package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	gconfig "github.com/Laisky/go-config/v2"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func settingsConfigFixture(t *testing.T, path string, args ...string) gconfig.Config {
	t.Helper()
	oldShared, oldS := gconfig.Shared, gconfig.S
	cfg := gconfig.New()
	gconfig.Shared, gconfig.S = cfg, cfg
	t.Cleanup(func() { gconfig.Shared, gconfig.S = oldShared, oldS })
	flags := pflag.NewFlagSet("startup", pflag.ContinueOnError)
	flags.String("config", path, "")
	flags.String("listen", "localhost:8080", "")
	flags.String("log-level", "info", "")
	flags.Bool("debug", false, "")
	flags.StringSlice("tasks", nil, "")
	require.NoError(t, flags.Parse(args))
	require.NoError(t, cfg.BindPFlags(flags))
	return cfg
}

func settingsFileFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.yml")
	require.NoError(t, os.WriteFile(path, []byte(`listen: file:8080
log-level: error
debug: true
settings:
  secret: fixture-secret
  db:
    redis:
      db: 2
      addr: localhost:6379
  web:
    sites:
      blog:
        host: example.invalid
`), 0600))
	return path
}

func TestStartupConfigurationFileEnvAndExplicitFlag(t *testing.T) {
	path := settingsFileFixture(t)
	cfg := settingsConfigFixture(t, path, "--listen=flag:8080")
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__SECRET", "env-fixture")
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__DB__REDIS__DB", "4")
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__WEB__SITES__BLOG__HOST", "env.invalid")
	t.Setenv("LAISKY_BLOG_GRAPHQL_LISTEN", "env:8080")
	require.NoError(t, setupSettings(context.Background()))
	require.Equal(t, "flag:8080", cfg.GetString("listen"))
	require.Equal(t, "env-fixture", cfg.GetString("settings.secret"))
	require.Equal(t, 4, cfg.GetInt("settings.db.redis.db"))
	require.Equal(t, "localhost:6379", cfg.GetString("settings.db.redis.addr"))
	require.Equal(t, "env.invalid", cfg.GetString("settings.web.sites.blog.host"))
	require.Equal(t, filepath.Dir(path), cfg.GetString("cfg_dir"))
	require.Equal(t, "error", cfg.GetString("log-level"), "file-only debug must not alter legacy logging")
}

func TestStartupConfigurationEnvironmentOnly(t *testing.T) {
	cfg := settingsConfigFixture(t, "", "--debug=false")
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__SECRET", "env-only-fixture")
	t.Setenv("LAISKY_BLOG_GRAPHQL_LISTEN", "env:8080")
	t.Setenv("LAISKY_BLOG_GRAPHQL__TASKS", `["heartbeat","telegram"]`)
	t.Setenv("LAISKY_BLOG_GRAPHQL__SETTINGS__MCP__TOOLS__FILE_IO__ENABLED", "true")
	t.Setenv("LAISKY_BLOG_GRAPHQL_DEBUG", "true")
	t.Setenv("UNRELATED_SETTINGS__SECRET", "must-not-be-loaded")
	require.NoError(t, setupSettings(context.Background()))
	require.Equal(t, "env-only-fixture", cfg.GetString("settings.secret"))
	require.Equal(t, "env:8080", cfg.GetString("listen"))
	require.Equal(t, []string{"heartbeat", "telegram"}, cfg.GetStringSlice("tasks"))
	require.True(t, cfg.GetBool("settings.mcp.tools.file_io.enabled"))
	require.False(t, cfg.GetBool("debug"))
	require.Equal(t, "info", cfg.GetString("log-level"))
	require.Equal(t, ".", cfg.GetString("cfg_dir"))
	require.NoError(t, validateStartupConfigWithGetter(cfg.Get))
}

func TestStartupConfigurationEnvDebugPreservesFlagBehavior(t *testing.T) {
	cfg := settingsConfigFixture(t, settingsFileFixture(t))
	t.Setenv("LAISKY_BLOG_GRAPHQL__debug", "true")
	require.NoError(t, setupSettings(context.Background()))
	require.Equal(t, "debug", cfg.GetString("log-level"))
}

