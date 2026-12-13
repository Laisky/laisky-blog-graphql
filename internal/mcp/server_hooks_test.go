package mcp

import (
	"testing"

	glog "github.com/Laisky/go-utils/v6/log"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// TestShouldDowngradeMCPErrorLog verifies expected resource-probe errors are downgraded.
func TestShouldDowngradeMCPErrorLog(t *testing.T) {
	require.True(t, shouldDowngradeMCPErrorLog(mcp.MethodResourcesList, requireError("request error: resources not supported")))
	require.True(t, shouldDowngradeMCPErrorLog(mcp.MethodResourcesTemplatesList, requireError("resources not supported")))
}

// TestShouldDowngradeMCPErrorLogFalse verifies unrelated errors remain at error level.
func TestShouldDowngradeMCPErrorLogFalse(t *testing.T) {
	require.False(t, shouldDowngradeMCPErrorLog(mcp.MethodToolsList, requireError("resources not supported")))
	require.False(t, shouldDowngradeMCPErrorLog(mcp.MethodResourcesList, requireError("other failure")))
	require.False(t, shouldDowngradeMCPErrorLog(mcp.MethodResourcesList, nil))
}

// requireError converts text to an error for test readability.
func requireError(msg string) error {
	return &textError{msg: msg}
}

// textError is a lightweight test error implementation.
type textError struct {
	msg string
}

// Error returns the test error message.
func (e *textError) Error() string {
	if e == nil {
		return ""
	}
	return e.msg
}

// TestMCPHooksSkipDisabledPayloadEncoding also guards dynamic log-level changes.
func TestMCPHooksSkipDisabledPayloadEncoding(t *testing.T) {
	logger, err := glog.NewWithName("mcp-hook-level-test", glog.LevelError)
	require.NoError(t, err)
	hooks := newMCPHooks(logger)
	payload := &countedHookPayload{}
	hooks.OnBeforeAny[0](t.Context(), 1, mcp.MethodToolsList, payload)
	hooks.OnSuccess[0](t.Context(), 1, mcp.MethodToolsList, nil, payload)
	require.Zero(t, payload.encodes)
	require.NoError(t, logger.ChangeLevel(glog.LevelInfo))
	hooks.OnBeforeAny[0](t.Context(), 1, mcp.MethodToolsList, payload)
	hooks.OnSuccess[0](t.Context(), 1, mcp.MethodToolsList, nil, payload)
	require.Equal(t, 1, payload.encodes)
	require.NoError(t, logger.ChangeLevel(glog.LevelDebug))
	hooks.OnBeforeAny[0](t.Context(), 1, mcp.MethodToolsList, payload)
	require.Equal(t, 2, payload.encodes)
}

type countedHookPayload struct{ encodes int }

func (p *countedHookPayload) MarshalJSON() ([]byte, error) {
	p.encodes++
	return []byte(`{"case":"synthetic log fixture"}`), nil
}
