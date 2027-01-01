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

// MonitorSnapshot is exact ordered BSON evidence; no row contents or credentials.
type MonitorSnapshot struct {
	Count  int64
	SHA256 [sha256.Size]byte
}
type monitorHasher struct {
	hash.Hash
	count int64
}

func newMonitorHasher() *monitorHasher { return &monitorHasher{Hash: sha256.New()} }
func (h *monitorHasher) append(raw []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(raw)))
	_, _ = h.Write(n[:])
	_, _ = h.Write(raw)
}
func (h *monitorHasher) snapshot() MonitorSnapshot {
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return MonitorSnapshot{h.count, sum}
}

type monitorMigrationIndex struct {
	field  string
	unique bool
}

func expectedMonitorIndexes(col string) map[string]monitorMigrationIndex {
	expected := map[string]monitorMigrationIndex{"_id_": {fieldDocumentID, false}}
	switch col {
	case alertTypeColName:
		expected["name_1"] = monitorMigrationIndex{fieldName, true}
	case userAlertRelationColName:
		expected["alert_id_1"] = monitorMigrationIndex{fieldAlertId, false}
	}
	return expected
}
func matchesMonitorIndex(idx bson.Raw, want monitorMigrationIndex) bool {
	key, ok := idx.Lookup("key").DocumentOK()
	if !ok {
		return false
	}
	elems, e := key.Elements()
	if e != nil || len(elems) != 1 || elems[0].Key() != want.field {
		return false
	}
	n, ok := exactBSONInteger(elems[0].Value())
	if !ok || n != 1 {
		return false
	}
	uniq := idx.Lookup("unique")
	if want.unique {
		v, ok := uniq.BooleanOK()
		if !ok || !v {
			return false
		}
	} else if uniq.Type != 0 {
		return false
	}
	elems, e = idx.Elements()
	if e != nil {
		return false
	}
	for _, el := range elems {
		switch el.Key() {
		case "v", "key", fieldName, "ns", "unique":
		default:
			return false
		}
	}
	return true
}
func qualifyMonitorSource(ctx context.Context, db *mongo.Database) error {
	for _, colName := range monitorTables {
		specs, e := db.ListCollectionSpecifications(ctx, bson.D{{Key: fieldName, Value: colName}})
		if e != nil || len(specs) != 1 || len(specs[0].Options) != 5 {
			return errors.New("monitor source collection missing or non-default options")
		}
		expected := expectedMonitorIndexes(colName)
		cur, e := db.Collection(colName).Indexes().List(ctx)
		if e != nil {
			return errors.New("cannot inspect monitor source indexes")
		}
		valid := true
		for cur.Next(ctx) {
			name, ok := cur.Current.Lookup(fieldName).StringValueOK()
			want, found := expected[name]
			if !ok || !found || !matchesMonitorIndex(cur.Current, want) {
				valid = false
				break
			}
			delete(expected, name)
		}
		if cur.Err() != nil {
			valid = false
		}
		_ = closeCursor(ctx, cur)
		if !valid || len(expected) != 0 {
			return errors.New("unsupported monitor source index profile")
		}
	}
	return nil
}
func readMonitorSource(ctx context.Context, db *mongo.Database, tx pgx.Tx) (MonitorSnapshot, error) {
	h := newMonitorHasher()
	for _, col := range monitorTables {
		h.append([]byte(col))
		cur, e := db.Collection(col).Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "$natural", Value: 1}}).SetBatchSize(128))
		if e != nil {
			return MonitorSnapshot{}, errors.New("read monitor source failed")
		}
		for cur.Next(ctx) {
			row, e := readMonitorRecord(col, cur.Current)
			if e != nil {
				_ = closeCursor(ctx, cur)
				return MonitorSnapshot{}, e
			}
			if tx != nil && insertMonitorRecord(ctx, tx, col, row) != nil {
				_ = closeCursor(ctx, cur)
				return MonitorSnapshot{}, errors.New("copy monitor source failed")
			}
			h.append(row.raw)
			h.count++
		}
		e = cur.Err()
		_ = closeCursor(ctx, cur)
		if e != nil {
			return MonitorSnapshot{}, errors.New("monitor source scan interrupted")
		}
	}
	return h.snapshot(), nil
}

