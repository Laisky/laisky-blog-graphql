package files

import (
	"context"
	"database/sql"
	"strings"

	errors "github.com/Laisky/errors/v2"
	logSDK "github.com/Laisky/go-utils/v6/log"

	"github.com/Laisky/laisky-blog-graphql/library/db/sql/kv"
)

// systemOwnerTables enumerates every mcp_files-family table that carries a
// system_owner column under proposal §2.6.3.
var systemOwnerTables = []string{
	tableMcpFiles, tableMcpFileChunks, "mcp_file_chunk_embeddings",
	"mcp_file_chunk_bm25", tableMcpFileIndexJobs, "mcp_file_versions",
}

// migrateFileSchema applies every numbered step after the recorded version from
// inside the startup migration transaction. RunMigrations skips this entire
// function after success.
func migrateFileSchema(ctx context.Context, db *sql.Tx, logger logSDK.Logger, isPostgres bool, from int64) error {
	if from < 1 {
		if err := migrateFileBaseline(ctx, db, logger, isPostgres); err != nil {
			return errors.WithStack(err)
		}
	}
	// Step 2: encrypted credential envelopes for the index worker live in the
	// shared kv table, so they commit with file rows and need no Redis.
	if from < 2 {
		if err := kv.CreateTable(ctx, db); err != nil {
			return errors.Wrap(err, "create credential envelope table")
		}
	}
	// Step 3: the opaque credential reference is new even on databases that
	// already have the envelope table. Existing outbox rows remain usable
	// with an empty reference; their legacy TTL envelopes are never guessed.
	if from < 3 {
		if isPostgres {
			if _, err := db.ExecContext(ctx, `ALTER TABLE mcp_file_index_jobs ADD COLUMN IF NOT EXISTS credential_id VARCHAR(64) NOT NULL DEFAULT ''`); err != nil {
				return errors.Wrap(err, "add index job credential ID")
			}
		} else if err := applyAddColumnIfMissing(ctx, db, tableMcpFileIndexJobs, "credential_id",
			`ALTER TABLE mcp_file_index_jobs ADD COLUMN credential_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return errors.WithStack(err)
		}
	}
	if from < 4 {
		return migratePageIndexTenants(ctx, db, isPostgres)
	}
	return nil
}

// migrateFileBaseline applies schema step 1: the file tables, their indexes and
// the revision schema.
func migrateFileBaseline(ctx context.Context, db *sql.Tx, logger logSDK.Logger, isPostgres bool) error {
	if err := ensureVectorExtension(ctx, db, logger, isPostgres); err != nil {
		return errors.WithStack(err)
	}
	for _, stmt := range migrationTableStatements(isPostgres) {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return errors.Wrap(err, "create mcp files tables")
		}
	}
	if err := applySystemOwnerColumns(ctx, db, isPostgres); err != nil {
		return errors.WithStack(err)
	}
	if err := applySkipRAGIndexColumn(ctx, db, isPostgres); err != nil {
		return errors.WithStack(err)
	}
	if err := applyFileSummaryColumns(ctx, db, isPostgres); err != nil {
		return errors.WithStack(err)
	}
	statements := []string{}
	if isPostgres {
		statements = []string{
			`CREATE UNIQUE INDEX IF NOT EXISTS uq_mcp_files_active ON mcp_files (apikey_hash, project, path) WHERE deleted = FALSE`,
			`CREATE INDEX IF NOT EXISTS idx_mcp_files_prefix ON mcp_files (apikey_hash, project, path text_pattern_ops) WHERE deleted = FALSE`,
			`CREATE INDEX IF NOT EXISTS idx_mcp_files_deleted_at ON mcp_files (deleted_at) WHERE deleted = TRUE`,
			`CREATE INDEX IF NOT EXISTS idx_mcp_file_chunks_prefix ON mcp_file_chunks (apikey_hash, project, file_path text_pattern_ops)`,
			`CREATE INDEX IF NOT EXISTS idx_mcp_file_index_jobs_pending ON mcp_file_index_jobs (status, available_at, id)`,
			`CREATE INDEX IF NOT EXISTS idx_mcp_file_versions_path ON mcp_file_versions (apikey_hash, project, path, created_at DESC)`,
		}
	}
	for _, stmt := range statements {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return errors.Wrap(err, "create index")
		}
	}
	for _, stmt := range systemOwnerIndexStatements() {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return errors.Wrap(err, "create system_owner index")
		}
	}
	return applyFileRevisionMigration(ctx, db, isPostgres)
}

// applySystemOwnerColumns adds the system_owner column on every mcp_files-family
// table. The migration is idempotent across Postgres and SQLite per §3.7.
func applySystemOwnerColumns(ctx context.Context, db migrationExecutor, isPostgres bool) error {
	for _, table := range systemOwnerTables {
		if isPostgres {
			stmt := `ALTER TABLE ` + table + ` ADD COLUMN IF NOT EXISTS system_owner TEXT NOT NULL DEFAULT ''`
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				return errors.Wrapf(err, "add system_owner column on %s", table)
			}
			continue
		}
		if err := applyAddColumnIfMissing(ctx, db, table, "system_owner",
			`ALTER TABLE `+table+` ADD COLUMN system_owner TEXT NOT NULL DEFAULT ''`); err != nil {
			return errors.Wrapf(err, "add system_owner column on %s", table)
		}
	}
	return nil
}

// applySkipRAGIndexColumn adds mcp_files.skip_rag_index to honor WriteOpts.SkipRAGIndex
// per §2.6.1. The flag is denormalized only on mcp_files; index workers consult it
// before enqueuing jobs.
func applySkipRAGIndexColumn(ctx context.Context, db migrationExecutor, isPostgres bool) error {
	if isPostgres {
		stmt := `ALTER TABLE mcp_files ADD COLUMN IF NOT EXISTS skip_rag_index BOOLEAN NOT NULL DEFAULT FALSE`
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return errors.Wrap(err, "add skip_rag_index column on mcp_files")
		}
		return nil
	}
	return applyAddColumnIfMissing(ctx, db, tableMcpFiles, "skip_rag_index",
		`ALTER TABLE mcp_files ADD COLUMN skip_rag_index BOOLEAN NOT NULL DEFAULT 0`)
}

// fileSummaryColumnSpec describes one additive column for the file-summary feature
// (docs/proposals/file_search_file_summaries.md §5.1). Types differ per engine.
type fileSummaryColumnSpec struct {
	table      string
	column     string
	pgType     string
	sqliteType string
}

// fileSummaryColumns are the additive, idempotent columns introduced by the
// file-level summary contract. All defaults are constant for SQLite ADD COLUMN.
var fileSummaryColumns = []fileSummaryColumnSpec{
	{tableMcpFiles, "content_hash", requiredHashColumn, requiredTextColumn},
	{tableMcpFiles, "file_summary", requiredTextColumn, requiredTextColumn},
	{tableMcpFiles, "summary_content_hash", requiredHashColumn, requiredTextColumn},
	{tableMcpFiles, "summary_word_count", "INTEGER NOT NULL DEFAULT 0", "INTEGER NOT NULL DEFAULT 0"},
	{tableMcpFiles, "summary_source", "VARCHAR(32) NOT NULL DEFAULT ''", requiredTextColumn},
	{tableMcpFiles, "summary_model", "VARCHAR(128) NOT NULL DEFAULT ''", requiredTextColumn},
	{tableMcpFiles, "summary_prompt_version", requiredHashColumn, requiredTextColumn},
	{tableMcpFiles, "summary_generation_key", requiredHashColumn, requiredTextColumn},
	{tableMcpFiles, "summary_status", "VARCHAR(16) NOT NULL DEFAULT 'pending'", "TEXT NOT NULL DEFAULT 'pending'"},
	{tableMcpFiles, "summary_updated_at", "TIMESTAMPTZ", "DATETIME"},
	{tableMcpFiles, "summary_error_code", requiredHashColumn, requiredTextColumn},
	{tableMcpFileChunks, "file_content_hash", requiredHashColumn, requiredTextColumn},
	{tableMcpFileIndexJobs, "content_hash", requiredHashColumn, requiredTextColumn},
	{tableMcpFileIndexJobs, "last_error_code", requiredHashColumn, requiredTextColumn},
	{tableMcpFileIndexJobs, "summary_generation_key", requiredHashColumn, requiredTextColumn},
}

// applyFileSummaryColumns adds the file-summary columns idempotently on Postgres and SQLite.
func applyFileSummaryColumns(ctx context.Context, db migrationExecutor, isPostgres bool) error {
	for _, c := range fileSummaryColumns {
		if isPostgres {
			stmt := `ALTER TABLE ` + c.table + ` ADD COLUMN IF NOT EXISTS ` + c.column + ` ` + c.pgType
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				return errors.Wrapf(err, "add %s.%s column", c.table, c.column)
			}
			continue
		}
		ddl := `ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.column + ` ` + c.sqliteType
		if err := applyAddColumnIfMissing(ctx, db, c.table, c.column, ddl); err != nil {
			return errors.Wrapf(err, "add %s.%s column", c.table, c.column)
		}
	}
	return nil
}

// applyAddColumnIfMissing probes SQLite's schema before adding an absent column.
func applyAddColumnIfMissing(ctx context.Context, db migrationExecutor, table, column, ddl string) error {
	exists, err := sqliteColumnExists(ctx, db, table, column)
	if err != nil {
		return errors.Wrapf(err, "probe %s.%s", table, column)
	}
	if exists {
		return nil
	}
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return errors.Wrapf(err, "add column %s.%s", table, column)
	}
	return nil
}

