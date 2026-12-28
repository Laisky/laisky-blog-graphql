package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Laisky/errors/v2"
	gconfig "github.com/Laisky/go-config/v2"
	gutils "github.com/Laisky/go-utils/v6"
	gcmd "github.com/Laisky/go-utils/v6/cmd"
	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/redis/go-redis/v9"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpmemory "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory"
	mcpplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugin"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/web"
	blogCtl "github.com/Laisky/laisky-blog-graphql/internal/web/blog/controller"
	blogDao "github.com/Laisky/laisky-blog-graphql/internal/web/blog/dao"
	blogModel "github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogOneAPI "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	blogSvc "github.com/Laisky/laisky-blog-graphql/internal/web/blog/service"
	telegramCtl "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/controller"
	telegramDao "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
	telegramModel "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/model"
	telegramSvc "github.com/Laisky/laisky-blog-graphql/internal/web/telegram/service"
	mongodb "github.com/Laisky/laisky-blog-graphql/library/db/mongo"
	rlibs "github.com/Laisky/laisky-blog-graphql/library/db/redis"
	"github.com/Laisky/laisky-blog-graphql/library/log"
	"github.com/Laisky/laisky-blog-graphql/library/memlimit"
	searchlib "github.com/Laisky/laisky-blog-graphql/library/search"
	"github.com/Laisky/laisky-blog-graphql/library/search/firecrawl"
	"github.com/Laisky/laisky-blog-graphql/library/search/google"
	"github.com/Laisky/laisky-blog-graphql/library/search/serpgoogle"
)

var apiCMD = &cobra.Command{
	Use:   "api",
	Short: "api",
	Long:  `graphql API service for laisky`,
	Args:  gcmd.NoExtraArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runAPIWithLogging(ctx, func(ctx context.Context) error {
			if err := initialize(ctx, cmd); err != nil {
				return err
			}
			return runAPI(ctx)
		})
	},
}

// init registers the api subcommand on the root command.
func init() {
	rootCMD.AddCommand(apiCMD)
}

