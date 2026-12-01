package web

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
)

func TestClassifyGraphQLFileIOPresentedErrors(t *testing.T) {
	for _, code := range []files.ErrorCode{
		files.ErrCodeRequestCanceled, files.ErrCodeRequestTimeout, files.ErrCodeResourceBusy,
		files.ErrCodeVersionConflict, files.ErrCodeInvalidArgument,
	} {
		expected, reason := classifyGraphQLPresentedError(files.NewError(code, "safe message", false))
		require.True(t, expected)
		require.Equal(t, string(code), reason)
	}

	// The same context text from a dependency is not evidence of a caller abort.
	expected, reason := classifyGraphQLPresentedError(context.DeadlineExceeded)
	require.False(t, expected)
	require.Equal(t, "server_error", reason)
	// Typed infrastructure errors bypass the legacy text classifier.
	expected, reason = classifyGraphQLPresentedError(files.NewError(files.ErrCodeSearchBackend, "database relation not found", false))
	require.False(t, expected)
	require.Equal(t, string(files.ErrCodeSearchBackend), reason)
}
