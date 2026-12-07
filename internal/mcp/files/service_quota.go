package files

import (
	"context"
	"database/sql"

	errors "github.com/Laisky/errors/v2"
)

// tenantUsage counts live physical entries once, including @DEFAULT, and does
// not count logical overlay views, tombstones, versions or search outbox rows.
type tenantUsage struct {
	bytes int64
	files int64
}

func (s *Service) readTenantUsage(ctx context.Context, q sqlQueryer, tenant, owner string) (tenantUsage, error) {
	var usage tenantUsage
	err := q.QueryRowContext(ctx, rebindSQL(`SELECT COALESCE(SUM(size), 0), COUNT(*)
		FROM mcp_files WHERE apikey_hash = ? AND deleted = FALSE AND system_owner = ?`, s.isPostgres),
		tenant, owner).Scan(&usage.bytes, &usage.files)
	return usage, errors.Wrap(err, "read live FileIO tenant usage")
}

// admitTenantUsage refuses growth above a satisfied ceiling or in an already
// exceeded dimension while letting legacy users reduce their usage in place.
func (s *Service) admitTenantUsage(before, after tenantUsage) error {
	return admitUsage(before, after, tenantUsage{bytes: s.settings.MaxTenantBytes, files: s.settings.MaxTenantFiles})
}

func admitUsage(before, after, limit tenantUsage) error {
	if after.bytes > max(before.bytes, limit.bytes) {
		recordFileIOAdmissionRefusal("tenant_quota")
		return NewError(ErrCodeQuotaExceeded, "tenant active file storage quota exceeded", false)
	}
	if after.files > max(before.files, limit.files) {
		recordFileIOAdmissionRefusal("tenant_quota")
		return NewError(ErrCodeQuotaExceeded, "tenant active file count quota exceeded", false)
	}
	return nil
}

func (s *Service) admitIndividualSize(existing *File, size int64) error {
	limit := s.settings.MaxFileBytes
	if existing != nil {
		limit = max(limit, existing.Size)
	}
	return ValidateFileSize(size, limit)
}

// admitOrdinaryWrite runs with the same tenant mutation lock as atomic
// FileIO. A replacing or reducing write does not need a quota scan.
func (s *Service) admitOrdinaryWrite(ctx context.Context, tx *sql.Tx, tenant, owner string, existing *File, size int64) error {
	delta := tenantUsage{bytes: size, files: 1}
	if existing != nil {
		delta = tenantUsage{bytes: size - existing.Size}
	}
	if delta.bytes <= 0 && delta.files <= 0 {
		return nil
	}
	if scope, ok := ctx.Value(pageIndexScopeKey{}).(pageIndexScope); ok && owner == PageIndexSystemOwner && tenant == pageIndexStorageIdentity {
		before, err := s.readPageIndexTenantUsage(ctx, tx, scope.tenant)
		if err != nil {
			return errors.WithStack(err)
		}
		return admitUsage(before, tenantUsage{bytes: before.bytes + delta.bytes, files: before.files + delta.files}, s.pageIndexLimit)
	}
	before, err := s.readTenantUsage(ctx, tx, tenant, owner)
	if err != nil {
		return errors.WithStack(err)
	}
	return s.admitTenantUsage(before, tenantUsage{bytes: before.bytes + delta.bytes, files: before.files + delta.files})
}
