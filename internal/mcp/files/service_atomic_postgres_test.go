package files

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAtomicPostgresAdmitsNetQuotaAndReplays(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.settings.MaxProjectBytes = 14
	root := "/memory/session"
	f.put("p", root+"/retired", "12345678")
	f.put("p", root+"/current", "ABC")
	existing := snapshotAtomic(t, f, "p", root)
	require.Len(t, existing.Files, 2)
	require.Equal(t, int64(3), existing.Files[0].SizeBytes)
	require.NotEmpty(t, existing.Files[0].Version)

	// First write would exceed project quota if applied per-file. The atomic
	// batch must calculate the final net size, including the later removal.
	batch := []AtomicMutation{
		{Path: root + "/current", Operation: "append", Content: "defg"},
		{Path: root + "/new", Operation: "truncate", Content: "1234567"},
		{Path: root + "/retired", Operation: "delete"},
	}
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, "p", root, existing.Revision, "first_request", batch))
	require.Equal(t, "ABCdefg", f.read("p", root+"/current"))
	require.Equal(t, "1234567", f.read("p", root+"/new"))
	_, err := f.svc.Read(WithPhysicalProjects(f.ctx), f.auth, "p", root+"/retired", 0, -1)
	require.True(t, IsCode(err, ErrCodeNotFound), "%v", err)
	after := snapshotAtomic(t, f, "p", root)
	require.NotEqual(t, existing.Revision, after.Revision)
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, "p", root, existing.Revision, "first_request", batch))
	require.Equal(t, after, snapshotAtomic(t, f, "p", root), "an ignored/lost acknowledgement cannot duplicate a write")
	require.Equal(t, "ABCdefg", f.read("p", root+"/current"))
	err = f.svc.CommitAtomic(f.ctx, f.auth, "p", root, after.Revision, "first_request", []AtomicMutation{})
	require.True(t, IsCode(err, ErrCodeInvalidArgument), "%v", err)
}

func TestAtomicPostgresQuotaAndFaultRollBackEveryWrite(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.settings.MaxProjectBytes = 9
	root := "/memory/session"
	f.put("p", root+"/first", "abc")
	before := snapshotAtomic(t, f, "p", root)
	mutations := []AtomicMutation{
		{Path: root + "/first", Operation: "append", Content: "BC"},
		{Path: root + "/second", Operation: "truncate", Content: "12345"},
	}
	err := f.svc.CommitAtomic(f.ctx, f.auth, "p", root, before.Revision, "over_quota", mutations)
	require.True(t, IsCode(err, ErrCodeQuotaExceeded), "%v", err)
	require.Equal(t, before, snapshotAtomic(t, f, "p", root))
	require.Equal(t, "abc", f.read("p", root+"/first"))

	// A real PostgreSQL failure occurs after the first path was already updated
	// and its history/outbox rows written inside the mutation transaction.
	_, err = f.svc.db.ExecContext(f.ctx, `
		CREATE FUNCTION atomic_test_fault() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.path = '/memory/session/second' THEN RAISE EXCEPTION 'test failure'; END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER atomic_test_fault BEFORE INSERT ON mcp_files FOR EACH ROW EXECUTE FUNCTION atomic_test_fault()`)
	require.NoError(t, err)
	err = f.svc.CommitAtomic(f.ctx, f.auth, "p", root, before.Revision, "faulted", mutations)
	require.True(t, IsCode(err, ErrCodeSearchBackend), "%v", err)
	require.Equal(t, before, snapshotAtomic(t, f, "p", root))
	var receipts, versions int
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM mcp_file_atomic_receipts").Scan(&receipts))
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM mcp_file_versions").Scan(&versions))
	require.Zero(t, receipts)
	require.Zero(t, versions)
	_, err = f.svc.db.ExecContext(f.ctx, "DROP TRIGGER atomic_test_fault ON mcp_files")
	require.NoError(t, err)

	// No committed journal can poison the session after either failure.
	mutations[1].Content = "1234"
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, "p", root, before.Revision, "retry_valid", mutations))
	require.Equal(t, "abcBC", f.read("p", root+"/first"))
	require.Equal(t, "1234", f.read("p", root+"/second"))
}

