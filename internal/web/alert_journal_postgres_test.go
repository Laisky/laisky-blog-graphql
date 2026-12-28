package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	gconfig "github.com/Laisky/go-config/v2"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/alertjournal"
	telegram "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/controller"
	telegramDao "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
	telegramSvc "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/service"
)

func newJournalPostgres(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("ALERT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ALERT_TEST_POSTGRES_DSN required")
	}
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	name := "journal_test_" + primitive.NewObjectID().Hex()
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

// TestPostgresAlertJournalCursor verifies true commit ordering, retention
// before cleanup, exact-repeat identity, restart and bounded eviction.
func TestPostgresAlertJournalCursor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := newJournalPostgres(t, ctx)
	first := alertjournal.New(pool, "synthetic-alert-id", 101)
	second := alertjournal.New(pool, "synthetic-alert-id", 101)
	require.NoError(t, first.Prepare(ctx))
	require.NoError(t, second.Prepare(ctx))
	const workers = 32
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			s := first
			if i%2 == 0 {
				s = second
			}
			errs <- s.Append(ctx, alertjournal.Event{Kind: "opaque", Bytes: i}, "")
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	page, err := first.Read(ctx, "", 10)
	require.NoError(t, err)
	require.EqualValues(t, workers, page.HighWatermark)
	require.True(t, page.HasMore)
	require.Len(t, page.Events, 10)
	cursor := page.Cursor
	repeated, err := second.Read(ctx, "", 10)
	require.NoError(t, err)
	require.Equal(t, page.Events, repeated.Events)
	require.Equal(t, cursor, repeated.Cursor)
	for i := range page.Events {
		require.EqualValues(t, i+1, page.Events[i].Sequence)
	}
	next, err := second.Read(ctx, cursor, 100)
	require.NoError(t, err)
	require.Len(t, next.Events, 22)
	require.EqualValues(t, 11, next.Events[0].Sequence)
	repeated, err = first.Read(ctx, cursor, 100)
	require.NoError(t, err)
	require.Equal(t, next.Events, repeated.Events)
	for range 2 {
		require.NoError(t, first.Append(ctx, alertjournal.Event{Kind: "cloud_monitoring"}, "stable-repeat"))
	}
	latest, err := first.Read(ctx, next.Cursor, 100)
	require.NoError(t, err)
	require.Len(t, latest.Events, 1)
	require.EqualValues(t, 33, latest.HighWatermark)
	// Raw stored expired row must not appear, even before cleanup.
	_, err = pool.Exec(ctx, "UPDATE telegram_alert_journal_event SET received_at=statement_timestamp()-interval '25 hours' WHERE seq<=10")
	require.NoError(t, err)
	expired, err := first.Read(ctx, "", 100)
	require.NoError(t, err)
	require.EqualValues(t, 11, expired.Earliest)
	require.Len(t, expired.Events, 23)
	short, err := first.Read(ctx, "", 1)
	require.NoError(t, err)
	require.EqualValues(t, 11, short.Events[0].Sequence)
	// Existing old reader cursor points to sequence 10; expire more rows.
	_, err = pool.Exec(ctx, "UPDATE telegram_alert_journal_event SET received_at=statement_timestamp()-interval '25 hours' WHERE seq<=12")
	require.NoError(t, err)
	expired, err = first.Read(ctx, cursor, 100)
	require.NoError(t, err)
	require.True(t, expired.Gap)
	require.EqualValues(t, 13, expired.Earliest)
	// Scope is server-owned; copying an opaque cursor to another scope is denied.
	other := alertjournal.New(pool, "other-alert-id", 101)
	require.NoError(t, other.Prepare(ctx))
	_, err = other.Read(ctx, cursor, 10)
	require.ErrorIs(t, err, alertjournal.ErrCursor)
	// Populate a full stream efficiently through synthetic SQL; next append evicts
	// an in-window row and increments gap_count instead of silently truncating.
	_, err = pool.Exec(ctx, `INSERT INTO telegram_alert_journal_event(scope,seq,received_at,projection)
 SELECT scope,n,statement_timestamp(),'{"kind":"opaque","payload_bytes":0}'::jsonb
 FROM telegram_alert_journal_stream CROSS JOIN generate_series(34,20000) n WHERE high_watermark=33`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE telegram_alert_journal_stream SET high_watermark=20000 WHERE high_watermark=33")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE telegram_alert_journal_event SET received_at=statement_timestamp() WHERE seq=1")
	require.NoError(t, err)
	require.NoError(t, first.Append(ctx, alertjournal.Event{Kind: "opaque"}, ""))
	capped, err := first.Read(ctx, "", 1)
	require.NoError(t, err)
	require.True(t, capped.Gap)
	require.Greater(t, capped.GapCount, page.GapCount)
	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM telegram_alert_journal_event").Scan(&count))
	require.Equal(t, 20000, count)
	// Cleanup runs even when the scope configuration is disabled.
	maintenance, stop := context.WithCancel(ctx)
	defer stop()
	go alertjournal.MaintainExpired(maintenance, pool)
	require.Eventually(t, func() bool {
		var remaining int
		return pool.QueryRow(ctx, "SELECT count(*) FROM telegram_alert_journal_event WHERE received_at<=statement_timestamp()-interval '24 hours'").Scan(&remaining) == nil && remaining == 0
	}, 5*time.Second, 50*time.Millisecond)
	restarted := alertjournal.New(pool, "synthetic-alert-id", 101)
	require.NoError(t, restarted.Prepare(ctx))
	resumed, err := restarted.Read(ctx, capped.Cursor, 10)
	require.NoError(t, err)
	require.True(t, resumed.Gap)
}

