package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	errors "github.com/Laisky/errors/v2"
)

// Bounds keep both request execution and metadata replies finite. Snapshots
// never send file contents (large files can still be read in pinned ranges).
const (
	maxAtomicFiles             = 4096
	maxAtomicMutations         = 256
	maxAtomicOptionalMutations = 16
	// MaxAtomicOperations is the total operation limit advertised by the MCP tool.
	MaxAtomicOperations         = maxAtomicMutations + maxAtomicOptionalMutations
	maxAtomicWriteBytes         = 4_000_000
	maxAtomicWorkBytes          = 4_000_000
	maxAtomicOptionalWriteBytes = 1 << 20
	// Keep the previous wire decoding envelope for exact replay of receipts
	// recorded before tightening admission. Newly admitted writes use 4 MB.
	maxRetainedAtomicOperations = 4160
	maxAtomicRequestBytes       = 32 << 20
)

// AtomicFile is an active file in a physical namespace snapshot.
type AtomicFile struct {
	Path      string `json:"path"`
	Version   string `json:"version"`
	UpdatedAt string `json:"updated_at"`
	SizeBytes int64  `json:"size_bytes"`
}

// AtomicSnapshot contains versioned file metadata and the namespace token to
// present on commit. It never includes files from an inherited project layer.
type AtomicSnapshot struct {
	Revision string       `json:"revision"`
	Files    []AtomicFile `json:"files"`
}

// AtomicMutation is an ordered exact-file append, overwrite, truncate, or delete.
// Deletes cannot authorize recursive or overlay mutations.
type AtomicMutation struct {
	Path      string `json:"path"`
	Operation string `json:"operation"`
	Content   string `json:"content"`
	Offset    int64  `json:"offset"`
	Optional  bool   `json:"optional,omitempty"`
}

// SupportsAtomic reports whether the FileIO backend provides atomic batches.
func (s *Service) SupportsAtomic() bool { return s.isPostgres }

// SupportsAtomicOnDatabase verifies the backend shares the native SQL
// transaction that a server-internal domain guard expects to join.
func (s *Service) SupportsAtomicOnDatabase(db *sql.DB) bool {
	return s.SupportsAtomic() && s.db == db
}

// AtomicCommitOutcomeUnknown reports an error from COMMIT itself. Mutations
// rolled back before reaching COMMIT are not uncertain.
func AtomicCommitOutcomeUnknown(err error) bool {
	var failure *mutationFailureError
	return errors.As(err, &failure) && failure.phase == "commit mutation transaction"
}

// SnapshotAtomic reads both the namespace token and metadata on a single
// server-side database snapshot. The transaction ends before any caller work.
func (s *Service) SnapshotAtomic(ctx context.Context, auth AuthContext, project, root string) (AtomicSnapshot, error) {
	if err := s.validateAtomicScope(auth, project, root); err != nil {
		return AtomicSnapshot{}, err
	}
	out := AtomicSnapshot{Files: []AtomicFile{}}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err := s.withReadSnapshot(ctx, true, func(q sqlQueryer) error {
		var err error
		out.Revision, err = newAtomicSnapshotRevision(ctx, q, auth, project, root)
		if err != nil {
			return err
		}
		below, args := belowPathSQL("path", root)
		params := append([]any{auth.APIKeyHash, project, root}, args...)
		params = append(params, maxAtomicFiles+1)
		rows, err := q.QueryContext(ctx, rebindSQL(`SELECT path, incarnation_id || ':' || CAST(revision AS TEXT), size, updated_at
			FROM mcp_files WHERE apikey_hash = ? AND project = ? AND system_owner = '' AND deleted = FALSE
			AND (path = ? OR `+below+`) ORDER BY path LIMIT ?`, true), params...)
		if err != nil {
			return errors.Wrap(err, "read atomic snapshot metadata")
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if len(out.Files) == maxAtomicFiles {
				return NewError(ErrCodePayloadTooLarge, "atomic snapshot has too many files", false)
			}
			var entry AtomicFile
			var updated time.Time
			if err := rows.Scan(&entry.Path, &entry.Version, &entry.SizeBytes, &updated); err != nil {
				return errors.Wrap(err, "scan atomic snapshot metadata")
			}
			entry.UpdatedAt = updated.UTC().Format(time.RFC3339Nano)
			out.Files = append(out.Files, entry)
		}
		return errors.Wrap(rows.Err(), "iterate atomic snapshot metadata")
	})
	if err != nil {
		return AtomicSnapshot{}, err
	}
	return out, nil
}

