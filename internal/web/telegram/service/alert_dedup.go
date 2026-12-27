package service

import (
	"context"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
)

// AlertDedupStore is optional; plain service.Interface implementations keep
// their existing behavior. The production Telegram service uses the monitor DB.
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
