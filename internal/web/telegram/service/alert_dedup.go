package service

import (
	"context"
	"time"

	gmw "github.com/Laisky/gin-middlewares/v7"
	gconfig "github.com/Laisky/go-config/v2"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
)

// AlertDedupStore is optional; plain service.Interface implementations keep
// their existing behavior. The production Telegram service uses the existing PostgreSQL pool.
type AlertDedupStore interface {
	Claim(ctx context.Context, key, token string) (dao.AlertDedupDecision, error)
	Finish(ctx context.Context, key, token string, accepted bool) error
}

// AlertDedupStore returns the optional semantic notification admission store.
func (s *Telegram) AlertDedupStore() AlertDedupStore {
	if s == nil {
		return nil
	}
	return s.alertDedup
}

// ConfigureAlertDedup installs optional state before exposing the alert resolvers.
// Configuration does not change any legacy MongoDB collection.
func (s *Telegram) ConfigureAlertDedup(ctx context.Context, pool *pgxpool.Pool) {
	if s == nil || pool == nil || gconfig.Shared.GetBool("settings.telegram.semantic_dedup.disabled") {
		return
	}
	store := dao.NewAlertDedup(pool)
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	if err := store.Prepare(bounded); err != nil {
		gmw.GetLogger(ctx).Warn("telegram alert dedup schema unavailable; original alert delivery retained")
	}
	cancel()
	s.alertDedup = store
	go store.RunCleanup(ctx)
}
