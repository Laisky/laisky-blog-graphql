package files_test

import (
	"context"
	"testing"

	logsdk "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/ctxkeys"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
)

// TestSearchLiteralPathPrefixSQLite verifies the path contract in SQLite.
func TestSearchLiteralPathPrefixSQLite(t *testing.T) {
	checkSearchLiteralPathPrefix(t, "sqlite")
}

// TestSearchLiteralPathPrefixPostgres verifies the same contract in pgvector.
func TestSearchLiteralPathPrefixPostgres(t *testing.T) {
	checkSearchLiteralPathPrefix(t, "postgres")
}

func checkSearchLiteralPathPrefix(t *testing.T, backend string) {
	t.Helper()
	c := newCredentialFixture(t, backend, func(s *files.Settings) {
		s.Search.EnforceSummary = false
		s.Search.LexicalCandidates = 20
		s.Search.VectorCandidates = 20
	})
	writer := c.service(t, 0, nil)
	write := func(auth files.AuthContext, project, path, content string) {
		t.Helper()
		_, err := writer.Write(c.ctx, auth, project, path, content, "utf-8", 0, files.WriteModeTruncate)
		require.NoError(t, err)
	}
	const (
		own    = "primary"
		peer   = "archive"
		prefix = "/foo_bar"
		longer = "/foo_bar.txt"
		child  = "/foo_bar/child.txt"
		wild   = "/fooXbar.txt"
		upper  = "/Foo_bar.txt"
	)
	write(c.auth, own, prefix, "needle primary")
	write(c.auth, own, longer, "needle longer")
	write(c.auth, own, wild, "needle needle needle needle excluded")
	write(c.auth, own, upper, "needle needle needle excluded")
	write(c.auth, peer, child, "needle archive")
	write(c.tenant(t, "sk-search-prefix-second-tenant"), own, "/foo_bar_other.txt", "needle forbidden")
	core, observed := observer.New(zap.DebugLevel)
	logger, err := logsdk.NewWithName("fileio-prefix-test", logsdk.LevelDebug, zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
	require.NoError(t, err)
	ctx := context.WithValue(c.ctx, ctxkeys.Logger, logger)
	reranker := &freshnessReranker{}
	lexical, err := files.NewService(c.db[1], c.settings, nil, reranker, nil, nil, nil, c.clock.Now)
	require.NoError(t, err)
	semanticOnly := c.settings
	semanticOnly.Search.LexicalCandidates = 0
	semantic, err := files.NewService(c.db[1], semanticOnly, c.embedder, reranker, nil, nil, nil, c.clock.Now)
	require.NoError(t, err)
	diagnostic, err := files.NewService(c.db[1], semanticOnly, nil, nil, nil, nil, nil, c.clock.Now)
	require.NoError(t, err)
	check := func(service *files.Service, project, query, filter string, expected ...string) {
		t.Helper()
		result, err := service.Search(ctx, c.auth, project, query, filter, 20)
		require.NoError(t, err)
		paths := make([]string, 0, len(result.Chunks))
		for _, hit := range result.Chunks {
			paths = append(paths, hit.FilePath)
		}
		require.ElementsMatch(t, expected, paths, "project=%s query=%s prefix=%s", project, query, filter)
	}
	check(lexical, own, "needle", prefix, prefix, longer)
	check(lexical, files.ProjectWildcard, "needle", prefix+"/", child)
	check(lexical, files.ProjectWildcard, "needle", "", prefix, longer, child, wild, upper)
	require.Empty(t, reranker.docs, "pre-index searches use raw fallback")
	runWorker(t, c.ctx, writer)

	for _, queryMode := range []struct {
		service *files.Service
		query   string
	}{{lexical, "needle"}, {semantic, "semanticprobe"}} {
		check(queryMode.service, own, queryMode.query, prefix, prefix, longer)
		check(queryMode.service, files.ProjectWildcard, queryMode.query, prefix, prefix, longer, child)
		check(queryMode.service, files.ProjectWildcard, queryMode.query, prefix+"/", child)
		check(queryMode.service, files.ProjectWildcard, queryMode.query, "", prefix, longer, child, wild, upper)
	}
	for _, scope := range []struct {
		project string
		count   int64
	}{{own, 2}, {files.ProjectWildcard, 3}} {
		observed.TakeAll()
		check(diagnostic, scope.project, "no_matching_word", prefix)
		entries := observed.FilterMessage("file search returned no candidates").All()
		require.Len(t, entries, 1)
		fields := entries[0].ContextMap()
		require.Equal(t, scope.count, fields["indexed_chunk_count"])
		require.Equal(t, scope.count, fields["indexed_embedding_count"])
	}

	small := c.settings
	small.Search.LexicalCandidates = 1
	limited, err := files.NewService(c.db[1], small, nil, reranker, nil, nil, nil, c.clock.Now)
	require.NoError(t, err)
	unfiltered, err := limited.Search(ctx, c.auth, own, "needle", "", 1)
	require.NoError(t, err)
	require.Len(t, unfiltered.Chunks, 1)
	require.Contains(t, []string{wild, upper}, unfiltered.Chunks[0].FilePath, "the fixture must rank an excluded file first without the prefix")
	reranker.docs = nil
	result, err := limited.Search(ctx, c.auth, own, "needle", prefix, 1)
	require.NoError(t, err)
	require.Len(t, result.Chunks, 1)
	require.Contains(t, []string{prefix, longer}, result.Chunks[0].FilePath)
	require.Len(t, reranker.docs, 1, "retrieval supplies a scoped indexed candidate, not a raw fallback")
	require.NotContains(t, reranker.docs[0], "excluded")
}