type monitorPGReader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func readMonitorTarget(ctx context.Context, reader monitorPGReader) (MonitorSnapshot, error) {
	h := newMonitorHasher()
	for _, col := range monitorTables {
		h.append([]byte(col))
		table, _ := monitorTable(col)
		fields := "object_id,created_at,modified_at,payload_bson"
		switch col {
		case alertTypeColName:
			fields += ",name,push_token,join_key"
		case usersColName:
			fields += ",name,uid"
		case userAlertRelationColName:
			fields += ",user_id,alert_id"
		}
		rows, e := reader.Query(ctx, "SELECT "+fields+" FROM "+table+" ORDER BY ordinal")
		if e != nil {
			return MonitorSnapshot{}, errors.New("read monitor target failed")
		}
		for rows.Next() {
			var id, raw, user, alert []byte
			var name, token, key string
			var uid int64
			var created, modified time.Time
			args := []any{&id, &created, &modified, &raw}
			switch col {
			case alertTypeColName:
				args = append(args, &name, &token, &key)
			case usersColName:
				args = append(args, &name, &uid)
			case userAlertRelationColName:
				args = append(args, &user, &alert)
			}
			if rows.Scan(args...) != nil {
				rows.Close()
				return MonitorSnapshot{}, errors.New("scan monitor target failed")
			}
			r, e := readMonitorRecord(col, raw)
			if e != nil || !bytes.Equal(r.id[:], id) || !r.created.Equal(created) || !r.modified.Equal(modified) ||
				r.name != name || r.token != token || r.key != key || r.uid != uid ||
				(col == userAlertRelationColName && (!bytes.Equal(r.user[:], user) || !bytes.Equal(r.alert[:], alert))) {
				rows.Close()
				return MonitorSnapshot{}, errors.New("monitor target projection mismatch")
			}
			h.append(raw)
			h.count++
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return MonitorSnapshot{}, errors.New("monitor target scan interrupted")
		}
	}
	return h.snapshot(), nil
}

// Reconcile verifies exact source order and every typed+raw target record.
// The caller must maintain independently verified writer quiescence.
func (s *PostgresMonitor) Reconcile(ctx context.Context, db *mongo.Database, deadline time.Time, doImport bool) (MonitorSnapshot, error) {
	if db == nil || db.Name() == "" || !deadline.After(time.Now()) || deadline.After(time.Now().Add(2*time.Hour)) {
		return MonitorSnapshot{}, errors.New("bounded monitor writer quiescence deadline required")
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if e := qualifyMonitorSource(ctx, db); e != nil {
		return MonitorSnapshot{}, e
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if e != nil {
		return MonitorSnapshot{}, errors.New("begin monitor reconciliation failed")
	}
	defer rollbackMonitor(ctx, tx)
	if e = verifyMonitorIndexLayout(ctx, tx); e != nil {
		return MonitorSnapshot{}, e
	}
	if _, e = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('monitor-migration-v1',0))"); e != nil {
		return MonitorSnapshot{}, errors.New("lock monitor reconciliation failed")
	}
	var version int
	var source string
	var count int64
	var digest []byte
	e = tx.QueryRow(ctx, "SELECT schema_version,source_db,source_count,source_sha256 FROM monitor.migration_seal WHERE singleton").Scan(&version, &source, &count, &digest)
	sealed := e == nil
	if sealed && (version != 1 || source != db.Name()) {
		return MonitorSnapshot{}, errors.New("monitor seal mismatch")
	}
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return MonitorSnapshot{}, errors.New("read monitor seal failed")
	}
	if doImport && !sealed {
		current, e := readMonitorTarget(ctx, tx)
		if e != nil {
			return MonitorSnapshot{}, e
		}
		if current.Count != 0 {
			return MonitorSnapshot{}, errors.New("unsealed monitor target not empty")
		}
	}
	var dst pgx.Tx
	if doImport && !sealed {
		dst = tx
	}
	first, e := readMonitorSource(ctx, db, dst)
	if e != nil {
		return MonitorSnapshot{}, e
	}
	second, e := readMonitorSource(ctx, db, nil)
	if e != nil || first != second {
		return MonitorSnapshot{}, errors.New("monitor source changed during reconciliation")
	}
	target, e := readMonitorTarget(ctx, tx)
	if e != nil {
		return MonitorSnapshot{}, e
	}
	if first != target {
		return MonitorSnapshot{}, errors.New("monitor source and target differ")
	}
	if sealed && (count != first.Count || !bytes.Equal(digest, first.SHA256[:])) {
		return MonitorSnapshot{}, errors.New("monitor migration seal evidence mismatch")
	}
	if doImport && !sealed {
		if _, e = tx.Exec(ctx, "INSERT INTO monitor.migration_seal(schema_version,source_db,source_count,source_sha256) VALUES(1,$1,$2,$3)", db.Name(), first.Count, first.SHA256[:]); e != nil {
			return MonitorSnapshot{}, errors.New("write monitor migration seal failed")
		}
	}
	if tx.Commit(ctx) != nil {
		return MonitorSnapshot{}, errors.New("commit monitor reconciliation failed")
	}
	return first, nil
}
