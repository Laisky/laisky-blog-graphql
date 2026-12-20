package files

import (
	"context"

	errors "github.com/Laisky/errors/v2"
)

type storageUsage struct {
	Bytes int64 `json:"bytes"`
	Files int64 `json:"files"`
}

type usageSummary struct {
	Tenant  storageUsage  `json:"tenant"`
	Project *storageUsage `json:"project,omitempty"`
}

// readUsageSummary uses the quota namespace and a single read snapshot, without
// retrieving file content, enumerating directories, or counting inherited files.
func (s *Service) readUsageSummary(ctx context.Context, auth AuthContext, project string) (usageSummary, error) {
	if err := s.validateAuth(auth); err != nil {
		return usageSummary{}, errors.WithStack(err)
	}
	owner := systemOwnerFromContext(ctx)
	if project == "" {
		total, err := s.readTenantUsage(ctx, s.db, auth.APIKeyHash, owner)
		return usageSummary{Tenant: storageUsage{Bytes: total.bytes, Files: total.files}}, err
	}
	var summary usageSummary
	summary.Project = &storageUsage{}
	err := s.db.QueryRowContext(ctx, rebindSQL(`SELECT COALESCE(SUM(size), 0), COUNT(*),
		COALESCE(SUM(CASE WHEN project = ? THEN size ELSE 0 END), 0),
		COUNT(CASE WHEN project = ? THEN 1 END)`+liveTenantFiles, s.isPostgres),
		project, project, auth.APIKeyHash, owner).
		Scan(&summary.Tenant.Bytes, &summary.Tenant.Files, &summary.Project.Bytes, &summary.Project.Files)
	return summary, errors.Wrap(err, "read live FileIO usage summary")
}
