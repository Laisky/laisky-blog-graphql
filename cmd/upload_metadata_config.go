package cmd

import (
	"context"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
)

const uploadMetadataBackendKey = "settings.db.telegram.upload_files_backend"
const gqAppConfigPrefix = "settings.db.gq_app"
const gqAppAddrField = "addr"
const gqAppPasswordField = "pwd"
const gqAppUserField = "user"
const uploadMetadataPostgresBackend = "postgres"

type uploadMetadataConfig struct {
	postgres      bool
	dsn, sourceDB string
}

// loadUploadMetadataConfig selects Mongo unless explicitly configured otherwise.
// A PostgreSQL selection needs the dedicated GraphQL app database and an
// explicit transport policy. Errors contain configuration field names only.
func loadUploadMetadataConfig(get configGetter) (uploadMetadataConfig, error) {
	return loadGQAppBackendConfig(get, uploadMetadataBackendKey, "settings.db.telegram.db", "upload metadata")
}

// One explicit gq_app database configuration for selected domain stores.
func loadGQAppBackendConfig(get configGetter, backendKey, sourceKey, purpose string) (uploadMetadataConfig, error) {
	var cfg uploadMetadataConfig
	raw, ok := mcpDatabaseScalar(get(backendKey))
	if !ok {
		return cfg, errors.New(backendKey + " must be a string")
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "mongo":
		return cfg, nil
	case uploadMetadataPostgresBackend:
		cfg.postgres = true
	default:
		return cfg, errors.New(backendKey + " must be mongo or postgres")
	}
	vals := map[string]string{}
	for _, name := range []string{gqAppAddrField, "db", gqAppUserField, gqAppPasswordField, "port", "sslmode"} {
		v, ok := mcpDatabaseScalar(get(gqAppConfigPrefix + "." + name))
		if !ok {
			return uploadMetadataConfig{}, errors.New(gqAppConfigPrefix + "." + name + " must be a scalar")
		}
		if name != gqAppPasswordField {
			v = strings.TrimSpace(v)
		}
		vals[name] = v
	}
	for _, name := range []string{gqAppAddrField, "db", gqAppUserField, "sslmode"} {
		if vals[name] == "" {
			return uploadMetadataConfig{}, errors.New(gqAppConfigPrefix + "." + name + " required for PostgreSQL " + purpose)
		}
	}
	switch vals["sslmode"] {
	case "disable", "require", "verify-ca", "verify-full":
	default:
		return uploadMetadataConfig{}, errors.New(gqAppConfigPrefix + ".sslmode must be explicit disable, require, verify-ca or verify-full")
	}
	port := 5432
	if vals["port"] != "" {
		n, e := strconv.Atoi(vals["port"])
		if e != nil || n < 1 || n > 65535 {
			return uploadMetadataConfig{}, errors.New(gqAppConfigPrefix + ".port must be valid")
		}
		port = n
	}
	source, ok := mcpDatabaseScalar(get(sourceKey))
	if !ok || strings.TrimSpace(source) == "" {
		return uploadMetadataConfig{}, errors.New(sourceKey + " required for " + purpose + " source seal")
	}
	host := strings.TrimPrefix(strings.TrimSuffix(vals[gqAppAddrField], "]"), "[")
	u := url.URL{Scheme: uploadMetadataPostgresBackend, Host: net.JoinHostPort(host, strconv.Itoa(port)), Path: "/" + vals["db"], RawPath: "/" + url.PathEscape(vals["db"]), User: url.UserPassword(vals[gqAppUserField], vals[gqAppPasswordField])}
	q := u.Query()
	q.Set("sslmode", vals["sslmode"])
	q.Set("timezone", "UTC")
	u.RawQuery = q.Encode()
	cfg.dsn = u.String()
	cfg.sourceDB = strings.TrimSpace(source)
	return cfg, nil
}

// openUploadMetadata verifies the explicit selected backend; never creates
// tables or silently falls back on a failed PostgreSQL seal.
func openUploadMetadata(ctx context.Context, cfg uploadMetadataConfig) (*dao.PostgresUploadMetadata, error) {
	if !cfg.postgres {
		return nil, nil //nolint:nilnil // legacy Mongo mode intentionally has no PostgreSQL store
	}
	store, e := dao.OpenPostgresUploadMetadata(ctx, cfg.dsn)
	if e != nil {
		return nil, e
	}
	if e = store.CheckSeal(ctx, cfg.sourceDB); e != nil {
		store.Close()
		return nil, e
	}
	return store, nil
}

func validateUploadMetadataConfig(get configGetter, errs *[]string) {
	if _, e := loadUploadMetadataConfig(get); e != nil {
		appendValidationErrorf(errs, "%s", e.Error())
	}
}