func (s *Service) validateAtomicScope(auth AuthContext, project, root string) error {
	if err := s.validateAuth(auth); err != nil {
		return err
	}
	if err := ValidateProject(project); err != nil {
		return err
	}
	if err := ValidatePath(root); err != nil {
		return err
	}
	if root == "" {
		return NewError(ErrCodeInvalidPath, "atomic namespace root is required", false)
	}
	if !s.SupportsAtomic() {
		return NewError(ErrCodeInvalidArgument, "atomic FileIO requires PostgreSQL", false)
	}
	return nil
}

// atomicScopeRevision includes all changes under this root and exact changes
// to possible ancestor blockers, but not changes in neighboring subtrees. The
// counters survive deletions, including a transient create/delete at a path
// the original snapshot showed absent.
func atomicScopeRevision(ctx context.Context, q sqlQueryer, tenant, project, root string) (string, error) {
	paths := append(parentPaths(root), root)
	params := make([]any, 0, 3+len(paths))
	params = append(params, root, tenant, project)
	for _, p := range paths {
		params = append(params, p)
	}
	rows, err := q.QueryContext(ctx, rebindSQL(`SELECT path,
		CASE WHEN path = ? THEN subtree_revision ELSE object_revision END
		FROM mcp_file_atomic_clocks WHERE apikey_hash = ? AND project = ?
		AND path IN (`+placeholders(len(paths))+`) ORDER BY path`, true), params...)
	if err != nil {
		return "", errors.Wrap(err, "read physical namespace revisions")
	}
	defer func() { _ = rows.Close() }()
	type pathRevision struct {
		Path     string
		Revision int64
	}
	revisions := make([]pathRevision, 0, len(paths))
	for rows.Next() {
		var entry pathRevision
		if err := rows.Scan(&entry.Path, &entry.Revision); err != nil {
			return "", errors.Wrap(err, "read namespace revision")
		}
		// Ignore newly recorded intermediate paths that only had changes in
		// sibling namespaces. Their exact file identity has not changed.
		if entry.Revision != 0 {
			revisions = append(revisions, entry)
		}
	}
	if err := rows.Err(); err != nil {
		return "", errors.Wrap(err, "iterate namespace revisions")
	}
	return atomicDigest(struct {
		Tenant, Project, Root string
		Scopes                []pathRevision
	}{tenant, project, root, revisions})
}

