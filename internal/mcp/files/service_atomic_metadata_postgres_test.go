package files

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func overrideAtomicTime(t *testing.T, f *overlayFixture, now time.Time) {
	t.Helper()
	// Private test schema only; use the same generation/expiry source as the
	// production code and no sleep or application-side clock offsets.
	_, err := f.svc.db.ExecContext(f.ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION mcp_file_atomic_now() RETURNS TIMESTAMPTZ
		LANGUAGE SQL STABLE AS 'SELECT TIMESTAMPTZ ''%s'''`, now.UTC().Format(time.RFC3339Nano)))
	require.NoError(t, err)
}

func overrideAtomicLimit(t *testing.T, f *overlayFixture, kind string, limit int) {
	t.Helper()
	require.Contains(t, []string{"clock", "receipt"}, kind)
	_, err := f.svc.db.ExecContext(f.ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION mcp_file_atomic_%s_limit() RETURNS BIGINT
		LANGUAGE SQL IMMUTABLE AS 'SELECT %d::bigint'`, kind, limit))
	require.NoError(t, err)
}

func TestAtomicMetadataPostgresReceiptLifecycle(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.auth.APIKeyHash = "atomic-metadata-lifecycle"
	var receiptLimit, clockLimit int
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT mcp_file_atomic_receipt_limit(), mcp_file_atomic_clock_limit()").
		Scan(&receiptLimit, &clockLimit))
	require.Equal(t, 50_000, receiptLimit)
	require.Equal(t, 100_000, clockLimit)
	overrideAtomicLimit(t, f, "receipt", 1)
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	overrideAtomicTime(t, f, start)
	project, root := "alpha", "/meta"
	change := []AtomicMutation{{Path: "/meta/x", Operation: "append", Content: "one"}}
	first := snapshotAtomic(t, f, project, root)
	const unchanged = "/read-only"
	read := snapshotAtomic(t, f, project, unchanged)
	for _, attempt := range []struct {
		auth          AuthContext
		project, root string
	}{
		{f.foreign, project, unchanged},
		{f.auth, "beta", unchanged},
		{f.auth, project, "/other-read-only"},
	} {
		err := f.svc.ValidateAtomicRevision(f.ctx, attempt.auth, attempt.project, attempt.root, read.Revision)
		require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	}
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, project, root, first.Revision, "original", change))
	var created, expires time.Time
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, `SELECT created_at, expires_at
		FROM mcp_file_atomic_receipts WHERE request_id = 'original'`).Scan(&created, &expires))
	require.Equal(t, start.UnixMicro(), created.UnixMicro())
	require.Equal(t, 168*time.Hour, expires.Sub(created))

	overrideAtomicTime(t, f, start.Add(time.Hour-time.Microsecond))
	require.NoError(t, f.svc.ValidateAtomicRevision(f.ctx, f.auth, project, unchanged, read.Revision))
	// Namespace and age no longer qualify, but the retained exact receipt does.
	overrideAtomicTime(t, f, start.Add(time.Hour))
	err := f.svc.ValidateAtomicRevision(f.ctx, f.auth, project, unchanged, read.Revision)
	require.True(t, IsCode(err, ErrCodeVersionConflict), "even unchanged snapshots expire: %v", err)
	err = f.svc.ValidateAtomicRevision(f.ctx, f.auth, project, root, first.Revision)
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	restarted, err := NewService(f.svc.db, f.svc.settings, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.NoError(t, restarted.CommitAtomic(f.ctx, f.auth, project, root, first.Revision, "original", change))
	err = restarted.CommitAtomic(f.ctx, f.auth, project, root, first.Revision, "original",
		[]AtomicMutation{{Path: "/meta/x", Operation: "append", Content: "different"}})
	require.True(t, IsCode(err, ErrCodeInvalidArgument), "%v", err)

	fresh := snapshotAtomic(t, f, "beta", root)
	require.NoError(t, restarted.ValidateAtomicRevision(f.ctx, f.auth, "beta", root, fresh.Revision),
		"a restarted service shares the signing key")
	require.NoError(t, restarted.CommitAtomic(f.ctx, f.auth, "beta", root, fresh.Revision, "read_only", nil))
	err = restarted.CommitAtomic(f.ctx, f.auth, "beta", root, fresh.Revision, "other", change)
	require.True(t, IsCode(err, ErrCodeQuotaExceeded), "%v", err)

	// Expired receipt can be reclaimed on admission. Its old snapshot cannot
	// perform a second write, including when using the same request ID.
	overrideAtomicTime(t, f, start.Add(168*time.Hour))
	second := snapshotAtomic(t, f, "beta", root)
	require.NoError(t, restarted.CommitAtomic(f.ctx, f.auth, "beta", root, second.Revision, "later", change))
	err = restarted.CommitAtomic(f.ctx, f.auth, project, root, first.Revision, "original", change)
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	require.Equal(t, "one", f.read(project, "/meta/x"))
	var ids string
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT string_agg(request_id, ',') FROM mcp_file_atomic_receipts").Scan(&ids))
	require.Equal(t, "later", ids)
	overrideAtomicTime(t, f, start.Add(2*168*time.Hour))
	n, err := restarted.sweepAtomicReceipts(f.ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	var used int
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT receipt_count FROM mcp_file_atomic_tenants WHERE apikey_hash = $1", f.auth.APIKeyHash).Scan(&used))
	require.Zero(t, used)
}

func TestAtomicMetadataPostgresReceiptConcurrentAdmission(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.auth.APIKeyHash = "atomic-metadata-concurrency"
	overrideAtomicLimit(t, f, "receipt", 1)
	const root = "/meta"
	projects := []string{"alpha", "beta"}
	start := make(chan struct{})
	outcomes := make(chan error, len(projects))
	for _, project := range projects {
		snapshot := snapshotAtomic(t, f, project, root)
		go func() {
			<-start
			outcomes <- f.svc.CommitAtomic(f.ctx, f.auth, project, root, snapshot.Revision, "commit",
				[]AtomicMutation{{Path: "/meta/x", Operation: "truncate", Content: "one"}})
		}()
	}
	close(start)
	var committed, refused int
	for range projects {
		err := <-outcomes
		switch {
		case err == nil:
			committed++
		case IsCode(err, ErrCodeQuotaExceeded):
			refused++
		default:
			require.NoError(t, err)
		}
	}
	require.Equal(t, 1, committed)
	require.Equal(t, 1, refused)
}

func TestAtomicMetadataPostgresEpochAndMixedWriterCleanup(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.auth.APIKeyHash = "atomic-metadata-clocks"
	f.foreign.APIKeyHash = "atomic-metadata-foreign"
	overrideAtomicLimit(t, f, "clock", 5)
	const root = "/never-written"
	base := snapshotAtomic(t, f, "alpha", root)
	foreign, err := f.svc.SnapshotAtomic(f.ctx, f.foreign, "alpha", root)
	require.NoError(t, err)
	f.put("alpha", "/source/nested/file", "retained")
	f.put("beta", "/churn/file", "temporary")
	checkClocks := func(wantEpoch, wantCount int) {
		t.Helper()
		var epoch, tracked, actual int
		err := f.svc.db.QueryRowContext(f.ctx, `SELECT epoch, clock_count,
			(SELECT count(*) FROM mcp_file_atomic_clocks WHERE apikey_hash = $1)
			FROM mcp_file_atomic_tenants WHERE apikey_hash = $1`, f.auth.APIKeyHash).Scan(&epoch, &tracked, &actual)
		require.NoError(t, err)
		require.Equal(t, wantEpoch, epoch)
		require.Equal(t, wantCount, tracked)
		require.Equal(t, actual, tracked)
		require.LessOrEqual(t, tracked, 5)
	}
	checkClocks(1, 5)
	require.NoError(t, f.svc.ValidateAtomicRevision(f.ctx, f.auth, "alpha", root, base.Revision))

	// Execute a longstanding SQL UPDATE shape independent of the new Go
	// mutation code. Clock resets must be covered by the existing trigger.
	changeLegacy := func(tx *sql.Tx) {
		t.Helper()
		_, err := tx.ExecContext(f.ctx, `UPDATE mcp_files SET project = 'gamma'
			WHERE apikey_hash = $1 AND project = 'beta' AND path = '/churn/file'`, f.auth.APIKeyHash)
		require.NoError(t, err)
	}
	tx, err := f.svc.db.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	changeLegacy(tx)
	var epoch int
	require.NoError(t, tx.QueryRowContext(f.ctx, "SELECT epoch FROM mcp_file_atomic_tenants WHERE apikey_hash = $1", f.auth.APIKeyHash).Scan(&epoch))
	require.Equal(t, 2, epoch)
	require.NoError(t, tx.Rollback())
	checkClocks(1, 5)
	require.NoError(t, f.svc.ValidateAtomicRevision(f.ctx, f.auth, "alpha", root, base.Revision))

	tx2, err := f.svc.db.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx2.Rollback() })
	changeLegacy(tx2)
	require.NoError(t, tx2.Commit())
	checkClocks(2, 2)
	err = f.svc.ValidateAtomicRevision(f.ctx, f.auth, "alpha", root, base.Revision)
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	require.NoError(t, f.svc.ValidateAtomicRevision(f.ctx, f.foreign, "alpha", root, foreign.Revision))
	fresh := snapshotAtomic(t, f, "alpha", root)
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, "alpha", root, fresh.Revision, "fresh", nil))

	// Ordinary recursive deletes and cross-project renames can advance the
	// epoch, but they must never be refused just because clock rows are full.
	f.put("gamma", "/churn/else", "other")
	f.put("gamma", "/third/one", "other")
	checkClocks(2, 5)
	_, err = f.svc.Delete(WithPhysicalProjects(f.ctx), f.auth, "alpha", "/source", true)
	require.NoError(t, err)
	checkClocks(3, 3)
	_, err = f.svc.Rename(WithPhysicalProjects(f.ctx), f.auth, RenameRequest{
		Project: "gamma", FromPath: "/third", TargetProject: "delta", ToPath: "/destination",
	})
	require.NoError(t, err)
	checkClocks(4, 2)
	require.Equal(t, "other", f.read("delta", "/destination/one"))
}

