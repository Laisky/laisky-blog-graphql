package files

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	errors "github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/gin-middlewares/v7"
	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/askuser"
	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
)

// NewHTTPHandler constructs an HTTP mux exposing the file_io management APIs.
func NewHTTPHandler(service *Service, logger logSDK.Logger, options ...FileHTTPOption) http.Handler {
	handler := &filesHTTPHandler{service: service, logger: logger}
	for _, option := range options {
		if option != nil {
			option(handler)
		}
	}
	authenticated := mcpauth.HTTPMiddleware(handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Apply before authentication so errors cannot be cached across credentials either.
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Add("Vary", "Authorization")
		authenticated.ServeHTTP(w, r)
	})
}

type filesHTTPHandler struct {
	service        *Service
	logger         logSDK.Logger
	writerResolver FileHTTPWriterResolver
}

const (
	versionsAPIPath = "/api/versions"
	fileAPIPath     = "/api/file"
)

// ServeHTTP routes requests for the file_io management endpoints.
func (h *filesHTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == usageAPIPath && r.Method == http.MethodGet:
		h.handleUsage(w, r)
	case r.URL.Path == projectsAPIPath && r.Method == http.MethodGet:
		h.handleListProjects(w, r)
	case r.URL.Path == versionsAPIPath && r.Method == http.MethodGet:
		h.handleListVersions(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/versions/") && strings.HasSuffix(r.URL.Path, "/content") && r.Method == http.MethodGet:
		h.handleReadVersion(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/versions/") && strings.HasSuffix(r.URL.Path, "/restore") && r.Method == http.MethodPost:
		h.handleRestoreVersion(w, r)
	case r.URL.Path == fileAPIPath && r.Method == http.MethodPut:
		h.handlePutFile(w, r)
	default:
		h.writeErrorWithLogger(w, h.logFromCtx(r.Context()), http.StatusNotFound, "resource not found")
	}
}

// handleListVersions returns version metadata for a given path.
func (h *filesHTTPHandler) handleListVersions(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	logger := h.logFromCtx(ctx)
	if h.service == nil {
		h.writeErrorWithLogger(w, logger, http.StatusServiceUnavailable, "files service unavailable")
		return
	}
	authCtx, err := askuser.ParseAuthorizationFromContext(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		h.writeErrorWithLogger(w, logger, http.StatusUnauthorized, err.Error())
		return
	}
	query := r.URL.Query()
	versions, err := h.service.ListVersions(ctx, toFilesAuth(authCtx), query.Get("project"), query.Get("path"))
	if err != nil {
		h.writeFileError(r.Context(), w, logger, err, "list file versions")
		return
	}
	items := make([]map[string]any, 0, len(versions))
	for _, v := range versions {
		items = append(items, map[string]any{"id": strconv.FormatUint(v.ID, 10), "size": v.Size, "created_at": v.CreatedAt.UTC().Format(time.RFC3339Nano)})
	}
	h.writeJSON(w, map[string]any{"versions": items})
}

// handleReadVersion returns the content of a specific historical version.
func (h *filesHTTPHandler) handleReadVersion(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	logger := h.logFromCtx(ctx)
	if h.service == nil {
		h.writeErrorWithLogger(w, logger, http.StatusServiceUnavailable, "files service unavailable")
		return
	}
	versionID, err := parseVersionID(r.URL.Path, "/content")
	if err != nil {
		h.writeErrorWithLogger(w, logger, http.StatusBadRequest, err.Error())
		return
	}
	authCtx, err := askuser.ParseAuthorizationFromContext(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		h.writeErrorWithLogger(w, logger, http.StatusUnauthorized, err.Error())
		return
	}
	query := r.URL.Query()
	version, err := h.service.ReadVersion(ctx, toFilesAuth(authCtx), query.Get("project"), query.Get("path"), versionID)
	if err != nil {
		h.writeFileError(r.Context(), w, logger, err, "read file version")
		return
	}
	encoding, content := encodingUTF8, string(version.Content)
	if !utf8.Valid(version.Content) {
		encoding, content = "base64", base64.StdEncoding.EncodeToString(version.Content)
	}
	h.writeJSON(w, map[string]any{"content": content, "content_encoding": encoding, "size": version.Size, "created_at": version.CreatedAt.UTC().Format(time.RFC3339Nano)})
}

// handleRestoreVersion restores historical bytes with a mandatory live-file precondition.
func (h *filesHTTPHandler) handleRestoreVersion(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	logger := h.logFromCtx(ctx)
	if h.service == nil {
		h.writeErrorWithLogger(w, logger, http.StatusServiceUnavailable, "files service unavailable")
		return
	}
	versionID, err := parseVersionID(r.URL.Path, "/restore")
	if err != nil {
		h.writeErrorWithLogger(w, logger, http.StatusBadRequest, err.Error())
		return
	}
	authCtx, err := askuser.ParseAuthorizationFromContext(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		h.writeErrorWithLogger(w, logger, http.StatusUnauthorized, err.Error())
		return
	}
	var payload struct {
		Project string `json:"project"`
		Path    string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&payload); err != nil {
		h.writeErrorWithLogger(w, logger, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	auth := toFilesAuth(authCtx)
	ctx, err = conditionalFileHTTPContext(ctx, r, auth, payload.Project, payload.Path, FileOperationRestore)
	if err != nil {
		h.writeFileError(r.Context(), w, logger, err, "validate restore precondition")
		return
	}
	result, err := h.restoreHTTPFile(ctx, auth, payload.Project, payload.Path, versionID)
	if err != nil {
		h.writeFileError(r.Context(), w, logger, err, "restore file version")
		return
	}
	w.Header().Set("ETag", `"`+result.Version+`"`)
	h.writeJSON(w, map[string]any{"bytes_written": result.BytesWritten, "version": result.Version})
}

// handlePutFile saves edited content using TRUNCATE write mode.
func (h *filesHTTPHandler) handlePutFile(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	logger := h.logFromCtx(ctx)
	if h.service == nil {
		h.writeErrorWithLogger(w, logger, http.StatusServiceUnavailable, "files service unavailable")
		return
	}
	authCtx, err := askuser.ParseAuthorizationFromContext(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		h.writeErrorWithLogger(w, logger, http.StatusUnauthorized, err.Error())
		return
	}
	var payload struct {
		Project string `json:"project"`
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&payload); err != nil {
		h.writeErrorWithLogger(w, logger, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	auth := toFilesAuth(authCtx)
	ctx, err = conditionalFileHTTPContext(ctx, r, auth, payload.Project, payload.Path, FileOperationWrite)
	if err != nil {
		h.writeFileError(r.Context(), w, logger, err, "validate write precondition")
		return
	}
	result, err := h.writeHTTPFile(ctx, auth, payload.Project, payload.Path, payload.Content)
	if err != nil {
		h.writeFileError(r.Context(), w, logger, err, "write file")
		return
	}
	w.Header().Set("ETag", `"`+result.Version+`"`)
	h.writeJSON(w, map[string]any{"bytes_written": result.BytesWritten, "version": result.Version})
}

// parseVersionID extracts a historical numeric version ID, not a live CAS token.
func parseVersionID(urlPath, suffix string) (uint64, error) {
	trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(urlPath, "/api/versions/"), suffix))
	if trimmed == "" {
		return 0, errors.New("missing version id")
	}
	id, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil {
		return 0, errors.Wrap(err, "invalid version id")
	}
	return id, nil
}

// toFilesAuth maps the verified caller to the files-package AuthContext
// through AuthFromVerified; an unverified or nil caller maps to the empty
// AuthContext, which every service method refuses.
func toFilesAuth(authCtx *mcpauth.Context) AuthContext {
	auth, _ := AuthFromVerified(authCtx)
	return auth
}

// writeFileError converts a service error to an HTTP response.
func (h *filesHTTPHandler) writeFileError(ctx context.Context, w http.ResponseWriter, logger logSDK.Logger, err error, action string) {
	if errors.Is(ctx.Err(), context.Canceled) {
		var failure *mutationFailureError
		if IsExpectedError(err) || errors.As(err, &failure) {
			// The peer disconnected. An unexpected mutation failure has
			// already been logged with redacted transaction-phase data.
			return
		}
	}
	if typed, ok := AsError(err); ok {
		status := http.StatusInternalServerError
		switch typed.Code {
		case ErrCodeNotFound:
			status = http.StatusNotFound
		case ErrCodePermissionDenied:
			status = http.StatusUnauthorized
		case ErrCodeAlreadyExists, ErrCodeNotEmpty, ErrCodeRevisionExhausted:
			status = http.StatusConflict
		case ErrCodeVersionConflict:
			status = http.StatusPreconditionFailed
		case ErrCodePreconditionRequired:
			status = http.StatusPreconditionRequired
			w.Header().Set("Cache-Control", "no-store")
		case ErrCodeIsDirectory, ErrCodeNotDirectory, ErrCodeInvalidArgument, ErrCodeInvalidPath, ErrCodeInvalidOffset, ErrCodeInvalidQuery, ErrCodeInvalidContent:
			status = http.StatusBadRequest
		case ErrCodePayloadTooLarge:
			status = http.StatusRequestEntityTooLarge
		case ErrCodeQuotaExceeded:
			status = http.StatusInsufficientStorage
		case ErrCodeRateLimited:
			status = http.StatusTooManyRequests
		case ErrCodeSearchBackend:
			status = http.StatusInternalServerError
		case ErrCodeResourceBusy:
			status = http.StatusConflict
		case ErrCodeRequestCanceled, ErrCodeRequestTimeout:
			status = http.StatusRequestTimeout
		}
		h.writeErrorWithLogger(w, logger, status, typed.Message)
		return
	}
	logger.Error(action, zap.Error(err))
	h.writeErrorWithLogger(w, logger, http.StatusInternalServerError, "internal server error")
}

// writeErrorWithLogger writes an error response with the provided logger.
func (h *filesHTTPHandler) writeErrorWithLogger(w http.ResponseWriter, logger logSDK.Logger, status int, message string) {
	if status >= 500 {
		logger.Error("files http error", zap.Int("status", status), zap.String("message", message))
	} else {
		logger.Warn("files http warning", zap.Int("status", status), zap.String("message", message))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": message}) //nolint:errchkjson // best-effort error response
}

// writeJSON writes a JSON response body.
func (h *filesHTTPHandler) writeJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(payload) //nolint:errchkjson // best-effort JSON response
}

// logFromCtx returns a context-aware logger for the handler.
func (h *filesHTTPHandler) logFromCtx(ctx context.Context) logSDK.Logger {
	if ctx != nil {
		logger := gmw.GetLogger(ctx)
		return logger.Named("files_http")
	}
	if h != nil && h.logger != nil {
		return h.logger
	}
	return logSDK.Shared.Named("files_http")
}
