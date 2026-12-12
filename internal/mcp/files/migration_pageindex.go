package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"

	errors "github.com/Laisky/errors/v2"
)

// migratePageIndexTenants adds accounting metadata only. Source rows and their
// history provide verified project pairs; matching is forward hashing, not
// guessing or reversing old catalog keys. Never rewrite a stored file.
func migratePageIndexTenants(ctx context.Context, tx *sql.Tx, postgres bool) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS mcp_pageindex_tenants (storage_project TEXT PRIMARY KEY, tenant TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_pageindex_tenants_tenant ON mcp_pageindex_tenants (tenant, storage_project)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return errors.Wrap(err, "initialize PageIndex tenant accounting")
		}
	}
	var legacyExists bool
	err := tx.QueryRowContext(ctx, rebindSQL(`SELECT EXISTS (SELECT 1 FROM mcp_files
		WHERE apikey_hash = ? AND system_owner = ? AND deleted = FALSE)`, postgres),
		legacyPageIndexIdentity, legacyPageIndexOwner).Scan(&legacyExists)
	if err != nil || !legacyExists {
		return errors.Wrap(err, "check for legacy PageIndex files")
	}
	if !postgres {
		return backfillSQLitePageIndexTenants(ctx, tx)
	}
	// system_owner-checked: user ownership evidence and legacy rows use distinct fixed owner predicates.
	_, err = tx.ExecContext(ctx, `WITH pairs AS (
		SELECT apikey_hash, project FROM mcp_files WHERE system_owner = '' AND apikey_hash <> ''
		UNION
		SELECT apikey_hash, project FROM mcp_file_versions WHERE system_owner = '' AND apikey_hash <> ''
	), keys AS (
		SELECT apikey_hash, 'tenant-' || encode(sha256(convert_to(apikey_hash,'UTF8') || decode('00','hex') || convert_to(project,'UTF8')),'hex') AS storage_project
		FROM pairs WHERE apikey_hash NOT LIKE 'system:%'
	)
	INSERT INTO mcp_pageindex_tenants (storage_project, tenant)
	SELECT k.storage_project, k.apikey_hash FROM keys AS k
	WHERE EXISTS (SELECT 1 FROM mcp_files AS f
		WHERE f.apikey_hash = $1 AND f.project = k.storage_project AND f.system_owner = $2 AND f.deleted = FALSE)
	ON CONFLICT (storage_project) DO NOTHING`, legacyPageIndexIdentity, legacyPageIndexOwner)
	return errors.Wrap(err, "backfill PageIndex tenant associations")
}

// backfillSQLitePageIndexTenants uses the same hash with a bounded keyset page
// because SQLite does not provide PostgreSQL's built-in SHA-256 function.
func backfillSQLitePageIndexTenants(ctx context.Context, tx *sql.Tx) error {
	const pageSize = 256
	var tenant, project string
	for {
		// system_owner-checked: user-owned evidence only; includes deletions and versions.
		rows, err := tx.QueryContext(ctx, `SELECT apikey_hash, project FROM (
			SELECT apikey_hash, project FROM mcp_files WHERE system_owner = ''
			UNION SELECT apikey_hash, project FROM mcp_file_versions WHERE system_owner = ''
		) WHERE apikey_hash NOT LIKE 'system:%' AND apikey_hash <> ''
		AND (apikey_hash, project) > (?, ?) ORDER BY apikey_hash, project LIMIT ?`, tenant, project, pageSize)
		if err != nil {
			return errors.Wrap(err, "list SQLite PageIndex ownership evidence")
		}
		page, err := readPageIndexOwnerPairs(rows)
		if err != nil {
			return errors.WithStack(err)
		}
		for _, pair := range page {
			tenant, project = pair[0], pair[1]
			key := pageIndexStorageProject(tenant, project)
			// system_owner-checked: only an exact legacy PageIndex namespace can be associated.
			if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_pageindex_tenants (storage_project, tenant)
				SELECT ?, ? WHERE EXISTS (SELECT 1 FROM mcp_files WHERE apikey_hash = ? AND project = ? AND system_owner = ? AND deleted = FALSE)
				ON CONFLICT (storage_project) DO NOTHING`, key, tenant, legacyPageIndexIdentity, key, legacyPageIndexOwner); err != nil {
				return errors.Wrap(err, "backfill SQLite PageIndex tenant association")
			}
		}
		if len(page) < pageSize {
			return nil
		}
	}
}

func readPageIndexOwnerPairs(rows *sql.Rows) ([][2]string, error) {
	defer func() { _ = rows.Close() }()
	var pairs [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return nil, errors.Wrap(err, "read SQLite PageIndex ownership evidence")
		}
		pairs = append(pairs, pair)
	}
	return pairs, errors.Wrap(rows.Err(), "iterate SQLite PageIndex ownership evidence")
}

// These identifiers and the hash format belong to the historical version-4 migration.
const legacyPageIndexOwner = "pageindex"
const legacyPageIndexIdentity = "system:" + legacyPageIndexOwner

func pageIndexStorageProject(tenant, project string) string {
	digest := sha256.Sum256([]byte(tenant + "\x00" + project))
	return "tenant-" + hex.EncodeToString(digest[:])
}