//nolint:gocognit,maintidx,contextcheck // large but straightforward initialization sequence; service constructors do not accept context
func runAPI(ctx context.Context) error {
	logger := log.Logger.Named("api")
	startTime := time.Now()
	if err := validateStartupConfig(); err != nil {
		return errors.Wrap(err, "validate startup configuration")
	}
	if limit := memlimit.SetGoSoftLimitFromContainer(memlimit.DefaultSoftLimitRatio); limit > 0 {
		logger.Info("set the Go soft memory limit from the container memory limit; set GOMEMLIMIT to choose another value or GOMEMLIMIT=off to disable it",
			zap.Int64("gomemlimit_bytes", limit))
	}

	arweaveClient, err := configuredArdrive(gconfig.S.Get, gconfig.S.GetString)
	if err != nil {
		return errors.Wrap(err, "configure Arweave wallet")
	}
	minioCli, err := minio.New(
		gconfig.S.GetString("settings.arweave.s3.endpoint"),
		&minio.Options{
			Creds: credentials.NewStaticV4(
				gconfig.S.GetString("settings.arweave.s3.access_key"),
				gconfig.S.GetString("settings.arweave.s3.secret"),
				"",
			),
			Secure: true,
		},
	)
	if err != nil {
		return errors.Wrap(err, "new minio client")
	}

	var args web.ResolverArgs

	// setup redis (non-blocking, lazy connection)
	args.Rdb = rlibs.NewDB(&redis.Options{
		Addr: gconfig.S.GetString("settings.db.redis.addr"),
		DB:   gconfig.S.GetInt("settings.db.redis.db"),
	})

	// ============================================================
	// Parallel database initialization using errgroup
	// ============================================================
	var (
		monitorDB       mongodb.DB
		telegramDB      mongodb.DB
		blogDB          mongodb.DB
		mcpStoresOpened *mcpStores
		oneAPIDB        *gorm.DB
		dbMutex         sync.Mutex
	)
	// Stop MCP workers before closing their pools, including on partial startup failure.
	ctx, stopServices := context.WithCancel(ctx)
	defer func() {
		stopServices()
		if closeErr := mcpStoresOpened.Close(); closeErr != nil {
			logger.Warn("close MCP postgres pools", zap.Error(closeErr))
		}
	}()

	userStore := strings.ToLower(strings.TrimSpace(gconfig.S.GetString("settings.web.sso.user_store")))
	if userStore == "" {
		userStore = ssoUserStoreMongo
	}

	logger.Debug("starting parallel database initialization")
	dbInitStart := time.Now()

	eg, egCtx := errgroup.WithContext(ctx)

	// MongoDB: monitor
	eg.Go(func() error {
		db, err := telegramModel.NewMonitorDB(egCtx)
		if err != nil {
			return errors.Wrap(err, "new monitor db")
		}
		dbMutex.Lock()
		monitorDB = db
		dbMutex.Unlock()
		return nil
	})

	// OneAPI SQL database: authoritative SSO user store when explicitly enabled.
	if userStore == ssoUserStoreOneAPI {
		eg.Go(func() error {
			db, err := blogOneAPI.NewDB(egCtx, loadOneAPIDBOptions())
			if err != nil {
				return errors.Wrap(err, "connect authoritative oneapi user database")
			}
			dbMutex.Lock()
			oneAPIDB = db
			dbMutex.Unlock()
			return nil
		})
	}

	// MongoDB: telegram
	eg.Go(func() error {
		db, err := telegramModel.NewTelegramDB(egCtx)
		if err != nil {
			return errors.Wrap(err, "new telegram db")
		}
		dbMutex.Lock()
		telegramDB = db
		dbMutex.Unlock()
		return nil
	})

	// MongoDB: blog
	eg.Go(func() error {
		db, err := blogModel.NewDB(egCtx)
		if err != nil {
			return errors.Wrap(err, "new blog db")
		}
		dbMutex.Lock()
		blogDB = db
		dbMutex.Unlock()
		return nil
	})

	// PostgreSQL: MCP database. An absent group leaves MCP storage off; a
	// configured one must come up, or startup fails.
	mcpDatabase, mcpConfigErr := loadMCPDatabaseConfig(gconfig.S.Get)
	if mcpConfigErr != nil {
		return errors.Wrap(mcpConfigErr, "load MCP database configuration")
	}
	if mcpDatabase.Configured {
		eg.Go(func() error {
			stores, err := openMCPStores(egCtx, mcpDatabase.Dial)
			if err != nil {
				return err
			}
			dbMutex.Lock()
			mcpStoresOpened = stores
			dbMutex.Unlock()
			return nil
		})
	}

	// Wait for all database connections
	if err := eg.Wait(); err != nil {
		return errors.Wrap(err, "parallel database initialization failed")
	}
	if oneAPIDB != nil {
		sqlDB, dbErr := oneAPIDB.DB()
		if dbErr != nil {
			return errors.Wrap(dbErr, "get oneapi sql database for shutdown")
		}
		defer func() {
			if closeErr := sqlDB.Close(); closeErr != nil {
				logger.Warn("close oneapi database", zap.Error(closeErr))
			}
		}()
	}
	logger.Info("parallel database initialization completed",
		zap.Duration("duration", time.Since(dbInitStart)))

	// ============================================================
	// Service initialization (depends on database connections)
	// ============================================================
	serviceInitStart := time.Now()

	// Setup telegram service
	telegramStart := time.Now()
	telegramTaskRequested := gutils.Contains(gconfig.Shared.GetStringSlice("tasks"), "telegram")
	if monitorDB != nil && telegramDB != nil {
		var botToken = gconfig.Shared.GetString("settings.telegram.token")
		if os.Getenv("TELEGRAM_BOT_TOKEN") != "" {
			logger.Info("rewrite telegram bot token from env")
			botToken = os.Getenv("TELEGRAM_BOT_TOKEN")
		}

		uploadCfg, cfgErr := loadUploadMetadataConfig(gconfig.S.Get)
		if cfgErr != nil {
			return errors.Wrap(cfgErr, "load upload metadata configuration")
		}
		uploadStore, storeErr := openUploadMetadata(ctx, uploadCfg)
		if storeErr != nil {
			return errors.Wrap(storeErr, "initialize selected upload metadata store")
		}
		var receiptWriter telegramDao.UploadMetadataWriter
		if uploadStore != nil {
			receiptWriter = uploadStore
		}
		uploadDAO := telegramDao.NewUploadWithMetadata(telegramDB, arweaveClient, minioCli, receiptWriter)
		defer func() {
			// Accepted paid uploads and receipt workers may outlive cancellation.
			// Failures or timeout are a cutover blocker; do not report successful drain.
			drainCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			failures, drainErr := uploadDAO.DrainUploadMetadata(drainCtx)
			if drainErr != nil || failures != 0 {
				logger.Error("Telegram upload metadata drain incomplete", zap.Uint64("metadata_failures", failures), zap.Error(drainErr))
			} else {
				logger.Info("Telegram upload metadata drained")
			}
			if uploadStore != nil {
				uploadStore.Close()
			}
		}()
		monitorCfg, cfgErr := loadMonitorConfig(gconfig.S.Get)
		if cfgErr != nil {
			return errors.Wrap(cfgErr, "load monitor configuration")
		}
		selectedMonitor, monitorStore, storeErr := openSelectedMonitor(ctx, monitorCfg, monitorDB, uploadStore)
		if storeErr != nil {
			return errors.Wrap(storeErr, "initialize selected monitor store")
		}
		defer monitorStore.Close()
		args.TelegramSvc, err = telegramSvc.New(ctx,
			selectedMonitor,
			telegramDao.NewTelegram(telegramDB),
			uploadDAO,
			telegramDao.NewAskUserToken(monitorDB),
			botToken,
			gconfig.Shared.GetString("settings.telegram.api"),
		)
		if err != nil {
			if telegramTaskRequested {
				return errors.Wrap(err, "new telegram service (required because 'telegram' task is enabled)")
			}
			logger.Error("new telegram service (continuing because 'telegram' task is not in -t tasks)",
				zap.Error(err))
			args.TelegramSvc = nil
		} else {
			// The alert rate limiter is required for telegram alerting. When the
			// task is explicitly requested, a configuration that cannot build it
			// must abort startup instead of silently disabling alerts.
			if throttleErr := telegramCtl.ValidateTelegramThrottleConfig(ctx); throttleErr != nil {
				if telegramTaskRequested {
					return errors.Wrap(throttleErr,
						"telegram alert throttle configuration is invalid (required because 'telegram' task is enabled)")
				}
				logger.Error("telegram alert throttle configuration is invalid; telegram alerting stays disabled",
					zap.Error(throttleErr))
			}
			if mcpStoresOpened != nil {
				args.TelegramSvc.ConfigureAlertDedup(ctx, mcpStoresOpened.pgx)
			}
			args.TelegramCtl = telegramCtl.NewTelegram(ctx, args.TelegramSvc)
		}
	} else {
		if telegramTaskRequested {
			return errors.Errorf("telegram task requested but databases unavailable (monitor_nil=%v, telegram_nil=%v)",
				monitorDB == nil, telegramDB == nil)
		}
		logger.Warn("telegram service skipped due to missing database connections",
			zap.Bool("monitor_nil", monitorDB == nil),
			zap.Bool("telegram_nil", telegramDB == nil))
	}
	logger.Debug("telegram service initialization completed",
		zap.Duration("duration", time.Since(telegramStart)))

	// The scoped journal is independent of notification admission and legacy storage.
	if args.TelegramSvc != nil && mcpStoresOpened != nil {
		args.TelegramSvc.ConfigureAlertJournal(ctx, mcpStoresOpened.pgx)
	}

	// Setup blog service
	blogStart := time.Now()
	if blogDB != nil {
		blogDaoInst := blogDao.New(logger.Named("blog_dao"), blogDB, arweaveClient)
		var oneAPIRepo *blogOneAPI.Repo
		if userStore == ssoUserStoreOneAPI {
			if oneAPIDB == nil {
				return errors.New("oneapi user store selected but database is unavailable")
			}
			oneAPIRepo = blogOneAPI.New(logger.Named("oneapi_sso_repo"), oneAPIDB)
		}
		args.BlogSvc, err = blogSvc.New(ctx, logger.Named("blog_svc"), blogDaoInst, oneAPIRepo)
		if err != nil {
			return errors.Wrap(err, "new blog service")
		}
		args.BlogCtl = blogCtl.New(args.BlogSvc)
	} else {
		logger.Warn("blog service skipped due to missing database connection")
	}
	logger.Debug("blog service initialization completed",
		zap.Duration("duration", time.Since(blogStart)))

	// Setup search engines
	searchStart := time.Now()
	{
		tiers, maxRetries := buildSearchEngineTiers(logger.Named("web_search_config"))
		if len(tiers) == 0 {
			logger.Warn("no web search engines configured")
		} else {
			manager, err := searchlib.NewManager(
				tiers,
				searchlib.WithLogger(log.Logger.Named("search_manager")),
				searchlib.WithMaxRetries(maxRetries),
			)
			if err != nil {
				logger.Error("init search manager", zap.Error(err))
			} else {
				args.WebSearchProvider = manager
			}
		}
	}
	logger.Debug("search engines initialization completed",
		zap.Duration("duration", time.Since(searchStart)))

	// Setup MCP services (ask_user, call_log, user_requests, RAG)
	mcpStart := time.Now()
	ragSettings := rag.LoadSettingsFromConfig()
	args.RAGSettings = ragSettings
	filePluginSettings := mcpplugin.LoadSettingsFromConfig()
	args.MCPToolsSettings = mcp.LoadToolsSettingsFromConfig()
	if mcpStoresOpened != nil {
		services, err := initMCPServices(ctx, mcpBootstrap{
			DB:            mcpStoresOpened.db.DB,
			CallLogDB:     mcpStoresOpened.pgx,
			RAG:           ragSettings,
			Files:         files.LoadSettingsFromConfig(),
			Memory:        mcpmemory.LoadSettingsFromConfig(),
			DefaultPlugin: filePluginSettings.DefaultPlugin,
			FileIOEnabled: args.MCPToolsSettings.FileIOEnabled,
			MemoryEnabled: args.MCPToolsSettings.MemoryEnabled,
			ConfigGet:     gconfig.S.Get,
			Logger:        logger,
			Constructors:  defaultMCPServiceConstructors(),
		})
		if err != nil {
			return errors.Wrap(err, "initialize MCP services")
		}
		services.apply(&args)
	} else {
		logger.Warn("MCP services skipped: settings.db.mcp is not configured")
	}
	logger.Debug("mcp services initialization completed",
		zap.Duration("duration", time.Since(mcpStart)))

	logger.Info("service initialization completed",
		zap.Duration("duration", time.Since(serviceInitStart)))

	// MCP tools settings control which tools are enabled.
	logger.Info("loaded MCP tools settings",
		zap.Bool("web_search_enabled", args.MCPToolsSettings.WebSearchEnabled),
		zap.Bool("web_fetch_enabled", args.MCPToolsSettings.WebFetchEnabled),
		zap.Bool("ask_user_enabled", args.MCPToolsSettings.AskUserEnabled),
		zap.Bool("get_user_request_enabled", args.MCPToolsSettings.GetUserRequestEnabled),
		zap.Bool("extract_key_info_enabled", args.MCPToolsSettings.ExtractKeyInfoEnabled),
		zap.Bool("file_io_enabled", args.MCPToolsSettings.FileIOEnabled),
		zap.Bool("memory_enabled", args.MCPToolsSettings.MemoryEnabled),
	)

	logger.Info("total startup initialization completed",
		zap.Duration("total_duration", time.Since(startTime)))

	resolver := web.NewResolver(args)
	return web.RunServerContext(ctx, gconfig.Shared.GetString("listen"), resolver)
}

