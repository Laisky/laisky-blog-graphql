package pageindex

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
)

func pageIndexPostgres(t *testing.T) (*sql.DB, *files.Service) {
	t.Helper()
	dsn := os.Getenv("FILEIO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FILEIO_TEST_POSTGRES_DSN to a disposable PostgreSQL instance with pgvector")
	}
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	_, err = admin.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public")
	require.NoError(t, err)
	var nonce [12]byte
	_, err = rand.Read(nonce[:])
	require.NoError(t, err)
	schema := "pageindex_" + hex.EncodeToString(nonce[:])
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	cfg.RuntimeParams["search_path"] = schema + ",public"
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(8)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db, newPostgresPageIndexService(t, db)
}

func newPostgresPageIndexService(t *testing.T, db *sql.DB) *files.Service {
	t.Helper()
	settings := files.LoadSettingsFromConfig()
	settings.Search.Enabled = false
	service, err := files.NewService(db, settings, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	return service
}

func newPostgresPageIndexPlugin(t *testing.T, service *files.Service) *Plugin {
	t.Helper()
	settings := persistenceTestSettings()
	sys, err := service.SystemNamespace(SysOwner)
	require.NoError(t, err)
	tok, err := NewTokenizer(settings.LLM.IndexingModel)
	require.NoError(t, err)
	p, err := New(PluginDeps{UserFS: service, SystemFS: sys, Settings: settings, LLM: NewStubLLM(), Tokenizer: tok})
	require.NoError(t, err)
	p.now = func() time.Time { return time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC) }
	require.NoError(t, p.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, p.Stop(context.Background())) })
	return p
}

var pageIndexTestTenant = files.AuthContext{APIKey: "test-key", APIKeyHash: "test-a", UserIdentity: "user:a"}

func pageIndexWrite(t *testing.T, p *Plugin, auth files.AuthContext, project, path, body string) error {
	t.Helper()
	_, err := p.Write(context.Background(), auth, project, path, body, "utf-8", 0, files.WriteModeTruncate)
	return err
}

func pageIndexActiveUsage(t *testing.T, db *sql.DB, auth files.AuthContext) (bytes, count, projects int64) {
	t.Helper()
	require.NoError(t, db.QueryRow(`SELECT COALESCE(SUM(f.size), 0), COUNT(*) FROM mcp_files f
		JOIN mcp_pageindex_tenants p ON p.storage_project = f.project
		WHERE p.tenant = $1 AND f.apikey_hash = $2 AND f.system_owner = $3 AND NOT f.deleted`,
		auth.APIKeyHash, "system:"+SysOwner, SysOwner).Scan(&bytes, &count))
	require.NoError(t, db.QueryRow("SELECT count(*) FROM mcp_pageindex_tenants WHERE tenant = $1", auth.APIKeyHash).Scan(&projects))
	return bytes, count, projects
}

func requirePageIndexUsage(t *testing.T, db *sql.DB, auth files.AuthContext, bytes, count, projects int64) {
	t.Helper()
	b, c, p := pageIndexActiveUsage(t, db, auth)
	require.Equal(t, bytes, b, "active bytes")
	require.Equal(t, count, c, "active files")
	require.Equal(t, projects, p, "associated projects")
}

