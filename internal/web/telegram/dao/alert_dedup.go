package dao

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	"go.mongodb.org/mongo-driver/bson"
	mongoLib "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	alertDedupCollection = "alert_delivery_dedup"
	alertDedupWindow     = time.Hour
	alertDedupLease      = 2 * time.Minute
	alertDedupRetention  = 24 * time.Hour
	alertDedupIndexRetry = time.Minute
)

// AlertDedupDecision is the result of the atomic per-recipient admission.
type AlertDedupDecision string

const (
	// AlertDedupClaimed is a new lease belonging to this attempt.
	AlertDedupClaimed AlertDedupDecision = "claimed"
	// AlertDedupSuppressed means a provider ACK exists in the rolling hour.
	AlertDedupSuppressed AlertDedupDecision = "suppressed"
	// AlertDedupPending is another live attempt with no confirmed outcome.
	AlertDedupPending AlertDedupDecision = "pending"
)

var errDedupStoreUnavailable = errors.New("telegram alert dedup storage unavailable")

// AlertDedup stores only hashed keys, lease nonces, times and counts. Delivery
// history and raw alert content are explicitly not retained.
type AlertDedup struct {
	collection       *mongoLib.Collection
	indexReady       atomic.Bool
	indexMu          sync.Mutex
	nextIndexAttempt time.Time
}

// NewAlertDedup constructs an optional dedup store in the existing monitor DB.
// Index initialization is bounded and optional; failures do not prevent startup.
func NewAlertDedup(monitor *Monitor) *AlertDedup {
	if monitor == nil {
		return nil
	}
	return &AlertDedup{collection: monitor.db.GetCol(alertDedupCollection)}
}

// Prepare initializes the optional retention index under the caller's deadline.
// A failure is retryable by later claims; it does not disable ordinary sending.
func (d *AlertDedup) Prepare(ctx context.Context) error {
	return d.ensureIndex(ctx)
}

