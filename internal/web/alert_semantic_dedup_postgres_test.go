package web

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	gconfig "github.com/Laisky/go-config/v2"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	telegram "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/controller"
	telegramDao "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
	telegramSvc "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/service"
)

// TestPostgresAlertDedupAtomicLease verifies atomic state against real PostgreSQL, not
// a fake that cannot establish unique-key races or SQL upsert behavior.
func TestPostgresAlertDedupAtomicLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := newAlertPostgres(t, ctx)
	first := telegramDao.NewAlertDedup(pool)
	second := telegramDao.NewAlertDedup(pool)
	require.NoError(t, first.Prepare(ctx))
	require.NoError(t, second.Prepare(ctx))
	const key = "synthetic-opaque-fingerprint"
	type result struct {
		token    string
		decision telegramDao.AlertDedupDecision
		err      error
	}
	const workers = 32
	results := make(chan result, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			store := first
			if i%2 == 0 {
				store = second
			}
			token := fmt.Sprintf("synthetic-lease-%d", i)
			decision, err := store.Claim(ctx, key, token)
			results <- result{token, decision, err}
		})
	}
	wg.Wait()
	close(results)
	var winner string
	pending := 0
	for got := range results {
		require.NoError(t, got.err)
		switch got.decision {
		case telegramDao.AlertDedupClaimed:
			require.Empty(t, winner, "only one atomic claim across separate store instances")
			winner = got.token
		case telegramDao.AlertDedupPending:
			pending++
		default:
			t.Fatalf("unexpected decision without any provider ACK: %s", got.decision)
		}
	}
	require.NotEmpty(t, winner)
	require.Equal(t, workers-1, pending)
	require.NoError(t, first.Finish(ctx, key, winner, true))
	for i := range 4 {
		decision, err := second.Claim(ctx, key, fmt.Sprintf("suppressed-%d", i))
		require.NoError(t, err)
		require.Equal(t, telegramDao.AlertDedupSuppressed, decision)
	}
	// A fresh service/store instance must read durable ACK and suppression counts.
	restarted := telegramDao.NewAlertDedup(pool)
	require.NoError(t, restarted.Prepare(ctx))
	decision, err := restarted.Claim(ctx, key, "fresh-process")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupSuppressed, decision)

	var state struct {
		LastSuccess time.Time `bson:"last_success_at"`
		NextAllowed time.Time `bson:"next_allowed_at"`
		ExpiresAt   time.Time `bson:"expires_at"`
		Suppressed  int64     `bson:"suppressed_count"`
		Seen        int64     `bson:"seen_count"`
	}
	require.NoError(t, pool.QueryRow(ctx, "SELECT last_success_at,next_allowed_at,expires_at,suppressed_count,seen_count FROM telegram_alert_delivery_dedup WHERE fingerprint=$1", key).
		Scan(&state.LastSuccess, &state.NextAllowed, &state.ExpiresAt, &state.Suppressed, &state.Seen))
	require.Equal(t, time.Hour, state.NextAllowed.Sub(state.LastSuccess), "duplicates must not extend the rolling window")
	require.EqualValues(t, 5, state.Suppressed)
	require.EqualValues(t, workers+5, state.Seen)
	require.True(t, state.ExpiresAt.After(state.NextAllowed))
	// Test explicit time boundary while TTL has not deleted the state row.
	change, err := pool.Exec(ctx, "UPDATE telegram_alert_delivery_dedup SET next_allowed_at=statement_timestamp()-interval '1 second' WHERE fingerprint=$1", key)
	require.NoError(t, err)
	require.EqualValues(t, 1, change.RowsAffected())
	decision, err = restarted.Claim(ctx, key, "after-window")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupClaimed, decision)
	require.NoError(t, restarted.Finish(ctx, key, "after-window", false))
	decision, err = second.Claim(ctx, key, "retry-failure")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupClaimed, decision, "no ACK means no suppressed hour")
	// Simulate the previous owner's lease expiring before its remote result.
	_, err = pool.Exec(ctx, "UPDATE telegram_alert_delivery_dedup SET lease_until=statement_timestamp()-interval '1 second' WHERE fingerprint=$1", key)
	require.NoError(t, err)
	decision, err = first.Claim(ctx, key, "new-owner")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupClaimed, decision)
	require.Error(t, second.Finish(ctx, key, "retry-failure", true), "stale nonce cannot set a success window")
	require.NoError(t, first.Finish(ctx, key, "new-owner", true))
	decision, err = second.Claim(ctx, key, "now-suppressed")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupSuppressed, decision)
	_, err = pool.Exec(ctx, "UPDATE telegram_alert_delivery_dedup SET expires_at='epoch',next_allowed_at='epoch' WHERE fingerprint=$1", key)
	require.NoError(t, err)
	require.NoError(t, first.Cleanup(ctx))
	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM telegram_alert_delivery_dedup").Scan(&count))
	require.Zero(t, count)

}

