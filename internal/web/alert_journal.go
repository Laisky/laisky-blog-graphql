package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Laisky/errors/v2"
	ginMw "github.com/Laisky/gin-middlewares/v7"
	"github.com/gin-gonic/gin"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/alertjournal"
	telegramSvc "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/service"
	"github.com/Laisky/laisky-blog-graphql/library/log"
)

const alertJournalPath = "/api/telegram/alerts"

// registerAlertJournalRoutes uses the existing verified MCP bearer boundary,
// without exposing any caller-controlled recipient or subscription parameter.
func registerAlertJournalRoutes(engine *gin.Engine, prefix urlPrefixConfig, resolver *Resolver, auth *mcpauth.Authenticator) {
	if resolver == nil || !resolver.args.TelegramSvc.AlertJournalEnabled() {
		return
	}
	handler := ginMw.FromStd(mcpauth.HTTPMiddlewareWith(auth, newAlertJournalHandler(resolver.args.TelegramSvc)).ServeHTTP)
	for _, path := range ssoRoutePaths(prefix, alertJournalPath) {
		engine.GET(path, handler)
	}
}

func newAlertJournalHandler(svc *telegramSvc.Telegram) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		query, parseErr := url.ParseQuery(r.URL.RawQuery)
		if parseErr != nil {
			writeAlertJournalError(w, http.StatusBadRequest, "invalid alert journal query")
			return
		}
		for key, values := range query {
			if (key != "cursor" && key != "limit") || len(values) != 1 {
				writeAlertJournalError(w, http.StatusBadRequest, "invalid alert journal query")
				return
			}
		}
		limit := alertjournal.DefaultLimit
		if raw := query.Get("limit"); raw != "" {
			var err error
			limit, err = strconv.Atoi(raw)
			if err != nil || limit < 1 || limit > alertjournal.MaxLimit {
				writeAlertJournalError(w, http.StatusBadRequest, "invalid alert journal limit")
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		page, err := svc.ReadAlertJournal(ctx, query.Get("cursor"), limit)
		switch {
		case err == nil:
			if err := json.NewEncoder(w).Encode(page); err != nil {
				log.Logger.Debug("alert journal response write failed")
			}
		case errors.Is(err, telegramSvc.ErrAlertJournalForbidden):
			writeAlertJournalError(w, http.StatusForbidden, "alert journal access denied")
		case errors.Is(err, alertjournal.ErrCursor):
			writeAlertJournalError(w, http.StatusBadRequest, "invalid alert journal cursor")
		default:
			w.Header().Set("Retry-After", "5")
			writeAlertJournalError(w, http.StatusServiceUnavailable, "alert journal unavailable")
		}
	})
}
func writeAlertJournalError(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]string{"error": msg}); err != nil {
		log.Logger.Debug("alert journal error response write failed")
	}
}