// buildFileCredentialProtector validates and constructs the FileIO credential protector.
// It accepts FileIO settings and returns nil when encryption is not configured, or a protector/error when configured.
func buildFileCredentialProtector(settings files.Settings) (*files.CredentialProtector, error) {
	if len(settings.Security.KEKs()) == 0 {
		return nil, nil //nolint:nilnil // nil,nil is intentional when encryption is not configured
	}

	credential, err := files.NewCredentialProtector(settings.Security)
	if err != nil {
		return nil, errors.Wrap(err, "new file credential protector")
	}

	return credential, nil
}

// configInt retrieves an integer configuration value using gconfig, falling back to def when missing or invalid.
func configInt(key string, def int) int {
	raw := gconfig.S.Get(key)
	switch value := raw.(type) {
	case nil:
		return def
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case string:
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return def
		}
		if parsed, err := strconv.Atoi(trimmed); err == nil {
			return parsed
		}
	}
	return def
}

// buildSearchEngineTiers constructs the prioritized search-engine tiers and max retry setting from configuration.
func buildSearchEngineTiers(logger logSDK.Logger) ([][]searchlib.Engine, int) {
	maxRetries := configInt("settings.websearch.max_retry", 3)
	if maxRetries < 0 {
		maxRetries = 0
	}

	buckets := make(map[int][]searchlib.Engine)

	rawEngines := toStringMap(gconfig.S.Get("settings.websearch.engines"))
	for name, value := range rawEngines {
		cfg := toStringMap(value)
		if cfg == nil {
			logger.Warn("skip search engine with invalid config", zap.String("engine", name))
			continue
		}
		if !boolFromValue(cfg["enabled"], false) {
			continue
		}

		priority := intFromValue(cfg["priority"], 1)
		if priority < 1 {
			priority = 1
		}

		engineType := stringFromValue(cfg["type"])
		if engineType == "" {
			// backward compatibility: if no type is specified, use the engine name as type
			engineType = name
		}

		engine, err := instantiateSearchEngine(name, engineType, cfg)
		if err != nil {
			logger.Error("init search engine",
				zap.String("engine", name),
				zap.String("type", engineType),
				zap.Error(err))
			continue
		}
		if engine == nil {
			logger.Warn("skip unknown search engine type",
				zap.String("engine", name),
				zap.String("type", engineType))
			continue
		}

		buckets[priority] = append(buckets[priority], engine)
	}

	if len(buckets) == 0 {
		addLegacySearchEngines(buckets, logger)
	}

	if len(buckets) == 0 {
		return nil, maxRetries
	}

	priorities := make([]int, 0, len(buckets))
	for priority := range buckets {
		priorities = append(priorities, priority)
	}
	sort.Ints(priorities)

	tiers := make([][]searchlib.Engine, 0, len(priorities))
	for _, priority := range priorities {
		tiers = append(tiers, buckets[priority])
	}

	return tiers, maxRetries
}

