package cmd

import (
	"context"
	"database/sql"
	"sync"

	"github.com/Laisky/errors/v2"
	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/askuser"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/calllog"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpmemory "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory"
	mcpplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugin"
	ragplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugins/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
	"github.com/Laisky/laisky-blog-graphql/internal/web"
	"github.com/Laisky/laisky-blog-graphql/library/db/postgres"
)

// mcpStores owns the two MCP PostgreSQL pools for the life of the process:
// database/sql for the services and pgx for call logs.
type mcpStores struct {
	db  *postgres.DB
	pgx *pgxpool.Pool
}

// openMCPStores verifies the configured database within the bounded startup
// retry and creates the pgx pool, which connects lazily. Nothing is left open
// when it fails.
func openMCPStores(ctx context.Context, dial postgres.DialInfo) (*mcpStores, error) {
	db, err := postgres.NewDB(ctx, dial)
	if err != nil {
		return nil, errors.Wrap(err, "connect configured MCP postgres")
	}
	pool, err := pgxpool.New(ctx, postgres.BuildDSN(dial))
	if err != nil {
		err = errors.Wrap(err, "create MCP pgx pool")
		if closeErr := db.DB.Close(); closeErr != nil {
			err = errors.Join(err, errors.Wrap(closeErr, "close MCP postgres pool"))
		}
		return nil, err
	}
	return &mcpStores{db: db, pgx: pool}, nil
}

// Close closes both pools. Cancel the services' context first: pgxpool.Close
// waits for acquired connections, and every background pass is bounded to end
// shortly after cancellation.
func (s *mcpStores) Close() error {
	if s == nil {
		return nil
	}
	s.pgx.Close()
	return errors.Wrap(s.db.DB.Close(), "close MCP postgres pool")
}

// mcpServiceConstructors builds the database-backed MCP services. Bootstrap
// tests replace single constructors to inject faults at the bootstrap boundary.
type mcpServiceConstructors struct {
	AskUser           func(db *sql.DB, logger logSDK.Logger) (*askuser.Service, error)
	CallLog           func(db calllog.DB, logger logSDK.Logger) (*calllog.Service, error)
	UserRequests      func(db *sql.DB, logger logSDK.Logger) (*userrequests.Service, error)
	RAG               func(db *sql.DB, settings rag.Settings, logger logSDK.Logger) (*rag.Service, error)
	Files             func(ctx context.Context, db *sql.DB, settings files.Settings, logger logSDK.Logger) (*files.Service, error)
	Memory            func(db *sql.DB, plugin mcpplugin.Plugin, settings mcpmemory.Settings, logger logSDK.Logger) (*mcpmemory.Service, error)
	UserRequestImages func(ctx context.Context, svc *userrequests.Service, logger logSDK.Logger) (*userrequests.ImageManager, error)
}

// defaultMCPServiceConstructors returns the production constructors.
func defaultMCPServiceConstructors() mcpServiceConstructors {
	return mcpServiceConstructors{
		AskUser: askuser.NewService,
		CallLog: func(db calllog.DB, logger logSDK.Logger) (*calllog.Service, error) {
			return calllog.NewService(db, logger, nil)
		},
		UserRequests: func(db *sql.DB, logger logSDK.Logger) (*userrequests.Service, error) {
			return userrequests.NewService(db, logger, nil, userrequests.LoadSettingsFromConfig()) //nolint:contextcheck // service factory does not require request context
		},
		RAG: func(db *sql.DB, settings rag.Settings, logger logSDK.Logger) (*rag.Service, error) {
			// The embedding provider is not contacted here, so an unreachable
			// provider never blocks startup.
			embedder := rag.NewOpenAIEmbedder(settings.OpenAIBaseURL, settings.EmbeddingModel, nil,
				rag.WithLogger(logger.Named("rag_embedder")))
			return rag.NewService(db, embedder, rag.ParagraphChunker{}, settings, logger)
		},
		Files: func(ctx context.Context, db *sql.DB, settings files.Settings, logger logSDK.Logger) (*files.Service, error) {
			credential, err := buildFileCredentialProtector(settings)
			if err != nil {
				return nil, errors.Wrap(err, "invalid mcp files credential configuration")
			}
			embedder := rag.NewOpenAIEmbedder(settings.EmbeddingBaseURL, settings.EmbeddingModel, nil,
				rag.WithLogger(logger.Named("files_embedder")))
			rerank := files.NewCohereRerankClient(settings.Search.RerankEndpoint, settings.Search.RerankModel, settings.Search.RerankTimeout)
			return files.NewServiceWithContext(ctx, db, settings, embedder, rerank, credential, logger, nil, nil)
		},
		Memory: func(db *sql.DB, plugin mcpplugin.Plugin, settings mcpmemory.Settings, logger logSDK.Logger) (*mcpmemory.Service, error) {
			return mcpmemory.NewService(db, plugin, settings, logger, nil)
		},
		UserRequestImages: buildUserRequestImageManager,
	}
}

