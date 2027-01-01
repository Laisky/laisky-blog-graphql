package dao

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gconfig "github.com/Laisky/go-config/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	md "go.mongodb.org/mongo-driver/mongo"

	"github.com/Laisky/laisky-blog-graphql/library/db/mongo"
)

func receiptFixtureDSN(t *testing.T, key, user string) string {
	t.Helper()
	dsn := os.Getenv(key)
	cfg, e := pgxpool.ParseConfig(dsn)
	require.NoError(t, e)
	require.Equal(t, "127.0.0.1", cfg.ConnConfig.Host)
	require.Equal(t, "fixture", cfg.ConnConfig.Database)
	require.Equal(t, user, cfg.ConnConfig.User)
	return dsn
}

type blockingReceiptWriter struct {
	store            UploadMetadataWriter
	started, release chan struct{}
}

func (w *blockingReceiptWriter) Append(ctx context.Context, m UploadFileMetadata) error {
	close(w.started)
	select {
	case <-w.release:
		return w.store.Append(ctx, m)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestNativeUploadMetadataAuthority exercises actual Mongo and PostgreSQL
// receipt paths with synthetic billing/Arweave/cache transports only.
func TestNativeUploadMetadataAuthority(t *testing.T) {
	if os.Getenv("GQ_UPLOAD_METADATA_TEST_FIXTURE") != "owned-synthetic" {
		t.Skip("owned native fixture required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	addr := os.Getenv("GQ_UPLOAD_METADATA_TEST_MONGO")
	host, _, e := net.SplitHostPort(addr)
	require.NoError(t, e)
	require.Equal(t, "127.0.0.1", host)
	db, e := mongo.NewDB(ctx, mongo.DialInfo{Addr: addr, DBName: "fixture", AuthDB: "admin", User: "fixture_root", Pwd: "fixture-root-password"})
	require.NoError(t, e)
	defer db.Close(ctx)
	col := db.GetCol(colUploadFiles)
	_, e = db.GetCol(colUploadUsers).InsertOne(ctx, bson.M{fieldTelegramUid: int64(12345), "oneapi_key": "fixture-key"})
	require.NoError(t, e)
	admin, e := pgxpool.New(ctx, receiptFixtureDSN(t, "GQ_UPLOAD_METADATA_TEST_ADMIN_PG_DSN", "fixture"))
	require.NoError(t, e)
	defer admin.Close()
	importer, e := OpenPostgresUploadMetadata(ctx, receiptFixtureDSN(t, "GQ_UPLOAD_METADATA_TEST_IMPORT_PG_DSN", "fixture_import"))
	require.NoError(t, e)
	defer importer.Close()
	runtime, e := OpenPostgresUploadMetadata(ctx, receiptFixtureDSN(t, "GQ_UPLOAD_METADATA_TEST_RUNTIME_PG_DSN", "fixture_runtime"))
	require.NoError(t, e)
	defer runtime.Close()
	require.Error(t, runtime.CheckSeal(ctx, "fixture"))
	require.Error(t, runtime.Append(ctx, UploadFileMetadata{FileID: "unsealed"}))
	require.Error(t, importer.PrepareSchema(ctx))
	require.Error(t, runtime.PrepareSchema(ctx))

	oldBucket, oldPrefix := gconfig.S.Get("settings.arweave.s3.bucket"), gconfig.S.Get("settings.arweave.s3.prefix")
	gconfig.S.Set("settings.arweave.s3.bucket", "arweave-cache")
	gconfig.S.Set("settings.arweave.s3.prefix", "files/")
	t.Cleanup(func() {
		gconfig.S.Set("settings.arweave.s3.bucket", oldBucket)
		gconfig.S.Set("settings.arweave.s3.prefix", oldPrefix)
	})
	done := make(chan struct{}, 10)
	client, e := minio.New("cache.example.test", &minio.Options{Creds: credentials.NewStaticV4("fixture-access", "fixture-secret", ""), Region: "us-east-1", Transport: uploadRoundTripper(func(r *http.Request) (*http.Response, error) {
		_, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			return nil, err
		}
		done <- struct{}{}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})})
	require.NoError(t, e)
	var charged atomic.Int64
	previous := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: uploadRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/token/consume" || r.Header.Get("Authorization") != "Bearer fixture-key" {
			return nil, context.Canceled
		}
		charged.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
	})}
	t.Cleanup(func() { http.DefaultClient = previous })
	loggerCtx, observed := uploadLogger(t)
	ar := &fakeArweaveUploader{fileID: "synthetic-same-file"}
	legacy := &Upload{db: db, ar: ar, minio: client}
	// Two independently paid calls for the same transaction id must keep two receipts.
	for range 2 {
		caller, stop := context.WithCancel(loggerCtx)
		fileID, e := legacy.UploadFileWithTelegramUID(caller, 12345, []byte("synthetic"), "text/plain")
		stop()
		require.NoError(t, e)
		require.Equal(t, ar.fileID, fileID)
	}
	failures, e := legacy.DrainUploadMetadata(ctx)
	require.NoError(t, e)
	require.Zero(t, failures)
	for range 2 {
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("cache worker did not finish")
		}
	}
	count, e := col.CountDocuments(ctx, bson.D{})
	require.NoError(t, e)
	require.EqualValues(t, 2, count)
	require.EqualValues(t, 2, charged.Load())
	_, e = legacy.UploadFileWithTelegramUID(loggerCtx, 12345, []byte("unpaid"), "text/plain")
	require.ErrorIs(t, e, ErrUploadMetadataAdmissionClosed)
	require.EqualValues(t, 2, charged.Load())
	// Direct API paid uploads do not record Telegram metadata and remain unaffected.
	fileID, e := legacy.UploadFileWithApikey(loggerCtx, "fixture-key", []byte("direct"), "text/plain")
	require.NoError(t, e)
	require.Equal(t, ar.fileID, fileID)
	require.EqualValues(t, 3, charged.Load())
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("direct cache worker did not finish")
	}
	count, e = col.CountDocuments(ctx, bson.D{})
	require.NoError(t, e)
	require.EqualValues(t, 2, count)
	// Preserve exact unknown BSON field types and 64-bit historical size/UID.
	historicalID := primitive.NewObjectID()
	_, e = col.InsertOne(ctx, bson.D{{Key: "_id", Value: historicalID}, {Key: fieldCreatedAt, Value: primitive.DateTime(1712345678123)}, {Key: "file_id", Value: ar.fileID}, {Key: "file_size", Value: int64(1) << 40}, {Key: fieldTelegramUid, Value: int64(1) << 45}, {Key: "legacy", Value: primitive.Binary{Subtype: 0, Data: []byte{0, 1, 2}}}})
	require.NoError(t, e)
	_, e = col.Indexes().CreateOne(ctx, md.IndexModel{Keys: bson.D{{Key: "file_id", Value: 1}}})
	require.NoError(t, e)
	_, e = ImportUploadMetadata(ctx, col, importer, time.Now().Add(time.Minute))
	require.ErrorContains(t, e, "indexes")
	_, e = col.Indexes().DropOne(ctx, "file_id_1")
	require.NoError(t, e)
	_, _, e = VerifyUploadMetadata(ctx, col, importer)
	require.ErrorContains(t, e, "parity mismatch")
	_, e = ImportUploadMetadata(ctx, col, importer, time.Time{})
	require.ErrorContains(t, e, "freeze")
	// A malformed later document rolls back an otherwise valid earlier copy.
	badID := primitive.NewObjectID()
	_, e = col.InsertOne(ctx, bson.D{{Key: "_id", Value: badID}, {Key: fieldCreatedAt, Value: time.Now()}, {Key: "file_id", Value: "synthetic-bad"}, {Key: "file_size", Value: "not-an-integer"}, {Key: fieldTelegramUid, Value: int64(12345)}})
	require.NoError(t, e)
	_, e = ImportUploadMetadata(ctx, col, importer, time.Now().Add(time.Minute))
	require.ErrorContains(t, e, "size")
	require.NoError(t, admin.QueryRow(ctx, "SELECT count(*) FROM uploads.files").Scan(&count))
	require.Zero(t, count)
	_, e = col.DeleteOne(ctx, bson.M{"_id": badID})
	require.NoError(t, e)
	snap, e := ImportUploadMetadata(ctx, col, importer, time.Now().Add(time.Minute))
	require.NoError(t, e)
	require.EqualValues(t, 3, snap.Count)
	replay, e := ImportUploadMetadata(ctx, col, importer, time.Now().Add(time.Minute))
	require.NoError(t, e)
	require.Equal(t, snap, replay)
	source, target, e := VerifyUploadMetadata(ctx, col, importer)
	require.NoError(t, e)
	require.Equal(t, snap, source)
	require.Equal(t, snap, target)
	var raw bson.Raw
	require.NoError(t, col.FindOne(ctx, bson.M{"_id": historicalID}).Decode(&raw))
	var stored []byte
	require.NoError(t, admin.QueryRow(ctx, "SELECT payload_bson FROM uploads.files WHERE object_id=$1", historicalID[:]).Scan(&stored))
	require.Equal(t, []byte(raw), stored)
	// Exact bytes alone are insufficient if a typed projection is corrupted.
	_, e = admin.Exec(ctx, "UPDATE uploads.files SET file_size=0 WHERE object_id=$1", historicalID[:])
	require.NoError(t, e)
	_, _, e = VerifyUploadMetadata(ctx, col, importer)
	require.ErrorContains(t, e, "projection mismatch")
	_, e = admin.Exec(ctx, "UPDATE uploads.files SET file_size=$1 WHERE object_id=$2", int64(1)<<40, historicalID[:])
	require.NoError(t, e)
	_, _, e = VerifyUploadMetadata(ctx, col, importer)
	require.NoError(t, e)
	require.Error(t, runtime.CheckSeal(ctx, "wrong-source"))
	require.NoError(t, runtime.CheckSeal(ctx, "fixture"))
	blocked := &blockingReceiptWriter{store: runtime, started: make(chan struct{}), release: make(chan struct{})}
	selected := &Upload{db: db, ar: ar, minio: client, metadataWriter: blocked}
	caller, stop := context.WithCancel(loggerCtx)
	fileID, e = selected.UploadFileWithTelegramUID(caller, 12345, []byte("PG receipt"), "text/plain")
	stop()
	require.NoError(t, e)
	require.Equal(t, ar.fileID, fileID)
	require.EqualValues(t, 4, charged.Load())
	select {
	case <-blocked.started:
	case <-ctx.Done():
		t.Fatal("receipt worker did not start")
	}
	drainResult := make(chan error, 1)
	go func() {
		n, err := selected.DrainUploadMetadata(ctx)
		if n != 0 && err == nil {
			err = context.Canceled
		}
		drainResult <- err
	}()
	require.Eventually(t, func() bool {
		selected.metadataGate.mu.Lock()
		defer selected.metadataGate.mu.Unlock()
		return selected.metadataGate.closed
	}, time.Second, time.Millisecond)
	select {
	case <-drainResult:
		t.Fatal("drain returned while receipt in progress")
	default:
	}
	_, e = selected.UploadFileWithTelegramUID(loggerCtx, 12345, []byte("no charge"), "text/plain")
	require.ErrorIs(t, e, ErrUploadMetadataAdmissionClosed)
	require.EqualValues(t, 4, charged.Load())
	close(blocked.release)
	select {
	case e = <-drainResult:
		require.NoError(t, e)
	case <-ctx.Done():
		t.Fatal("drain did not finish")
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("PG cache worker did not finish")
	}
	count, e = col.CountDocuments(ctx, bson.D{})
	require.NoError(t, e)
	require.EqualValues(t, 3, count)
	require.NoError(t, admin.QueryRow(ctx, "SELECT count(*) FROM uploads.files").Scan(&count))
	require.EqualValues(t, 4, count)
	_, e = ImportUploadMetadata(ctx, col, importer, time.Now().Add(time.Minute))
	require.ErrorContains(t, e, "parity")
	// A selected PG failure logs and remains a best-effort receipt failure:
	// no fallback Mongo insert, second charge or failed upload response.
	_, e = admin.Exec(ctx, "ALTER TABLE uploads.files RENAME TO files_unavailable")
	require.NoError(t, e)
	failing := &Upload{db: db, ar: ar, minio: client, metadataWriter: runtime}
	fileID, e = failing.UploadFileWithTelegramUID(loggerCtx, 12345, []byte("PG fails"), "text/plain")
	require.NoError(t, e)
	require.Equal(t, ar.fileID, fileID)
	require.EqualValues(t, 5, charged.Load())
	failures, e = failing.DrainUploadMetadata(ctx)
	require.NoError(t, e)
	require.EqualValues(t, 1, failures)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("failed receipt cache worker did not finish")
	}
	require.Len(t, observed.FilterMessage("save uploaded arweave file info").All(), 1)
	count, e = col.CountDocuments(ctx, bson.D{})
	require.NoError(t, e)
	require.EqualValues(t, 3, count)
	_, e = admin.Exec(ctx, "ALTER TABLE uploads.files_unavailable RENAME TO files")
	require.NoError(t, e)
}
