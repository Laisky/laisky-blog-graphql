package telegram

import (
	"context"
	"strconv"
	"sync/atomic"
	"time"

	gmw "github.com/Laisky/gin-middlewares/v7"
	"github.com/Laisky/zap"
	"github.com/google/uuid"
	"golang.org/x/time/rate"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/model"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/service"
)

const (
	alertDedupStoreTimeout = 2 * time.Second
	alertDedupSendTimeout  = time.Minute
)

type alertRecipientResult uint8

const (
	alertRecipientAttempted alertRecipientResult = iota
	alertRecipientSuppressed
	alertRecipientPending
)

var (
	alertDedupSuppressedCount atomic.Uint64
	alertDedupPendingCount    atomic.Uint64
	alertDedupDegradedCount   atomic.Uint64
	alertDedupSummaryLog      = rate.Sometimes{Interval: time.Minute}
	alertDedupDegradedLog     = rate.Sometimes{Interval: time.Minute}
)

// optionalAlertDedup preserves existing service.Interface implementations.
type optionalAlertDedup interface {
	AlertDedupStore() service.AlertDedupStore
}

// dedupFingerprintKey keeps recipient identity and raw semantic parts out of
// persistent data; the opaque key also isolates alert types and recipients.
func dedupFingerprintKey(alert *model.AlertTypes, uid int, fingerprint string) string {
	return hashAlertParts(alertFingerprintVersion, alert.ID.Hex(), strconv.Itoa(uid), fingerprint)
}

// alertDedupBudget limits cumulative optional database overhead for a complete
// fanout, not per recipient. Each operation also preserves most of the
// remaining caller deadline for actual provider delivery.
type alertDedupBudget struct {
	remaining time.Duration
	degraded  bool
}

func newAlertDedupBudget() *alertDedupBudget {
	return &alertDedupBudget{remaining: alertDedupStoreTimeout}
}

func (b *alertDedupBudget) begin(ctx context.Context, detach bool) (context.Context, func(), bool) {
	if b.degraded || b.remaining <= 0 {
		return nil, nil, false
	}
	timeout := b.remaining
	if deadline, ok := ctx.Deadline(); ok && ctx.Err() == nil {
		timeout = min(timeout, max(0, time.Until(deadline)/5))
	}
	if timeout <= 0 || (!detach && ctx.Err() != nil) {
		return nil, nil, false
	}
	base := ctx
	if detach {
		base = context.WithoutCancel(ctx)
	}
	start := time.Now()
	bounded, cancel := context.WithTimeout(base, timeout)
	return bounded, func() { cancel(); b.remaining -= time.Since(start) }, true
}

// deliverAlertRecipient is the only per-recipient semantic admission path. A
// missing or untrusted fingerprint, optional storage fault or disabled feature
// retains the ordinary authenticated/rate-limited attempt.
func (r *MutationResolver) deliverAlertRecipient(ctx context.Context, alert *model.AlertTypes, uid int, complete, fingerprint string, budget *alertDedupBudget) (alertRecipientResult, error) {
	if r.dedup == nil || fingerprint == "" || alert.ID.IsZero() {
		return alertRecipientAttempted, r.svc.SendAlertToUser(ctx, uid, complete)
	}
	key := dedupFingerprintKey(alert, uid, fingerprint)
	token := uuid.NewString()
	claimCtx, cancel, allowed := budget.begin(ctx, false)
	if !allowed {
		if !budget.degraded {
			budget.degraded = true
			logDedupDegraded(ctx)
		}
		return alertRecipientAttempted, r.svc.SendAlertToUser(ctx, uid, complete)
	}
	decision, err := r.dedup.Claim(claimCtx, key, token)
	cancel()
	if err != nil {
		budget.degraded = true
		logDedupDegraded(ctx)
		return alertRecipientAttempted, r.svc.SendAlertToUser(ctx, uid, complete)
	}
	switch decision {
	case dao.AlertDedupSuppressed:
		alertDedupSuppressedCount.Add(1)
		logDedupSummary(ctx)
		return alertRecipientSuppressed, nil
	case dao.AlertDedupPending:
		// No confirmed delivery exists. Return a visible retryable result rather
		// than falsely acknowledging this recipient or waiting without bounds.
		alertDedupPendingCount.Add(1)
		logDedupSummary(ctx)
		return alertRecipientPending, nil
	case dao.AlertDedupClaimed:
		return alertRecipientAttempted, r.deliverClaimedAlert(ctx, uid, complete, key, token, budget)
	default:
		budget.degraded = true
		logDedupDegraded(ctx)
		return alertRecipientAttempted, r.svc.SendAlertToUser(ctx, uid, complete)
	}
}

// deliverClaimedAlert bounds sending well within the PostgreSQL lease. A confirmed
// provider result is finalized with an independent short context even if the
// caller disconnects after ACK. A failed state write never resends on this call.
func (r *MutationResolver) deliverClaimedAlert(ctx context.Context, uid int, complete, key, token string, budget *alertDedupBudget) error {
	sendCtx, cancel := context.WithTimeout(ctx, alertDedupSendTimeout)
	err := r.svc.SendAlertToUser(sendCtx, uid, complete)
	cancel()
	finishCtx, finishCancel, allowed := budget.begin(ctx, true)
	if !allowed {
		budget.degraded = true
		logDedupDegraded(ctx)
		return err
	}
	defer finishCancel()
	if finishErr := r.dedup.Finish(finishCtx, key, token, err == nil); finishErr != nil {
		budget.degraded = true
		logDedupDegraded(ctx)
	}
	return err
}

// logDedupSummary keeps counters visible without noisy per-recipient logs.
func logDedupSummary(ctx context.Context) {
	alertDedupSummaryLog.Do(func() {
		gmw.GetLogger(ctx).Named("telegram_alert_dedup").Info("telegram alert dedup summary",
			zap.Uint64("suppressed_total", alertDedupSuppressedCount.Load()),
			zap.Uint64("pending_total", alertDedupPendingCount.Load()))
	})
}

// logDedupDegraded never logs raw database errors, message, recipient or key.
func logDedupDegraded(ctx context.Context) {
	alertDedupDegradedCount.Add(1)
	alertDedupDegradedLog.Do(func() {
		gmw.GetLogger(ctx).Named("telegram_alert_dedup").Warn("telegram alert dedup degraded; original alert delivery retained",
			zap.Uint64("degraded_total", alertDedupDegradedCount.Load()))
	})
}
