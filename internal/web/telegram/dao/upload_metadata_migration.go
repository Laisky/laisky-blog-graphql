package dao

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/jackc/pgx/v5"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// UploadMetadataSnapshot is privacy-minimized exact ordered BSON evidence.
type UploadMetadataSnapshot struct {
	Count  int64
	SHA256 [sha256.Size]byte
}

type uploadReceiptHasher struct {
	hash.Hash
	count int64
}

func newUploadReceiptHasher() *uploadReceiptHasher { return &uploadReceiptHasher{Hash: sha256.New()} }
func (h *uploadReceiptHasher) append(raw []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(raw)))
	_, _ = h.Write(length[:])
	_, _ = h.Write(raw)
	h.count++
}
func (h *uploadReceiptHasher) snapshot() UploadMetadataSnapshot {
	var digest [sha256.Size]byte
	copy(digest[:], h.Sum(nil))
	return UploadMetadataSnapshot{Count: h.count, SHA256: digest}
}

// qualifyUploadMetadataSource refuses unknown indexes/options rather than
// claiming a source policy (TTL, unique, validator, capped) was migrated.
func qualifyUploadMetadataSource(ctx context.Context, col *mongo.Collection) error {
	if col == nil || col.Name() != colUploadFiles {
		return errors.New("explicit upload_files source required")
	}
	specs, e := col.Database().ListCollectionSpecifications(ctx, bson.D{{Key: fieldName, Value: col.Name()}})
	if e != nil || len(specs) != 1 || len(specs[0].Options) != 5 {
		return errors.New("upload metadata source collection missing or non-default options")
	}
	cur, e := col.Indexes().List(ctx)
	if e != nil {
		return errors.New("cannot inspect upload metadata source indexes")
	}
	defer func() { _ = closeCursor(ctx, cur) }()
	if !cur.Next(ctx) {
		return errors.New("upload metadata ID index missing")
	}
	idx := cur.Current
	name, _ := idx.Lookup(fieldName).StringValueOK()
	key, ok := idx.Lookup("key").DocumentOK()
	if !ok || name != "_id_" {
		return errors.New("unsupported upload metadata source indexes")
	}
	fields, e := key.Elements()
	if e != nil || len(fields) != 1 || fields[0].Key() != fieldDocumentID {
		return errors.New("invalid upload metadata ID index")
	}
	direction, ok := exactUploadInteger(fields[0].Value())
	if !ok || direction != 1 {
		return errors.New("invalid upload metadata ID index direction")
	}
	elements, e := idx.Elements()
	if e != nil {
		return errors.New("invalid upload metadata source index metadata")
	}
	for _, el := range elements {
		switch el.Key() {
		case "v", "key", fieldName, "ns":
		default:
			return errors.New("unsupported upload metadata index options")
		}
	}
	if cur.Next(ctx) || cur.Err() != nil {
		return errors.New("unsupported upload metadata source indexes")
	}
	return nil
}

func readUploadMetadataSource(ctx context.Context, col *mongo.Collection, tx pgx.Tx) (UploadMetadataSnapshot, error) {
	var zero UploadMetadataSnapshot
	cur, e := col.Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: fieldDocumentID, Value: 1}}).SetBatchSize(128))
	if e != nil {
		return zero, errors.New("cannot read upload metadata source")
	}
	defer func() { _ = closeCursor(ctx, cur) }()
	h := newUploadReceiptHasher()
	for cur.Next(ctx) {
		row, e := decodeUploadReceipt(cur.Current)
		if e != nil {
			return zero, e
		}
		if tx != nil {
			if _, e = tx.Exec(ctx, insertUploadReceiptSQL, row.ID[:], row.CreatedAt, row.FileID, row.Size, row.UID, row.Raw); e != nil {
				return zero, errors.New("copy upload metadata failed")
			}
		}
		h.append(row.Raw)
	}
	if cur.Err() != nil {
		return zero, errors.New("upload metadata source scan interrupted")
	}
	return h.snapshot(), nil
}

type uploadMetadataReader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func readUploadMetadataTarget(ctx context.Context, reader uploadMetadataReader) (UploadMetadataSnapshot, error) {
	var zero UploadMetadataSnapshot
	rows, e := reader.Query(ctx, "SELECT object_id,created_at,file_id,file_size,telegram_uid,payload_bson FROM uploads.files ORDER BY object_id")
	if e != nil {
		return zero, errors.New("cannot read PostgreSQL upload metadata")
	}
	defer rows.Close()
	h := newUploadReceiptHasher()
	for rows.Next() {
		var id, raw []byte
		var at time.Time
		var fileID string
		var size, uid int64
		if e = rows.Scan(&id, &at, &fileID, &size, &uid, &raw); e != nil {
			return zero, errors.New("cannot read PostgreSQL receipt projection")
		}
		row, e := decodeUploadReceipt(raw)
		if e != nil || !bytes.Equal(id, row.ID[:]) || !at.Equal(row.CreatedAt) || fileID != row.FileID || size != row.Size || uid != row.UID {
			return zero, errors.New("PostgreSQL upload metadata projection mismatch")
		}
		h.append(raw)
	}
	if rows.Err() != nil {
		return zero, errors.New("PostgreSQL upload metadata scan interrupted")
	}
	return h.snapshot(), nil
}

