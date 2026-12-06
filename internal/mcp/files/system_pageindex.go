package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"

	errors "github.com/Laisky/errors/v2"
)

// PageIndexSystemOwner is the private namespace reserved for PageIndex.
const PageIndexSystemOwner = "pageindex"

const pageIndexStorageIdentity = "system:" + PageIndexSystemOwner

type pageIndexScopeKey struct{}

type pageIndexScope struct {
	tenant         string
	storageProject string
}

// PageIndexStorageProject preserves the existing on-disk project key. Never
// use it as a tenant key: it identifies only one tenant/project pair.
func PageIndexStorageProject(auth AuthContext, project string) string {
	return pageIndexStorageProject(auth.APIKeyHash, project)
}

func pageIndexStorageProject(tenant, project string) string {
	digest := sha256.Sum256([]byte(tenant + "\x00" + project))
	return "tenant-" + hex.EncodeToString(digest[:])
}

// WithPageIndexProject scopes internal storage to an authenticated caller's
// logical project. The caller must pass server-verified auth, not request data.
func WithPageIndexProject(ctx context.Context, auth AuthContext, project string) context.Context {
	return context.WithValue(ctx, pageIndexScopeKey{}, pageIndexScope{
		tenant: auth.APIKeyHash, storageProject: PageIndexStorageProject(auth, project),
	})
}

func scopedPageIndex(ctx context.Context, project string) (pageIndexScope, error) {
	scope, _ := ctx.Value(pageIndexScopeKey{}).(pageIndexScope)
	if strings.TrimSpace(scope.tenant) == "" || strings.HasPrefix(scope.tenant, "system:") || scope.storageProject != project {
		return pageIndexScope{}, NewError(ErrCodePermissionDenied, "PageIndex requires an authenticated project scope", false)
	}
	return scope, nil
}

// associatePageIndexProject binds a project under the verified tenant lock.
// Keep the historical physical keys intact, including version and catalog IDs.
func (s *Service) associatePageIndexProject(ctx context.Context, tx *sql.Tx, scope pageIndexScope) error {
	var tenant string
	read := func() error {
		err := tx.QueryRowContext(ctx, rebindSQL(`SELECT tenant FROM mcp_pageindex_tenants WHERE storage_project = ?`, s.isPostgres), scope.storageProject).Scan(&tenant)
		return errors.Wrap(err, "verify PageIndex project association")
	}
	err := read()
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, rebindSQL(`INSERT INTO mcp_pageindex_tenants (storage_project, tenant)
			VALUES (?, ?) ON CONFLICT (storage_project) DO NOTHING`, s.isPostgres), scope.storageProject, scope.tenant)
		if err != nil {
			return errors.Wrap(err, "associate PageIndex project")
		}
		err = read()
	}
	if err != nil {
		return errors.WithStack(err)
	}
	if tenant != scope.tenant {
		return NewError(ErrCodePermissionDenied, "PageIndex project belongs to another tenant", false)
	}
	return nil
}

// claimLegacyPageIndexProject enrolls an existing unmatched project on first
// access with the verified pair. Reads of absent projects create no state.
func (s *Service) claimLegacyPageIndexProject(ctx context.Context, scope pageIndexScope) error {
	unmatched, err := s.unmatchedPageIndexProject(ctx, s.db, scope)
	if err != nil || !unmatched {
		return errors.WithStack(err)
	}
	return s.withTenantLock(ctx, scope.tenant, func(tx *sql.Tx) error {
		// A concurrent final delete may have removed the legacy project
		// between the optimistic lookup and taking the tenant lock.
		unmatched, err := s.unmatchedPageIndexProject(ctx, tx, scope)
		if err != nil || !unmatched {
			return errors.WithStack(err)
		}
		return s.associatePageIndexProject(ctx, tx, scope)
	})
}

func (s *Service) unmatchedPageIndexProject(ctx context.Context, q sqlQueryer, scope pageIndexScope) (bool, error) {
	var unmatched bool
	err := q.QueryRowContext(ctx,
		rebindSQL(`SELECT NOT EXISTS (SELECT 1 FROM mcp_pageindex_tenants WHERE storage_project = ? AND tenant = ?)
			AND EXISTS (SELECT 1 FROM mcp_files WHERE apikey_hash = ? AND project = ? AND system_owner = ? AND deleted = FALSE)`, s.isPostgres),
		scope.storageProject, scope.tenant, pageIndexStorageIdentity, scope.storageProject, PageIndexSystemOwner).Scan(&unmatched)
	return unmatched, errors.Wrap(err, "find unmatched legacy PageIndex project")
}

// forgetEmptyPageIndexProject avoids retaining quota metadata after the last
// live file is deleted. History and the deterministic physical key survive.
func (s *Service) forgetEmptyPageIndexProject(ctx context.Context, tx *sql.Tx, scope pageIndexScope) error {
	// system_owner-checked: active legacy PageIndex rows only.
	_, err := tx.ExecContext(ctx, rebindSQL(`DELETE FROM mcp_pageindex_tenants WHERE storage_project = ? AND tenant = ?
		AND NOT EXISTS (SELECT 1 FROM mcp_files WHERE apikey_hash = ? AND project = ? AND system_owner = ? AND deleted = FALSE)`, s.isPostgres),
		scope.storageProject, scope.tenant, pageIndexStorageIdentity, scope.storageProject, PageIndexSystemOwner)
	return errors.Wrap(err, "forget empty PageIndex project association")
}

// readPageIndexTenantUsage counts only this tenant's live PageIndex rows.
func (s *Service) readPageIndexTenantUsage(ctx context.Context, q sqlQueryer, tenant string) (tenantUsage, error) {
	var usage tenantUsage
	err := q.QueryRowContext(ctx, rebindSQL(`SELECT COALESCE(SUM(f.size), 0), COUNT(*)
		FROM mcp_pageindex_tenants AS p JOIN mcp_files AS f ON f.project = p.storage_project
		WHERE p.tenant = ? AND f.apikey_hash = ? AND f.system_owner = ? AND f.deleted = FALSE`, s.isPostgres),
		tenant, pageIndexStorageIdentity, PageIndexSystemOwner).Scan(&usage.bytes, &usage.files)
	return usage, errors.Wrap(err, "read live PageIndex tenant usage")
}