func TestAtomicMetadataPostgresUpgradesOriginalReceipts(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.auth.APIKeyHash = "atomic-metadata-upgrade"
	const project, root = "alpha", "/meta"
	// Reinstall only the original atomic feature schema in a private test DB
	// before writing representative legacy data (not a production rollback).
	dropTestAtomicFeatureSchema(t, f)
	for _, statement := range atomicSchemaStatements {
		_, err := f.svc.db.ExecContext(f.ctx, statement)
		require.NoError(t, err)
	}

	old, err := atomicScopeRevision(f.ctx, f.svc.db, f.auth.APIKeyHash, project, root)
	require.NoError(t, err)
	change := []AtomicMutation{{Path: "/meta/x", Operation: "append", Content: "legacy"}}
	f.put(project, "/meta/x", "legacy")
	digest, err := atomicDigest(struct {
		Root, Revision string
		Operations     []AtomicMutation
	}{root, old, change})
	require.NoError(t, err)
	_, err = f.svc.db.ExecContext(f.ctx, `INSERT INTO mcp_file_atomic_receipts (apikey_hash, project, request_id, digest)
		VALUES ($1, $2, 'before_upgrade', $3)`, f.auth.APIKeyHash, project, digest)
	require.NoError(t, err)

	require.NoError(t, RunMigrations(f.ctx, f.svc.db, nil))
	var count int
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT receipt_count FROM mcp_file_atomic_tenants WHERE apikey_hash = $1", f.auth.APIKeyHash).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, project, root, old, "before_upgrade", change))
	require.Equal(t, "legacy", f.read(project, "/meta/x"))
	err = f.svc.CommitAtomic(f.ctx, f.auth, project, root, old, "no_legacy_receipt", change)
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	// A still-running original atomic writer uses this insert shape and
	// must not create a new unsealed receipt. Existing file data stays put.
	tx, err := f.svc.db.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(f.ctx, "UPDATE mcp_files SET content = 'temporary text' WHERE apikey_hash = $1", f.auth.APIKeyHash)
	require.NoError(t, err)
	_, err = tx.ExecContext(f.ctx, `INSERT INTO mcp_file_atomic_receipts (apikey_hash, project, request_id, digest)
		VALUES ($1, $2, 'legacy_writer', $3)`, f.auth.APIKeyHash, project, digest)
	require.ErrorContains(t, err, "atomic FileIO writer upgrade required")
	require.NoError(t, tx.Rollback())
	require.Equal(t, "legacy", f.read(project, "/meta/x"))
	require.NoError(t, RunMigrations(f.ctx, f.svc.db, nil))
}