// VerifyUploadMetadata is read-only. It refuses count/hash mismatch or source
// instability; exact source freeze must be established separately.
func VerifyUploadMetadata(ctx context.Context, col *mongo.Collection, store *PostgresUploadMetadata) (source, target UploadMetadataSnapshot, err error) {
	if err = qualifyUploadMetadataSource(ctx, col); err != nil {
		return
	}
	if source, err = readUploadMetadataSource(ctx, col, nil); err != nil {
		return
	}
	if target, err = readUploadMetadataTarget(ctx, store.pool); err != nil {
		return
	}
	again, err := readUploadMetadataSource(ctx, col, nil)
	if err != nil {
		return source, target, err
	}
	if again != source || target != source {
		return source, target, errors.New("upload metadata snapshot parity mismatch")
	}
	err = qualifyUploadMetadataSource(ctx, col)
	return
}

// ImportUploadMetadata copies the small frozen source atomically, or verifies
// an existing sealed snapshot without mutation. Never overwrites, truncates or
// deletes records. Runtime writer activation is a separate operation.
func ImportUploadMetadata(ctx context.Context, col *mongo.Collection, store *PostgresUploadMetadata, freezeUntil time.Time) (UploadMetadataSnapshot, error) {
	var zero UploadMetadataSnapshot
	now := time.Now()
	if !freezeUntil.After(now) || freezeUntil.Sub(now) > 2*time.Hour {
		return zero, errors.New("bounded upload metadata writer freeze required")
	}
	ctx, cancel := context.WithDeadline(ctx, freezeUntil)
	defer cancel()
	if e := qualifyUploadMetadataSource(ctx, col); e != nil {
		return zero, e
	}
	tx, e := store.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if e != nil {
		return zero, errors.New("start upload metadata import failed")
	}
	defer func() {
		rollbackCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		_ = tx.Rollback(rollbackCtx)
	}()
	var locked bool
	if e = tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(72618302027003)").Scan(&locked); e != nil || !locked {
		return zero, errors.New("upload metadata import already running")
	}
	var sealed bool
	if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM uploads.files_migration_seal)").Scan(&sealed); e != nil {
		return zero, errors.New("cannot inspect upload metadata seal")
	}
	var source UploadMetadataSnapshot
	if sealed {
		source, e = readUploadMetadataSource(ctx, col, nil)
	} else {
		var empty bool
		if e = tx.QueryRow(ctx, "SELECT NOT EXISTS(SELECT 1 FROM uploads.files)").Scan(&empty); e != nil || !empty {
			return zero, errors.New("unsealed upload metadata target must be empty")
		}
		source, e = readUploadMetadataSource(ctx, col, tx)
	}
	if e != nil {
		return zero, e
	}
	target, e := readUploadMetadataTarget(ctx, tx)
	if e != nil {
		return zero, e
	}
	again, e := readUploadMetadataSource(ctx, col, nil)
	if e != nil || again != source || target != source {
		return zero, errors.New("upload metadata snapshot parity mismatch")
	}
	if e = qualifyUploadMetadataSource(ctx, col); e != nil {
		return zero, e
	}
	if ctx.Err() != nil {
		return zero, errors.New("upload metadata freeze expired")
	}
	name := col.Database().Name()
	if sealed {
		var db string
		var version int
		var count int64
		var digest []byte
		e = tx.QueryRow(ctx, "SELECT source_db,schema_version,source_count,source_sha256 FROM uploads.files_migration_seal WHERE singleton").Scan(&db, &version, &count, &digest)
		if e != nil || db != name || version != 1 || count != source.Count || !bytes.Equal(digest, source.SHA256[:]) {
			return zero, errors.New("upload metadata migration seal mismatch")
		}
	} else if _, e = tx.Exec(ctx, "INSERT INTO uploads.files_migration_seal(singleton,schema_version,source_db,source_count,source_sha256) VALUES(true,1,$1,$2,$3)", name, source.Count, source.SHA256[:]); e != nil {
		return zero, errors.New("cannot create upload metadata migration seal")
	}
	if e = tx.Commit(ctx); e != nil {
		return zero, errors.New("commit upload metadata import failed")
	}
	return source, nil
}
