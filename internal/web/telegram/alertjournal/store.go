// Package alertjournal records a bounded, selected alert stream, not chat history.
package alertjournal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	Retention    = 24 * time.Hour
	DefaultLimit = 50
	MaxLimit     = 100
	// Hard per-stream row cap; expiry is also enforced on every read.
	maxRows = 20000
)

var (
	ErrUnavailable = errors.New("alert journal unavailable")
	ErrCursor      = errors.New("invalid alert journal cursor")
)

// Event is deliberately a projection, never an original message.
type Event struct {
	Sequence   int64     `json:"sequence"`
	ReceivedAt time.Time `json:"received_at"`
	Kind       string    `json:"kind"`
	Service    string    `json:"service,omitempty"`
	Level      string    `json:"level,omitempty"`
	Category   string    `json:"category,omitempty"`
	Family     string    `json:"family,omitempty"`
	Status     int       `json:"status,omitempty"`
	Bytes      int       `json:"payload_bytes"`
}

// Page exposes a bounded snapshot and explicit continuity information.
type Page struct {
	Events           []Event   `json:"events"`
	Cursor           string    `json:"cursor"`
	HasMore          bool      `json:"has_more"`
	Gap              bool      `json:"gap"`
	GapCount         int64     `json:"gap_count"`
	Earliest         int64     `json:"earliest_sequence"`
	HighWatermark    int64     `json:"high_watermark"`
	CoverageSince    time.Time `json:"coverage_since"`
	RetentionSeconds int       `json:"retention_seconds"`
	// The fail-open delivery contract cannot guarantee complete journal coverage.
	BestEffort bool `json:"best_effort"`
}

// Store owns one immutable server-selected scope. No caller supplies it.
type Store struct {
	pool    *pgxpool.Pool
	scope   string
	ready   atomic.Bool
	pending atomic.Int64
	mu      sync.Mutex
	next    time.Time
}

// New constructs an isolated stream using an already-owned PostgreSQL pool.
func New(pool *pgxpool.Pool, alertID string, uid int) *Store {
	if pool == nil || alertID == "" || uid == 0 {
		return nil
	}
	h := sha256.Sum256([]byte("telegram-journal-v1:" + alertID + ":" + strconv.Itoa(uid)))
	return &Store{pool: pool, scope: hex.EncodeToString(h[:])}
}

// Prepare creates additive tables with a bounded inter-process schema lock.
func (s *Store) Prepare(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return errors.WithStack(ErrUnavailable)
	}
	if s.ready.Load() {
		return nil
	}
	if !s.mu.TryLock() {
		return errors.WithStack(ErrUnavailable)
	}
	defer s.mu.Unlock()
	if s.ready.Load() {
		return nil
	}
	if time.Now().Before(s.next) {
		return errors.WithStack(ErrUnavailable)
	}
	if err := s.prepare(ctx); err != nil {
		s.next = time.Now().Add(time.Minute)
		return errors.WithStack(ErrUnavailable)
	}
	s.ready.Store(true)
	return nil
}

// Rollback uses the same bounded operation context, so optional storage
// cannot extend a delivery deadline during network cleanup. pgxpool releases
// the connection even on rollback failure.
func rollback(ctx context.Context, tx pgx.Tx) { _ = tx.Rollback(ctx) }

func (s *Store) prepare(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errors.WithStack(err)
	}
	defer rollback(ctx, tx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(140731625, 2)"); err != nil {
		return errors.WithStack(err)
	}
	if _, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS telegram_alert_journal_stream (
 scope text PRIMARY KEY, high_watermark bigint NOT NULL DEFAULT 0,
 gap_count bigint NOT NULL DEFAULT 0, coverage_since timestamptz NOT NULL DEFAULT statement_timestamp()
 )`); err != nil {
		return errors.WithStack(err)
	}
	if _, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS telegram_alert_journal_event (
 scope text NOT NULL, seq bigint NOT NULL, received_at timestamptz NOT NULL,
 stable_id text, projection jsonb NOT NULL CHECK(octet_length(projection::text)<=1024),
 PRIMARY KEY(scope,seq), UNIQUE(scope,stable_id)
 )`); err != nil {
		return errors.WithStack(err)
	}
	if _, err = tx.Exec(ctx, "CREATE INDEX IF NOT EXISTS telegram_alert_journal_expiry_idx ON telegram_alert_journal_event(received_at)"); err != nil {
		return errors.WithStack(err)
	}
	// A new writer process means earlier fail-open coverage may be incomplete.
	// Advance the explicit continuity counter even on a clean restart.
	if _, err = tx.Exec(ctx, `INSERT INTO telegram_alert_journal_stream(scope) VALUES($1)
 ON CONFLICT(scope) DO UPDATE SET gap_count=telegram_alert_journal_stream.gap_count+1`, s.scope); err != nil {
		return errors.WithStack(err)
	}
	return errors.WithStack(tx.Commit(ctx))
}