func TestAtomicPostgresOrdinaryMutationInvalidatesStaleBatch(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.put(DefaultProject, "/memory/s/inherited", "default")
	f.put("p", "/memory/s/state", "initial")
	before := snapshotAtomic(t, f, "p", "/memory/s")
	require.Len(t, before.Files, 1)
	require.Equal(t, "/memory/s/state", before.Files[0].Path)
	commit := func(token, id string) error {
		return f.svc.CommitAtomic(f.ctx, f.auth, "p", "/memory/s", token, id,
			[]AtomicMutation{{Path: "/memory/s/state", Operation: "truncate", Content: "planned"}})
	}

	// Unrelated project/tenant/session writes do not force a replan.
	f.put("p", "/memory/sibling/state", "other session")
	f.put("q", "/memory/s/state", "other project")
	_, err := f.svc.Write(f.ctx, f.foreign, "p", "/memory/s/state", "other tenant", "utf-8", 0, WriteModeTruncate)
	require.NoError(t, err)
	require.Equal(t, before.Revision, snapshotAtomic(t, f, "p", "/memory/s").Revision)

	// An ordinary write or a namespace rename must win over a stale snapshot.
	f.put("p", "/memory/s/state", "newer")
	err = commit(before.Revision, "stale_replace")
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	require.Equal(t, "newer", f.read("p", "/memory/s/state"))
	fresh := snapshotAtomic(t, f, "p", "/memory/s")
	_, err = f.svc.Rename(WithPhysicalProjects(f.ctx), f.auth, RenameRequest{Project: "p", FromPath: "/memory/s", ToPath: "/moved/s"})
	require.NoError(t, err)
	err = commit(fresh.Revision, "stale_rename")
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	require.Equal(t, "newer", f.read("p", "/moved/s/state"))

	// Empty -> create -> delete is a distinct generation even after all
	// visible files disappear. The stale writer must not recreate the file.
	empty := snapshotAtomic(t, f, "p", "/memory/s")
	f.put("p", "/memory/s/state", "transient")
	_, err = f.svc.Delete(WithPhysicalProjects(f.ctx), f.auth, "p", "/memory/s", true)
	require.NoError(t, err)
	require.Empty(t, snapshotAtomic(t, f, "p", "/memory/s").Files)
	err = commit(empty.Revision, "stale_delete")
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	_, err = f.svc.Read(WithPhysicalProjects(f.ctx), f.auth, "p", "/memory/s/state", 0, -1)
	require.True(t, IsCode(err, ErrCodeNotFound), "%v", err)
}

func TestAtomicPostgresConcurrentQuotaAndVisibility(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.settings.MaxProjectBytes = 6
	a := snapshotAtomic(t, f, "p", "/memory/a")
	b := snapshotAtomic(t, f, "p", "/memory/b")
	ready, release := make(chan struct{}), make(chan struct{})
	first, second := make(chan error, 1), make(chan error, 1)
	go func() {
		first <- f.svc.CommitAtomicWithGuard(f.ctx, f.auth, "p", "/memory/a", a.Revision, "first",
			[]AtomicMutation{{Path: "/memory/a/x", Operation: "truncate", Content: "xxx"}, {Path: "/memory/a/y", Operation: "truncate", Content: "yyy"}},
			func(_ *sql.Tx, apply func() error) error {
				err := apply()
				close(ready)
				<-release
				return err
			})
	}()
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	select {
	case <-ready:
	case err := <-first:
		t.Fatalf("first batch returned before the visibility barrier: %v", err)
	}
	require.Equal(t, a, snapshotAtomic(t, f, "p", "/memory/a"), "readers do not see uncommitted files")
	go func() {
		second <- f.svc.CommitAtomic(f.ctx, f.auth, "p", "/memory/b", b.Revision, "second",
			[]AtomicMutation{{Path: "/memory/b/z", Operation: "truncate", Content: "z"}})
	}()
	close(release)
	released = true
	require.NoError(t, <-first)
	err := <-second
	require.True(t, IsCode(err, ErrCodeQuotaExceeded), "%v", err)
	require.Len(t, snapshotAtomic(t, f, "p", "/memory/a").Files, 2)
	require.Equal(t, b, snapshotAtomic(t, f, "p", "/memory/b"))
}