func atomicDigest(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", errors.Wrap(err, "encode FileIO atomic digest")
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// atomicRequestDigest keeps the persisted JSON digest for valid UTF-8. For
// malformed strings from direct Go callers, use a separate, lossless encoding
// rather than letting JSON replace bytes. Mutation validation still decides
// whether to apply or discard optional work.
func atomicRequestDigest(root, revision string, mutations []AtomicMutation) (string, error) {
	if !utf8.ValidString(root) || !utf8.ValidString(revision) {
		return rawAtomicRequestDigest(root, revision, mutations), nil
	}
	for _, m := range mutations {
		if !utf8.ValidString(m.Path) || !utf8.ValidString(m.Operation) || !utf8.ValidString(m.Content) {
			return rawAtomicRequestDigest(root, revision, mutations), nil
		}
	}
	return atomicDigest(struct {
		Root, Revision string
		Operations     []AtomicMutation
	}{root, revision, mutations})
}

func rawAtomicRequestDigest(root, revision string, mutations []AtomicMutation) string {
	h := sha256.New()
	// A leading NUL cannot occur in a JSON object encoding. The marker
	// disjoins this format from legacy digests without changing either the
	// receipt schema or the namespace revision format.
	_, _ = io.WriteString(h, "\x00fileio-atomic-request-v1")
	writeUint := func(value uint64) {
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], value)
		_, _ = h.Write(buf[:])
	}
	writeString := func(value string) {
		writeUint(uint64(len(value)))
		_, _ = io.WriteString(h, value)
	}
	writeString(root)
	writeString(revision)
	// Tag nil separately from a non-nil empty slice, just like legacy JSON.
	if mutations == nil {
		writeUint(0)
	} else {
		writeUint(uint64(len(mutations)) + 1)
	}
	for _, m := range mutations {
		writeString(m.Path)
		writeString(m.Operation)
		writeString(m.Content)
		writeUint(uint64(m.Offset)) // #nosec G115 -- Preserve the signed offset as its two's-complement bit pattern.
		if m.Optional {
			writeUint(1)
		} else {
			writeUint(0)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ValidateAtomicRevision closes a staged read at a stable physical revision
// without taking writer admission or leaving a commit receipt for a read.
func (s *Service) ValidateAtomicRevision(ctx context.Context, auth AuthContext, project, root, revision string) error {
	if err := s.validateAtomicScope(auth, project, root); err != nil {
		return err
	}
	return s.withReadSnapshot(ctx, true, func(q sqlQueryer) error {
		return validateAtomicSnapshotRevision(ctx, q, auth, project, root, revision)
	})
}

// CommitAtomic admits quota and applies all file changes plus a durable success
// receipt in the same tenant mutation transaction. Retry an uncertain result
// only with the same request ID and payload, never as a new blind write.
func (s *Service) CommitAtomic(ctx context.Context, auth AuthContext, project, root, revision, requestID string, mutations []AtomicMutation) error {
	return s.commitAtomic(ctx, auth, project, root, revision, requestID, mutations, nil)
}

// CommitAtomicWithGuard lets the native memory service record its domain
// idempotency state alongside the same physical FileIO mutation. The trusted
// guard may skip apply when the logical turn already finished. It must never
// call external services or commit the enclosing SQL transaction.
func (s *Service) CommitAtomicWithGuard(ctx context.Context, auth AuthContext, project, root, revision, requestID string, mutations []AtomicMutation, guard func(*sql.Tx, func() error) error) error {
	return s.commitAtomic(ctx, auth, project, root, revision, requestID, mutations, guard)
}

func (s *Service) commitAtomic(ctx context.Context, auth AuthContext, project, root, revision, requestID string, mutations []AtomicMutation, guard func(*sql.Tx, func() error) error) error {
	if err := s.validateAtomicScope(auth, project, root); err != nil {
		return err
	}
	if !validAtomicRequestID(requestID) {
		return NewError(ErrCodeInvalidArgument, "invalid atomic request ID", false)
	}
	if err := validateAtomicRequestEnvelope(revision, mutations); err != nil {
		return err
	}
	digest, err := atomicRequestDigest(root, revision, mutations)
	if err != nil {
		return err
	}

	if len(mutations) == 0 && guard == nil {
		// A snapshot-only operation does not reserve an ID or create audit
		// state. Reject reuse of an ID previously used by a mutating commit.
		return s.withReadSnapshot(ctx, true, func(q sqlQueryer) error {
			replayed, err := lookupAtomicOutcome(ctx, q, auth, project, requestID, digest)
			if replayed || err != nil {
				return err
			}
			return validateAtomicSnapshotRevision(ctx, q, auth, project, root, revision)
		})
	}

	ctx = contextWithSystemOwner(WithPhysicalProjects(ctx), "")
	return s.withTenantLock(ctx, auth.APIKeyHash, func(tx *sql.Tx) error {
		if err := lockAtomicTenantMetadata(ctx, tx, auth.APIKeyHash); err != nil {
			return err
		}
		replayed, err := lookupAtomicOutcome(ctx, tx, auth, project, requestID, digest)
		if replayed || err != nil {
			return err
		}

		required, optional, err := s.prepareAtomicMutations(root, mutations)
		if err != nil {
			return err
		}
		// Admit before file work, but cover a trusted guard that skips apply.
		// Cache refusal as well, so a guard cannot obscure it by returning nil
		// or cause a second pass over expired receipts in this transaction.
		var receiptAdmissionChecked bool
		var receiptAdmissionErr error
		admitReceipt := func() error {
			if !receiptAdmissionChecked {
				receiptAdmissionErr = ensureAtomicReceiptCapacity(ctx, tx, auth)
				receiptAdmissionChecked = true
			}
			return receiptAdmissionErr
		}
		apply := func() error {
			if err := validateAtomicSnapshotRevision(ctx, tx, auth, project, root, revision); err != nil {
				return err
			}
			if err := admitReceipt(); err != nil {
				return err
			}
			return s.applyPreparedAtomicMutations(ctx, tx, auth, project, required, optional)
		}
		if guard == nil {
			err = apply()
		} else {
			err = guard(tx, apply)
		}
		if err != nil {
			return err
		}
		// Every successful request on this path needs a receipt, even when
		// all optional work is discarded or a guard does not call apply.
		if err := admitReceipt(); err != nil {
			return err
		}
		return recordAtomicOutcome(ctx, tx, auth, project, requestID, digest)
	})
}

func (s *Service) applyPreparedAtomicMutations(ctx context.Context, tx *sql.Tx, auth AuthContext, project string, required, optional []AtomicMutation) error {
	remaining := int64(maxAtomicWorkBytes)
	if s.settings.atomicWorkBytes > 0 {
		remaining = min(remaining, s.settings.atomicWorkBytes)
	}
	if err := s.applyAtomicMutations(ctx, tx, auth, project, required, &remaining); err != nil {
		return err
	}
	return s.tryAtomicOptional(ctx, tx, auth, project, optional, &remaining)
}

func validAtomicRequestID(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for i := range len(value) {
		b := value[i]
		if b != '-' && b != '_' && !isASCIILetterOrDigit(b) {
			return false
		}
	}
	return true
}

func atomicWriteMode(operation string) WriteMode {
	switch operation {
	case "append":
		return WriteModeAppend
	case "overwrite":
		return WriteModeOverwrite
	case "truncate":
		return WriteModeTruncate
	default:
		return ""
	}
}

// validateAtomicRequestEnvelope keeps candidate encodings bounded, including
// legacy payloads whose successful receipts may still need exact replay.
func validateAtomicRequestEnvelope(revision string, mutations []AtomicMutation) error {
	if len(revision) > 512 || len(mutations) > maxRetainedAtomicOperations {
		return NewError(ErrCodePayloadTooLarge, "atomic request exceeds the replay envelope", false)
	}
	budget := maxAtomicRequestBytes
	for _, op := range mutations {
		if len(op.Content) > budget || len(op.Path) > budget-len(op.Content) ||
			len(op.Operation) > budget-len(op.Content)-len(op.Path) {
			return NewError(ErrCodePayloadTooLarge, "atomic request exceeds the byte bound", false)
		}
		budget -= len(op.Content) + len(op.Path) + len(op.Operation)
	}
	return nil
}

// prepareAtomicMutations validates new work only. Optional telemetry may be
// dropped and cannot take the budget reserved for required operations.
func (s *Service) prepareAtomicMutations(root string, mutations []AtomicMutation) (required, optional []AtomicMutation, err error) {
	if len(mutations) > MaxAtomicOperations {
		return nil, nil, NewError(ErrCodePayloadTooLarge, "too many atomic mutations", false)
	}
	requiredPaths := make(map[string]struct{})
	requiredBytes := 0
	for _, op := range mutations {
		if op.Optional {
			optional = append(optional, op)
		} else {
			required = append(required, op)
			requiredPaths[op.Path] = struct{}{}
			requiredBytes += len(op.Content)
		}
	}
	if len(required) > maxAtomicMutations {
		return nil, nil, NewError(ErrCodePayloadTooLarge, "too many required atomic mutations", false)
	}
	contentBudget := maxAtomicWriteBytes
	if s.settings.atomicPayloadBytes > 0 {
		contentBudget = min(contentBudget, s.settings.atomicPayloadBytes)
	}
	if err := s.validateAtomicMutations(root, required, contentBudget); err != nil {
		return nil, nil, err
	}
	if len(optional) > maxAtomicOptionalMutations {
		return required, nil, nil
	}
	if s.validateAtomicMutations(root, optional, min(maxAtomicOptionalWriteBytes, contentBudget-requiredBytes)) != nil {
		optional = nil
	}
	for _, op := range optional {
		if _, overwritesRequired := requiredPaths[op.Path]; overwritesRequired {
			return required, nil, nil
		}
	}
	return required, optional, nil
}

func (s *Service) validateAtomicMutations(root string, mutations []AtomicMutation, byteBudget int) error {
	for _, op := range mutations {
		if err := ValidatePath(op.Path); err != nil {
			return err
		}
		if op.Path != root && !strings.HasPrefix(op.Path, root+"/") {
			return NewError(ErrCodePermissionDenied, "mutation is outside the atomic namespace", false)
		}
		if op.Operation == string(FileOperationDelete) {
			if op.Content != "" || op.Offset != 0 {
				return NewError(ErrCodeInvalidArgument, "delete does not take content or offset", false)
			}
			continue
		}
		mode := atomicWriteMode(op.Operation)
		if mode == "" || op.Offset < 0 || (mode == WriteModeTruncate && op.Offset != 0) {
			return NewError(ErrCodeInvalidArgument, "invalid atomic write operation or offset", false)
		}
		if len(op.Content) > byteBudget {
			return NewError(ErrCodePayloadTooLarge, "atomic content exceeds the batch byte bound", false)
		}
		if !utf8.ValidString(op.Content) {
			return NewError(ErrCodeInvalidContent, "content must be valid UTF-8", false)
		}
		byteBudget -= len(op.Content)
		if err := ValidatePayloadSize(int64(len(op.Content)), s.settings.MaxPayloadBytes); err != nil {
			return err
		}
	}
	return nil
}

// tryAtomicOptional stores best-effort telemetry after admitting the required
// net size, while retaining the same lock, revision and database transaction.
// A failed optional SQL write or quota check rolls back only its own changes.
func (s *Service) tryAtomicOptional(ctx context.Context, tx *sql.Tx, auth AuthContext, project string, optional []AtomicMutation, remaining *int64) error {
	if len(optional) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT fileio_optional"); err != nil {
		return errors.Wrap(err, "open FileIO telemetry savepoint")
	}
	if err := s.applyAtomicMutations(ctx, tx, auth, project, optional, remaining); err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT fileio_optional"); rollbackErr != nil {
			return errors.Wrap(rollbackErr, "roll back FileIO telemetry")
		}
		s.LoggerFromContext(ctx).Debug("optional FileIO changes were not stored")
	}
	_, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT fileio_optional")
	return errors.Wrap(err, "release FileIO telemetry savepoint")
}

