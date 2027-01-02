package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMonitorConfigDefaultAndSharedGQApp(t *testing.T) {
	settings := map[string]any{}
	get := func(k string) any { return settings[k] }
	cfg, err := loadMonitorConfig(get)
	require.NoError(t, err)
	require.False(t, cfg.postgres)
	selected, store, err := openSelectedMonitor(context.Background(), cfg, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Nil(t, store)
	settings[monitorBackendKey] = "postgres"
	_, err = loadMonitorConfig(get)
	require.ErrorContains(t, err, "settings.db.gq_app.addr")
	settings[gqAppConfigPrefix+".addr"] = "127.0.0.1"
	settings[gqAppConfigPrefix+".db"] = "gq_app"
	settings[gqAppConfigPrefix+".user"] = "fixture"
	settings[gqAppConfigPrefix+".pwd"] = "synthetic password"
	settings[gqAppConfigPrefix+".sslmode"] = "disable"
	settings["settings.db.monitor.db"] = "legacy_monitor"
	settings["settings.db.telegram.db"] = "legacy_telegram"
	settings[uploadMetadataBackendKey] = "postgres"
	cfg, err = loadMonitorConfig(get)
	require.NoError(t, err)
	require.Equal(t, "legacy_monitor", cfg.sourceDB)
	upload, err := loadUploadMetadataConfig(get)
	require.NoError(t, err)
	require.Equal(t, "legacy_telegram", upload.sourceDB)
	require.Equal(t, upload.dsn, cfg.dsn)
	settings[gqAppConfigPrefix+".sslmode"] = "prefer"
	_, err = loadMonitorConfig(get)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "synthetic password")
	settings[monitorBackendKey] = "unknown"
	_, err = loadMonitorConfig(get)
	require.ErrorContains(t, err, "must be mongo or postgres")
}