func TestAtomicPostgresScopeAndVersion(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	root := "/memory/s"
	f.put("p", root+"/data", "p-data")
	f.put("q", root+"/data", "q-data")
	before := snapshotAtomic(t, f, "p", root)
	_, err := f.svc.SnapshotAtomic(f.ctx, AuthContext{}, "p", root)
	require.True(t, IsCode(err, ErrCodePermissionDenied), "%v", err)
	op := []AtomicMutation{{Path: root + "/data", Operation: "truncate", Content: "changed"}}
	err = f.svc.CommitAtomic(f.ctx, f.foreign, "p", root, before.Revision, "bad_tenant", op)
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	err = f.svc.CommitAtomic(f.ctx, f.auth, "q", root, before.Revision, "bad_project", op)
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	err = f.svc.CommitAtomic(f.ctx, f.auth, "p", root, before.Revision, "bad_root", []AtomicMutation{{Path: "/memory/sibling/data", Operation: "delete"}})
	require.True(t, IsCode(err, ErrCodePermissionDenied), "%v", err)
	// Version-pinned physical reads still use the shared FileIO API.
	readCtx, err := WithFilePreconditions(WithPhysicalProjects(context.Background()), f.auth, "p", root+"/data",
		FileOperationRead, FilePreconditions{ExpectedVersion: before.Files[0].Version})
	require.NoError(t, err)
	_, err = f.svc.Read(readCtx, f.auth, "p", root+"/data", 0, -1)
	require.NoError(t, err)
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, "p", root, before.Revision, "good", op))
	_, err = f.svc.Read(readCtx, f.auth, "p", root+"/data", 0, -1)
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
}

func snapshotAtomic(t *testing.T, f *overlayFixture, project, root string) AtomicSnapshot {
	t.Helper()
	out, err := f.svc.SnapshotAtomic(f.ctx, f.auth, project, root)
	require.NoError(t, err)
	return out
}

func TestAtomicPostgresAdditiveUpgradePreservesLegacyRowsAndLedger(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	// This fixture uses a private, disposable schema. Remove only the new
	// feature objects to reproduce a successful version-3 deployment before
	// the rolling upgrade; the old FileIO tables and revision trigger remain.
	_, err := f.svc.db.ExecContext(f.ctx, `
		DROP TRIGGER mcp_file_track_atomic_clock ON mcp_files;
		DROP FUNCTION mcp_file_track_atomic_clock();
		DROP FUNCTION mcp_file_touch_atomic_clock(TEXT,TEXT,TEXT);
		DROP TABLE mcp_file_atomic_clocks, mcp_file_atomic_receipts;`)
	require.NoError(t, err)
	root, project := "/memory/legacy", "demo"
	f.put(project, root+"/existing", "old bytes")
	readBefore, err := f.svc.Read(f.ctx, f.auth, project, root+"/existing", 0, -1)
	require.NoError(t, err)
	before, err := readFileMigrationVersion(f.ctx, f.svc.db, true, false)
	require.NoError(t, err)
	require.NoError(t, RunMigrations(f.ctx, f.svc.db, nil))
	after, err := readFileMigrationVersion(f.ctx, f.svc.db, true, false)
	require.NoError(t, err)
	require.Equal(t, before, after, "older deployed binaries continue to accept the core schema")
	legacy, err := f.svc.Read(f.ctx, f.auth, project, root+"/existing", 0, -1)
	require.NoError(t, err)
	require.Equal(t, readBefore, legacy, "migration does not rewrite files or their versions")

	snap := snapshotAtomic(t, f, project, root)
	require.Len(t, snap.Files, 1)
	require.Equal(t, legacy.Version, snap.Files[0].Version)
	// A still-running ordinary writer uses the same longstanding schema and
	// statement shape. Its write invalidates a pending new-client snapshot.
	f.put(project, root+"/existing", "new ordinary writer value")
	err = f.svc.CommitAtomic(f.ctx, f.auth, project, root, snap.Revision, "stale_upgrade",
		[]AtomicMutation{{Path: root + "/existing", Operation: "truncate", Content: "stale"}})
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
	require.Equal(t, "new ordinary writer value", f.read(project, root+"/existing"))
	require.NoError(t, RunMigrations(f.ctx, f.svc.db, nil), "warm migration must remain repeatable")
}

