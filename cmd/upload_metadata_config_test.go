package cmd

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestUploadMetadataConfigDefaultsAndExplicitSelection(t *testing.T) {
	settings := map[string]any{}
	get := func(k string) any { return settings[k] }
	cfg, e := loadUploadMetadataConfig(get)
	require.NoError(t, e)
	require.False(t, cfg.postgres)
	store, e := openUploadMetadata(context.Background(), cfg)
	require.NoError(t, e)
	require.Nil(t, store)
	settings[uploadMetadataBackendKey] = "postgres"
	_, e = loadUploadMetadataConfig(get)
	require.ErrorContains(t, e, "settings.db.gq_app.addr")
	settings[gqAppConfigPrefix+".addr"] = "127.0.0.1"
	settings[gqAppConfigPrefix+".db"] = "gq_app"
	settings[gqAppConfigPrefix+".user"] = "receipt writer"
	settings[gqAppConfigPrefix+".pwd"] = " x ' \\ @:/ "
	settings[gqAppConfigPrefix+".sslmode"] = "disable"
	settings[gqAppConfigPrefix+".port"] = "15432"
	settings["settings.db.telegram.db"] = "legacy_telegram"
	cfg, e = loadUploadMetadataConfig(get)
	require.NoError(t, e)
	require.True(t, cfg.postgres)
	require.Equal(t, "legacy_telegram", cfg.sourceDB)
	parsed, e := pgxpool.ParseConfig(cfg.dsn)
	require.NoError(t, e)
	require.Equal(t, "127.0.0.1", parsed.ConnConfig.Host)
	require.Equal(t, uint16(15432), parsed.ConnConfig.Port)
	require.Equal(t, "receipt writer", parsed.ConnConfig.User)
	require.Equal(t, settings[gqAppConfigPrefix+".pwd"], parsed.ConnConfig.Password)
	require.Equal(t, "gq_app", parsed.ConnConfig.Database)
	for _, value := range []string{"prefer", "invalid", ""} {
		settings[gqAppConfigPrefix+".sslmode"] = value
		_, e = loadUploadMetadataConfig(get)
		require.Error(t, e)
		require.NotContains(t, e.Error(), " x ' ")
	}
	settings[gqAppConfigPrefix+".sslmode"] = "disable"
	settings[gqAppConfigPrefix+".port"] = "-1"
	_, e = loadUploadMetadataConfig(get)
	require.ErrorContains(t, e, "port")
	settings[uploadMetadataBackendKey] = "unknown"
	_, e = loadUploadMetadataConfig(get)
	require.ErrorContains(t, e, "must be mongo or postgres")
}
