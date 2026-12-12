package mcp

import (
	"context"
	"slices"

	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	mcp "github.com/mark3labs/mcp-go/mcp"
	srv "github.com/mark3labs/mcp-go/server"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/askuser"
	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
	"github.com/Laisky/laisky-blog-graphql/library/httpbody"
)

// toolsListPreferenceLimit is the historical bound for applying preferences.
const toolsListPreferenceLimit = 64 << 10

// addToolListPreferences filters the SDK's typed output after pagination but
// before encoding. Preferences hide discovery entries, not permission to call
// a known tool; the SDK's WithToolFilter also blocks calls, so it is not used.
func addToolListPreferences(hooks *srv.Hooks, service *userrequests.Service, logger logSDK.Logger) {
	if service == nil {
		return
	}
	hooks.AddAfterListTools(func(ctx context.Context, _ any, _ *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
		caller, verified := mcpauth.FromContext(ctx)
		if !verified {
			return
		}
		// The SDK invokes this hook after reading the complete POST. Count the
		// actual bytes, including chunked bodies, without buffering them again.
		charge, tracked := httpbody.ChargeFromContext(ctx)
		if !tracked || charge.Charged() > toolsListPreferenceLimit {
			return
		}
		auth := askuser.FromSharedContext(caller)
		if auth == nil {
			return
		}
		disabled, err := service.GetDisabledTools(ctx, auth)
		if err != nil {
			logger.Warn("load disabled tools failed", zap.Error(err), zap.String("user_identity", auth.UserIdentity))
			return
		}
		if len(disabled) == 0 {
			return
		}
		result.Tools = slices.DeleteFunc(result.Tools, func(tool mcp.Tool) bool {
			return slices.Contains(disabled, tool.Name)
		})
	})
}