// sqliteColumnExists returns true when PRAGMA table_info reports the column.
func sqliteColumnExists(ctx context.Context, db migrationExecutor, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, errors.Wrap(err, "pragma table_info")
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, errors.Wrap(err, "scan pragma row")
		}
		if name == column {
			return true, nil
		}
	}
	return false, errors.WithStack(rows.Err())
}

// systemOwnerIndexStatements returns the supporting indexes for system_owner predicates.
func systemOwnerIndexStatements() []string {
	return []string{
		`CREATE INDEX IF NOT EXISTS mcp_files_system_owner_idx ON mcp_files (system_owner, apikey_hash, project, path)`,
		`CREATE INDEX IF NOT EXISTS mcp_file_chunks_system_owner_idx ON mcp_file_chunks (system_owner, apikey_hash, project, file_path)`,
		`CREATE INDEX IF NOT EXISTS mcp_file_index_jobs_system_owner_idx ON mcp_file_index_jobs (system_owner, status, available_at)`,
		`CREATE INDEX IF NOT EXISTS mcp_file_versions_system_owner_idx ON mcp_file_versions (system_owner, apikey_hash, project, path, created_at DESC)`,
	}
}

// migrationTableStatements returns CREATE TABLE statements for supported databases.
func migrationTableStatements(isPostgres bool) []string {
	if isPostgres {
		return []string{
			`CREATE TABLE IF NOT EXISTS mcp_files (
				id BIGSERIAL PRIMARY KEY,
				apikey_hash VARCHAR(64) NOT NULL,
				project VARCHAR(128) NOT NULL,
				path VARCHAR(1024) NOT NULL,
				content BYTEA NOT NULL,
				size BIGINT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL,
				deleted BOOLEAN NOT NULL DEFAULT FALSE,
				deleted_at TIMESTAMPTZ
			)`,
			`CREATE TABLE IF NOT EXISTS mcp_file_chunks (
				id BIGSERIAL PRIMARY KEY,
				apikey_hash VARCHAR(64) NOT NULL,
				project VARCHAR(128) NOT NULL,
				file_path VARCHAR(1024) NOT NULL,
				chunk_index INTEGER NOT NULL,
				start_byte BIGINT NOT NULL,
				end_byte BIGINT NOT NULL,
				chunk_content TEXT NOT NULL,
				content_hash VARCHAR(64) NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL,
				last_served_at TIMESTAMPTZ
			)`,
			`CREATE TABLE IF NOT EXISTS mcp_file_chunk_embeddings (
				chunk_id BIGINT PRIMARY KEY,
				embedding vector(1536) NOT NULL,
				model VARCHAR(128) NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS mcp_file_chunk_bm25 (
				chunk_id BIGINT PRIMARY KEY,
				tokens JSONB NOT NULL,
				token_count INTEGER NOT NULL,
				tokenizer VARCHAR(64) NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS mcp_file_index_jobs (
				id BIGSERIAL PRIMARY KEY,
				apikey_hash VARCHAR(64) NOT NULL,
				project VARCHAR(128) NOT NULL,
				file_path VARCHAR(1024) NOT NULL,
				operation VARCHAR(16) NOT NULL,
				file_updated_at TIMESTAMPTZ,
				status VARCHAR(16) NOT NULL,
				retry_count INTEGER NOT NULL,
				available_at TIMESTAMPTZ NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS mcp_file_versions (
				id BIGSERIAL PRIMARY KEY,
				apikey_hash VARCHAR(64) NOT NULL,
				project VARCHAR(128) NOT NULL,
				path VARCHAR(1024) NOT NULL,
				content BYTEA NOT NULL,
				size BIGINT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				source_file_id BIGINT
			)`,
		}
	}
	return []string{
		`CREATE TABLE IF NOT EXISTS mcp_files (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			apikey_hash TEXT NOT NULL,
			project TEXT NOT NULL,
			path TEXT NOT NULL,
			content BLOB NOT NULL,
			size INTEGER NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			deleted BOOLEAN NOT NULL DEFAULT FALSE,
			deleted_at DATETIME
		)`,
		`CREATE TABLE IF NOT EXISTS mcp_file_chunks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			apikey_hash TEXT NOT NULL,
			project TEXT NOT NULL,
			file_path TEXT NOT NULL,
			chunk_index INTEGER NOT NULL,
			start_byte INTEGER NOT NULL,
			end_byte INTEGER NOT NULL,
			chunk_content TEXT NOT NULL,
			content_hash TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			last_served_at DATETIME
		)`,
		`CREATE TABLE IF NOT EXISTS mcp_file_chunk_embeddings (
			chunk_id INTEGER PRIMARY KEY,
			embedding TEXT NOT NULL,
			model TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS mcp_file_chunk_bm25 (
			chunk_id INTEGER PRIMARY KEY,
			tokens TEXT NOT NULL,
			token_count INTEGER NOT NULL,
			tokenizer TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS mcp_file_index_jobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			apikey_hash TEXT NOT NULL,
			project TEXT NOT NULL,
			file_path TEXT NOT NULL,
			operation TEXT NOT NULL,
			file_updated_at DATETIME,
			status TEXT NOT NULL,
			retry_count INTEGER NOT NULL,
			available_at DATETIME NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS mcp_file_versions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			apikey_hash TEXT NOT NULL,
			project TEXT NOT NULL,
			path TEXT NOT NULL,
			content BLOB NOT NULL,
			size INTEGER NOT NULL,
			created_at DATETIME NOT NULL,
			source_file_id INTEGER
		)`,
	}
}