// Append assigns a contiguous sequence while holding the stream row lock.
// Commit order is therefore also cursor order across replicas. A stable
// producer ID can suppress only an exact repeat of that logical event.
func (s *Store) Append(ctx context.Context, e Event, stableID string) error {
	if len(stableID) > 128 {
		return errors.WithStack(ErrUnavailable)
	}
	if err := s.Prepare(ctx); err != nil {
		s.pending.Add(1)
		return errors.WithStack(err)
	}
	if err := s.append(ctx, e, stableID); err != nil {
		s.pending.Add(1)
		return errors.WithStack(ErrUnavailable)
	}
	return nil
}

func (s *Store) append(ctx context.Context, e Event, stableID string) error {
	payload, err := json.Marshal(e)
	if err != nil || len(payload) > 1024 {
		return errors.WithStack(ErrUnavailable)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errors.WithStack(err)
	}
	defer rollback(ctx, tx)
	var high int64
	if err = tx.QueryRow(ctx, "SELECT high_watermark FROM telegram_alert_journal_stream WHERE scope=$1 FOR UPDATE", s.scope).Scan(&high); err != nil {
		return errors.WithStack(err)
	}
	lost := s.pending.Swap(0)
	committed := false
	defer func() {
		if !committed {
			s.pending.Add(lost)
		}
	}()
	var id any
	if stableID != "" {
		id = stableID
		if _, err = tx.Exec(ctx, "DELETE FROM telegram_alert_journal_event WHERE scope=$1 AND stable_id=$2 AND received_at<=statement_timestamp()-interval '24 hours'", s.scope, stableID); err != nil {
			return errors.WithStack(err)
		}
	}
	result, err := tx.Exec(ctx, `INSERT INTO telegram_alert_journal_event(scope,seq,received_at,stable_id,projection)
 VALUES($1,$2,statement_timestamp(),$3,$4) ON CONFLICT(scope,stable_id) DO NOTHING`, s.scope, high+1, id, payload)
	if err != nil {
		return errors.WithStack(err)
	}
	if result.RowsAffected() == 1 {
		high++
	}
	// Explicit hard bound even under authorized traffic floods. Count rows
	// removed before their time cutoff as a durable coverage gap.
	var dropped int64
	if err = tx.QueryRow(ctx, `WITH removed AS (
 DELETE FROM telegram_alert_journal_event WHERE scope=$1 AND seq<=$2 RETURNING received_at
 ) SELECT count(*) FILTER (WHERE received_at>statement_timestamp()-interval '24 hours') FROM removed`, s.scope, high-maxRows).Scan(&dropped); err != nil {
		return errors.WithStack(err)
	}
	if _, err = tx.Exec(ctx, "UPDATE telegram_alert_journal_stream SET high_watermark=$2,gap_count=gap_count+$3 WHERE scope=$1", s.scope, high, lost+dropped); err != nil {
		return errors.WithStack(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return errors.WithStack(err)
	}
	committed = true
	return nil
}

func (s *Store) cursor(seq, gap int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(s.scope + ":" + strconv.FormatInt(seq, 10) + ":" + strconv.FormatInt(gap, 10)))
}

func (s *Store) parseCursor(value string) (seq, gap int64, err error) {
	if value == "" {
		return 0, 0, nil
	}
	if len(value) > 160 {
		return 0, 0, errors.WithStack(ErrCursor)
	}
	raw, decodeErr := base64.RawURLEncoding.DecodeString(value)
	pieces := strings.Split(string(raw), ":")
	if decodeErr != nil || len(pieces) != 3 || pieces[0] != s.scope {
		return 0, 0, errors.WithStack(ErrCursor)
	}
	seq, err = strconv.ParseInt(pieces[1], 10, 64)
	if err != nil || seq < 0 {
		return 0, 0, errors.WithStack(ErrCursor)
	}
	gap, err = strconv.ParseInt(pieces[2], 10, 64)
	if err != nil || gap < 0 {
		return 0, 0, errors.WithStack(ErrCursor)
	}
	return seq, gap, nil
}