func (s *Service) applyAtomicMutations(ctx context.Context, tx *sql.Tx, auth AuthContext, project string, mutations []AtomicMutation, remaining *int64) error {
	hasWrite := false
	for _, op := range mutations {
		if op.Operation != "delete" {
			hasWrite = true
			break
		}
	}
	var before tenantUsage
	if hasWrite {
		var err error
		before, err = s.readTenantUsage(ctx, tx, auth.APIKeyHash, "")
		if err != nil {
			return err
		}
	}
	for _, op := range mutations {
		if err := s.chargeAtomicWork(ctx, tx, auth, project, op, remaining); err != nil {
			return err
		}
		if op.Operation == string(FileOperationDelete) {
			if err := s.softDeletePathsTx(ctx, tx, auth, project, []string{op.Path}, s.clock(), true); err != nil {
				return err
			}
			continue
		}
		if _, err := s.applyWriteTx(ctx, tx, auth, project, op.Path, []byte(op.Content),
			atomicWriteMode(op.Operation), op.Offset, int64(len(op.Content)), WriteOpts{}, false); err != nil {
			return err
		}
	}
	if !hasWrite {
		// Delete-only work reduces both dimensions and may clean up even an
		// already over-quota legacy tenant.
		return nil
	}
	after, err := s.readTenantUsage(ctx, tx, auth.APIKeyHash, "")
	if err != nil {
		return err
	}
	return s.admitTenantUsage(before, after)
}

