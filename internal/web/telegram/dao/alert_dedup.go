package dao

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/jackc/pgx/v5/pgxpool"
)

const alertDedupIndexRetry = time.Minute

// AlertDedupDecision describes the atomic per-recipient admission.
type AlertDedupDecision string

const (
	AlertDedupClaimed    AlertDedupDecision = "claimed"
	AlertDedupSuppressed AlertDedupDecision = "suppressed"
	AlertDedupPending    AlertDedupDecision = "pending"
)

var errDedupStoreUnavailable = errors.New("telegram alert dedup storage unavailable")

// AlertDedup stores only opaque keys and fixed-size state using the existing
// PostgreSQL pool. No new MongoDB collection or raw event history is created.
type AlertDedup struct {
	pool        *pgxpool.Pool
	ready       atomic.Bool
	mu          sync.Mutex
	nextPrepare time.Time
}

// NewAlertDedup constructs an optional PostgreSQL state store.
func NewAlertDedup(pool *pgxpool.Pool) *AlertDedup {
	if pool == nil {
		return nil
	}
	return &AlertDedup{pool: pool}
}

// Prepare establishes the additive schema, serializing independent startups.
// A failure is optional and is retried at most once per minute.
func (d *AlertDedup) Prepare(ctx context.Context) error {
	if d == nil || d.pool == nil {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	if d.ready.Load() {
		return nil
	}
	if !d.mu.TryLock() {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	defer d.mu.Unlock()
	if d.ready.Load() {
		return nil
	}
	if time.Now().Before(d.nextPrepare) {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	if err := d.prepareSchema(ctx); err != nil {
		d.nextPrepare = time.Now().Add(alertDedupIndexRetry)
		return errors.WithStack(errDedupStoreUnavailable)
	}
	d.ready.Store(true)
	return nil
}

func (d *AlertDedup) prepareSchema(ctx context.Context) error {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return errors.WithStack(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(140731625, 1)"); err != nil {
		return errors.WithStack(err)
	}
	if _, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS telegram_alert_delivery_dedup (
 fingerprint text PRIMARY KEY CHECK (octet_length(fingerprint) <= 128),
 lease_token text NOT NULL CHECK (octet_length(lease_token) <= 128),
 lease_until timestamptz NOT NULL,
 next_allowed_at timestamptz NOT NULL,
 last_success_at timestamptz,
 first_seen_at timestamptz NOT NULL,
 last_seen_at timestamptz NOT NULL,
 expires_at timestamptz NOT NULL,
 seen_count bigint NOT NULL,
 suppressed_count bigint NOT NULL,
 decision text NOT NULL CHECK (decision IN ('claimed','suppressed','pending'))
 )`); err != nil {
		return errors.WithStack(err)
	}
	if _, err = tx.Exec(ctx, "CREATE INDEX IF NOT EXISTS telegram_alert_dedup_expiry_idx ON telegram_alert_delivery_dedup (expires_at)"); err != nil {
		return errors.WithStack(err)
	}
	return errors.WithStack(tx.Commit(ctx))
}

// Claim serializes contenders on one primary key in a single upsert. All
// decisions use one database timestamp; repeats cannot move the ACK window.
func (d *AlertDedup) Claim(ctx context.Context, key, token string) (AlertDedupDecision, error) {
	if err := d.Prepare(ctx); err != nil {
		return "", errors.WithStack(err)
	}
	if key == "" || token == "" || len(key) > 128 || len(token) > 128 {
		return "", errors.WithStack(errDedupStoreUnavailable)
	}
	var decision AlertDedupDecision
	var owner string
	err := d.pool.QueryRow(ctx, `INSERT INTO telegram_alert_delivery_dedup AS d
 (fingerprint,lease_token,lease_until,next_allowed_at,first_seen_at,last_seen_at,expires_at,seen_count,suppressed_count,decision)
 VALUES ($1,$2,statement_timestamp()+interval '2 minutes','epoch',statement_timestamp(),statement_timestamp(),statement_timestamp()+interval '24 hours',1,0,'claimed')
 ON CONFLICT (fingerprint) DO UPDATE SET
 decision=CASE WHEN d.next_allowed_at>statement_timestamp() THEN 'suppressed' WHEN d.lease_until>statement_timestamp() THEN 'pending' ELSE 'claimed' END,
 lease_token=CASE WHEN d.next_allowed_at<=statement_timestamp() AND d.lease_until<=statement_timestamp() THEN EXCLUDED.lease_token ELSE d.lease_token END,
 lease_until=CASE WHEN d.next_allowed_at<=statement_timestamp() AND d.lease_until<=statement_timestamp() THEN EXCLUDED.lease_until ELSE d.lease_until END,
 last_seen_at=GREATEST(d.last_seen_at,EXCLUDED.last_seen_at),
 expires_at=GREATEST(d.expires_at,EXCLUDED.expires_at),
 seen_count=d.seen_count+1,
 suppressed_count=d.suppressed_count+CASE WHEN d.next_allowed_at>statement_timestamp() THEN 1 ELSE 0 END
 RETURNING decision,lease_token`, key, token).Scan(&decision, &owner)
	if err != nil {
		return "", errors.WithStack(errDedupStoreUnavailable)
	}
	switch decision {
	case AlertDedupClaimed:
		if owner != token {
			return "", errors.WithStack(errDedupStoreUnavailable)
		}
	case AlertDedupSuppressed, AlertDedupPending:
	default:
		return "", errors.WithStack(errDedupStoreUnavailable)
	}
	return decision, nil
}

// Finish records an ACK only for the current lease. Unconfirmed outcomes
// simply release it. A stale owner cannot overwrite a new lease.
func (d *AlertDedup) Finish(ctx context.Context, key, token string, accepted bool) error {
	if d == nil || d.pool == nil || key == "" || token == "" {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	result, err := d.pool.Exec(ctx, `UPDATE telegram_alert_delivery_dedup SET
 lease_token='',lease_until='epoch',
 last_success_at=CASE WHEN $3 THEN statement_timestamp() ELSE last_success_at END,
 next_allowed_at=CASE WHEN $3 THEN statement_timestamp()+interval '1 hour' ELSE next_allowed_at END,
 expires_at=statement_timestamp()+interval '24 hours'
 WHERE fingerprint=$1 AND lease_token=$2`, key, token, accepted)
	if err != nil || result.RowsAffected() != 1 {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	return nil
}

// Cleanup removes at most 5000 idle rows per pass. Eligibility is independent
// of cleanup; locks skip concurrent claims, and index bounds the ordered scan.
func (d *AlertDedup) Cleanup(ctx context.Context) error {
	if err := d.Prepare(ctx); err != nil {
		return errors.WithStack(err)
	}
	_, err := d.pool.Exec(ctx, `DELETE FROM telegram_alert_delivery_dedup WHERE fingerprint IN (
 SELECT fingerprint FROM telegram_alert_delivery_dedup WHERE expires_at<=statement_timestamp()
 AND lease_until<=statement_timestamp() AND next_allowed_at<=statement_timestamp()
 ORDER BY expires_at LIMIT 5000 FOR UPDATE SKIP LOCKED)`)
	if err != nil {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	return nil
}

// RunCleanup keeps physical retention bounded even if no alerts arrive.
func (d *AlertDedup) RunCleanup(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		pass, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = d.Cleanup(pass)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
