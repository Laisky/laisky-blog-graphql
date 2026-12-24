package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	general "github.com/Laisky/laisky-blog-graphql/internal/web/general/controller"
	twitter "github.com/Laisky/laisky-blog-graphql/internal/web/twitter/controller"
	"github.com/Laisky/laisky-blog-graphql/library/auth"
	"github.com/Laisky/laisky-blog-graphql/library/config"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
	"github.com/Laisky/laisky-blog-graphql/library/log"

	"github.com/Laisky/errors/v2"
	gconfig "github.com/Laisky/go-config/v2"
	gutils "github.com/Laisky/go-utils/v6"
	gcmd "github.com/Laisky/go-utils/v6/cmd"
	glog "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/spf13/cobra"
)

var rootCMD = &cobra.Command{
	Use:   "laisky-blog-graphql",
	Short: "laisky-blog-graphql",
	Long:  `graphql API service for laisky`,
	Args:  gcmd.NoExtraArgs,
}

func initialize(ctx context.Context, cmd *cobra.Command) error {
	if err := gconfig.Shared.BindPFlags(cmd.Flags()); err != nil {
		return errors.Wrap(err, "bind pflags")
	}

	if err := setupSettings(ctx); err != nil {
		return errors.Wrap(err, "setup settings")
	}
	setupLogger(ctx)
	setupLibrary(ctx)
	setupModules(ctx)

	return nil
}

func setupModules(ctx context.Context) {
	// blog.Initialize(ctx)
	// Twitter and general initialization can run in parallel
	// Both are independent and don't depend on each other
	var wg sync.WaitGroup

	wg.Go(func() {
		twitter.Initialize(ctx)
	})

	wg.Go(func() {
		general.Initialize(ctx)
	})

	wg.Wait()
}

func setupLibrary(_ context.Context) {
	if err := auth.Initialize([]byte(gconfig.Shared.GetString("settings.secret"))); err != nil {
		log.Logger.Panic("init jwt", zap.Error(err))
	}

	if err := jwt.Initialize([]byte(gconfig.Shared.GetString("settings.secret"))); err != nil {
		log.Logger.Panic("setup jwt", zap.Error(err))
	}
}

func setupSettings(_ context.Context) error {
	// Preserve the legacy CLI-only startup debug behavior for configurations
	// that do not explicitly set debug in the environment.
	debugMode := gconfig.Shared.GetBool("debug")
	cfgPath := gconfig.Shared.GetString("config")
	if err := config.LoadStartup(cfgPath); err != nil {
		return errors.Wrap(err, "load startup configuration")
	}
	if hasStartupDebugEnv() {
		debugMode = gconfig.Shared.GetBool("debug")
	}
	if debugMode {
		fmt.Println("run in debug mode")
		gconfig.Shared.Set("log-level", "debug")
	} else {
		fmt.Println("run in prod mode")
	}
	gutils.SetInternalClock(100 * time.Millisecond)
	return nil
}

// hasStartupDebugEnv recognizes a raw or JSON debug override without reading
// or exposing its value. Explicitly changed flags still take precedence.
func hasStartupDebugEnv() bool {
	for _, item := range os.Environ() {
		name, _, _ := strings.Cut(item, "=")
		suffix, ok := strings.CutPrefix(name, config.EnvPrefix+"_")
		if ok && (strings.EqualFold(suffix, "debug") || strings.EqualFold(suffix, "_debug")) {
			return true
		}
	}
	return false
}

func setupLogger(ctx context.Context) {
	// log
	alertPusher, err := glog.NewAlert(
		ctx,
		gconfig.Shared.GetString("settings.logger.push_api"),
		glog.WithAlertType(gconfig.Shared.GetString("settings.logger.alert_type")),
		glog.WithAlertToken(gconfig.Shared.GetString("settings.logger.push_token")),
		glog.WithAlertMaxMessageBytes(1<<20),
	)
	if err != nil {
		log.Logger.Panic("create AlertPusher", zap.Error(err))
	}

	log.Logger = log.Logger.WithOptions(
		zap.WrapCore(func(core zapcore.Core) zapcore.Core {
			return zapcore.NewTee(core, log.WebDiagnosticAlertCore(alertPusher))
		}),
	).Named(log.ServiceLoggerScope)

	lvl := gconfig.Shared.GetString("log-level")
	if err := log.Logger.ChangeLevel(glog.Level(lvl)); err != nil {
		log.Logger.Panic("change log level", zap.Error(err), zap.String("level", lvl))
	}
}

func init() {
	rootCMD.PersistentFlags().Bool("debug", false, "run in debug mode")
	rootCMD.PersistentFlags().Bool("dry", false, "run in dry mode")
	rootCMD.PersistentFlags().String("listen", "localhost:8080", "like `localhost:8080`")
	rootCMD.PersistentFlags().StringP("config", "c", "/etc/laisky-blog-graphql/settings.yml", "config file path (empty for environment-only configuration)")
	rootCMD.PersistentFlags().String("log-level", "info", "`debug/info/error`")
	rootCMD.PersistentFlags().StringSliceP("tasks", "t", []string{},
		"which tasks want to runnning, like\n ./main -t t1,t2,heartbeat")
	rootCMD.PersistentFlags().Int("heartbeat", 60, "heartbeat seconds")
}

// Execute execute root command
func Execute() {
	if err := rootCMD.Execute(); err != nil {
		glog.Shared.Panic("start", zap.Error(err))
	}
}