// TestPostgresScopedAlertJournalEndToEnd drives real GraphQL and GCP ingress,
// real legacy subscriber DAO, real PostgreSQL and the mounted authenticated
// read endpoint. Only one-api authority and Telegram network are loopback.
func TestPostgresScopedAlertJournalEndToEnd(t *testing.T) { testScopedAlertJournal(t, false, false) }

// TestPostgresScopedAlertJournalCoexistsWithDedup remains source-compatible
// when notification deduplication is not yet released. Once both are present,
// it verifies that accepted occurrences remain distinct from notifications.
func TestPostgresScopedAlertJournalCoexistsWithDedup(t *testing.T) {
	var candidate *telegramSvc.Telegram
	if _, ok := any(candidate).(interface {
		ConfigureAlertDedup(context.Context, *pgxpool.Pool)
	}); !ok {
		t.Skip("independent notification dedup feature not present")
	}
	testScopedAlertJournal(t, true, false)
}

// TestPostgresScopedAlertJournalSelectedMonitor runs real GraphQL/GCP ingress,
// dedup and journal reader against one selected PostgreSQL monitor authority.
func TestPostgresScopedAlertJournalSelectedMonitor(t *testing.T) {
	if os.Getenv("GQ_MONITOR_TEST_FIXTURE") != "owned-synthetic" {
		t.Skip("owned monitor fixture required")
	}
	testScopedAlertJournal(t, true, true)
}
func testScopedAlertJournal(t *testing.T, enableDedup, selectedPostgres bool) {
	setupGinTestMode()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := newAlertMongo(t, ctx)
	pool := newJournalPostgres(t, ctx)
	for _, key := range []string{"tasks", "settings.telegram.max_len", "settings.telegram.throttle.total_burst", "settings.telegram.throttle.total_per_sec", "settings.telegram.throttle.each_title_per_sec", "settings.telegram.throttle.each_title_burst", "settings.telegram.alert_journal.alert_id", "settings.telegram.alert_journal.owner_uid", "settings.telegram.alert_journal.reader_key_hash", "settings.telegram.semantic_dedup.disabled"} {
		prior := gconfig.Shared.Get(key)
		t.Cleanup(func() { gconfig.Shared.Set(key, prior) })
		gconfig.Shared.Set(key, 1000)
	}
	gconfig.Shared.Set("tasks", []string{})
	gconfig.Shared.Set("settings.telegram.max_len", 3000)
	const reader = "sk-synthetic-journal-reader"
	derived, err := mcpauth.DeriveFromAPIKey(reader)
	require.NoError(t, err)
	alertID, otherID, firstID, secondID := primitive.NewObjectID(), primitive.NewObjectID(), primitive.NewObjectID(), primitive.NewObjectID()
	gconfig.Shared.Set("settings.telegram.alert_journal.alert_id", alertID.Hex())
	gconfig.Shared.Set("settings.telegram.alert_journal.owner_uid", 101)
	gconfig.Shared.Set("settings.telegram.alert_journal.reader_key_hash", derived.APIKeyHash)
	ts := time.Now().Truncate(time.Millisecond)
	_, err = db.Collection("alert_types").InsertMany(ctx, []any{bson.M{"_id": alertID, "name": receiverAlertType, "push_token": receiverAlertToken, "join_key": "abcdef", "created_at": ts, "modified_at": ts}, bson.M{"_id": otherID, "name": "other_alert", "push_token": "other-token", "join_key": "abcdef", "created_at": ts, "modified_at": ts}})
	require.NoError(t, err)
	_, err = db.Collection("users").InsertMany(ctx, []any{bson.M{"_id": firstID, "uid": 101, "name": "first", "created_at": ts, "modified_at": ts}, bson.M{"_id": secondID, "uid": 102, "name": "second", "created_at": ts, "modified_at": ts}})
	require.NoError(t, err)
	_, err = db.Collection("user_alert_relations").InsertMany(ctx, []any{bson.M{"alert_id": alertID, "user_id": firstID, "created_at": ts, "modified_at": ts}, bson.M{"alert_id": alertID, "user_id": secondID, "created_at": ts, "modified_at": ts}, bson.M{"alert_id": otherID, "user_id": secondID, "created_at": ts, "modified_at": ts}})
	require.NoError(t, err)
	bot := &receiverBot{failures: map[string]string{}}
	endpoint := httptest.NewServer(bot)
	t.Cleanup(endpoint.Close)
	selected := telegramDao.NewMonitor(ssoMongoDB{db})
	if selectedPostgres {
		require.NoError(t, selected.EnsureIndexes(ctx))
		postgresDSN := os.Getenv("ALERT_TEST_POSTGRES_DSN")
		parsed, e := pgxpool.ParseConfig(postgresDSN)
		require.NoError(t, e)
		require.Equal(t, "127.0.0.1", parsed.ConnConfig.Host)
		require.Equal(t, "journal_fixture", parsed.ConnConfig.Database)
		require.Equal(t, "fixture", parsed.ConnConfig.User)
		verifyDSN := func(key, user string) string {
			dsn := os.Getenv(key)
			cfg, e := pgxpool.ParseConfig(dsn)
			require.NoError(t, e)
			require.Equal(t, "127.0.0.1", cfg.ConnConfig.Host)
			require.Equal(t, "journal_fixture", cfg.ConnConfig.Database)
			require.Equal(t, user, cfg.ConnConfig.User)
			return dsn
		}
		schema, e := telegramDao.OpenPostgresMonitor(ctx, verifyDSN("GQ_MONITOR_TEST_JOURNAL_SCHEMA_DSN", "fixture_schema"))
		require.NoError(t, e)
		defer schema.Close()
		require.NoError(t, schema.PrepareSchema(ctx))
		admin, e := pgxpool.New(ctx, postgresDSN)
		require.NoError(t, e)
		defer admin.Close()
		_, e = admin.Exec(ctx, `GRANT USAGE ON SCHEMA monitor TO fixture_import,fixture_runtime;
 GRANT SELECT,INSERT ON monitor.alert_types,monitor.users,monitor.user_alert_relations,monitor.migration_seal TO fixture_import;
 GRANT USAGE ON ALL SEQUENCES IN SCHEMA monitor TO fixture_import,fixture_runtime;
 GRANT SELECT,INSERT ON monitor.alert_types,monitor.users,monitor.user_alert_relations TO fixture_runtime;
 GRANT UPDATE(push_token,join_key, modified_at, payload_bson) ON monitor.alert_types TO fixture_runtime;
 GRANT DELETE ON monitor.user_alert_relations TO fixture_runtime;
 GRANT SELECT(singleton,schema_version,source_db) ON monitor.migration_seal TO fixture_runtime;`)
		require.NoError(t, e)
		importer, e := telegramDao.OpenPostgresMonitor(ctx, verifyDSN("GQ_MONITOR_TEST_JOURNAL_IMPORT_DSN", "fixture_import"))
		require.NoError(t, e)
		defer importer.Close()
		snap, e := importer.Reconcile(ctx, db, time.Now().Add(time.Minute), true)
		require.NoError(t, e)
		require.EqualValues(t, 7, snap.Count)
		runtime, e := telegramDao.OpenPostgresMonitor(ctx, verifyDSN("GQ_MONITOR_TEST_JOURNAL_RUNTIME_DSN", "fixture_runtime"))
		require.NoError(t, e)
		defer runtime.Close()
		require.NoError(t, runtime.CheckSeal(ctx, db.Name()))
		selected, e = telegramDao.NewPostgresMonitor(runtime)
		require.NoError(t, e)
	}
	svc, err := telegramSvc.New(ctx, selected, nil, nil, nil, receiverAlertToken, endpoint.URL)
	require.NoError(t, err)
	svc.ConfigureAlertJournal(ctx, pool)
	if enableDedup {
		gconfig.Shared.Set("settings.telegram.semantic_dedup.disabled", false)
		configurer, ok := any(svc).(interface {
			ConfigureAlertDedup(context.Context, *pgxpool.Pool)
		})
		require.True(t, ok)
		configurer.ConfigureAlertDedup(ctx, pool)
	}
	require.True(t, svc.AlertJournalEnabled())
	resolver := NewResolver(ResolverArgs{TelegramSvc: svc, TelegramCtl: telegram.NewTelegram(ctx, svc)})
	gql := handler.New(NewExecutableSchema(Config{Resolvers: resolver}))
	gql.AddTransport(transport.POST{})
	gqlServer := httptest.NewServer(gql)
	t.Cleanup(gqlServer.Close)
	harness := &receiverHarness{server: gqlServer, bot: bot}
	var revoked atomic.Bool
	opts := mcpauth.UnmeteredOptions("journal-test")
	opts.PositiveTTL = time.Nanosecond
	opts.NegativeTTL = time.Nanosecond
	auth, err := mcpauth.NewAuthenticator(mcpauth.ValidatorFunc(func(_ context.Context, key string) error {
		if key == "sk-other-valid" || (key == reader && !revoked.Load()) {
			return nil
		}
		return mcpauth.ErrCredentialRejected
	}), opts)
	require.NoError(t, err)
	router := gin.New()
	registerAlertJournalRoutes(router, urlPrefixConfig{}, resolver, auth)
	registerCloudMonitoringAlertRoutes(router, urlPrefixConfig{}, resolver)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	read := func(key, query string, want int) string {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+alertJournalPath+query, nil)
		require.NoError(t, err)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		require.Equal(t, want, response.StatusCode)
		var raw json.RawMessage
		require.NoError(t, json.NewDecoder(response.Body).Decode(&raw))
		return string(raw)
	}
	page := func(query string) alertjournal.Page {
		var p alertjournal.Page
		require.NoError(t, json.Unmarshal([]byte(read(reader, query, 200)), &p))
		return p
	}
	require.Empty(t, page("").Events)
	read("", "", 401)
	read("sk-other-valid", "", 403)
	read(receiverAlertToken, "", 401)
	read(reader, "?owner_uid=102", 400)
	body := "logger: \x60go-ramjet.run_dynamic_web_crawler.verified_crawler_task\x60\ntime: \x602026-12-26T10:55:21Z\x60\nlevel: \x60error\x60\nmessage: \x60private secret DO-NOT-STORE\x60\n{\"source_service\":\"go-ramjet\",\"target_hostname\":\"synthetic.test\",\"upstream_status\":419,\"error\":\"Invalid http status code or phrase (-32602) DO-NOT-STORE\",\"token\":\"DO-NOT-STORE\",\"url\":\"https://private.example/DO-NOT-STORE\"}"
	require.NotEmpty(t, harness.call(t, "bad-token", body).Errors)
	require.Empty(t, page("").Events)
	require.Empty(t, harness.call(t, receiverAlertToken, body).Errors)
	if enableDedup {
		require.Empty(t, harness.call(t, receiverAlertToken, strings.Replace(body, `"source_service":"go-ramjet"`, `"source_service":"go-ramjet","task_id":"another-occurrence"`, 1)).Errors)
	}
	require.Empty(t, harness.call(t, receiverAlertToken, "opaque private DO-NOT-STORE").Errors)
	p := page("?limit=1")
	require.Len(t, p.Events, 1)
	require.Equal(t, "renderer_invalid_http_status", p.Events[0].Family)
	require.Equal(t, 419, p.Events[0].Status)
	require.True(t, p.HasMore)
	require.True(t, p.BestEffort)
	require.NotContains(t, read(reader, "", 200), "DO-NOT-STORE")
	next := page("?cursor=" + url.QueryEscape(p.Cursor))
	if enableDedup {
		require.Len(t, next.Events, 2)
		require.Equal(t, "structured", next.Events[0].Kind)
		require.Equal(t, "opaque", next.Events[1].Kind)
	} else {
		require.Len(t, next.Events, 1)
		require.Equal(t, "opaque", next.Events[0].Kind)
	}
	// Actual cloud ingress: exact stable incident retry records once but does not
	// alter existing provider fanout (dedup #125 is independent).
	post := func(typ, token, incident string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+cloudMonitoringAlertPath, strings.NewReader(fmt.Sprintf(`{"version":"1.2","incident":{"incident_id":%q,"state":"open","severity":"Critical","summary":"DO-NOT-STORE"}}`, incident)))
		require.NoError(t, err)
		req.SetBasicAuth(typ, token)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.Equal(t, 204, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
	}
	post(receiverAlertType, receiverAlertToken, "stable-1")
	post(receiverAlertType, receiverAlertToken, "stable-1")
	post(receiverAlertType, receiverAlertToken, "stable-2")
	post("other_alert", "other-token", "unrelated-incident")
	after := page("")
	if enableDedup {
		require.Len(t, after.Events, 5)
		require.Equal(t, "cloud_monitoring", after.Events[3].Kind)
	} else {
		require.Len(t, after.Events, 4)
		require.Equal(t, "cloud_monitoring", after.Events[2].Kind)
	}
	deliveries, _ := bot.snapshot()
	if enableDedup {
		require.Len(t, deliveries, 9, "semantic suppression must not remove accepted journal occurrences")
	} else {
		require.Len(t, deliveries, 11, "journal must not suppress original provider deliveries")
	}
	var stored string
	require.NoError(t, pool.QueryRow(ctx, "SELECT json_agg(e)::text FROM telegram_alert_journal_event e").Scan(&stored))
	require.NotContains(t, stored, "DO-NOT-STORE")
	require.NotContains(t, stored, "private.example")
	require.NotContains(t, stored, "stable-1")
	// Force actual PostgreSQL insert failure, preserve successful provider send.
	_, err = pool.Exec(ctx, "ALTER TABLE telegram_alert_journal_event RENAME TO telegram_alert_journal_event_fault")
	require.NoError(t, err)
	require.Empty(t, harness.call(t, receiverAlertToken, "lost but delivered").Errors)
	_, err = pool.Exec(ctx, "ALTER TABLE telegram_alert_journal_event_fault RENAME TO telegram_alert_journal_event")
	require.NoError(t, err)
	require.Empty(t, harness.call(t, receiverAlertToken, "recovered").Errors)
	recovered := page("?cursor=" + url.QueryEscape(after.Cursor))
	require.True(t, recovered.Gap)
	require.Len(t, recovered.Events, 1)
	require.Greater(t, recovered.GapCount, after.GapCount)
	deliveries, _ = bot.snapshot()
	if enableDedup {
		require.Len(t, deliveries, 13)
	} else {
		require.Len(t, deliveries, 15)
	}
	// A healthy provider must not lose recipients solely because the
	// optional PostgreSQL journal waits on its stream row lock.
	blocked, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = blocked.Rollback(context.Background()) }()
	_, err = blocked.Exec(ctx, "SELECT scope FROM telegram_alert_journal_stream FOR UPDATE")
	require.NoError(t, err)
	shortCtx, shortCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	_, err = resolver.mutationResolver.telegramMutation.TelegramMonitorAlert(shortCtx, receiverAlertType, receiverAlertToken, "opaque lock-contended occurrence")
	shortCancel()
	require.NoError(t, err, "optional journal contention must preserve ordinary delivery time")
	require.NoError(t, blocked.Rollback(ctx))
	afterLock, _ := bot.snapshot()
	require.Len(t, afterLock, len(deliveries)+2)
	lockedPage := page("?cursor=" + url.QueryEscape(recovered.Cursor))
	require.True(t, lockedPage.Gap)
	require.Empty(t, lockedPage.Events)
	require.Empty(t, harness.call(t, receiverAlertToken, "opaque recovery after lock").Errors)
	lockRecovered := page("?cursor=" + url.QueryEscape(recovered.Cursor))
	require.True(t, lockRecovered.Gap)
	require.Greater(t, lockRecovered.GapCount, recovered.GapCount)
	require.Len(t, lockRecovered.Events, 1)
	revoked.Store(true)
	read(reader, "", 401)
	revoked.Store(false)
	read(reader, "", 200)
	require.NoError(t, selected.RemoveUAR(ctx, 101, receiverAlertType))
	read(reader, "", 403)
	if selectedPostgres {
		// Unchanged Mongo subscription must not reauthorize after selected PG removal.
		count, e := db.Collection("user_alert_relations").CountDocuments(ctx, bson.M{"alert_id": alertID, "user_id": firstID})
		require.NoError(t, e)
		require.EqualValues(t, 1, count)
		alert, e := selected.ValidateTokenForAlertType(ctx, receiverAlertToken, receiverAlertType)
		require.NoError(t, e)
		require.NoError(t, selected.RefreshAlertTokenAndKey(ctx, alert))
		require.NotEmpty(t, harness.call(t, receiverAlertToken, "old credential").Errors)
		require.Empty(t, harness.call(t, alert.PushToken, "new credential").Errors)
	}
}
