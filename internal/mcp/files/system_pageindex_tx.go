package files

import (
	"context"
	"database/sql"
	"slices"

	errors "github.com/Laisky/errors/v2"
)

// PageIndexTransactionalFS is the internal transaction capability of the
// PageIndex namespace. It is not part of the public FileIO batch API.
type PageIndexTransactionalFS interface {
	UpdatePageIndex(context.Context, *Service, AuthContext, string, func(PageIndexTx) error) error
}

// PageIndexTx binds one authenticated tenant and project to a transaction.
// Its methods are only usable synchronously within UpdatePageIndex.
type PageIndexTx interface {
	Read(path string) ([]byte, error)
	Write(path string, body []byte) error
	Delete(paths []string) error
	PublishSummary(path string, in PluginSummaryInput) (bool, error)
	DeleteSource(path string, recursive bool) (DeleteResult, []string, error)
}

type pageIndexTx struct {
	ctx                     context.Context
	tx                      *sql.Tx
	svc                     *Service
	auth                    AuthContext
	project, storageProject string
	wrote                   bool
}

// UpdatePageIndex uses the same tenant lock as user-file changes, preserving
// version history and admitting net system usage after all mutations together.
func (s *systemFS) UpdatePageIndex(ctx context.Context, userFS *Service, auth AuthContext, project string, fn func(PageIndexTx) error) error {
	if s.owner != PageIndexSystemOwner || s.svc != userFS {
		return NewError(ErrCodePermissionDenied, "PageIndex requires a shared FileIO service", false)
	}
	if err := s.svc.validateAuth(auth); err != nil {
		return errors.WithStack(err)
	}
	if err := ValidateProject(project); err != nil {
		return errors.WithStack(err)
	}
	storageProject := PageIndexStorageProject(auth, project)
	ctx = contextWithSystemOwner(WithPageIndexProject(ctx, auth, project), PageIndexSystemOwner)
	return errors.WithStack(s.svc.runUserMutation(ctx, pageIndexStorageIdentity, storageProject, func(tx *sql.Tx, _ bool) error {
		scope := pageIndexScope{tenant: auth.APIKeyHash, storageProject: storageProject}
		before, err := s.svc.readPageIndexTenantUsage(ctx, tx, scope.tenant)
		if err != nil {
			return errors.WithStack(err)
		}
		page := &pageIndexTx{ctx: ctx, tx: tx, svc: s.svc, auth: auth, project: project, storageProject: storageProject}
		if err := fn(page); err != nil {
			return errors.WithStack(err)
		}
		if page.wrote {
			after, err := s.svc.readPageIndexTenantUsage(ctx, tx, scope.tenant)
			if err != nil {
				return errors.WithStack(err)
			}
			if err := admitUsage(before, after, s.svc.pageIndexLimit); err != nil {
				return errors.WithStack(err)
			}
		}
		return errors.WithStack(s.svc.forgetEmptyPageIndexProject(ctx, tx, scope))
	}))
}

// Read returns a live exact system file without an overlay or a nested lock.
func (p *pageIndexTx) Read(path string) ([]byte, error) {
	if err := checkPageIndexTxPath(path); err != nil {
		return nil, errors.WithStack(err)
	}
	file, err := p.svc.findActiveFileTx(p.ctx, p.tx, pageIndexStorageIdentity, p.storageProject, path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, NewError(ErrCodeNotFound, "system file not found", false)
	}
	if err != nil {
		return nil, errors.Wrap(err, "read PageIndex system file")
	}
	return file.Content, nil
}

// Write stages an exact system write using the ordinary versioning pipeline.
func (p *pageIndexTx) Write(path string, body []byte) error {
	if err := checkPageIndexTxPath(path); err != nil {
		return errors.WithStack(err)
	}
	size := int64(len(body))
	if err := ValidatePayloadSize(size, p.svc.settings.MaxPayloadBytes); err != nil {
		return errors.WithStack(err)
	}
	_, err := p.svc.applyWriteTx(p.ctx, p.tx, AuthContext{APIKeyHash: pageIndexStorageIdentity}, p.storageProject,
		path, body, WriteModeTruncate, 0, size, WriteOpts{SystemOwner: PageIndexSystemOwner}, false)
	if err != nil {
		return errors.Wrap(err, "write PageIndex system file")
	}
	p.wrote = true
	return nil
}

