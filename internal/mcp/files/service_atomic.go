package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	errors "github.com/Laisky/errors/v2"
)

// Bounds keep both request execution and metadata replies finite. Snapshots
// never send file contents (large files can still be read in pinned ranges).
const (
	maxAtomicFiles              = 4096
	maxAtomicMutations          = 4096
	maxAtomicWriteBytes         = 16 << 20
	maxAtomicOptionalMutations  = 64
	maxAtomicOptionalWriteBytes = 1 << 20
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
		out.Revision, err = atomicScopeRevision(ctx, q, auth.APIKeyHash, project, root)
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

// ValidateAtomicRevision closes a staged read at a stable physical revision
// without taking writer admission or leaving a commit receipt for a read.
func (s *Service) ValidateAtomicRevision(ctx context.Context, auth AuthContext, project, root, revision string) error {
	if err := s.validateAtomicScope(auth, project, root); err != nil {
		return err
	}
	return checkAtomicScopeRevision(ctx, s.db, auth, project, root, revision)
}

func checkAtomicScopeRevision(ctx context.Context, q sqlQueryer, auth AuthContext, project, root, revision string) error {
	actual, err := atomicScopeRevision(ctx, q, auth.APIKeyHash, project, root)
	if err != nil {
		return err
	}
	if actual != revision {
		return NewError(ErrCodeVersionConflict, "atomic namespace changed; re-read and recompute the batch", false)
	}
	return nil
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
	if _, err := hex.DecodeString(revision); len(revision) != sha256.Size*2 || err != nil {
		return NewError(ErrCodeInvalidArgument, "invalid atomic namespace revision", false)
	}
	required, optional, err := s.prepareAtomicMutations(root, mutations)
	if err != nil {
		return err
	}
	digest, err := atomicDigest(struct {
		Root, Revision string
		Operations     []AtomicMutation
	}{root, revision, mutations})
	if err != nil {
		return err
	}

	if len(required) == 0 && len(optional) == 0 && guard == nil {
		// A snapshot-only operation does not reserve an ID or create audit
		// state. Reject reuse of an ID previously used by a mutating commit.
		return s.withReadSnapshot(ctx, true, func(q sqlQueryer) error {
			replayed, err := lookupAtomicOutcome(ctx, q, auth, project, requestID, digest)
			if replayed || err != nil {
				return err
			}
			return checkAtomicScopeRevision(ctx, q, auth, project, root, revision)
		})
	}

	ctx = contextWithSystemOwner(WithPhysicalProjects(ctx), "")
	return s.withTenantLock(ctx, auth.APIKeyHash, func(tx *sql.Tx) error {
		replayed, err := lookupAtomicOutcome(ctx, tx, auth, project, requestID, digest)
		if replayed || err != nil {
			return err
		}

		apply := func() error {
			if err := checkAtomicScopeRevision(ctx, tx, auth, project, root, revision); err != nil {
				return err
			}
			if err := s.applyAtomicMutations(ctx, tx, auth, project, required); err != nil {
				return err
			}
			return s.tryAtomicOptional(ctx, tx, auth, project, optional)
		}
		if guard == nil {
			err = apply()
		} else {
			err = guard(tx, apply)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO mcp_file_atomic_receipts (apikey_hash, project, request_id, digest) VALUES ($1, $2, $3, $4)`,
			auth.APIKeyHash, project, requestID, digest)
		return errors.Wrap(err, "record atomic commit outcome")
	})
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

func lookupAtomicOutcome(ctx context.Context, q sqlQueryer, auth AuthContext, project, requestID, digest string) (bool, error) {
	var prior string
	err := q.QueryRowContext(ctx, `SELECT digest FROM mcp_file_atomic_receipts WHERE apikey_hash = $1 AND project = $2 AND request_id = $3`,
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

// prepareAtomicMutations enforces a hard envelope before allocating the
// request digest. Optional telemetry is additionally constrained and may be
// omitted, but it must never change the required file's successful result.
func (s *Service) prepareAtomicMutations(root string, mutations []AtomicMutation) (required, optional []AtomicMutation, err error) {
	if len(mutations) > maxAtomicMutations+maxAtomicOptionalMutations {
		return nil, nil, NewError(ErrCodePayloadTooLarge, "too many atomic mutations", false)
	}
	budget := maxAtomicRequestBytes
	requiredPaths := make(map[string]struct{})
	for _, op := range mutations {
		// Hard wire protection only. Other limits treat an optional error
		// as dropping optional work, not as rejecting the required commit.
		if len(op.Content) > budget || len(op.Path) > budget-len(op.Content) ||
			len(op.Operation) > budget-len(op.Content)-len(op.Path) {
			return nil, nil, NewError(ErrCodePayloadTooLarge, "atomic request exceeds the byte bound", false)
		}
		budget -= len(op.Content) + len(op.Path) + len(op.Operation)
		if op.Optional {
			optional = append(optional, op)
		} else {
			required = append(required, op)
			requiredPaths[op.Path] = struct{}{}
		}
	}
	if len(required) > maxAtomicMutations {
		return nil, nil, NewError(ErrCodePayloadTooLarge, "too many required atomic mutations", false)
	}
	if err := s.validateAtomicMutations(root, required, maxAtomicWriteBytes); err != nil {
		return nil, nil, err
	}
	if len(optional) > maxAtomicOptionalMutations {
		return required, nil, nil
	}
	// An invalid optional mutation discards optional work, not the batch.
	if s.validateAtomicMutations(root, optional, maxAtomicOptionalWriteBytes) != nil {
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
		if op.Operation == "delete" {
			if op.Content != "" || op.Offset != 0 {
				return NewError(ErrCodeInvalidArgument, "delete does not take content or offset", false)
			}
			continue
		}
		mode := atomicWriteMode(op.Operation)
		if mode == "" || op.Offset < 0 || (mode == WriteModeTruncate && op.Offset != 0) {
			return NewError(ErrCodeInvalidArgument, "invalid atomic write operation or offset", false)
		}
		if !utf8.ValidString(op.Content) {
			return NewError(ErrCodeInvalidContent, "content must be valid UTF-8", false)
		}
		if len(op.Content) > byteBudget {
			return NewError(ErrCodePayloadTooLarge, "atomic content exceeds the batch byte bound", false)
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
func (s *Service) tryAtomicOptional(ctx context.Context, tx *sql.Tx, auth AuthContext, project string, optional []AtomicMutation) error {
	if len(optional) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT fileio_optional"); err != nil {
		return errors.Wrap(err, "open FileIO telemetry savepoint")
	}
	if err := s.applyAtomicMutations(ctx, tx, auth, project, optional); err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT fileio_optional"); rollbackErr != nil {
			return errors.Wrap(rollbackErr, "roll back FileIO telemetry")
		}
		s.LoggerFromContext(ctx).Debug("optional FileIO changes were not stored")
	}
	_, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT fileio_optional")
	return errors.Wrap(err, "release FileIO telemetry savepoint")
}

func (s *Service) applyAtomicMutations(ctx context.Context, tx *sql.Tx, auth AuthContext, project string, mutations []AtomicMutation) error {
	wrote := false
	for _, op := range mutations {
		if op.Operation == "delete" {
			targets, err := s.deleteTargetsTx(ctx, tx, auth.APIKeyHash, project, op.Path, false, false)
			if err != nil {
				return err
			}
			if len(targets) != 1 || targets[0].Path != op.Path {
				return NewError(ErrCodeNotFound, "atomic delete requires an exact file", false)
			}
			if err := s.softDeletePathsTx(ctx, tx, auth, project, []string{op.Path}, s.clock(), true); err != nil {
				return err
			}
			continue
		}
		if _, err := s.applyWriteTx(ctx, tx, auth, project, op.Path, []byte(op.Content),
			atomicWriteMode(op.Operation), op.Offset, int64(len(op.Content)), WriteOpts{}, false); err != nil {
			return err
		}
		wrote = true
	}
	// Quota is computed from the final authoritative row state, under the shared
	// tenant lock. Intermediate writes and SQL outbox/history changes are never
	// visible when the final check fails. Delete-only batches still allow cleanup
	// on over-limit projects, just like ordinary FileIO.
	if wrote {
		return s.ensureProjectQuota(ctx, tx, auth.APIKeyHash, project, 0, nil)
	}
	return nil
}