// ensureVectorExtension creates the pgvector extension when available. A savepoint
// keeps the optional legacy-name fallback usable inside the migration transaction.
func ensureVectorExtension(ctx context.Context, db migrationExecutor, logger logSDK.Logger, isPostgres bool) error {
	if db == nil {
		return errors.New("sql db is nil")
	}
	if !isPostgres {
		return nil
	}
	_, transactional := db.(*sql.Tx)
	if transactional {
		if _, err := db.ExecContext(ctx, "SAVEPOINT fileio_vector_extension"); err != nil {
			return errors.Wrap(err, "savepoint vector extension")
		}
	}
	if _, err := db.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS vector"); err != nil {
		if !shouldFallbackToPgvector(err) {
			return errors.Wrap(err, "create vector extension")
		}
		if transactional {
			if _, rollbackErr := db.ExecContext(ctx, "ROLLBACK TO SAVEPOINT fileio_vector_extension"); rollbackErr != nil {
				return errors.Wrap(rollbackErr, "rollback vector extension attempt")
			}
		}
		if logger != nil {
			logger.Debug("pgvector extension unavailable under name 'vector', retrying with legacy name")
		}
		if _, execErr := db.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS pgvector"); execErr != nil {
			return errors.Wrap(execErr, "create pgvector extension")
		}
	}
	if transactional {
		if _, err := db.ExecContext(ctx, "RELEASE SAVEPOINT fileio_vector_extension"); err != nil {
			return errors.Wrap(err, "release vector extension savepoint")
		}
	}
	return nil
}

// shouldFallbackToPgvector checks whether the error indicates a legacy extension name.
func shouldFallbackToPgvector(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "extension \"vector\"") && strings.Contains(msg, "not") && strings.Contains(msg, "available")
}