// Delete soft-deletes exact system paths, retaining their existing history.
func (p *pageIndexTx) Delete(paths []string) error {
	for _, path := range paths {
		if err := checkPageIndexTxPath(path); err != nil {
			return errors.WithStack(err)
		}
	}
	now := p.svc.clock()
	for chunk := range slices.Chunk(paths, 256) {
		if err := p.svc.softDeletePathsTx(p.ctx, p.tx, AuthContext{APIKeyHash: pageIndexStorageIdentity}, p.storageProject, chunk, now, false); err != nil {
			return errors.Wrap(err, "delete PageIndex system files")
		}
	}
	return nil
}

func checkPageIndexTxPath(path string) error {
	if path == "" {
		return NewError(ErrCodeInvalidPath, "system file path is required", false)
	}
	return errors.WithStack(ValidatePath(path))
}

// PublishSummary guards the source generation inside the publication lock.
func (p *pageIndexTx) PublishSummary(path string, in PluginSummaryInput) (bool, error) {
	if err := checkPageIndexTxPath(path); err != nil {
		return false, errors.WithStack(err)
	}
	published, err := p.svc.publishPluginSummaryTx(p.ctx, p.tx, p.auth, p.project, path, in)
	return published, errors.WithStack(err)
}

// DeleteSource applies ordinary preconditions and delete semantics. Returned
// paths identify active targets and any retained legacy sources for orphan cleanup.
func (p *pageIndexTx) DeleteSource(path string, recursive bool) (DeleteResult, []string, error) {
	if err := checkPageIndexTxPath(path); err != nil {
		return DeleteResult{}, nil, errors.WithStack(err)
	}
	ctx := contextWithSystemOwner(p.ctx, "")
	overlay := overlayApplies(ctx, p.project)
	conditions := filePreconditionsFromContext(ctx, p.auth, p.project, path, FileOperationDelete)
	if err := p.svc.checkVersionTx(ctx, p.tx, p.auth, p.project, path, conditions.ExpectedVersion, false, overlay); err != nil {
		return DeleteResult{}, nil, errors.WithStack(err)
	}
	targets, err := p.svc.deleteTargetsTx(ctx, p.tx, p.auth.APIKeyHash, p.project, path, recursive, overlay)
	if err != nil && !IsCode(err, ErrCodeNotFound) {
		return DeleteResult{}, nil, errors.WithStack(err)
	}
	paths := []string{path}
	if recursive && (len(targets) != 1 || targets[0].Path != path) {
		paths, err = p.retainedSourcePaths(ctx, path)
		if err != nil {
			return DeleteResult{}, nil, errors.WithStack(err)
		}
	}
	for _, target := range targets {
		paths = append(paths, target.Path)
	}
	layers, grouped := groupPathsByProject(targets)
	now := p.svc.clock()
	for _, layer := range layers {
		if err := p.svc.softDeletePathsTx(ctx, p.tx, p.auth, layer, grouped[layer], now, true); err != nil {
			return DeleteResult{}, nil, errors.Wrap(err, "delete PageIndex source files")
		}
	}
	return DeleteResult{DeletedCount: len(targets)}, paths, nil
}

func (p *pageIndexTx) retainedSourcePaths(ctx context.Context, path string) ([]string, error) {
	below, args := belowPathSQL("path", path)
	params := append([]any{p.auth.APIKeyHash, p.project, ""}, args...)
	rows, err := p.tx.QueryContext(ctx, rebindSQL("SELECT DISTINCT path FROM mcp_files WHERE apikey_hash = ? AND project = ? AND system_owner = ? AND deleted = TRUE AND "+below,
		p.svc.isPostgres), params...)
	if err != nil {
		return nil, errors.Wrap(err, "find retained PageIndex sources")
	}
	defer func() { _ = rows.Close() }()
	paths := []string{path}
	for rows.Next() {
		var source string
		if err := rows.Scan(&source); err != nil {
			return nil, errors.Wrap(err, "read retained PageIndex source path")
		}
		paths = append(paths, source)
	}
	return paths, errors.Wrap(rows.Err(), "scan retained PageIndex source paths")
}
