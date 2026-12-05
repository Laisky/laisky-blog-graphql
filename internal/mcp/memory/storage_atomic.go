package memory

import (
	"context"
	"database/sql"
	"strings"

	errors "github.com/Laisky/errors/v2"
	filesdk "github.com/Laisky/go-utils/v6/agents/files"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugin"
)

// nativeAtomicStorage delegates atomic commits and ordinary operations to the
// same FileIO backend and uses the SDK's shared staging implementation.
type nativeAtomicStorage struct {
	*storageAdapter
	fileIO *files.Service
	guard  func(context.Context, *sql.Tx, func() error) error
}

var _ filesdk.AtomicStorage = (*nativeAtomicStorage)(nil)

var errNativeAtomicUnavailable = errors.New("native atomic memory is unavailable for this FileIO backend")

func (service *Service) nativeStorage(ctx context.Context, auth files.AuthContext, project string) (*nativeAtomicStorage, error) {
	if !service.isPostgres {
		return nil, errNativeAtomicUnavailable
	}
	resolved := service.fileService
	if selector, ok := resolved.(interface {
		Resolve(context.Context, files.AuthContext, string, string) (mcpplugin.Plugin, error)
	}); ok {
		var err error
		resolved, err = selector.Resolve(ctx, auth, project, "")
		if err != nil {
			return nil, err
		}
	}
	source, ok := resolved.(interface{ AtomicFileService() *files.Service })
	if !ok {
		return nil, errNativeAtomicUnavailable
	}
	fileIO := source.AtomicFileService()
	if fileIO == nil || !fileIO.SupportsAtomicOnDatabase(service.db) {
		return nil, errNativeAtomicUnavailable
	}
	adapter, err := newStorageAdapter(resolved, auth)
	if err != nil {
		return nil, err
	}
	return &nativeAtomicStorage{storageAdapter: adapter, fileIO: fileIO}, nil
}

// AtomicOwner confirms that this adapter owns the same backend as its methods.
func (adapter *nativeAtomicStorage) AtomicOwner() filesdk.Storage { return adapter }

// SnapshotAtomic captures metadata and the revision of the physical namespace.
func (adapter *nativeAtomicStorage) SnapshotAtomic(ctx context.Context, project, root string) (filesdk.AtomicSnapshot, error) {
	out, err := adapter.fileIO.SnapshotAtomic(ctx, adapter.auth, project, root)
	if err != nil {
		return filesdk.AtomicSnapshot{}, err
	}
	entries := make([]filesdk.AtomicFile, 0, len(out.Files))
	for _, entry := range out.Files {
		entries = append(entries, filesdk.AtomicFile(entry))
	}
	return filesdk.AtomicSnapshot{Revision: out.Revision, Files: entries}, nil
}

// ReadVersion returns content and version from the same FileIO read statement.
func (adapter *nativeAtomicStorage) ReadVersion(ctx context.Context, project, path string, offset, length int64) (string, string, error) {
	out, err := adapter.fileIO.Read(files.WithPhysicalProjects(ctx), adapter.auth, project, path, offset, length)
	return out.Content, out.Version, err
}

// CommitAtomic joins the lifecycle guard and the FileIO persistence boundary.
func (adapter *nativeAtomicStorage) CommitAtomic(ctx context.Context, project, root, revision, requestID string, mutations []filesdk.AtomicMutation) error {
	if len(mutations) == 0 && adapter.guard == nil {
		return adapter.fileIO.ValidateAtomicRevision(ctx, adapter.auth, project, root, revision)
	}
	batch := make([]files.AtomicMutation, 0, len(mutations))
	for _, mutation := range mutations {
		batch = append(batch, files.AtomicMutation(mutation))
	}
	session := strings.TrimPrefix(root, "/memory/")
	err := adapter.fileIO.CommitAtomicWithGuard(ctx, adapter.auth, project, root, revision, requestID, batch,
		func(tx *sql.Tx, apply func() error) error {
			// Older lifecycle servers used this lock and then performed per-file
			// writes. Never wait for it under the FileIO tenant lock during a
			// rolling update; report contention so the caller can retry safely.
			if err := acquireSessionLock(ctx, tx, adapter.auth.APIKeyHash, project, session, 0); err != nil {
				if typed, ok := AsError(err); ok && typed.Code == ErrCodeResourceBusy {
					return files.NewError(files.ErrCodeResourceBusy, typed.Message, true)
				}
				return err
			}
			if adapter.guard != nil {
				return adapter.guard(ctx, tx, apply)
			}
			return apply()
		})
	if files.AtomicCommitOutcomeUnknown(err) {
		return errors.Join(err, filesdk.ErrOutcomeUnknown)
	}
	return err
}
