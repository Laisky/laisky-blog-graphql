package files_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/auth/authtest"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
)

func TestFileUsageHTTP(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			f := newRaceFixture(t, backend, nil)
			a := authtest.Verified("sk-usage-owner-a")
			b := authtest.Verified("sk-usage-owner-b")
			write := func(tenant, project, path, content string) {
				t.Helper()
				_, err := f.svc[0].Write(f.ctx, files.AuthContext{APIKeyHash: tenant}, project, path, content, "utf-8", 0, files.WriteModeTruncate)
				require.NoError(t, err)
			}
			write(a.APIKeyHash, "shared", "/a.txt", "longer")
			write(a.APIKeyHash, "shared", "/a.txt", "é")
			write(a.APIKeyHash, "shared", "/nested/empty.txt", "")
			write(a.APIKeyHash, "other", "/b.txt", "abc")
			write(a.APIKeyHash, files.DefaultProject, "/inherited.txt", "1234")
			write(b.APIKeyHash, "shared", "/b.txt", "foreign")
			write(a.APIKeyHash, "deleted", "/gone.txt", "12345")
			write(a.APIKeyHash, "hidden", "/system.txt", "12345")
			_, err := f.db[0].ExecContext(f.ctx, f.query("UPDATE mcp_files SET deleted = TRUE WHERE project = ?"), "deleted")
			require.NoError(t, err)
			_, err = f.db[0].ExecContext(f.ctx, f.query("UPDATE mcp_files SET system_owner = ? WHERE project = ?"), "pageindex", "hidden")
			require.NoError(t, err)

			handler := files.NewHTTPHandler(f.svc[0], nil)
			get := func(key, query string, status int, body string) {
				t.Helper()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/usage"+query, nil)
				if key != "" {
					req.Header.Set("Authorization", "Bearer "+key)
				}
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, req)
				require.Equal(t, status, rr.Code, rr.Body.String())
				require.Contains(t, rr.Header().Get("Cache-Control"), "no-store")
				require.Contains(t, rr.Header().Get("Vary"), "Authorization")
				if body != "" {
					require.JSONEq(t, body, rr.Body.String())
				}
			}
			get("", "", http.StatusUnauthorized, "")
			get(a.APIKey, "", http.StatusOK, `{"tenant":{"bytes":9,"files":4}}`)
			get(a.APIKey, "?project=shared", http.StatusOK, `{"tenant":{"bytes":9,"files":4},"project":{"bytes":2,"files":2}}`)
			get(a.APIKey, "?project=%40DEFAULT", http.StatusOK, `{"tenant":{"bytes":9,"files":4},"project":{"bytes":4,"files":1}}`)
			get(a.APIKey, "?project=empty", http.StatusOK, `{"tenant":{"bytes":9,"files":4},"project":{"bytes":0,"files":0}}`)
			get(b.APIKey, "?project=shared", http.StatusOK, `{"tenant":{"bytes":7,"files":1},"project":{"bytes":7,"files":1}}`)
			get(a.APIKey, "?project=../bad", http.StatusBadRequest, "")
			get(a.APIKey, "?project=shared&project=other", http.StatusBadRequest, "")
			write(a.APIKeyHash, "shared", "/a.txt", "12345")
			get(a.APIKey, "?project=shared", http.StatusOK, `{"tenant":{"bytes":12,"files":4},"project":{"bytes":5,"files":2}}`)
		})
	}
}