// ensureIndex creates the TTL cleanup index once and retries a failed creation
// at a bounded cadence. Concurrent callers need not wait for optional storage.
func (d *AlertDedup) ensureIndex(ctx context.Context) error {
	if d == nil || d.collection == nil {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	if d.indexReady.Load() {
		return nil
	}
	if !d.indexMu.TryLock() {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	defer d.indexMu.Unlock()
	if d.indexReady.Load() {
		return nil
	}
	if time.Now().Before(d.nextIndexAttempt) {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	_, err := d.collection.Indexes().CreateOne(ctx, mongoLib.IndexModel{
		Keys:    bson.D{{Key: "expires_at", Value: 1}},
		Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0),
	})
	if err != nil {
		d.nextIndexAttempt = time.Now().Add(alertDedupIndexRetry)
		return errors.WithStack(errDedupStoreUnavailable)
	}
	d.indexReady.Store(true)
	return nil
}

// Claim atomically admits or suppresses this recipient using the Mongo server's
// clock. A unique _id includes alert type, fingerprint and recipient; its
// default index is already unique. The update condition never uses upsert with
// an ambiguous non-key filter. Concurrent initial insert conflict is retried
// once as an existing-key update.
func (d *AlertDedup) Claim(ctx context.Context, key, token string) (AlertDedupDecision, error) {
	if err := d.ensureIndex(ctx); err != nil {
		return "", err
	}
	if key == "" || token == "" {
		return "", errors.WithStack(errDedupStoreUnavailable)
	}
	filter := bson.D{{Key: "_id", Value: key}}
	update := alertDedupClaimPipeline(token)
	var result struct {
		Decision   AlertDedupDecision `bson:"decision"`
		LeaseToken string             `bson:"lease_token"`
	}
	opt := options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After).
		SetProjection(bson.D{{Key: "decision", Value: 1}, {Key: "lease_token", Value: 1}})
	err := d.collection.FindOneAndUpdate(ctx, filter, update, opt).Decode(&result)
	if mongoLib.IsDuplicateKeyError(err) {
		opt.SetUpsert(false)
		err = d.collection.FindOneAndUpdate(ctx, filter, update, opt).Decode(&result)
	}
	if err != nil {
		return "", errors.WithStack(errDedupStoreUnavailable)
	}
	switch result.Decision {
	case AlertDedupClaimed:
		if result.LeaseToken != token {
			return "", errors.WithStack(errDedupStoreUnavailable)
		}
	case AlertDedupSuppressed, AlertDedupPending:
	default:
		return "", errors.WithStack(errDedupStoreUnavailable)
	}
	return result.Decision, nil
}

// Finish records an ACK only for the current lease nonce. Rejected, canceled
// or unconfirmed delivery merely releases the lease. A stale owner may never
// overwrite a newer owner's result. Provider send and this write are not one
// transaction; ambiguous finalization favors a subsequent duplicate over loss.
func (d *AlertDedup) Finish(ctx context.Context, key, token string, accepted bool) error {
	if d == nil || d.collection == nil || key == "" || token == "" {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	filter := bson.D{{Key: "_id", Value: key}, {Key: "lease_token", Value: token}}
	update := alertDedupFinishPipeline(accepted)
	result, err := d.collection.UpdateOne(ctx, filter, update)
	if err != nil || result.MatchedCount != 1 {
		return errors.WithStack(errDedupStoreUnavailable)
	}
	return nil
}

// dedupExpr builds a small aggregation expression.
func dedupExpr(operator string, arguments ...any) bson.D {
	return bson.D{{Key: operator, Value: bson.A(arguments)}}
}

// dedupSet builds a pipeline stage using named fields.
func dedupSet(fields ...bson.E) bson.D {
	return bson.D{{Key: "$set", Value: bson.D(fields)}}
}

func alertDedupClaimPipeline(token string) mongoLib.Pipeline {
	epoch := time.Unix(0, 0).UTC()
	return mongoLib.Pipeline{
		dedupSet(
			bson.E{Key: "first_seen_at", Value: dedupExpr("$ifNull", "$first_seen_at", "$$NOW")},
			bson.E{Key: "next_allowed_at", Value: dedupExpr("$ifNull", "$next_allowed_at", epoch)},
			bson.E{Key: "lease_until", Value: dedupExpr("$ifNull", "$lease_until", epoch)},
			bson.E{Key: "lease_token", Value: dedupExpr("$ifNull", "$lease_token", "")},
			bson.E{Key: "seen_count", Value: dedupExpr("$ifNull", "$seen_count", int64(0))},
			bson.E{Key: "suppressed_count", Value: dedupExpr("$ifNull", "$suppressed_count", int64(0))},
		),
		dedupSet(bson.E{Key: "decision", Value: dedupExpr("$cond",
			dedupExpr("$gt", "$next_allowed_at", "$$NOW"), AlertDedupSuppressed,
			dedupExpr("$cond", dedupExpr("$gt", "$lease_until", "$$NOW"),
				AlertDedupPending, AlertDedupClaimed))}),
		dedupSet(
			bson.E{Key: "lease_token", Value: dedupExpr("$cond", dedupExpr("$eq", "$decision", AlertDedupClaimed), token, "$lease_token")},
			bson.E{Key: "lease_until", Value: dedupExpr("$cond", dedupExpr("$eq", "$decision", AlertDedupClaimed),
				dedupExpr("$add", "$$NOW", alertDedupLease.Milliseconds()), "$lease_until")},
			bson.E{Key: "last_seen_at", Value: "$$NOW"},
			bson.E{Key: "expires_at", Value: dedupExpr("$add", "$$NOW", alertDedupRetention.Milliseconds())},
			bson.E{Key: "seen_count", Value: dedupExpr("$add", "$seen_count", int64(1))},
			bson.E{Key: "suppressed_count", Value: dedupExpr("$cond", dedupExpr("$eq", "$decision", AlertDedupSuppressed),
				dedupExpr("$add", "$suppressed_count", int64(1)), "$suppressed_count")},
		),
	}
}

func alertDedupFinishPipeline(accepted bool) mongoLib.Pipeline {
	fields := []bson.E{
		{Key: "lease_until", Value: time.Unix(0, 0).UTC()},
		{Key: "lease_token", Value: ""},
		{Key: "expires_at", Value: dedupExpr("$add", "$$NOW", alertDedupRetention.Milliseconds())},
	}
	if accepted {
		fields = append(fields,
			bson.E{Key: "last_success_at", Value: "$$NOW"},
			bson.E{Key: "next_allowed_at", Value: dedupExpr("$add", "$$NOW", alertDedupWindow.Milliseconds())},
		)
	}
	return mongoLib.Pipeline{dedupSet(fields...)}
}
