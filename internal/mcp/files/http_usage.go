package files

import (
	"context"
	"net/http"
	"time"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
)

const usageAPIPath = "/api/usage"

// handleUsage returns live physical storage charged to this credential.
// A project does not count inherited @DEFAULT files as its own storage.
func (h *filesHTTPHandler) handleUsage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	logger := h.logFromCtx(ctx)
	if h.service == nil {
		h.writeErrorWithLogger(w, logger, http.StatusServiceUnavailable, "files service unavailable")
		return
	}
	// The console middleware is the sole credential reader. Require its verified
	// identity rather than parsing any request headers again in this handler.
	verified, _ := mcpauth.FromContext(ctx)
	auth, ok := AuthFromVerified(verified)
	if !ok {
		h.writeErrorWithLogger(w, logger, http.StatusUnauthorized, "authorization required")
		return
	}
	var project string
	if values, ok := r.URL.Query()["project"]; ok {
		if len(values) != 1 {
			h.writeErrorWithLogger(w, logger, http.StatusBadRequest, "invalid project")
			return
		}
		project = values[0]
		if err := ValidateProject(project); err != nil {
			h.writeFileError(ctx, w, logger, err, "validate usage project")
			return
		}
	}
	result, err := h.service.readUsageSummary(ctx, auth, project)
	if err != nil {
		h.writeFileError(ctx, w, logger, err, "read file usage")
		return
	}
	h.writeJSON(w, result)
}
