package files

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"math"
	"strings"
	"time"

	errors "github.com/Laisky/errors/v2"
)

const (
	atomicSnapshotLifetime = time.Hour
	atomicRevisionPrefix   = "a1."
	atomicReceiptSweepSize = 256
)

// The seal's expiry is signed along with the tenant epoch and the physical
// scope digest (which includes the tenant, project, root, and scope clocks).
// The DB persists the signing key and supplies time to all service instances.
func newAtomicSnapshotRevision(ctx context.Context, q sqlQueryer, auth AuthContext, project, root string) (string, error) {
	seal, err := readAtomicSeal(ctx, q, auth.APIKeyHash)
	if err != nil {
		return "", err
	}
	scope, err := atomicScopeRevision(ctx, q, auth.APIKeyHash, project, root)
	if err != nil {
		return "", err
	}
	payload := binary.BigEndian.AppendUint64(nil, uint64(seal.now.Add(atomicSnapshotLifetime).UnixMicro()))
	payload = append(payload, seal.sign(payload, scope)...)
	return atomicRevisionPrefix + base64.RawURLEncoding.EncodeToString(payload), nil
}

func validateAtomicSnapshotRevision(ctx context.Context, q sqlQueryer, auth AuthContext, project, root, revision string) error {
	encoded, ok := strings.CutPrefix(revision, atomicRevisionPrefix)
	if !ok || len(encoded) != base64.RawURLEncoding.EncodedLen(8+sha256.Size) {
		return NewError(ErrCodeVersionConflict, "invalid or obsolete atomic snapshot; re-read and recompute the batch", false)
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(payload) != 8+sha256.Size {
		return NewError(ErrCodeVersionConflict, "invalid atomic snapshot; re-read and recompute the batch", false)
	}
	seal, err := readAtomicSeal(ctx, q, auth.APIKeyHash)
	if err != nil {
		return err
	}
	rawExpiry := binary.BigEndian.Uint64(payload[:8])
	if rawExpiry > math.MaxInt64 {
		return NewError(ErrCodeVersionConflict, "invalid atomic snapshot; re-read and recompute the batch", false)
	}
	expiry := time.UnixMicro(int64(rawExpiry))
	if !seal.now.Before(expiry) || expiry.After(seal.now.Add(atomicSnapshotLifetime)) {
		return NewError(ErrCodeVersionConflict, "expired or invalid atomic snapshot; re-read and recompute the batch", false)
	}
	scope, err := atomicScopeRevision(ctx, q, auth.APIKeyHash, project, root)
	if err != nil {
		return err
	}
	if !hmac.Equal(payload[8:], seal.sign(payload[:8], scope)) {
		return NewError(ErrCodeVersionConflict, "atomic namespace changed or snapshot is invalid; re-read and recompute the batch", false)
	}
	return nil
}

type atomicSeal struct {
	key   []byte
	now   time.Time
	epoch uint64
}

func readAtomicSeal(ctx context.Context, q sqlQueryer, tenant string) (atomicSeal, error) {
	var seal atomicSeal
	err := q.QueryRowContext(ctx, `SELECT signing_key, mcp_file_atomic_now(),
		COALESCE((SELECT epoch FROM mcp_file_atomic_tenants WHERE apikey_hash = $1), 1)
		FROM mcp_file_atomic_config WHERE id = TRUE`, tenant).Scan(&seal.key, &seal.now, &seal.epoch)
	return seal, errors.Wrap(err, "read atomic snapshot seal")
}

func (s atomicSeal) sign(expiry []byte, scope string) []byte {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte(atomicRevisionPrefix))
	_, _ = mac.Write(expiry)
	_, _ = mac.Write(binary.BigEndian.AppendUint64(nil, s.epoch))
	_, _ = mac.Write([]byte(scope))
	return mac.Sum(nil)
}