func TestStartupConfigurationFileStillRequired(t *testing.T) {
	cfg := settingsConfigFixture(t, filepath.Join(t.TempDir(), "missing.yml"))
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__SECRET", "synthetic-secret")
	err := setupSettings(context.Background())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "synthetic-secret")
	require.Empty(t, cfg.GetString("settings.secret"))
}

func TestStartupConfigurationMalformedEnvironmentRefused(t *testing.T) {
	settingsConfigFixture(t, "")
	t.Setenv("LAISKY_BLOG_GRAPHQL__SETTINGS__SECRET", "{invalid-synthetic-secret")
	err := setupSettings(context.Background())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "invalid-synthetic-secret")
}

func TestStartupConfigurationStructuredDeploymentValues(t *testing.T) {
	cfg := settingsConfigFixture(t, settingsFileFixture(t), "--config=")
	t.Setenv("LAISKY_BLOG_GRAPHQL__SETTINGS__DB__AKORD__APIKEYS", `["synthetic-api-a","synthetic-api-b"]`)
	t.Setenv("LAISKY_BLOG_GRAPHQL__SETTINGS__GENERAL__LOCKS__USER_PREFIX_MAP", `{"test-user":["prefix-a","prefix-b"]}`)
	t.Setenv("LAISKY_BLOG_GRAPHQL__SETTINGS__WEB__SSO__CLIENTS", `{"ramjet-cv":{"redirect_uris":["https://example.invalid/callback"]}}`)
	t.Setenv("LAISKY_BLOG_GRAPHQL__SETTINGS__MCP__FILES__SECURITY__ENCRYPTION_KEKS", `{"1":"synthetic-key-material-not-a-real-key","2":"synthetic-key-material-new-version"}`)
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__SECRET", `-----BEGIN FIXTURE-----
line: # literal
-----END FIXTURE-----`)
	require.NoError(t, setupSettings(context.Background()))
	require.Equal(t, ".", cfg.GetString("cfg_dir"), "explicit --config= overrides the file path")
	require.Equal(t, []string{"synthetic-api-a", "synthetic-api-b"}, cfg.GetStringSlice("settings.db.akord.apikeys"))
	require.Equal(t, []string{"prefix-a", "prefix-b"}, cfg.GetStringSlice("settings.general.locks.user_prefix_map.test-user"))
	require.Equal(t, []string{"https://example.invalid/callback"}, cfg.GetStringSlice("settings.web.sso.clients.ramjet-cv.redirect_uris"))
	require.Equal(t, "synthetic-key-material-not-a-real-key", cfg.GetString("settings.mcp.files.security.encryption_keks.1"))
	require.Equal(t, "synthetic-key-material-new-version", cfg.GetString("settings.mcp.files.security.encryption_keks.2"))
	require.Equal(t, `-----BEGIN FIXTURE-----
line: # literal
-----END FIXTURE-----`, cfg.GetString("settings.secret"))
	require.Empty(t, cfg.GetString("settings.db.redis.addr"), "file contents must not load with explicit empty path")
}

func TestStartupConfigurationInvalidValueRedacted(t *testing.T) {
	cfg := settingsConfigFixture(t, "")
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__DB__REDIS__DB", "private-invalid-fixture")
	require.NoError(t, setupSettings(context.Background()))
	err := validateStartupConfigWithGetter(cfg.Get)
	require.ErrorContains(t, err, "settings.db.redis.db")
	require.NotContains(t, err.Error(), "private-invalid-fixture")
}

func TestStartupConfigurationLegacyFileDebugFlag(t *testing.T) {
	path := settingsFileFixture(t)
	cfg := settingsConfigFixture(t, path, "--debug")
	require.NoError(t, setupSettings(context.Background()))
	require.Equal(t, "debug", cfg.GetString("log-level"))
	require.Equal(t, "file:8080", cfg.GetString("listen"))
	require.Equal(t, filepath.Dir(path), cfg.GetString("cfg_dir"))
}
