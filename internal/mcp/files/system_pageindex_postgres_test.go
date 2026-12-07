package files

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPageIndexPostgresTenantQuota exercises the same SystemFS used by trees
// and catalogs, under small deterministic limits on a disposable database.
func TestPageIndexPostgresTenantQuota(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	require.Equal(t, int64(100_000_000), f.svc.pageIndexLimit.bytes)
	require.Equal(t, int64(65_535), f.svc.pageIndexLimit.files)
	f.svc.pageIndexLimit = tenantUsage{bytes: 10, files: 3}
	f.svc.settings.MaxTenantBytes = 5
	sys, err := f.svc.SystemNamespace(PageIndexSystemOwner)
	require.NoError(t, err)
	ctxFor := func(a AuthContext, p string) context.Context { return WithPageIndexProject(f.ctx, a, p) }
	write := func(a AuthContext, p, path, payload string) error {
		return sys.Write(ctxFor(a, p), PageIndexStorageProject(a, p), path, []byte(payload))
	}
	const catalog = "/pageindex/index.json"
	const tree = "/pageindex/tree.json"

	f.put("first", "/user.txt", "12345")
	require.NoError(t, write(f.auth, "first", catalog, "1234"))
	require.NoError(t, write(f.auth, "second", catalog, "123456"))
	require.NoError(t, write(f.foreign, "first", catalog, "0123456789"))
	require.True(t, IsCode(write(f.auth, "third", tree, "x"), ErrCodeQuotaExceeded))
	require.True(t, IsCode(write(f.foreign, "third", tree, "x"), ErrCodeQuotaExceeded))

	for _, entry := range []struct {
		auth AuthContext
		want string
	}{{f.auth, "1234"}, {f.foreign, "0123456789"}} {
		body, err := sys.Read(ctxFor(entry.auth, "first"), PageIndexStorageProject(entry.auth, "first"), catalog)
		require.NoError(t, err)
		require.Equal(t, entry.want, string(body))
	}

	list, err := sys.List(ctxFor(f.auth, "first"), PageIndexStorageProject(f.auth, "first"), "/pageindex")
	require.NoError(t, err)
	require.Equal(t, []string{catalog}, list)
	userRows, err := f.svc.List(f.ctx, f.auth, PageIndexStorageProject(f.auth, "first"), "", 8, 1000)
	require.NoError(t, err)
	require.Empty(t, userRows.Entries)
	_, err = f.svc.Read(f.ctx, f.auth, PageIndexStorageProject(f.auth, "first"), catalog, 0, -1)
	require.True(t, IsCode(err, ErrCodeNotFound), "%v", err)

	require.NoError(t, write(f.auth, "second", catalog, "12"))
	require.NoError(t, write(f.auth, "third", tree, "1234"))
	require.NoError(t, write(f.auth, "third", tree, "12"))
	// Eight bytes in use, but all three file slots are taken.
	require.True(t, IsCode(write(f.auth, "third", "/pageindex/_meta.json", "{}"), ErrCodeQuotaExceeded))
	require.NoError(t, sys.Delete(ctxFor(f.auth, "first"), PageIndexStorageProject(f.auth, "first"), catalog))
	require.NoError(t, write(f.auth, "third", "/pageindex/_meta.json", "{}"))
}

