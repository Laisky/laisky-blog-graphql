package files

import (
	"context"
	"database/sql"

	errors "github.com/Laisky/errors/v2"
)

// migrateAtomicFileIO is a separate, additive Postgres feature migration. Keeping
// it out of the core ledger allows older readers and writers to roll back
// safely; the trigger observes their mutations using the same longstanding
// mcp_files write paths. No existing rows are rewritten or backfilled.
func migrateAtomicFileIO(ctx context.Context, db *sql.DB) error {
	var present bool
	query := `SELECT EXISTS (SELECT 1 FROM pg_class
	WHERE relnamespace = current_schema()::regnamespace AND relname = 'mcp_file_atomic_receipts')`
	if err := db.QueryRowContext(ctx, query).Scan(&present); err != nil {
		return errors.Wrap(err, "check atomic FileIO schema")
	}
	if present {
		return nil
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return errors.Wrap(err, "begin atomic FileIO migration")
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(4606287, hashtext(current_schema()))`); err != nil {
		return errors.Wrap(err, "lock atomic FileIO migration")
	}
	if err := tx.QueryRowContext(ctx, query).Scan(&present); err != nil {
		return errors.Wrap(err, "recheck atomic FileIO schema")
	}
	if !present {
		for _, statement := range atomicSchemaStatements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return errors.Wrap(err, "install atomic FileIO schema")
			}
		}
	}
	return errors.Wrap(tx.Commit(), "commit atomic FileIO migration")
}

var atomicSchemaStatements = []string{
	`CREATE TABLE mcp_file_atomic_clocks (
		apikey_hash TEXT NOT NULL, project TEXT NOT NULL, path TEXT NOT NULL,
		object_revision BIGINT NOT NULL, subtree_revision BIGINT NOT NULL,
		PRIMARY KEY (apikey_hash, project, path)
	)`,
	// Capture search_path at installation so updates from mixed-version processes
	// or maintenance SQL always touch the correct schema, not a shared table.
	`CREATE FUNCTION mcp_file_touch_atomic_clock(holder TEXT, layer TEXT, name TEXT)
	RETURNS void LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
	BEGIN
		WITH split AS (SELECT string_to_array(substring(name FROM 2), '/') AS parts)
		INSERT INTO mcp_file_atomic_clocks AS c (apikey_hash, project, path, object_revision, subtree_revision)
		SELECT holder, layer, '/' || array_to_string(parts[1:n], '/'),
			CASE WHEN n = cardinality(parts) THEN 1 ELSE 0 END, 1
		FROM split, generate_series(1, cardinality(parts)) AS p(n)
		WHERE left(name, 1) = '/' ORDER BY n
		ON CONFLICT (apikey_hash, project, path) DO UPDATE SET
			object_revision = c.object_revision + EXCLUDED.object_revision,
			subtree_revision = c.subtree_revision + 1;
	END $$`,
	`CREATE FUNCTION mcp_file_track_atomic_clock() RETURNS trigger
	LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
	BEGIN
		IF TG_OP = 'INSERT' THEN
			IF NOT NEW.deleted AND NEW.system_owner = '' THEN
				PERFORM mcp_file_touch_atomic_clock(NEW.apikey_hash, NEW.project, NEW.path);
			END IF;
		ELSIF TG_OP = 'DELETE' THEN
			IF NOT OLD.deleted AND OLD.system_owner = '' THEN
				PERFORM mcp_file_touch_atomic_clock(OLD.apikey_hash, OLD.project, OLD.path);
			END IF;
		ELSIF (NEW.apikey_hash, NEW.project, NEW.path, NEW.system_owner)
			IS DISTINCT FROM (OLD.apikey_hash, OLD.project, OLD.path, OLD.system_owner) THEN
			IF NOT OLD.deleted AND OLD.system_owner = '' THEN
				PERFORM mcp_file_touch_atomic_clock(OLD.apikey_hash, OLD.project, OLD.path);
			END IF;
			IF NOT NEW.deleted AND NEW.system_owner = '' THEN
				PERFORM mcp_file_touch_atomic_clock(NEW.apikey_hash, NEW.project, NEW.path);
			END IF;
		ELSIF NEW.system_owner = '' AND (NOT OLD.deleted OR NOT NEW.deleted) THEN
			PERFORM mcp_file_touch_atomic_clock(NEW.apikey_hash, NEW.project, NEW.path);
		END IF;
		RETURN NULL;
	END $$`,
	`CREATE TRIGGER mcp_file_track_atomic_clock
		AFTER INSERT OR DELETE OR UPDATE OF content, path, deleted, apikey_hash, project, system_owner
		ON mcp_files FOR EACH ROW EXECUTE FUNCTION mcp_file_track_atomic_clock()`,
	// Only the terminal outcome and operation digest are stored, not user data.
	`CREATE TABLE mcp_file_atomic_receipts (
		apikey_hash TEXT NOT NULL, project TEXT NOT NULL, request_id TEXT NOT NULL,
		digest TEXT NOT NULL, PRIMARY KEY (apikey_hash, project, request_id)
	)`,
}