// instantiateSearchEngine creates a concrete search engine based on its type and raw configuration map.
// The name parameter is the user-chosen identifier for the engine instance.
func instantiateSearchEngine(name, engineType string, cfg map[string]any) (searchlib.Engine, error) { //nolint:nilnil // nil,nil signals unknown engine type to caller
	switch engineType {
	case "google":
		apiKey := stringFromValue(cfg["api_key"])
		cx := stringFromValue(cfg["cx"])
		if apiKey == "" || cx == "" {
			return nil, errors.New("missing api_key or cx")
		}
		adapter, err := searchlib.NewGoogleEngineAdapter(google.NewSearchEngine(apiKey, cx), name)
		if err != nil {
			return nil, errors.Wrap(err, "wrap google adapter")
		}
		return adapter, nil
	case "serp_google":
		apiKey := stringFromValue(cfg["api_key"])
		if apiKey == "" {
			return nil, errors.New("missing api_key")
		}
		return serpgoogle.NewSearchEngine(apiKey, serpgoogle.WithName(name)), nil
	case "firecrawl":
		apiKey := stringFromValue(cfg["api_key"])
		if apiKey == "" {
			return nil, errors.New("missing api_key")
		}
		opts := []firecrawl.Option{firecrawl.WithName(name)}
		if limit := intFromValue(cfg["limit"], 0); limit > 0 {
			opts = append(opts, firecrawl.WithLimit(limit))
		}
		return firecrawl.NewSearchEngine(apiKey, opts...), nil
	default:
		return nil, nil //nolint:nilnil // unknown engine type is not an error
	}
}

