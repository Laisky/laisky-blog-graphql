package dao

import (
	"context"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

const uploadMetadataDDL = `CREATE SCHEMA IF NOT EXISTS uploads;
CREATE TABLE IF NOT EXISTS uploads.files (
 object_id bytea PRIMARY KEY CHECK (octet_length(object_id)=12),
 created_at timestamptz NOT NULL,
 file_id text NOT NULL,
 file_size bigint NOT NULL,
 telegram_uid bigint NOT NULL,
 payload_bson bytea NOT NULL CHECK (octet_length(payload_bson)>=5)
);
CREATE TABLE IF NOT EXISTS uploads.files_migration_seal (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 schema_version integer NOT NULL CHECK(schema_version=1),
 source_db text NOT NULL CHECK(length(source_db)>0),
 source_count bigint NOT NULL CHECK(source_count>=0),
 source_sha256 bytea NOT NULL CHECK(octet_length(source_sha256)=32)
);`

// PostgresUploadMetadata is the append-only receipt store. Runtime never
// creates schema, reads receipt contents or mutates existing rows.
type PostgresUploadMetadata struct {
	pool  *pgxpool.Pool
	ready atomic.Bool
}

// OpenPostgresUploadMetadata opens a bounded pool and verifies connectivity.
// The error strings intentionally do not include DSNs or source payloads.
func OpenPostgresUploadMetadata(ctx context.Context, dsn string) (*PostgresUploadMetadata, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("upload metadata PostgreSQL settings missing")
	}
	cfg, e := pgxpool.ParseConfig(dsn)
	if e != nil {
		return nil, errors.New("invalid upload metadata PostgreSQL settings")
	}
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.MaxConnLifetime = time.Hour
	pool, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		return nil, errors.New("open upload metadata PostgreSQL pool failed")
	}
	ping, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if e = pool.Ping(ping); e != nil {
		pool.Close()
		return nil, errors.New("upload metadata PostgreSQL unreachable")
	}
	return &PostgresUploadMetadata{pool: pool}, nil
}

// Close releases this store's owned pool.
func (s *PostgresUploadMetadata) Close() {
	if s != nil {
		s.pool.Close()
	}
}

// PrepareSchema is an explicit owner-only migration command, never serving startup.
func (s *PostgresUploadMetadata) PrepareSchema(ctx context.Context) error {
	if _, e := s.pool.Exec(ctx, uploadMetadataDDL); e != nil {
		return errors.New("prepare upload metadata schema failed")
	}
	return nil
}

// CheckSeal admits the selected source only after exact verified migration.
func (s *PostgresUploadMetadata) CheckSeal(ctx context.Context, sourceDB string) error {
	if sourceDB == "" {
		return errors.New("upload metadata source database missing")
	}
	var version int
	var db string
	if e := s.pool.QueryRow(ctx, "SELECT schema_version,source_db FROM uploads.files_migration_seal WHERE singleton").Scan(&version, &db); e != nil || version != 1 || db != sourceDB {
		return errors.New("upload metadata PostgreSQL migration seal missing or mismatched")
	}
	s.ready.Store(true)
	return nil
}

type uploadReceiptRow struct {
	ID        primitive.ObjectID
	CreatedAt time.Time
	FileID    string
	Size, UID int64
	Raw       []byte
}

func exactUploadInteger(v bson.RawValue) (int64, bool) {
	if n, ok := v.Int32OK(); ok {
		return int64(n), true
	}
	return v.Int64OK()
}

// decodeUploadReceipt preserves raw BSON and qualifies exactly the typed
// projections. Unexpected source shapes fail instead of dropping data.
func decodeUploadReceipt(raw bson.Raw) (uploadReceiptRow, error) {
	var row uploadReceiptRow
	if e := raw.Validate(); e != nil {
		return row, errors.New("invalid upload receipt BSON")
	}
	// Projected fields must have one unambiguous BSON value. Unknown fields
	// remain byte-preserved, including their original order.
	elements, e := raw.Elements()
	if e != nil {
		return row, errors.New("invalid upload receipt BSON elements")
	}
	seen := map[string]bool{}
	for _, element := range elements {
		switch element.Key() {
		case fieldDocumentID, fieldCreatedAt, uploadReceiptFileID, uploadReceiptSize, fieldTelegramUid:
			if seen[element.Key()] {
				return row, errors.New("duplicate upload receipt projection field")
			}
			seen[element.Key()] = true
		}
	}
	id, ok := raw.Lookup(fieldDocumentID).ObjectIDOK()
	if !ok {
		return row, errors.New("invalid upload receipt ID")
	}
	created, ok := raw.Lookup(fieldCreatedAt).DateTimeOK()
	if !ok {
		return row, errors.New("invalid upload receipt timestamp")
	}
	at := primitive.DateTime(created).Time()
	if at.Year() < 1 || at.Year() > 9999 {
		return row, errors.New("upload receipt timestamp outside qualified range")
	}
	fileID, ok := raw.Lookup(uploadReceiptFileID).StringValueOK()
	if !ok || !utf8.ValidString(fileID) || strings.ContainsRune(fileID, 0) {
		return row, errors.New("invalid upload receipt file ID")
	}
	size, ok := exactUploadInteger(raw.Lookup(uploadReceiptSize))
	if !ok {
		return row, errors.New("invalid upload receipt size")
	}
	uid, ok := exactUploadInteger(raw.Lookup(fieldTelegramUid))
	if !ok {
		return row, errors.New("invalid upload receipt UID")
	}
	return uploadReceiptRow{ID: id, CreatedAt: at, FileID: fileID, Size: size, UID: uid, Raw: append([]byte(nil), raw...)}, nil
}

const insertUploadReceiptSQL = "INSERT INTO uploads.files(object_id,created_at,file_id,file_size,telegram_uid,payload_bson) VALUES($1,$2,$3,$4,$5,$6)"

// Append creates a new receipt even if its file_id has appeared before.
// Raw BSON is retained for exact rollback/reconciliation without extra copies
// of content or user credentials. Time and integer encoding match Mongo writes.
func (s *PostgresUploadMetadata) Append(ctx context.Context, m UploadFileMetadata) error {
	if !s.ready.Load() {
		return errors.New("upload metadata PostgreSQL writer not sealed")
	}
	id := primitive.NewObjectID()
	raw, e := bson.Marshal(bson.D{{Key: fieldDocumentID, Value: id}, {Key: fieldCreatedAt, Value: m.CreatedAt}, {Key: uploadReceiptFileID, Value: m.FileID}, {Key: uploadReceiptSize, Value: m.Size}, {Key: fieldTelegramUid, Value: m.TelegramUID}})
	if e != nil {
		return errors.New("encode upload receipt failed")
	}
	row, e := decodeUploadReceipt(raw)
	if e != nil {
		return e
	}
	if _, e = s.pool.Exec(ctx, insertUploadReceiptSQL, row.ID[:], row.CreatedAt, row.FileID, row.Size, row.UID, row.Raw); e != nil {
		return errors.New("insert upload receipt PostgreSQL failed")
	}
	return nil
}