// Read only returns rows within the current 24-hour window. A consistent
// snapshot prevents asynchronous inserts or cleanup causing an invisible gap.
func (s *Store) Read(ctx context.Context, cursor string, limit int) (Page, error) {
	if limit < 1 || limit > MaxLimit {
		return Page{}, errors.WithStack(ErrCursor)
	}
	seq, previousGap, err := s.parseCursor(cursor)
	if err != nil {
		return Page{}, errors.WithStack(err)
	}
	if !s.ready.Load() {
		return Page{}, errors.WithStack(ErrUnavailable)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Page{}, errors.WithStack(ErrUnavailable)
	}
	defer rollback(ctx, tx)
	p := Page{Events: []Event{}, BestEffort: true, RetentionSeconds: int(Retention.Seconds())}
	var earliest *int64
	err = tx.QueryRow(ctx, `SELECT high_watermark,gap_count,coverage_since,
 (SELECT min(seq) FROM telegram_alert_journal_event WHERE scope=$1 AND received_at>transaction_timestamp()-interval '24 hours')
 FROM telegram_alert_journal_stream WHERE scope=$1`, s.scope).Scan(&p.HighWatermark, &p.GapCount, &p.CoverageSince, &earliest)
	if err != nil {
		return Page{}, errors.WithStack(ErrUnavailable)
	}
	if seq > p.HighWatermark || previousGap > p.GapCount {
		return Page{}, errors.WithStack(ErrCursor)
	}
	p.Earliest = p.HighWatermark + 1
	if earliest != nil {
		p.Earliest = *earliest
	}
	p.Gap = (cursor != "" && (seq < p.Earliest-1 || previousGap != p.GapCount)) || (cursor == "" && p.GapCount > 0) || s.pending.Load() > 0
	rows, err := tx.Query(ctx, `SELECT seq,received_at,projection FROM telegram_alert_journal_event
 WHERE scope=$1 AND seq>$2 AND received_at>transaction_timestamp()-interval '24 hours' ORDER BY seq LIMIT $3`, s.scope, seq, limit+1)
	if err != nil {
		return Page{}, errors.WithStack(ErrUnavailable)
	}
	defer rows.Close()
	expected := max(seq+1, p.Earliest)
	for rows.Next() {
		var event Event
		var raw []byte
		var n int64
		var when time.Time
		if err = rows.Scan(&n, &when, &raw); err != nil || json.Unmarshal(raw, &event) != nil {
			return Page{}, errors.WithStack(ErrUnavailable)
		}
		if len(p.Events) == limit {
			p.HasMore = true
			break
		}
		if n != expected {
			p.Gap = true
		}
		expected = n + 1
		event.Sequence = n
		event.ReceivedAt = when.UTC()
		p.Events = append(p.Events, event)
		seq = n
	}
	if err = rows.Err(); err != nil {
		return Page{}, errors.WithStack(ErrUnavailable)
	}
	if !p.HasMore {
		if seq < p.HighWatermark && (cursor != "" || len(p.Events) > 0) {
			p.Gap = true
		}
		seq = p.HighWatermark
	}
	p.Cursor = s.cursor(seq, p.GapCount)
	return p, nil
}

// Maintain flushes locally observed failures after recovery and deletes expired
// rows even with no incoming alert. Failed coverage is never represented as
// complete, including a restart while the database was unavailable.
func (s *Store) Maintain(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		s.maintainOnce(bounded)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (s *Store) maintainOnce(ctx context.Context) {
	if s.Prepare(ctx) != nil {
		return
	}
	lost := s.pending.Swap(0)
	if lost > 0 {
		if _, err := s.pool.Exec(ctx, "UPDATE telegram_alert_journal_stream SET gap_count=gap_count+$2 WHERE scope=$1", s.scope, lost); err != nil {
			s.pending.Add(lost)
		}
	}
	// Global expiry handles disabled/rotated scopes as long as the journal is configured.
	cleanupExpired(ctx, s.pool)
}

// MaintainExpired retains cleanup of existing rows even when the selected
// journal scope is disabled. It never creates new storage.
func MaintainExpired(ctx context.Context, pool *pgxpool.Pool) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		cleanupExpired(bounded, pool)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func cleanupExpired(ctx context.Context, pool *pgxpool.Pool) {
	var exists bool
	if pool.QueryRow(ctx, "SELECT to_regclass('telegram_alert_journal_event') IS NOT NULL").Scan(&exists) != nil || !exists {
		return
	}
	_, _ = pool.Exec(ctx, `DELETE FROM telegram_alert_journal_event WHERE (scope,seq) IN (
 SELECT scope,seq FROM telegram_alert_journal_event WHERE received_at<=statement_timestamp()-interval '24 hours'
 ORDER BY received_at LIMIT 5000 FOR UPDATE SKIP LOCKED)`)
}