// lockAtomicTenantMetadata serializes with the mcp_files trigger, including
// older ordinary writers, and with the receipt sweeper. Call while holding the
// existing FileIO tenant transaction lock.
func lockAtomicTenantMetadata(ctx context.Context, tx *sql.Tx, tenant string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_file_atomic_tenants (apikey_hash) VALUES ($1) ON CONFLICT DO NOTHING`, tenant); err != nil {
		return errors.Wrap(err, "initialize tenant atomic metadata")
	}
	var epoch int64
	err := tx.QueryRowContext(ctx, `SELECT epoch FROM mcp_file_atomic_tenants WHERE apikey_hash = $1 FOR UPDATE`, tenant).Scan(&epoch)
	return errors.Wrap(err, "lock tenant atomic metadata")
}

func lookupAtomicOutcome(ctx context.Context, q sqlQueryer, auth AuthContext, project, requestID, digest string) (bool, error) {
	var prior string
	err := q.QueryRowContext(ctx, `SELECT digest FROM mcp_file_atomic_receipts
		WHERE apikey_hash = $1 AND project = $2 AND request_id = $3 AND expires_at > mcp_file_atomic_now()`,
		auth.APIKeyHash, project, requestID).Scan(&prior)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, errors.Wrap(err, "read atomic commit outcome")
	case prior != digest:
		return false, NewError(ErrCodeInvalidArgument, "atomic request ID was used with a different payload", false)
	default:
		return true, nil
	}
}

func ensureAtomicReceiptCapacity(ctx context.Context, tx *sql.Tx, auth AuthContext) error {
	var n, limit int64
	if err := tx.QueryRowContext(ctx, `SELECT receipt_count, mcp_file_atomic_receipt_limit()
		FROM mcp_file_atomic_tenants WHERE apikey_hash = $1`, auth.APIKeyHash).Scan(&n, &limit); err != nil {
		return errors.Wrap(err, "read tenant receipt capacity")
	}
	if n < limit {
		return nil
	}

	// At capacity, reclaim expired receipts in a bounded batch using the
	// tenant/expiry index. Usually this is sufficient for direct admission.
	nPruned, err := pruneAtomicReceipts(ctx, tx, auth.APIKeyHash)
	if err != nil {
		return err
	}
	if n-nPruned < limit {
		return nil
	}
	if nPruned > 0 {
		// A migrated tenant can still have more physical rows than the cap
		// after one bounded reclaim. Count only live receipts in this rare
		// path, stopping at the cap; expired backlog must not block new work.
		var full bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM mcp_file_atomic_receipts
			WHERE apikey_hash = $1 AND expires_at > mcp_file_atomic_now()
			ORDER BY expires_at OFFSET $2 LIMIT 1
		)`, auth.APIKeyHash, limit-1).Scan(&full)
		if err != nil {
			return errors.Wrap(err, "read live atomic receipt capacity")
		}
		if !full {
			return nil
		}
	}
	recordFileIOAdmissionRefusal("receipt_quota")
	return NewError(ErrCodeQuotaExceeded, "tenant atomic commit receipt limit reached", false)
}

func recordAtomicOutcome(ctx context.Context, tx *sql.Tx, auth AuthContext, project, requestID, digest string) error {
	// An expired receipt for this exact ID can still be present if the
	// sweeper has not reached it. Only a fresh, already validated snapshot
	// can reuse that ID, and the replacement keeps the same total count.
	result, err := tx.ExecContext(ctx, `INSERT INTO mcp_file_atomic_receipts AS r (apikey_hash, project, request_id, digest, protocol_version)
		VALUES ($1, $2, $3, $4, 1)
		ON CONFLICT (apikey_hash, project, request_id) DO UPDATE
			SET digest = EXCLUDED.digest, created_at = EXCLUDED.created_at, expires_at = EXCLUDED.expires_at,
				protocol_version = EXCLUDED.protocol_version
		WHERE r.expires_at <= mcp_file_atomic_now()`, auth.APIKeyHash, project, requestID, digest)
	if err != nil {
		return errors.Wrap(err, "record atomic commit outcome")
	}
	n, err := result.RowsAffected()
	if err != nil {
		return errors.Wrap(err, "verify atomic commit outcome was recorded")
	}
	if n != 1 {
		return NewError(ErrCodeInvalidArgument, "atomic request ID already has a retained receipt", false)
	}
	return nil
}

func pruneAtomicReceipts(ctx context.Context, tx *sql.Tx, tenant string) (int64, error) {
	result, err := tx.ExecContext(ctx, `WITH expired AS MATERIALIZED (
			SELECT ctid FROM mcp_file_atomic_receipts WHERE apikey_hash = $1 AND expires_at <= mcp_file_atomic_now()
			ORDER BY expires_at LIMIT $2
		)
		DELETE FROM mcp_file_atomic_receipts AS r USING expired WHERE r.ctid = expired.ctid`,
		tenant, atomicReceiptSweepSize)
	if err != nil {
		return 0, errors.Wrap(err, "delete expired atomic receipts")
	}
	n, err := result.RowsAffected()
	return n, errors.Wrap(err, "count expired atomic receipts")
}

// sweepAtomicReceipts does one bounded batch and never waits on a tenant
// actively mutating files. It uses the same metadata row lock as admission.
func (s *Service) sweepAtomicReceipts(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, errors.Wrap(err, "start atomic receipt cleanup")
	}
	defer func() { _ = tx.Rollback() }()
	var tenant string
	err = tx.QueryRowContext(ctx, `SELECT t.apikey_hash
		FROM mcp_file_atomic_receipts AS r JOIN mcp_file_atomic_tenants AS t USING (apikey_hash)
		WHERE r.expires_at <= mcp_file_atomic_now() ORDER BY r.expires_at
		LIMIT 1 FOR UPDATE OF t SKIP LOCKED`).Scan(&tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, errors.Wrap(err, "find expired atomic receipt batch")
	}
	n, err := pruneAtomicReceipts(ctx, tx, tenant)
	if err != nil {
		return 0, err
	}
	return n, errors.Wrap(tx.Commit(), "commit atomic receipt cleanup")
}
