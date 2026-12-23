// Package config contains all the configuration used in the application.
package config

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/Laisky/laisky-blog-graphql/library/log"

	"github.com/Laisky/errors/v2"

	gconfig "github.com/Laisky/go-config/v2"
	"github.com/Laisky/zap"
)

const (
	// EnvPrefix is the application-specific configuration environment prefix.
	EnvPrefix = "LAISKY_BLOG_GRAPHQL"

	testConfigEnvKey      = "LAISKY_BLOG_TEST_CONFIG"
	testConfigDefaultPath = "../../docs/example/config/settings.yml"
)

// LoadFromFile loads configuration from cfgPath and stores the base directory for later lookups.
func LoadFromFile(cfgPath string) {
	gconfig.Shared.Set("cfg_dir", filepath.Dir(cfgPath))
	if err := gconfig.Shared.LoadFromFile(cfgPath); err != nil {
		log.Logger.Panic("load configuration",
			zap.Error(err),
			zap.String("config", cfgPath))
	}

	log.Logger.Info("load configuration",
		zap.String("config", cfgPath))
}

// LoadStartup loads the selected file with environment overrides. An explicit
// empty path selects environment-only configuration. Existing non-empty paths
// remain mandatory, and cfg_dir retains the file's directory (or "." without a file).
func LoadStartup(cfgPath string) error {
	gconfig.Shared.Set("cfg_dir", filepath.Dir(cfgPath))
	if cfgPath == "" {
		if err := gconfig.LoadFromEnv(gconfig.Shared, EnvPrefix); err != nil {
			return errors.Wrap(err, "load environment configuration")
		}
		log.Logger.Info("load environment configuration", zap.String("prefix", EnvPrefix))
		return nil
	}
	if err := gconfig.Shared.LoadFromFile(cfgPath, gconfig.WithEnvPrefix(EnvPrefix)); err != nil {
		return errors.Wrap(err, "load configuration file and environment")
	}
	log.Logger.Info("load configuration", zap.String("config", cfgPath))
	return nil
}

// LoadTest loads configuration for tests from an overrideable path.
// It first respects LAISKY_BLOG_TEST_CONFIG and falls back to docs/example config within the repo.
func LoadTest() {
	if cfgPath := os.Getenv(testConfigEnvKey); cfgPath != "" {
		LoadFromFile(cfgPath)
		return
	}

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		log.Logger.Panic("resolve test config path")
	}

	LoadFromFile(filepath.Clean(filepath.Join(filepath.Dir(file), testConfigDefaultPath)))
}