func dropTestAtomicFeatureSchema(t *testing.T, f *overlayFixture) {
	t.Helper()
	_, err := f.svc.db.ExecContext(f.ctx, `
		DROP TRIGGER mcp_file_track_atomic_clock ON mcp_files;
		DROP FUNCTION mcp_file_track_atomic_clock();
		DROP FUNCTION mcp_file_touch_atomic_clock(TEXT, TEXT, TEXT);
		DROP TABLE mcp_file_atomic_clocks, mcp_file_atomic_receipts, mcp_file_atomic_tenants, mcp_file_atomic_config;
		DROP FUNCTION mcp_file_count_atomic_receipt(), mcp_file_atomic_now(), mcp_file_atomic_receipt_limit(), mcp_file_atomic_clock_limit();`)
	require.NoError(t, err)
}

func TestAtomicMetadataPostgresDroppedOptionalRetainsReceipt(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.auth.APIKeyHash = "atomic-dropped-optional"
	f.svc.settings.MaxPayloadBytes = 1
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	overrideAtomicTime(t, f, start)
	const project, root, id = "alpha", "/meta", "optional"
	snapshot := snapshotAtomic(t, f, project, root)
	batch := []AtomicMutation{{Path: root + "/metric", Operation: "truncate", Content: "ok", Optional: true}}
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, project, root, snapshot.Revision, id, batch))
	require.Empty(t, snapshotAtomic(t, f, project, root).Files)
	var used int
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, `SELECT receipt_count FROM mcp_file_atomic_tenants
		WHERE apikey_hash = $1`, f.auth.APIKeyHash).Scan(&used))
	require.Equal(t, 1, used)
	overrideAtomicTime(t, f, start.Add(time.Hour))
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, project, root, snapshot.Revision, id, batch))
	changed := []AtomicMutation{{Path: root + "/metric", Operation: "truncate", Content: "no", Optional: true}}
	err := f.svc.CommitAtomic(f.ctx, f.auth, project, root, snapshot.Revision, id, changed)
	require.True(t, IsCode(err, ErrCodeInvalidArgument), "%v", err)
}

