package files

import (
	"context"
	"crypto/rand"
	"database/sql"

	errors "github.com/Laisky/errors/v2"
)

// migrateAtomicFileIO is a separate, additive Postgres feature migration. Keeping
// it out of the core ledger allows older readers and writers to roll back
// safely for ordinary FileIO operations. The trigger observes their changes
// through the same longstanding mcp_files write paths.
func migrateAtomicFileIO(ctx context.Context, db *sql.DB) error {
	var present bool
	query := `SELECT EXISTS (SELECT 1 FROM pg_class
	WHERE relnamespace = current_schema()::regnamespace AND relname = 'mcp_file_atomic_config')`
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
	if present {
		return errors.Wrap(tx.Commit(), "finish atomic FileIO migration check")
	}
	var original bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_class
		WHERE relnamespace = current_schema()::regnamespace AND relname = 'mcp_file_atomic_receipts')`).Scan(&original); err != nil {
		return errors.Wrap(err, "check original atomic FileIO schema")
	}
	if !original {
		for _, statement := range atomicSchemaStatements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return errors.Wrap(err, "install atomic FileIO schema")
			}
		}
	}
	for _, statement := range atomicBoundStatements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return errors.Wrap(err, "install atomic FileIO metadata bounds")
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return errors.Wrap(err, "generate atomic revision signing key")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_file_atomic_config (id, signing_key) VALUES (TRUE, $1)`, key); err != nil {
		return errors.Wrap(err, "initialize atomic revision signing key")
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

var atomicBoundStatements = []string{
	// Quiesce legacy mutations while installing the counters and swapping the
	// existing trigger implementation. These locks end at migration commit.
	`LOCK TABLE mcp_files IN SHARE ROW EXCLUSIVE MODE`,
	`LOCK TABLE mcp_file_atomic_receipts IN SHARE ROW EXCLUSIVE MODE`,
	`CREATE TABLE mcp_file_atomic_config (
		id BOOLEAN PRIMARY KEY CHECK (id), signing_key BYTEA NOT NULL CHECK (octet_length(signing_key) = 32)
	)`,
	`CREATE TABLE mcp_file_atomic_tenants (
		apikey_hash TEXT PRIMARY KEY, epoch BIGINT NOT NULL DEFAULT 1 CHECK (epoch > 0),
		clock_count BIGINT NOT NULL DEFAULT 0 CHECK (clock_count >= 0),
		receipt_count BIGINT NOT NULL DEFAULT 0 CHECK (receipt_count >= 0)
	)`,
	// These are fixed protocol policy in production. Integration tests can
	// substitute smaller limits or a deterministic clock in their own schemas.
	`CREATE FUNCTION mcp_file_atomic_clock_limit() RETURNS BIGINT
		LANGUAGE SQL IMMUTABLE AS 'SELECT 100000::bigint'`,
	`CREATE FUNCTION mcp_file_atomic_receipt_limit() RETURNS BIGINT
		LANGUAGE SQL IMMUTABLE AS 'SELECT 50000::bigint'`,
	`CREATE FUNCTION mcp_file_atomic_now() RETURNS TIMESTAMPTZ
		LANGUAGE SQL STABLE AS 'SELECT statement_timestamp()'`,
	`ALTER TABLE mcp_file_atomic_receipts
		ADD COLUMN created_at TIMESTAMPTZ NOT NULL DEFAULT mcp_file_atomic_now(),
		ADD COLUMN expires_at TIMESTAMPTZ NOT NULL DEFAULT (mcp_file_atomic_now() + INTERVAL '168 hours'),
		ADD COLUMN protocol_version SMALLINT NOT NULL DEFAULT 0`,
	`CREATE INDEX mcp_file_atomic_receipts_tenant_expiry ON mcp_file_atomic_receipts (apikey_hash, expires_at)`,
	`CREATE INDEX mcp_file_atomic_receipts_expiry ON mcp_file_atomic_receipts (expires_at)`,
	`INSERT INTO mcp_file_atomic_tenants (apikey_hash, clock_count)
		SELECT apikey_hash, count(*) FROM mcp_file_atomic_clocks GROUP BY apikey_hash`,
	`INSERT INTO mcp_file_atomic_tenants (apikey_hash, receipt_count)
		SELECT apikey_hash, count(*) FROM mcp_file_atomic_receipts GROUP BY apikey_hash
		ON CONFLICT (apikey_hash) DO UPDATE SET receipt_count = EXCLUDED.receipt_count`,
	`DELETE FROM mcp_file_atomic_clocks AS c USING mcp_file_atomic_tenants AS t
		WHERE c.apikey_hash = t.apikey_hash AND t.clock_count > mcp_file_atomic_clock_limit()`,
	`UPDATE mcp_file_atomic_tenants SET epoch = epoch + 1, clock_count = 0
		WHERE clock_count > mcp_file_atomic_clock_limit()`,
	`CREATE OR REPLACE FUNCTION mcp_file_touch_atomic_clock(holder TEXT, layer TEXT, name TEXT)
	RETURNS void LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
	DECLARE
		paths TEXT[];
		used BIGINT;
		needed BIGINT;
		capacity BIGINT := mcp_file_atomic_clock_limit();
	BEGIN
		IF left(name, 1) IS DISTINCT FROM '/' THEN RETURN; END IF;
		WITH split AS (SELECT string_to_array(substring(name FROM 2), '/') AS parts)
		SELECT array_agg('/' || array_to_string(parts[1:n], '/') ORDER BY n) INTO paths
		FROM split, generate_series(1, cardinality(parts)) AS p(n);
		IF coalesce(cardinality(paths), 0) = 0 THEN RETURN; END IF;

		INSERT INTO mcp_file_atomic_tenants (apikey_hash) VALUES (holder) ON CONFLICT DO NOTHING;
		SELECT clock_count INTO STRICT used FROM mcp_file_atomic_tenants WHERE apikey_hash = holder FOR UPDATE;
		SELECT count(*) INTO needed FROM unnest(paths) AS p(path)
		WHERE NOT EXISTS (SELECT FROM mcp_file_atomic_clocks AS c
			WHERE c.apikey_hash = holder AND c.project = layer AND c.path = p.path);

		IF used + needed > capacity THEN
			DELETE FROM mcp_file_atomic_clocks WHERE apikey_hash = holder;
			UPDATE mcp_file_atomic_tenants SET epoch = epoch + 1, clock_count = 0 WHERE apikey_hash = holder;
			-- Older writers might use a path deeper than our entire (test)
			-- capacity. Invalidate old snapshots but don't reject cleanup.
			IF cardinality(paths) > capacity THEN RETURN; END IF;
			needed := cardinality(paths);
		END IF;
		INSERT INTO mcp_file_atomic_clocks AS c (apikey_hash, project, path, object_revision, subtree_revision)
		SELECT holder, layer, path, CASE WHEN path = name THEN 1 ELSE 0 END, 1
		FROM unnest(paths) AS p(path)
		ON CONFLICT (apikey_hash, project, path) DO UPDATE SET
			object_revision = c.object_revision + EXCLUDED.object_revision,
			subtree_revision = c.subtree_revision + 1;
		IF needed <> 0 THEN
			UPDATE mcp_file_atomic_tenants SET clock_count = clock_count + needed WHERE apikey_hash = holder;
		END IF;
	END $$`,
	`CREATE FUNCTION mcp_file_count_atomic_receipt() RETURNS trigger
	LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
	BEGIN
		IF TG_OP = 'INSERT' THEN
			-- The old protocol can still read retained receipts. Its new
			-- unsealed commits must not proceed once expiry/pruning starts,
			-- even if an older atomic handler remains reachable.
			IF NEW.protocol_version <> 1 THEN
				RAISE EXCEPTION USING ERRCODE = '23514', MESSAGE = 'atomic FileIO writer upgrade required';
			END IF;
			INSERT INTO mcp_file_atomic_tenants (apikey_hash, receipt_count) VALUES (NEW.apikey_hash, 1)
			ON CONFLICT (apikey_hash) DO UPDATE
				SET receipt_count = mcp_file_atomic_tenants.receipt_count + 1;
		ELSE
			UPDATE mcp_file_atomic_tenants SET receipt_count = receipt_count - 1
				WHERE apikey_hash = OLD.apikey_hash;
		END IF;
		RETURN NULL;
	END $$`,
	`CREATE TRIGGER mcp_file_count_atomic_receipt
		AFTER INSERT OR DELETE ON mcp_file_atomic_receipts FOR EACH ROW
		EXECUTE FUNCTION mcp_file_count_atomic_receipt()`,
}
