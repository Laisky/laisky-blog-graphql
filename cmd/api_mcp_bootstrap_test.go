package cmd

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"

	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/askuser"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/calllog"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpmemory "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory"
	mcpplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugin"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
)

// bootstrapCalls counts constructor calls of a fake bootstrap.
type bootstrapCalls struct {
	askUser, callLog, userRequests, rag, files, memory, images atomic.Int32
}

// fakeConstructors returns constructors whose parallel services succeed with
// empty values and whose FileIO constructor fails, so a test reaches only
// the stage it injects a fault into. No database is touched.
func fakeConstructors(calls *bootstrapCalls) mcpServiceConstructors {
	return mcpServiceConstructors{
		AskUser: func(*sql.DB, logSDK.Logger) (*askuser.Service, error) {
			calls.askUser.Add(1)
			return &askuser.Service{}, nil
		},
		CallLog: func(calllog.DB, logSDK.Logger) (*calllog.Service, error) {
			calls.callLog.Add(1)
			return &calllog.Service{}, nil
		},
		UserRequests: func(*sql.DB, logSDK.Logger) (*userrequests.Service, error) {
			calls.userRequests.Add(1)
			return &userrequests.Service{}, nil
		},
		RAG: func(*sql.DB, rag.Settings, logSDK.Logger) (*rag.Service, error) {
			calls.rag.Add(1)
			return &rag.Service{}, nil
		},
		Files: func(context.Context, *sql.DB, files.Settings, logSDK.Logger) (*files.Service, error) {
			calls.files.Add(1)
			return nil, errors.New("files unavailable in fake bootstrap")
		},
		Memory: func(*sql.DB, mcpplugin.Plugin, mcpmemory.Settings, logSDK.Logger) (*mcpmemory.Service, error) {
			calls.memory.Add(1)
			return nil, errors.New("memory unavailable in fake bootstrap")
		},
		UserRequestImages: func(context.Context, *userrequests.Service, logSDK.Logger) (*userrequests.ImageManager, error) {
			calls.images.Add(1)
			return nil, errors.New("images unavailable in fake bootstrap")
		},
	}
}

func fakeBootstrap(t *testing.T, ctors mcpServiceConstructors, ragEnabled bool) mcpBootstrap {
	t.Helper()
	logger, _ := newObservedLogger(t)
	return mcpBootstrap{
		RAG:           rag.Settings{Enabled: ragEnabled},
		FileIOEnabled: true,
		ConfigGet:     newMapConfigGetter(map[string]any{}),
		Logger:        logger,
		Constructors:  ctors,
	}
}

// TestMCPBootstrapFailsWhenARequiredParallelServiceFails reproduces review
// finding 1: a failed required constructor used to be logged and dropped,
// leaving a partial MCP catalog. Now the bootstrap stops before FileIO and
// memory, so no worker starts and the caller can restart cleanly.
func TestMCPBootstrapFailsWhenARequiredParallelServiceFails(t *testing.T) {
	cases := []struct {
		name    string
		message string
		inject  func(*mcpServiceConstructors, error)
	}{
		{"ask_user", "initialize ask_user service", func(c *mcpServiceConstructors, err error) {
			c.AskUser = func(*sql.DB, logSDK.Logger) (*askuser.Service, error) { return nil, err }
		}},
		{"call_log", "initialize call_log service", func(c *mcpServiceConstructors, err error) {
			c.CallLog = func(calllog.DB, logSDK.Logger) (*calllog.Service, error) { return nil, err }
		}},
		{"user_requests", "initialize user_requests service", func(c *mcpServiceConstructors, err error) {
			c.UserRequests = func(*sql.DB, logSDK.Logger) (*userrequests.Service, error) { return nil, err }
		}},
		{"extract_key_info", "initialize extract_key_info service", func(c *mcpServiceConstructors, err error) {
			c.RAG = func(*sql.DB, rag.Settings, logSDK.Logger) (*rag.Service, error) { return nil, err }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls bootstrapCalls
			ctors := fakeConstructors(&calls)
			cause := errors.New("relation is not a table")
			tc.inject(&ctors, cause)

			services, err := initMCPServices(context.Background(), fakeBootstrap(t, ctors, true))
			require.Error(t, err)
			require.Nil(t, services)
			require.ErrorIs(t, err, cause)
			require.ErrorContains(t, err, tc.message)
			require.Zero(t, calls.files.Load(), "FileIO must not start after a required service failed")
			require.Zero(t, calls.memory.Load())
			require.Zero(t, calls.images.Load())
		})
	}
}

// TestMCPBootstrapTreatsAMissingServiceAsAFailure guards against a
// constructor that returns neither a service nor an error.
func TestMCPBootstrapTreatsAMissingServiceAsAFailure(t *testing.T) {
	var calls bootstrapCalls
	ctors := fakeConstructors(&calls)
	ctors.CallLog = func(calllog.DB, logSDK.Logger) (*calllog.Service, error) { return nil, nil } //nolint:nilnil // the fault under test

	_, err := initMCPServices(context.Background(), fakeBootstrap(t, ctors, false))
	require.ErrorContains(t, err, "initialize call_log service: constructor returned no service")
	require.Zero(t, calls.files.Load())
}

// TestMCPBootstrapFailsWhenFileIOFails covers the sequential stage: FileIO is
// required, and memory and image support are never built without it.
func TestMCPBootstrapFailsWhenFileIOFails(t *testing.T) {
	var calls bootstrapCalls
	ctors := fakeConstructors(&calls)

	_, err := initMCPServices(context.Background(), fakeBootstrap(t, ctors, false))
	require.ErrorContains(t, err, "initialize FileIO service")
	require.EqualValues(t, 1, calls.files.Load())
	require.Zero(t, calls.memory.Load())
	require.Zero(t, calls.images.Load())
}

// TestMCPBootstrapBuildsExtractKeyInfoOnlyWhenEnabled keeps the existing
// opt-in: extract_key_info needs pgvector, so a deployment that leaves it off
// must not depend on it.
func TestMCPBootstrapBuildsExtractKeyInfoOnlyWhenEnabled(t *testing.T) {
	var calls bootstrapCalls
	ctors := fakeConstructors(&calls)
	ctors.RAG = func(*sql.DB, rag.Settings, logSDK.Logger) (*rag.Service, error) {
		calls.rag.Add(1)
		return nil, errors.New("pgvector is not installed")
	}

	_, err := initMCPServices(context.Background(), fakeBootstrap(t, ctors, false))
	require.ErrorContains(t, err, "initialize FileIO service", "the disabled RAG constructor must not run")
	require.Zero(t, calls.rag.Load())
	require.EqualValues(t, 1, calls.askUser.Load())
	require.EqualValues(t, 1, calls.callLog.Load())
	require.EqualValues(t, 1, calls.userRequests.Load())
}