func TestAtomicMetadataPostgresGuardedReceiptAdmissionRollsBack(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.auth.APIKeyHash = "atomic-guard-admission"
	overrideAtomicLimit(t, f, "receipt", 1)
	const project, root = "alpha", "/meta"
	_, err := f.svc.db.ExecContext(f.ctx, "CREATE TABLE guarded_fixture (value TEXT NOT NULL)")
	require.NoError(t, err)
	guard := func(tx *sql.Tx, apply func() error) error {
		if _, err := tx.ExecContext(f.ctx, "INSERT INTO guarded_fixture VALUES ('done')"); err != nil {
			return err
		}
		return apply()
	}
	first := []AtomicMutation{{Path: root + "/first", Operation: "truncate", Content: "one"}}
	snapshot := snapshotAtomic(t, f, project, root)
	require.NoError(t, f.svc.CommitAtomicWithGuard(f.ctx, f.auth, project, root, snapshot.Revision, "first", first, guard))
	require.NoError(t, f.svc.CommitAtomicWithGuard(f.ctx, f.auth, project, root, snapshot.Revision, "first", first, guard),
		"an exact retry must not apply the guard again or need capacity")
	second := []AtomicMutation{{Path: root + "/second", Operation: "truncate", Content: "two"}}
	afterFirst := snapshotAtomic(t, f, project, root)
	err = f.svc.CommitAtomicWithGuard(f.ctx, f.auth, project, root, afterFirst.Revision, "second", second, guard)
	require.True(t, IsCode(err, ErrCodeQuotaExceeded), "%v", err)
	require.Equal(t, afterFirst.Files, snapshotAtomic(t, f, project, root).Files)
	require.NoError(t, f.svc.ValidateAtomicRevision(f.ctx, f.auth, project, root, afterFirst.Revision))
	var guards, receipts int
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT count(*) FROM guarded_fixture").Scan(&guards))
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT count(*) FROM mcp_file_atomic_receipts").Scan(&receipts))
	require.Equal(t, 1, guards)
	require.Equal(t, 1, receipts)
}

func TestAtomicMetadataPostgresExpiredLegacyReceiptsDoNotBlockAdmission(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.auth.APIKeyHash = "atomic-expired-legacy"
	const project, root = "alpha", "/meta"
	dropTestAtomicFeatureSchema(t, f)
	for _, statement := range atomicSchemaStatements {
		_, err := f.svc.db.ExecContext(f.ctx, statement)
		require.NoError(t, err)
	}
	// Seed earlier successful receipt metadata directly in the legacy schema.
	// The fixture is one small cleanup page plus one row, without generating
	// batches or making concurrent requests to reach a limit.
	_, err := f.svc.db.ExecContext(f.ctx, `INSERT INTO mcp_file_atomic_receipts (apikey_hash, project, request_id, digest)
		SELECT $1, $2, 'legacy_' || n, 'fixture_digest' FROM generate_series(1, $3::integer) AS n`,
		f.auth.APIKeyHash, project, atomicReceiptSweepSize+1)
	require.NoError(t, err)
	require.NoError(t, RunMigrations(f.ctx, f.svc.db, nil))
	overrideAtomicLimit(t, f, "receipt", 1)
	var expires time.Time
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT max(expires_at) FROM mcp_file_atomic_receipts").Scan(&expires))
	overrideAtomicTime(t, f, expires)

	snapshot := snapshotAtomic(t, f, project, root)
	batch := []AtomicMutation{{Path: root + "/new", Operation: "truncate", Content: "one"}}
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, project, root, snapshot.Revision, "new", batch))
	require.Equal(t, "one", f.read(project, root+"/new"))
	var physical, live int
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, `SELECT count(*), count(*) FILTER (WHERE expires_at > mcp_file_atomic_now())
		FROM mcp_file_atomic_receipts WHERE apikey_hash = $1`, f.auth.APIKeyHash).Scan(&physical, &live))
	require.Equal(t, 2, physical, "one cleanup page plus the successful new receipt")
	require.Equal(t, 1, live)
}