// TestPostgresSemanticAlertDedupEndToEnd drives two independently constructed
// receiver services, legacy subscription Mongo plus PostgreSQL and the actual loopback Telegram sender.
func TestPostgresSemanticAlertDedupEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := newAlertMongo(t, ctx)
	pool := newAlertPostgres(t, ctx)
	for _, key := range []string{"tasks", "settings.telegram.max_len", "settings.telegram.throttle.total_burst", "settings.telegram.throttle.total_per_sec",
		"settings.telegram.throttle.each_title_per_sec", "settings.telegram.throttle.each_title_burst", "settings.telegram.semantic_dedup.disabled"} {
		prior := gconfig.Shared.Get(key)
		t.Cleanup(func() { gconfig.Shared.Set(key, prior) })
		gconfig.Shared.Set(key, 1000)
	}
	gconfig.Shared.Set("tasks", []string{})
	gconfig.Shared.Set("settings.telegram.max_len", 3000)
	gconfig.Shared.Set("settings.telegram.semantic_dedup.disabled", false)
	alertID := primitive.NewObjectID()
	_, err := db.Collection("alert_types").InsertOne(ctx, bson.M{"_id": alertID, "name": receiverAlertType, "push_token": receiverAlertToken})
	require.NoError(t, err)
	firstID, secondID := primitive.NewObjectID(), primitive.NewObjectID()
	_, err = db.Collection("users").InsertMany(ctx, []any{bson.M{"_id": firstID, "uid": 101}, bson.M{"_id": secondID, "uid": 102}})
	require.NoError(t, err)
	_, err = db.Collection("user_alert_relations").InsertMany(ctx, []any{
		bson.M{"alert_id": alertID, "user_id": firstID}, bson.M{"alert_id": alertID, "user_id": secondID},
		bson.M{"alert_id": alertID, "user_id": secondID},
	})
	require.NoError(t, err)
	bot := &receiverBot{failures: map[string]string{}}
	endpoint := httptest.NewServer(bot)
	t.Cleanup(endpoint.Close)
	newReceiver := func() *telegram.MutationResolver {
		svc, err := telegramSvc.New(ctx, telegramDao.NewMonitor(ssoMongoDB{db}), nil, nil, nil, receiverAlertToken, endpoint.URL)
		require.NoError(t, err)
		svc.ConfigureAlertDedup(ctx, pool)
		telegram.NewTelegram(ctx, svc)
		return telegram.NewMutationResolver(svc)
	}
	first, second := newReceiver(), newReceiver()
	// Existing opaque messages still deliver and warm both credential directories.
	for _, receiver := range []*telegram.MutationResolver{first, second} {
		_, err = receiver.TelegramMonitorAlert(ctx, receiverAlertType, receiverAlertToken, "opaque initialization")
		require.NoError(t, err)
	}
	synthetic := func(task string, status int) string {
		return fmt.Sprintf("logger: \x60go-ramjet.run_dynamic_web_crawler.verified_crawler_task\x60\ntime: \x602026-12-26T10:55:21Z\x60\nlevel: \x60error\x60\nmessage: \x60verified crawler task failed\x60\n"+
			"{\"source_service\":\"go-ramjet\",\"stage\":\"render\",\"error_code\":\"render_failed\",\"upstream_status\":%d,\"task_id\":%q,\"target_hostname\":\"synthetic.test\","+
			"\"error\":\"Invalid http status code or phrase (-32602)\"}", status, task)
	}
	const workers = 16
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			receiver := first
			if i%2 == 0 {
				receiver = second
			}
			_, err := receiver.TelegramMonitorAlert(ctx, receiverAlertType, receiverAlertToken, synthetic(fmt.Sprint(i), 419))
			results <- err
		})
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			var fanout *telegram.AlertFanoutError
			require.ErrorAs(t, err, &fanout)
			require.Positive(t, fanout.Pending, "in-flight recipient must return retryable ambiguity")
		}
	}
	deliveries, parseErrors := bot.snapshot()
	require.Empty(t, parseErrors)
	require.Len(t, deliveries, 6, "two warm-ups (4) and one semantic notification per recipient (2)")
	require.ElementsMatch(t, []string{"101", "102"}, []string{deliveries[4].UID, deliveries[5].UID})
	for _, d := range deliveries[4:] {
		require.Contains(t, d.Text, "upstream_status\":419")
		require.Empty(t, d.Fields["parse_mode"])
	}
	_, err = second.TelegramMonitorAlert(ctx, receiverAlertType, receiverAlertToken, synthetic("suppress-next", 419))
	require.NoError(t, err)
	deliveries, _ = bot.snapshot()
	require.Len(t, deliveries, 6)
	// Different upstream status must send independently; a following retry only
	// attempts the failed recipient, regardless of which receiver handles it.
	bot.mu.Lock()
	bot.failures["102"] = "api"
	bot.mu.Unlock()
	_, err = first.TelegramMonitorAlert(ctx, receiverAlertType, receiverAlertToken, synthetic("partial", 429))
	var fanout *telegram.AlertFanoutError
	require.ErrorAs(t, err, &fanout)
	require.Equal(t, 1, fanout.Accepted)
	require.Equal(t, 1, fanout.Rejected)
	bot.mu.Lock()
	delete(bot.failures, "102")
	bot.mu.Unlock()
	_, err = second.TelegramMonitorAlert(ctx, receiverAlertType, receiverAlertToken, synthetic("retry", 429))
	require.NoError(t, err)
	deliveries, parseErrors = bot.snapshot()
	require.Empty(t, parseErrors)
	require.Len(t, deliveries, 9)
	require.Equal(t, "102", deliveries[8].UID)
	// Dedup state stores only opaque keys/lease/time/counters, not the payload.
	var count int
	var snapshot string
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*),coalesce(json_agg(d)::text,'') FROM telegram_alert_delivery_dedup d").Scan(&count, &snapshot))
	require.Equal(t, 4, count)
	require.NotContains(t, snapshot, "synthetic.test")
	require.NotContains(t, snapshot, "synthetic-task")
	gconfig.Shared.Set("settings.telegram.semantic_dedup.disabled", true)
	disabled := newReceiver()
	_, err = disabled.TelegramMonitorAlert(ctx, receiverAlertType, receiverAlertToken, synthetic("disabled", 429))
	require.NoError(t, err)
	deliveries, _ = bot.snapshot()
	require.Len(t, deliveries, 11, "explicit disable preserves ordinary sending")
}

// newAlertPostgres uses a private test schema, never production state.
func newAlertPostgres(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("ALERT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ALERT_TEST_POSTGRES_DSN required")
	}
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	name := "alert_test_" + primitive.NewObjectID().Hex()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+name)
	require.NoError(t, err)
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		pool.Close()
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := admin.Exec(cleanup, "DROP SCHEMA "+name+" CASCADE")
		require.NoError(t, err)
		admin.Close()
	})
	return pool
}