// addLegacySearchEngines populates engines using the legacy flat configuration keys when the new format is absent.
func addLegacySearchEngines(buckets map[int][]searchlib.Engine, logger logSDK.Logger) {
	apiKey := strings.TrimSpace(gconfig.S.GetString("settings.websearch.google.api_key"))
	cx := strings.TrimSpace(gconfig.S.GetString("settings.websearch.google.cx"))
	if apiKey != "" && cx != "" {
		adapter, err := searchlib.NewGoogleEngineAdapter(google.NewSearchEngine(apiKey, cx))
		if err != nil {
			logger.Error("init legacy google search adapter", zap.Error(err))
		} else {
			buckets[1] = append(buckets[1], adapter)
		}
	}

	serpKey := strings.TrimSpace(gconfig.S.GetString("settings.websearch.serp_google.api_key"))
	if serpKey != "" {
		buckets[2] = append(buckets[2], serpgoogle.NewSearchEngine(serpKey))
	}
}

// boolFromValue attempts to coerce the provided value into a boolean, returning def when conversion fails.
func boolFromValue(value any, def bool) bool {
	switch v := value.(type) {
	case nil:
		return def
	case bool:
		return v
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return def
		}
		if parsed, err := strconv.ParseBool(trimmed); err == nil {
			return parsed
		}
		if parsed, err := strconv.Atoi(trimmed); err == nil {
			return parsed != 0
		}
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	}
	return def
}

// intFromValue attempts to coerce the provided value into an integer, returning def when conversion fails.
func intFromValue(value any, def int) int {
	switch v := value.(type) {
	case nil:
		return def
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return def
		}
		if parsed, err := strconv.Atoi(trimmed); err == nil {
			return parsed
		}
	}
	return def
}

// stringFromValue coerces the provided value into a trimmed string representation.
func stringFromValue(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case fmt.Stringer:
		return strings.TrimSpace(v.String())
	case []byte:
		return strings.TrimSpace(string(v))
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

// toStringMap converts supported map structures into map[string]any for uniform processing.
func toStringMap(value any) map[string]any {
	switch v := value.(type) {
	case map[string]any:
		return v
	case map[interface{}]interface{}:
		result := make(map[string]any, len(v))
		for key, item := range v {
			result[fmt.Sprint(key)] = item
		}
		return result
	default:
		return nil
	}
}