// TestPageIndexPostgresConcurrentProjectAdmission checks one shared allowance
// for different projects and backend connections.
func TestPageIndexPostgresConcurrentProjectAdmission(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.pageIndexLimit = tenantUsage{bytes: 9, files: 5}
	sys, err := f.svc.SystemNamespace(PageIndexSystemOwner)
	require.NoError(t, err)
	start := make(chan struct{})
	out := make(chan error, 2)
	for _, project := range []string{"one", "two"} {
		go func() {
			<-start
			ctx := WithPageIndexProject(f.ctx, f.auth, project)
			out <- sys.Write(ctx, PageIndexStorageProject(f.auth, project), "/pageindex/index.json", []byte("12345"))
		}()
	}
	close(start)
	var committed, refused int
	for range 2 {
		switch err := <-out; {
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

func TestPageIndexPostgresPreservesLegacyCatalogs(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	db := f.svc.db
	const catalog, tree = "/pageindex/index.json", "/pageindex/tree.json"
	const oldCatalog = `{"/doc.md":{"doc_id":"tree"}}`
	const oldTree = `{"doc_description":"original"}`
	const legacyProject = "past"
	// Simulate the old writer's physical keys in a disposable schema. The
	// migrated deployment never calls this unscoped storage path.
	legacy := AuthContext{APIKeyHash: pageIndexStorageIdentity}
	legacyCtx := contextWithSystemOwner(f.ctx, PageIndexSystemOwner)
	seed := func(a AuthContext, p, path, body string) WriteResult {
		result, err := f.svc.WriteWith(legacyCtx, legacy, PageIndexStorageProject(a, p), path, body, encodingUTF8, 0,
			WriteModeTruncate, WriteOpts{SystemOwner: PageIndexSystemOwner})
		require.NoError(t, err)
		return result
	}
	for _, a := range []AuthContext{f.auth, f.foreign} {
		_, err := f.svc.Write(WithPhysicalProjects(f.ctx), a, legacyProject, "/doc.md", "source", encodingUTF8, 0, WriteModeTruncate)
		require.NoError(t, err)
		seed(a, legacyProject, catalog, oldCatalog)
		seed(a, legacyProject, tree, oldTree)
	}
	// The second write provides an existing file version to preserve.
	write := seed(f.auth, legacyProject, tree, oldTree)
	seed(f.auth, "orphan", tree, strings.Repeat("x", 4))
	key := PageIndexStorageProject(f.auth, legacyProject)
	before, err := f.svc.Read(legacyCtx, legacy, key, tree, 0, -1)
	require.NoError(t, err)
	require.Equal(t, write.Version, before.Version)
	// Roll just this isolated schema's ledger back one step without touching
	// the seeded data. Run the normal startup path twice.
	_, err = db.ExecContext(f.ctx, `DROP TABLE mcp_pageindex_tenants;
		DELETE FROM mcp_file_schema_migrations WHERE version = 4;
		INSERT INTO mcp_file_schema_migrations (version) VALUES (3)`)
	require.NoError(t, err)
	require.NoError(t, RunMigrations(f.ctx, db, nil))
	require.NoError(t, RunMigrations(f.ctx, db, nil))
	after, err := f.svc.Read(legacyCtx, legacy, key, tree, 0, -1)
	require.NoError(t, err)
	require.Equal(t, before, after)
	counts := func() int {
		var n int
		require.NoError(t, db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM mcp_pageindex_tenants`).Scan(&n))
		return n
	}
	require.Equal(t, 2, counts(), "only attributable legacy projects migrate")
	used, err := f.svc.readPageIndexTenantUsage(f.ctx, db, f.auth.APIKeyHash)
	require.NoError(t, err)
	require.Equal(t, tenantUsage{bytes: int64(len(oldCatalog) + len(oldTree)), files: 2}, used)

	sys, err := f.svc.SystemNamespace(PageIndexSystemOwner)
	require.NoError(t, err)
	for _, a := range []AuthContext{f.auth, f.foreign} {
		ctx := WithPageIndexProject(f.ctx, a, legacyProject)
		project := PageIndexStorageProject(a, legacyProject)
		body, err := sys.Read(ctx, project, catalog)
		require.NoError(t, err)
		require.Equal(t, oldCatalog, string(body))
		body, err = sys.Read(ctx, project, tree)
		require.NoError(t, err)
		require.Equal(t, oldTree, string(body))
	}
	f.svc.pageIndexLimit = tenantUsage{bytes: used.bytes, files: 3}
	ctx := WithPageIndexProject(f.ctx, f.auth, "orphan")
	orphan := PageIndexStorageProject(f.auth, "orphan")
	err = sys.Write(ctx, orphan, tree, []byte("larger"))
	require.True(t, IsCode(err, ErrCodeQuotaExceeded), "%v", err)
	require.Equal(t, 3, counts(), "a denied write must not unaccount a verified legacy association")
	body, err := sys.Read(ctx, orphan, tree)
	require.NoError(t, err)
	require.Equal(t, "xxxx", string(body))
	require.NoError(t, sys.Write(ctx, orphan, tree, []byte("xxx")))
	require.NoError(t, sys.Delete(ctx, orphan, tree))
	require.Equal(t, 2, counts(), "empty projects keep no quota mapping")
}

// TestPageIndexPostgresAtomicFileQuota checks the real net file-count admission
// with four slots, including a first publication that must not spend its first slot.
func TestPageIndexPostgresAtomicFileQuota(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.pageIndexLimit = tenantUsage{bytes: 1000, files: 4}
	raw, err := f.svc.SystemNamespace(PageIndexSystemOwner)
	require.NoError(t, err)
	sys, ok := raw.(PageIndexTransactionalFS)
	require.True(t, ok)
	paths := []string{"/tree.json", "/index.json", "/_meta.json"}
	put := func(project string) error {
		return sys.UpdatePageIndex(f.ctx, f.svc, f.auth, project, func(tx PageIndexTx) error {
			for _, path := range paths {
				if err := tx.Write(path, []byte("{}")); err != nil {
					return err
				}
			}
			return nil
		})
	}
	require.NoError(t, put("first"))
	require.True(t, IsCode(put("second"), ErrCodeQuotaExceeded))
	project := PageIndexStorageProject(f.auth, "second")
	scoped := WithPageIndexProject(f.ctx, f.auth, "second")
	active, err := raw.List(scoped, project, "")
	require.NoError(t, err)
	require.Empty(t, active)
	usage, err := f.svc.readPageIndexTenantUsage(f.ctx, f.svc.db, f.auth.APIKeyHash)
	require.NoError(t, err)
	require.Equal(t, tenantUsage{bytes: 6, files: 3}, usage)
	require.NoError(t, raw.Write(scoped, project, "/fixture.json", []byte("{}")))
	f.svc.pageIndexLimit.bytes = 8
	require.NoError(t, sys.UpdatePageIndex(f.ctx, f.svc, f.auth, "second", func(tx PageIndexTx) error {
		// Tenants at quota may replace a slot; final, not intermediate, usage governs.
		if err := tx.Write("/replacement.json", []byte("{}")); err != nil {
			return err
		}
		return tx.Delete([]string{"/fixture.json"})
	}))
	usage, err = f.svc.readPageIndexTenantUsage(f.ctx, f.svc.db, f.auth.APIKeyHash)
	require.NoError(t, err)
	require.Equal(t, tenantUsage{bytes: 8, files: 4}, usage)
}

// TestPageIndexPostgresCancelledTransaction verifies cancellation after the
// staged writes still rolls back files, version rows and project association.
func TestPageIndexPostgresCancelledTransaction(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	raw, err := f.svc.SystemNamespace(PageIndexSystemOwner)
	require.NoError(t, err)
	sys, ok := raw.(PageIndexTransactionalFS)
	require.True(t, ok)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	err = sys.UpdatePageIndex(ctx, f.svc, f.auth, "cancel", func(tx PageIndexTx) error {
		if err := tx.Write("/tree.json", []byte("{}")); err != nil {
			return err
		}
		if err := tx.Write("/index.json", []byte("{}")); err != nil {
			return err
		}
		cancel()
		return nil
	})
	require.Error(t, err)
	var projects int
	require.NoError(t, f.svc.db.QueryRowContext(f.ctx, "SELECT count(*) FROM mcp_pageindex_tenants WHERE tenant = $1", f.auth.APIKeyHash).Scan(&projects))
	require.Zero(t, projects)
	usage, err := f.svc.readPageIndexTenantUsage(f.ctx, f.svc.db, f.auth.APIKeyHash)
	require.NoError(t, err)
	require.Equal(t, tenantUsage{}, usage)
}
