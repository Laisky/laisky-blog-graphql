package dao

import (
	"context"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	md "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	tb "gopkg.in/telebot.v3"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dto"
	"github.com/Laisky/laisky-blog-graphql/library/db/mongo"
)

func TestNativeMonitorPostgresAuthority(t *testing.T) {
	if os.Getenv("GQ_MONITOR_TEST_FIXTURE") != "owned-synthetic" {
		t.Skip("owned native fixture required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	addr := os.Getenv("GQ_MONITOR_TEST_MONGO")
	host, _, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", host)
	db, err := mongo.NewDB(ctx, mongo.DialInfo{Addr: addr, DBName: "fixture", AuthDB: "admin", User: "fixture_root", Pwd: "fixture-root-password"})
	require.NoError(t, err)
	defer db.Close(ctx)
	legacy := NewMonitor(db)
	require.NoError(t, legacy.EnsureIndexes(ctx))
	source := db.GetCol(alertTypeColName).Database()
	admin, err := pgxpool.New(ctx, receiptFixtureDSN(t, "GQ_MONITOR_TEST_ADMIN_DSN", "fixture"))
	require.NoError(t, err)
	defer admin.Close()
	schema, err := OpenPostgresMonitor(ctx, receiptFixtureDSN(t, "GQ_MONITOR_TEST_SCHEMA_DSN", "fixture_schema"))
	require.NoError(t, err)
	defer schema.Close()
	require.NoError(t, schema.PrepareSchema(ctx))
	_, err = admin.Exec(ctx, `GRANT USAGE ON SCHEMA monitor TO fixture_import,fixture_runtime;
 GRANT SELECT,INSERT ON monitor.alert_types,monitor.users,monitor.user_alert_relations,monitor.migration_seal TO fixture_import;
 GRANT USAGE ON ALL SEQUENCES IN SCHEMA monitor TO fixture_import,fixture_runtime;
 GRANT SELECT,INSERT ON monitor.alert_types,monitor.users,monitor.user_alert_relations TO fixture_runtime;
 GRANT UPDATE(push_token,join_key, modified_at, payload_bson) ON monitor.alert_types TO fixture_runtime;
 GRANT DELETE ON monitor.user_alert_relations TO fixture_runtime;
 GRANT SELECT(singleton,schema_version,source_db) ON monitor.migration_seal TO fixture_runtime;`)
	require.NoError(t, err)

	importer, err := OpenPostgresMonitor(ctx, receiptFixtureDSN(t, "GQ_MONITOR_TEST_IMPORT_DSN", "fixture_import"))
	require.NoError(t, err)
	defer importer.Close()
	runtime, err := OpenPostgresMonitor(ctx, receiptFixtureDSN(t, "GQ_MONITOR_TEST_RUNTIME_DSN", "fixture_runtime"))
	require.NoError(t, err)
	defer runtime.Close()
	require.Error(t, runtime.CheckSeal(ctx, "fixture"))
	require.Error(t, importer.PrepareSchema(ctx))
	require.Error(t, runtime.PrepareSchema(ctx))
	for _, sql := range []string{"CREATE TABLE monitor.forbidden(n int)", "DELETE FROM monitor.users", "UPDATE monitor.users SET uid=5", "UPDATE monitor.alert_types SET name='forbidden'", "SELECT source_sha256 FROM monitor.migration_seal", "UPDATE monitor.migration_seal SET source_db='forbidden'", "SET ROLE fixture_owner"} {
		_, err = runtime.pool.Exec(ctx, sql)
		require.Error(t, err)
	}

	ts := time.UnixMilli(123456789)
	id := func(hex string) primitive.ObjectID {
		v, e := primitive.ObjectIDFromHex(hex)
		require.NoError(t, e)
		return v
	}
	high, low := id("0000000000000000000000f0"), id("000000000000000000000001")
	a1, a2 := id("0000000000000000000000f1"), id("000000000000000000000002")
	token1, token2 := "fixture-token-000001", "fixture-token-000002"
	key := "abcdef"
	alerts := []interface{}{
		bson.D{{Key: "_id", Value: a1}, {Key: "name", Value: "first"}, {Key: "push_token", Value: token1}, {Key: "join_key", Value: key}, {Key: "created_at", Value: ts}, {Key: "modified_at", Value: ts}, {Key: "opaque", Value: primitive.Binary{Subtype: 0x80, Data: []byte{1, 2, 3}}}},
		bson.D{{Key: "_id", Value: a2}, {Key: "name", Value: "second"}, {Key: "push_token", Value: token2}, {Key: "join_key", Value: key}, {Key: "created_at", Value: ts}, {Key: "modified_at", Value: ts}},
	}
	_, err = source.Collection(alertTypeColName).InsertMany(ctx, alerts)
	require.NoError(t, err)
	_, err = source.Collection(usersColName).InsertMany(ctx, []interface{}{
		bson.M{"_id": high, "uid": int32(42), "name": "first-user", "created_at": ts, "modified_at": ts},
		bson.M{"_id": low, "uid": int64(42), "name": "duplicate-user", "created_at": ts, "modified_at": ts},
	})
	require.NoError(t, err)
	rels := source.Collection(userAlertRelationColName)
	for _, user := range []primitive.ObjectID{high, primitive.NewObjectID(), high} {
		_, err = rels.InsertOne(ctx, bson.M{"_id": primitive.NewObjectID(), "user_id": user, "alert_id": a1, "created_at": ts, "modified_at": ts})
		require.NoError(t, err)
	}
	_, err = rels.InsertOne(ctx, bson.M{"_id": primitive.NewObjectID(), "user_id": high, "alert_id": primitive.NewObjectID(), "created_at": ts, "modified_at": ts})
	require.NoError(t, err)
	deadline := time.Now().Add(2 * time.Minute)
	// Exact live-style indexes are accepted; unknown secondary index not ignored.
	_, err = rels.Indexes().CreateOne(ctx, optionsIndexFixture("user_id"))
	require.NoError(t, err)
	_, err = importer.Reconcile(ctx, source, deadline, true)
	require.ErrorContains(t, err, "index profile")
	_, err = rels.Indexes().DropOne(ctx, "user_id_1")
	require.NoError(t, err)
	// Malformed final record aborts all three target copies and seal.
	badID := primitive.NewObjectID()
	_, err = rels.InsertOne(ctx, bson.M{"_id": badID, "user_id": high, "alert_id": "malformed", "created_at": ts, "modified_at": ts})
	require.NoError(t, err)
	_, err = importer.Reconcile(ctx, source, deadline, true)
	require.Error(t, err)
	var unsealed int
	require.NoError(t, admin.QueryRow(ctx, "SELECT (SELECT count(*) FROM monitor.alert_types)+(SELECT count(*) FROM monitor.users)+(SELECT count(*) FROM monitor.user_alert_relations)+(SELECT count(*) FROM monitor.migration_seal)").Scan(&unsealed))
	require.Zero(t, unsealed)
	_, err = rels.DeleteOne(ctx, bson.M{"_id": badID})
	require.NoError(t, err)
	snap, err := importer.Reconcile(ctx, source, deadline, true)
	require.NoError(t, err)
	require.EqualValues(t, 8, snap.Count)
	same, err := importer.Reconcile(ctx, source, deadline, true)
	require.NoError(t, err)
	require.Equal(t, snap, same)
	// Typed projection mismatch refuses reconciliation; original bytes remain.
	_, err = admin.Exec(ctx, "UPDATE monitor.users SET name='tampered' WHERE object_id=$1", high[:])
	require.NoError(t, err)
	_, err = importer.Reconcile(ctx, source, deadline, false)
	require.ErrorContains(t, err, "projection mismatch")
	_, err = admin.Exec(ctx, "UPDATE monitor.users SET name='first-user' WHERE object_id=$1", high[:])
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "CREATE UNIQUE INDEX forbidden_unique_uid ON monitor.users(uid) WHERE uid<>42")
	require.NoError(t, err)
	require.ErrorContains(t, runtime.CheckSeal(ctx, "fixture"), "index layout")
	_, err = admin.Exec(ctx, "DROP INDEX monitor.forbidden_unique_uid")
	require.NoError(t, err)
	require.Error(t, runtime.CheckSeal(ctx, "different"))
	require.NoError(t, runtime.CheckSeal(ctx, "fixture"))
	pg, err := NewPostgresMonitor(runtime)
	require.NoError(t, err)
	// Compare real domain API results on both backends.
	cfg := &dto.QueryCfg{Page: 0, Size: 10}
	lu, err := legacy.LoadUsers(ctx, cfg)
	require.NoError(t, err)
	pu, err := pg.LoadUsers(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, lu, pu)
	require.Equal(t, high, pu[0].ID)
	la, err := legacy.LoadAlertTypes(ctx, cfg)
	require.NoError(t, err)
	pa, err := pg.LoadAlertTypes(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, la, pa)
	require.Equal(t, a1, pa[0].ID)
	lc, lcomplete, err := legacy.LoadAlertCredentials(ctx, 1)
	require.NoError(t, err)
	pc, pcomplete, err := pg.LoadAlertCredentials(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, lc, pc)
	require.Equal(t, lcomplete, pcomplete)
	require.False(t, pcomplete)
	require.Equal(t, "second", pc[0].Name)
	lsubs, err := legacy.LoadUsersByAlertType(ctx, la[0])
	require.NoError(t, err)
	psubs, err := pg.LoadUsersByAlertType(ctx, pa[0])
	require.NoError(t, err)
	require.Equal(t, lsubs, psubs)
	require.Len(t, psubs, 2)
	latypes, err := legacy.LoadAlertTypesByUser(ctx, lu[0])
	require.NoError(t, err)
	patypes, err := pg.LoadAlertTypesByUser(ctx, pu[0])
	require.NoError(t, err)
	require.Equal(t, latypes, patypes)
	require.Len(t, patypes, 2)
	u, err := pg.CreateOrGetUser(ctx, &tb.User{ID: 42, Username: "not-renamed"})
	require.NoError(t, err)
	require.Equal(t, lu[0], u)
	_, err = pg.CreateAlertType(ctx, "first")
	require.ErrorContains(t, err, "already exists")
	_, err = pg.ValidateTokenForAlertType(ctx, token1, "first")
	require.NoError(t, err)
	_, err = pg.IsUserSubAlert(ctx, 42, "first")
	require.NoError(t, err)
	require.NoError(t, pg.RefreshAlertTokenAndKey(ctx, pa[0]))
	_, err = pg.ValidateTokenForAlertType(ctx, token1, "first")
	require.ErrorIs(t, err, ErrAlertUnauthorized)
	_, err = pg.ValidateTokenForAlertType(ctx, pa[0].PushToken, "first")
	require.NoError(t, err)
	var raw []byte
	require.NoError(t, admin.QueryRow(ctx, "SELECT payload_bson FROM monitor.alert_types WHERE object_id=$1", a1[:]).Scan(&raw))
	sub, opaque := bson.Raw(raw).Lookup("opaque").Binary()
	require.Equal(t, byte(0x80), sub)
	require.Equal(t, []byte{1, 2, 3}, opaque)
	require.NoError(t, pg.RemoveUAR(ctx, 42, "first"))
	_, err = pg.IsUserSubAlert(ctx, 42, "first")
	require.Error(t, err)
	psubs, err = pg.LoadUsersByAlertType(ctx, pa[0])
	require.NoError(t, err)
	require.Empty(t, psubs)
	// Concurrent create and subscription operations retain a single new row.
	var wg sync.WaitGroup
	errs := make(chan error, 24)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			user, e := pg.CreateOrGetUser(ctx, &tb.User{ID: 100, Username: "concurrent"})
			if e != nil {
				errs <- e
				return
			}
			_, e = pg.CreateOrGetUserAlertRelations(ctx, user, pa[1])
			errs <- e
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}
	var count int
	require.NoError(t, admin.QueryRow(ctx, "SELECT count(*) FROM monitor.users WHERE uid=100").Scan(&count))
	require.Equal(t, 1, count)
	psubs, err = pg.LoadUsersByAlertType(ctx, pa[1])
	require.NoError(t, err)
	require.Len(t, psubs, 1)
	// Selected backend faults stay storage errors, never unauthorized or Mongo fallback.
	_, err = admin.Exec(ctx, "ALTER TABLE monitor.alert_types RENAME TO unavailable")
	require.NoError(t, err)
	_, err = pg.ValidateTokenForAlertType(ctx, token1, "first")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrAlertUnauthorized)
	_, err = admin.Exec(ctx, "ALTER TABLE monitor.unavailable RENAME TO alert_types")
	require.NoError(t, err)
	legacyAlert, err := legacy.ValidateTokenForAlertType(ctx, token1, "first")
	require.NoError(t, err)
	require.Equal(t, a1, legacyAlert.ID)

	// The always-on Mongo path retains native equality and upsert behavior
	// after the explicit typed BSON predicate refactor.
	legacyUser, err := legacy.CreateOrGetUser(ctx, &tb.User{ID: 7001, Username: "literal-user"})
	require.NoError(t, err)
	repeatedUser, err := legacy.CreateOrGetUser(ctx, &tb.User{ID: 7001, Username: "not-renamed"})
	require.NoError(t, err)
	require.Equal(t, legacyUser, repeatedUser)
	legacyNamed, err := legacy.CreateAlertType(ctx, "literal-name")
	require.NoError(t, err)
	_, err = legacy.CreateAlertType(ctx, "literal-name")
	require.ErrorContains(t, err, "already exists")
	selected, err := legacy.LoadAlertTypes(ctx, &dto.QueryCfg{Name: "literal-name", Size: 10})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, legacyNamed.ID, selected[0].ID)
	relation, err := legacy.CreateOrGetUserAlertRelations(ctx, legacyUser, legacyNamed)
	require.NoError(t, err)
	sameRelation, err := legacy.CreateOrGetUserAlertRelations(ctx, legacyUser, legacyNamed)
	require.NoError(t, err)
	require.Equal(t, relation, sameRelation)
	require.NoError(t, legacy.RemoveUAR(ctx, 7001, "literal-name"))
	_, err = legacy.IsUserSubAlert(ctx, 7001, "literal-name")
	require.Error(t, err)
	// The selected synthetic PostgreSQL source remains unrelated to this
	// Mongo-side compatibility exercise.
	var pgLegacyCount int
	require.NoError(t, admin.QueryRow(ctx, "SELECT count(*) FROM monitor.users WHERE uid=7001").Scan(&pgLegacyCount))
	require.Zero(t, pgLegacyCount)
}
func optionsIndexFixture(field string) md.IndexModel {
	return md.IndexModel{Keys: bson.D{{Key: field, Value: 1}}, Options: options.Index()}
}