// chargeAtomicWork reads only the current size before loading content, history
// or index data. Every operation, including a repeated path, debits the budget.
func (s *Service) chargeAtomicWork(ctx context.Context, tx *sql.Tx, auth AuthContext, project string, op AtomicMutation, remaining *int64) error {
	var previous int64
	err := tx.QueryRowContext(ctx, `SELECT size FROM mcp_files
		WHERE apikey_hash = $1 AND project = $2 AND path = $3 AND deleted = FALSE AND system_owner = ''`,
		auth.APIKeyHash, project, op.Path).Scan(&previous)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if op.Operation == string(FileOperationDelete) {
			if _, err := s.deleteTargetsTx(ctx, tx, auth.APIKeyHash, project, op.Path, false, false); err != nil {
				return err
			}
			return NewError(ErrCodeNotFound, "atomic delete requires an exact file", false)
		}
	case err != nil:
		return errors.Wrap(err, "read atomic file size")
	}
	result, err := atomicResultSize(previous, op)
	if err != nil {
		return err
	}
	cost := max(previous, result)
	if cost > *remaining {
		recordFileIOAdmissionRefusal("atomic_work")
		return NewError(ErrCodePayloadTooLarge, "atomic file work budget exceeded", false)
	}
	*remaining -= cost
	return nil
}

func atomicResultSize(previous int64, op AtomicMutation) (int64, error) {
	payload := int64(len(op.Content))
	switch op.Operation {
	case "delete":
		return 0, nil
	case "truncate":
		return payload, nil
	case "append":
		if previous <= math.MaxInt64-payload {
			return previous + payload, nil
		}
	case "overwrite":
		if op.Offset <= previous && op.Offset <= math.MaxInt64-payload {
			return max(previous, op.Offset+payload), nil
		}
	}
	return 0, NewError(ErrCodeInvalidOffset, "atomic write offset or size is outside file bounds", false)
}