// mcpBootstrap is the input of initMCPServices.
type mcpBootstrap struct {
	DB            *sql.DB
	CallLogDB     calllog.DB
	RAG           rag.Settings
	Files         files.Settings
	Memory        mcpmemory.Settings
	DefaultPlugin string
	FileIOEnabled bool
	MemoryEnabled bool
	ConfigGet     configGetter
	Logger        logSDK.Logger
	Constructors  mcpServiceConstructors
}

// mcpServices are the initialized database-backed MCP services.
type mcpServices struct {
	AskUser           *askuser.Service
	CallLog           *calllog.Service
	UserRequests      *userrequests.Service
	UserRequestImages *userrequests.ImageManager
	RAG               *rag.Service
	Files             *files.Service
	FileManager       *mcpplugin.Manager
	Memory            *mcpmemory.Service
}

// initMCPServices initializes every database-backed MCP service of a configured
// MCP database, then starts their background workers on ctx.
//
// With the database configured, ask_user, user requests and call logs are
// always required: they need nothing beyond PostgreSQL, and call logs back
// billing and auditing of every tool call. FileIO is required while the
// file_io or memory tool is enabled (file_io is on by default), memory while
// the memory tool is enabled, and extract_key_info while it is enabled. An
// explicitly disabled tool keeps the previous behavior: its service failure
// is logged and that service is left out. Image attachments stay optional:
// they depend on object storage, not on PostgreSQL.
//
// A required failure returns an error, so the supervisor restarts a fresh
// bootstrap instead of serving a partial catalog. Workers start only after
// every service is built; on error the caller cancels ctx and closes the pools.
func initMCPServices(ctx context.Context, in mcpBootstrap) (*mcpServices, error) {
	logger := in.Logger
	ctors := in.Constructors
	var (
		out  mcpServices
		eg   errgroup.Group
		mu   sync.Mutex
		keep = func(set func()) { mu.Lock(); defer mu.Unlock(); set() }
	)

	eg.Go(func() error {
		svc, err := requiredService(ctors.AskUser(in.DB, logger.Named("ask_user")))
		if err != nil {
			return errors.Wrap(err, "initialize ask_user service")
		}
		keep(func() { out.AskUser = svc })
		return nil
	})
	eg.Go(func() error {
		svc, err := requiredService(ctors.CallLog(in.CallLogDB, logger.Named("call_log")))
		if err != nil {
			return errors.Wrap(err, "initialize call_log service")
		}
		keep(func() { out.CallLog = svc })
		return nil
	})
	eg.Go(func() error {
		svc, err := requiredService(ctors.UserRequests(in.DB, logger.Named("user_requests")))
		if err != nil {
			return errors.Wrap(err, "initialize user_requests service")
		}
		keep(func() { out.UserRequests = svc })
		return nil
	})
	if in.RAG.Enabled {
		eg.Go(func() error {
			svc, err := requiredService(ctors.RAG(in.DB, in.RAG, logger.Named("extract_key_info")))
			if err != nil {
				return errors.Wrap(err, "initialize extract_key_info service (settings.mcp.tools.extract_key_info.enabled is true)")
			}
			keep(func() { out.RAG = svc })
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err //nolint:wrapcheck // each goroutine already names its service
	}

	if files.LegacyConfigConfigured() {
		logger.Warn("settings.mcp.files.* is deprecated; use settings.mcp.tools.memory.plugins.rag.*")
	}
	fileIORequired := in.FileIOEnabled || in.MemoryEnabled
	if err := initMCPFileServices(ctx, in, &out); err != nil {
		if fileIORequired {
			return nil, err
		}
		logger.Warn("FileIO and memory services unavailable; continuing because the file_io and memory tools are disabled",
			zap.Error(err))
	}

	imageLogger := logger.Named("user_requests_images")
	images, err := ctors.UserRequestImages(ctx, out.UserRequests, imageLogger)
	switch {
	case errors.Is(err, userrequests.ErrImageFeatureDisabled):
	case err != nil:
		imageLogger.Warn("user_requests image support unavailable", zap.Error(err))
	default:
		out.UserRequestImages = images
	}

	// Every required service exists: start the background work.
	if out.FileManager != nil {
		if err := out.FileManager.StartAll(ctx); err != nil {
			if fileIORequired {
				return nil, errors.Wrap(err, "start file plugin manager")
			}
			logger.Warn("start file plugin manager; continuing because the file_io and memory tools are disabled",
				zap.Error(err))
		}
	}
	out.UserRequests.StartRetentionWorker(ctx)
	if out.UserRequestImages != nil {
		out.UserRequestImages.StartLifecycleController(ctx, imageLogger)
		out.UserRequests.StartImageGCWorker(ctx)
		out.UserRequests.StartImageReconcileWorker(ctx, out.UserRequestImages)
	}
	return &out, nil
}

// initMCPFileServices builds FileIO, its plugin manager and memory. Memory is
// left out with a warning when its tool is disabled and only it fails.
func initMCPFileServices(ctx context.Context, in mcpBootstrap, out *mcpServices) error {
	logger := in.Logger
	fileSvc, err := requiredService(in.Constructors.Files(ctx, in.DB, in.Files, logger.Named("mcp_files")))
	if err != nil {
		return errors.Wrap(err, "initialize FileIO service")
	}
	ragFilePlugin, err := ragplugin.New(fileSvc)
	if err != nil {
		return errors.Wrap(err, "new rag file plugin")
	}
	manager, err := newMCPFileManager(in.ConfigGet, logger, in.DefaultPlugin, ragFilePlugin)
	if err != nil {
		return errors.Wrap(err, "new mcp file plugin manager")
	}
	memorySvc, err := requiredService(in.Constructors.Memory(in.DB, manager, in.Memory, logger.Named("mcp_memory")))
	if err != nil {
		if in.MemoryEnabled {
			return errors.Wrap(err, "initialize memory service (settings.mcp.tools.memory.enabled is true)")
		}
		logger.Warn("memory service unavailable; continuing because the memory tool is disabled", zap.Error(err))
	}
	out.Files, out.FileManager, out.Memory = fileSvc, manager, memorySvc
	return nil
}

// requiredService turns a constructor that returned neither a service nor an
// error into an error, so a required service can never be silently missing.
func requiredService[T any](svc *T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, errors.New("constructor returned no service")
	}
	return svc, nil
}

// apply publishes the services to the resolver arguments.
func (s *mcpServices) apply(args *web.ResolverArgs) {
	args.AskUserService = s.AskUser
	if args.TelegramSvc != nil {
		args.TelegramSvc.SetAskUserService(s.AskUser)
	}
	args.CallLogService = s.CallLog
	args.UserRequestService = s.UserRequests
	if s.UserRequestImages != nil {
		args.UserRequestImages = s.UserRequestImages
	}
	if s.RAG != nil {
		args.RAGService = s.RAG
	}
	if s.Files != nil {
		args.FilesService = s.Files
		args.MCPFileService = s.FileManager
	}
	if s.Memory != nil {
		args.MemoryService = s.Memory
	}
}
