package web

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gconfig "github.com/Laisky/go-config/v2"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	telegram "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/controller"
	telegramDao "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
	telegramSvc "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/service"
)

// TestMongoAlertDedupAtomicLease verifies atomic state against real Mongo, not
// a fake that cannot establish unique-key races or aggregation pipeline behavior.
func TestMongoAlertDedupAtomicLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := newAlertMongo(t, ctx)
	first := telegramDao.NewAlertDedup(telegramDao.NewMonitor(ssoMongoDB{db}))
	second := telegramDao.NewAlertDedup(telegramDao.NewMonitor(ssoMongoDB{db}))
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
	restarted := telegramDao.NewAlertDedup(telegramDao.NewMonitor(ssoMongoDB{db}))
	require.NoError(t, restarted.Prepare(ctx))
	decision, err := restarted.Claim(ctx, key, "fresh-process")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupSuppressed, decision)
	col := db.Collection("alert_delivery_dedup")
	var state struct {
		LastSuccess time.Time `bson:"last_success_at"`
		NextAllowed time.Time `bson:"next_allowed_at"`
		ExpiresAt   time.Time `bson:"expires_at"`
		Suppressed  int64     `bson:"suppressed_count"`
		Seen        int64     `bson:"seen_count"`
	}
	require.NoError(t, col.FindOne(ctx, bson.M{"_id": key}).Decode(&state))
	require.Equal(t, time.Hour, state.NextAllowed.Sub(state.LastSuccess), "duplicates must not extend the rolling window")
	require.EqualValues(t, 5, state.Suppressed)
	require.EqualValues(t, workers+5, state.Seen)
	require.True(t, state.ExpiresAt.After(state.NextAllowed))
	// Test explicit time boundary while TTL has not deleted the state row.
	change, err := col.UpdateOne(ctx, bson.M{"_id": key}, bson.M{"$set": bson.M{"next_allowed_at": time.Now().Add(-time.Second)}})
	require.NoError(t, err)
	require.EqualValues(t, 1, change.MatchedCount)
	decision, err = restarted.Claim(ctx, key, "after-window")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupClaimed, decision)
	require.NoError(t, restarted.Finish(ctx, key, "after-window", false))
	decision, err = second.Claim(ctx, key, "retry-failure")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupClaimed, decision, "no ACK means no suppressed hour")
	// Simulate the previous owner's lease expiring before its remote result.
	_, err = col.UpdateOne(ctx, bson.M{"_id": key}, bson.M{"$set": bson.M{"lease_until": time.Now().Add(-time.Second)}})
	require.NoError(t, err)
	decision, err = first.Claim(ctx, key, "new-owner")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupClaimed, decision)
	require.Error(t, second.Finish(ctx, key, "retry-failure", true), "stale nonce cannot set a success window")
	require.NoError(t, first.Finish(ctx, key, "new-owner", true))
	decision, err = second.Claim(ctx, key, "now-suppressed")
	require.NoError(t, err)
	require.Equal(t, telegramDao.AlertDedupSuppressed, decision)
	indexes, err := col.Indexes().List(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, indexes.Close(ctx)) }()
	var ttl []bson.M
	require.NoError(t, indexes.All(ctx, &ttl))
	var haveTTL bool
	for _, index := range ttl {
		if index["name"] == "expires_at_ttl" {
			require.EqualValues(t, 0, index["expireAfterSeconds"])
			haveTTL = true
		}
	}
	require.True(t, haveTTL)
}

// TestMongoSemanticAlertDedupEndToEnd drives two independently constructed
// receiver services, a real Mongo DB and the actual loopback Telegram sender.
func TestMongoSemanticAlertDedupEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := newAlertMongo(t, ctx)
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
		return fmt.Sprintf("logger: \x60go-ramjet.run_dynamic_web_crawler.verified_crawler_task\x60\ntime: \x602026-12-26T10:55:21Z\x60\nlevel: \x60error\x60\nmessage: \x60verified crawler task failed\x60\n{\"source_service\":\"go-ramjet\",\"stage\":\"render\",\"error_code\":\"render_failed\",\"upstream_status\":%d,\"task_id\":%q,\"target_hostname\":\"synthetic.test\",\"error\":\"Invalid http status code or phrase (-32602)\"}", status, task)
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
	cursor, err := db.Collection("alert_delivery_dedup").Find(ctx, bson.M{})
	require.NoError(t, err)
	var rows []bson.M
	require.NoError(t, cursor.All(ctx, &rows))
	require.Len(t, rows, 4)
	for _, row := range rows {
		for key := range row {
			switch key {
			case "_id", "first_seen_at", "next_allowed_at", "lease_until", "lease_token", "seen_count", "suppressed_count", "decision", "last_seen_at", "expires_at", "last_success_at":
			default:
				t.Fatalf("unexpected retained dedup field %s", key)
			}
		}
		require.Len(t, fmt.Sprint(row["_id"]), 64)
		require.False(t, strings.Contains(fmt.Sprint(row), "synthetic.test"))
	}
	gconfig.Shared.Set("settings.telegram.semantic_dedup.disabled", true)
	disabled := newReceiver()
	_, err = disabled.TelegramMonitorAlert(ctx, receiverAlertType, receiverAlertToken, synthetic("disabled", 429))
	require.NoError(t, err)
	deliveries, _ = bot.snapshot()
	require.Len(t, deliveries, 11, "explicit disable preserves ordinary sending")
}