func TestPostgresPageIndexQuotaRefusalRollsBack(t *testing.T) {
	db, svc := pageIndexPostgres(t)
	p := newPostgresPageIndexPlugin(t, svc)
	auth, ctx := pageIndexTestTenant, context.Background()
	const fixture = "# Manual\n\nA normal document with indexed content."
	require.NoError(t, pageIndexWrite(t, p, auth, "seed", "/doc.md", fixture))
	pctx, project := scopedStorageProject(ctx, auth, "seed")
	sys, err := svc.SystemNamespace(SysOwner)
	require.NoError(t, err)
	tree, err := sys.Read(pctx, project, treePath(docIDFromAuth(auth, "seed", "/doc.md")))
	require.NoError(t, err)
	bytes, _, _ := pageIndexActiveUsage(t, db, auth)
	// Simulate unrelated stored usage with an accounting-only row. No large
	// allocation is needed to put the real tenant-byte admission at its edge.
	_, err = db.Exec(`UPDATE mcp_files SET size = size + $1
		WHERE project = $2 AND path = $3 AND apikey_hash = $4 AND system_owner = $5`,
		int64(100_000_000)-bytes-int64(len(tree))-16, project, metaPath(), "system:"+SysOwner, SysOwner)
	require.NoError(t, err)
	b, c, refs := pageIndexActiveUsage(t, db, auth)
	for range 2 {
		err := pageIndexWrite(t, p, auth, "next", "/doc.md", fixture)
		require.True(t, files.IsCode(err, files.ErrCodeQuotaExceeded), "%v", err)
	}
	requirePageIndexUsage(t, db, auth, b, c, refs)
	var physical int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM mcp_files WHERE project = $1
		AND apikey_hash = $2 AND system_owner = $3 AND NOT deleted`,
		files.PageIndexStorageProject(auth, "next"), "system:"+SysOwner, SysOwner).Scan(&physical))
	require.Zero(t, physical, "even unassociated PageIndex rows must not persist")
}

func TestPostgresPageIndexFinalDeleteReleasesUsage(t *testing.T) {
	db, svc := pageIndexPostgres(t)
	p := newPostgresPageIndexPlugin(t, svc)
	auth := pageIndexTestTenant
	for _, tc := range []struct {
		project, target string
		recursive       bool
	}{{"exact", "/docs/doc.md", false}, {"recursive", "/docs", true}} {
		t.Run(tc.project, func(t *testing.T) {
			require.NoError(t, pageIndexWrite(t, p, auth, tc.project, "/docs/doc.md", "# Manual\n\nA normal document."))
			_, err := p.Delete(context.Background(), auth, tc.project, tc.target, tc.recursive)
			require.NoError(t, err)
			requirePageIndexUsage(t, db, auth, 0, 0, 0)
		})
	}
}

func TestPostgresPageIndexTransactionalFailures(t *testing.T) {
	for _, pathKind := range []string{"tree", "catalog", "meta"} {
		t.Run(pathKind, func(t *testing.T) {
			db, svc := pageIndexPostgres(t)
			p := newPostgresPageIndexPlugin(t, svc)
			ctx, auth := context.Background(), pageIndexTestTenant
			const doc, project = "/doc.md", "replace"
			require.NoError(t, pageIndexWrite(t, p, auth, project, doc, "# Old\n\nOriginal live text."))
			scoped, key := scopedStorageProject(ctx, auth, project)
			sys, err := svc.SystemNamespace(SysOwner)
			require.NoError(t, err)
			treeKey := treePath(docIDFromAuth(auth, project, doc))
			pathByKind := map[string]string{"tree": treeKey, "catalog": indexPath(), "meta": metaPath()}
			original := make(map[string][]byte, len(pathByKind))
			for _, path := range pathByKind {
				original[path], err = sys.Read(scoped, key, path)
				require.NoError(t, err)
			}
			b, c, refs := pageIndexActiveUsage(t, db, auth)
			_, err = db.Exec(`CREATE TABLE pageindex_test_failpoint (path TEXT NOT NULL);
				CREATE FUNCTION reject_pageindex_stage() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN IF NEW.system_owner = 'pageindex' AND EXISTS (SELECT 1 FROM pageindex_test_failpoint WHERE path = NEW.path) THEN
					RAISE EXCEPTION 'forced PageIndex persistence failure';
				END IF; RETURN NEW; END $$;
				CREATE TRIGGER reject_pageindex_stage BEFORE INSERT OR UPDATE ON mcp_files
					FOR EACH ROW EXECUTE FUNCTION reject_pageindex_stage();`)
			require.NoError(t, err)
			_, err = db.Exec("INSERT INTO pageindex_test_failpoint (path) VALUES ($1)", pathByKind[pathKind])
			require.NoError(t, err)
			err = pageIndexWrite(t, p, auth, project, doc, "# New\n\nUpdated document text.")
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "forced PageIndex persistence failure", pgErr.Message)
			requirePageIndexUsage(t, db, auth, b, c, refs)
			for path, want := range original {
				got, err := sys.Read(scoped, key, path)
				require.NoError(t, err)
				require.Equal(t, want, got, path)
			}
			_, err = db.Exec("DROP TRIGGER reject_pageindex_stage ON mcp_files")
			require.NoError(t, err)
			require.NoError(t, p.indexAndPublish(ctx, auth, project, doc, "# New\n\nUpdated document text.", 0))
			entry, err := p.store.GetTree(scoped, key, docIDFromAuth(auth, project, doc))
			require.NoError(t, err)
			require.Equal(t, files.HashFileContent([]byte("# New\n\nUpdated document text.")), entry.SourceContentHash)
		})
	}
}

func TestPostgresPageIndexConcurrentPublication(t *testing.T) {
	db, svc := pageIndexPostgres(t)
	a := newPostgresPageIndexPlugin(t, svc)
	b := newPostgresPageIndexPlugin(t, newPostgresPageIndexService(t, db))
	ctx, auth := context.Background(), pageIndexTestTenant
	const doc = "# Manual\n\nThe same content makes the storage cost predictable."
	run := func(projects, paths [2]string) []error {
		start := make(chan struct{})
		out := make(chan error, 2)
		for i, p := range []*Plugin{a, b} {
			go func() {
				<-start
				_, err := p.Write(ctx, auth, projects[i], paths[i], doc, "utf-8", 0, files.WriteModeTruncate)
				out <- err
			}()
		}
		close(start)
		return []error{<-out, <-out}
	}
	for _, err := range run([2]string{"shared", "shared"}, [2]string{"/a.md", "/b.md"}) {
		require.NoError(t, err)
	}
	scoped, key := scopedStorageProject(ctx, auth, "shared")
	ix, err := a.store.GetIndex(scoped, key)
	require.NoError(t, err)
	require.Len(t, ix, 2)
	meta, err := a.store.GetMeta(scoped, key)
	require.NoError(t, err)
	require.Equal(t, 2, meta.Count)

	// Leave room for one real batch, with slack for the tree timestamp
	// length. The FileIO fixture covers exact byte and count boundaries.
	require.NoError(t, pageIndexWrite(t, a, auth, "measure", "/a.md", doc))
	measureScoped, measureKey := scopedStorageProject(ctx, auth, "measure")
	sys, err := svc.SystemNamespace(SysOwner)
	require.NoError(t, err)
	var batchSize int64
	for _, path := range []string{indexPath(), metaPath(), treePath(docIDFromAuth(auth, "measure", "/a.md"))} {
		body, err := sys.Read(measureScoped, measureKey, path)
		require.NoError(t, err)
		batchSize += int64(len(body))
	}
	used, count, refs := pageIndexActiveUsage(t, db, auth)
	_, err = db.Exec(`UPDATE mcp_files SET size = size + $1
		WHERE project = $2 AND path = $3 AND apikey_hash = $4 AND system_owner = $5`,
		100_000_000-used-batchSize-16, key, metaPath(), "system:"+SysOwner, SysOwner)
	require.NoError(t, err)
	var successes, refusals int
	for _, err := range run([2]string{"one", "two"}, [2]string{"/a.md", "/a.md"}) {
		switch {
		case err == nil:
			successes++
		case files.IsCode(err, files.ErrCodeQuotaExceeded):
			refusals++
		default:
			require.NoError(t, err)
		}
	}
	require.Equal(t, 1, successes)
	require.Equal(t, 1, refusals)
	usedAfter, countAfter, refsAfter := pageIndexActiveUsage(t, db, auth)
	require.GreaterOrEqual(t, usedAfter, int64(100_000_000-32))
	require.LessOrEqual(t, usedAfter, int64(100_000_000))
	require.Equal(t, count+3, countAfter)
	require.Equal(t, refs+1, refsAfter)
	foreign := files.AuthContext{APIKey: "key-b", APIKeyHash: "test-b", UserIdentity: "user:b"}
	require.NoError(t, pageIndexWrite(t, a, foreign, "one", "/a.md", doc))
	_, foreignCount, foreignRefs := pageIndexActiveUsage(t, db, foreign)
	require.Equal(t, int64(3), foreignCount)
	require.Equal(t, int64(1), foreignRefs)
}

func TestPostgresPageIndexLegacyCleanup(t *testing.T) {
	db, svc := pageIndexPostgres(t)
	p := newPostgresPageIndexPlugin(t, svc)
	ctx, auth := context.Background(), pageIndexTestTenant
	sys, err := svc.SystemNamespace(SysOwner)
	require.NoError(t, err)
	for _, tc := range []struct {
		project, target string
		recursive       bool
	}{{"exact", "/docs/a.md", false}, {"recursive", "/docs", true}} {
		t.Run(tc.project, func(t *testing.T) {
			scoped, key := scopedStorageProject(ctx, auth, tc.project)
			orphan := treePath(docIDFromAuth(auth, tc.project, "/docs/a.md"))
			_, err := svc.Write(ctx, auth, tc.project, "/docs/a.md", "# Manual", "utf-8", 0, files.WriteModeTruncate)
			require.NoError(t, err)
			require.NoError(t, sys.Write(scoped, key, orphan, []byte("{}")))
			require.NoError(t, sys.Write(scoped, key, indexPath(), []byte("{}")))
			require.NoError(t, sys.Write(scoped, key, metaPath(), []byte("{\"count\":0}")))
			// Legacy project exceeds the new allowance; ordinary deletion is still allowed.
			_, err = db.Exec(`UPDATE mcp_files SET size = 100000001
				WHERE project = $1 AND apikey_hash = $2 AND system_owner = $3 AND path = $4`,
				key, "system:"+SysOwner, SysOwner, orphan)
			require.NoError(t, err)
			if tc.recursive {
				// A historical ordinary delete may have left only its source
				// tombstone to prove which deterministic tree belongs here.
				_, err := svc.Delete(ctx, auth, tc.project, "/docs/a.md", false)
				require.NoError(t, err)
			}
			result, err := p.Delete(ctx, auth, tc.project, tc.target, tc.recursive)
			if tc.recursive {
				require.True(t, files.IsCode(err, files.ErrCodeNotFound), "%v", err)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, result.DeletedCount)
			}
			requirePageIndexUsage(t, db, auth, 0, 0, 0)
			_, err = p.Delete(ctx, auth, tc.project, tc.target, tc.recursive)
			require.True(t, files.IsCode(err, files.ErrCodeNotFound), "%v", err)
			requirePageIndexUsage(t, db, auth, 0, 0, 0)
			var history int
			require.NoError(t, db.QueryRow(`SELECT count(*) FROM mcp_file_versions
				WHERE project = $1 AND apikey_hash = $2 AND system_owner = $3 AND path = $4`,
				key, "system:"+SysOwner, SysOwner, orphan).Scan(&history))
			require.Positive(t, history, "cleanup retains the FileIO version")
		})
	}
}

func TestPostgresPageIndexDeleteAndPublishConverge(t *testing.T) {
	db, svc := pageIndexPostgres(t)
	p := newPostgresPageIndexPlugin(t, svc)
	q := newPostgresPageIndexPlugin(t, newPostgresPageIndexService(t, db))
	ctx, auth := context.Background(), pageIndexTestTenant
	const project, survivor, deleted, body = "shared", "/keep.md", "/docs/remove.md", "# A document\n\nLocal indexing fixture."
	for _, path := range []string{survivor, deleted} {
		require.NoError(t, pageIndexWrite(t, p, auth, project, path, body))
	}
	start := make(chan struct{})
	out := make(chan error, 2)
	go func() {
		<-start
		_, err := p.Delete(ctx, auth, project, "/docs", true)
		out <- err
	}()
	go func() {
		<-start
		out <- q.indexAndPublish(ctx, auth, project, deleted, body, 0)
	}()
	close(start)
	for range 2 {
		require.NoError(t, <-out)
	}
	scoped, key := scopedStorageProject(ctx, auth, project)
	ix, err := p.store.GetIndex(scoped, key)
	require.NoError(t, err)
	require.Len(t, ix, 1)
	entry := ix[survivor]
	require.NotEmpty(t, entry.DocID)
	tree, err := p.store.GetTree(scoped, key, entry.DocID)
	require.NoError(t, err)
	require.Equal(t, files.HashFileContent([]byte(body)), tree.SourceContentHash)
	meta, err := p.store.GetMeta(scoped, key)
	require.NoError(t, err)
	require.Equal(t, 1, meta.Count)
	_, err = p.store.GetTree(scoped, key, docIDFromAuth(auth, project, deleted))
	require.True(t, files.IsCode(err, files.ErrCodeNotFound), "%v", err)
	_, count, refs := pageIndexActiveUsage(t, db, auth)
	require.Equal(t, int64(3), count)
	require.Equal(t, int64(1), refs)
}