func TestAtomicPostgresSnapshotOnlyDoesNotWriteOrWaitForWriter(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	project, root := "demo", "/memory/read"
	f.put(project, root+"/file", "one")
	snapshot := snapshotAtomic(t, f, project, root)
	tx, err := f.svc.db.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(f.ctx, "SELECT pg_advisory_xact_lock($1)", tenantLockKey(f.auth.APIKeyHash))
	require.NoError(t, err)
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, project, root, snapshot.Revision, "readonly", nil))
	var count int
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM mcp_file_atomic_receipts").Scan(&count))
	require.Zero(t, count)
	require.NoError(t, tx.Rollback())
	f.put(project, root+"/file", "two")
	err = f.svc.CommitAtomic(f.ctx, f.auth, project, root, snapshot.Revision, "readonly", nil)
	require.True(t, IsCode(err, ErrCodeVersionConflict), "%v", err)
}

func TestAtomicPostgresOptionalChangesCannotFailOrResurrectRequiredState(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.settings.MaxProjectBytes = 10
	project, root := "demo", "/memory/optional"
	for _, tt := range []struct {
		id      string
		option  AtomicMutation
		persist bool
	}{
		{id: "oversize", option: AtomicMutation{Path: root + "/metrics", Operation: "truncate", Content: "12345678901", Optional: true}},
		{id: "outside", option: AtomicMutation{Path: "/another/metrics", Operation: "truncate", Content: "x", Optional: true}},
		{id: "overlap", option: AtomicMutation{Path: root + "/data", Operation: "truncate", Content: "overlap", Optional: true}},
		{id: "accepted", option: AtomicMutation{Path: root + "/metrics", Operation: "truncate", Content: "x", Optional: true}, persist: true},
	} {
		t.Run(tt.id, func(t *testing.T) {
			snapshot := snapshotAtomic(t, f, project, root)
			batch := []AtomicMutation{{Path: root + "/data", Operation: "truncate", Content: "required"}, tt.option}
			require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, project, root, snapshot.Revision, tt.id, batch))
			require.Equal(t, "required", f.read(project, root+"/data"))
			metrics, err := f.svc.Read(WithPhysicalProjects(f.ctx), f.auth, project, root+"/metrics", 0, -1)
			if tt.persist {
				require.NoError(t, err)
				require.Equal(t, "x", metrics.Content)
			} else {
				require.True(t, IsCode(err, ErrCodeNotFound), "%v", err)
			}
			_, err = f.svc.Delete(WithPhysicalProjects(f.ctx), f.auth, project, root, true)
			require.NoError(t, err)
			require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, project, root, snapshot.Revision, tt.id, batch))
			require.Empty(t, snapshotAtomic(t, f, project, root).Files, "retry must not recreate any required or optional files after deletion")
		})
	}
}

func TestAtomicPostgresOptionalSQLFailureRollsBackOnlyTelemetry(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	root := "/memory/s"
	revision := snapshotAtomic(t, f, "p", root).Revision
	_, err := f.svc.db.ExecContext(f.ctx, `
		CREATE FUNCTION fail_only_optional() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.path = '/memory/s/failed-metrics' THEN RAISE EXCEPTION 'optional failure'; END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER fail_only_optional BEFORE INSERT ON mcp_files FOR EACH ROW EXECUTE FUNCTION fail_only_optional()`)
	require.NoError(t, err)
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, "p", root, revision, "failed_optional", []AtomicMutation{
		{Path: root + "/data", Operation: "truncate", Content: "required"},
		{Path: root + "/metrics", Operation: "truncate", Content: "reverted", Optional: true},
		{Path: root + "/failed-metrics", Operation: "truncate", Content: "errors", Optional: true},
	}))
	snapshot := snapshotAtomic(t, f, "p", root)
	require.Len(t, snapshot.Files, 1)
	require.Equal(t, root+"/data", snapshot.Files[0].Path)
	require.Equal(t, "required", f.read("p", root+"/data"))
}
