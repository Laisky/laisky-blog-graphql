package mcp

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	errors "github.com/Laisky/errors/v2"
	gutils "github.com/Laisky/go-utils/v6"
	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	mcp "github.com/mark3labs/mcp-go/mcp"
	srv "github.com/mark3labs/mcp-go/server"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/askuser"
	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/calllog"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/ctxkeys"
	mcpmemory "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory"
	mcpplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugin"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/tools"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
	"github.com/Laisky/laisky-blog-graphql/library/billing/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/clientip"
	rlibs "github.com/Laisky/laisky-blog-graphql/library/db/redis"
	"github.com/Laisky/laisky-blog-graphql/library/log"
	searchlib "github.com/Laisky/laisky-blog-graphql/library/search"
)

type ctxKey string

const (
	keyAuthorization ctxKey = "authorization"
	keyLogger        ctxKey = "logger"
	httpLogBodyLimit int    = 4096
)

type callRecorder interface {
	Record(context.Context, calllog.RecordInput) error
}

// externalBillingReporter reports MCP usage events to the centralized billing system.
type externalBillingReporter func(context.Context, string, oneapi.Price, string) error

// addToolWithSchemaValidation logs schema warnings and registers a tool handler.
func addToolWithSchemaValidation(mcpServer *srv.MCPServer, logger logSDK.Logger, definition mcp.Tool, handler srv.ToolHandlerFunc) {
	logInvalidArrayItemSchemas(logger, definition)
	mcpServer.AddTool(definition, handler)
}

// registerTool binds a tool once so direct calls and pipeline calls share the
// same adapter, audit, and billing behavior.
func (s *Server) registerTool(tool tools.Tool, price oneapi.Price) {
	definition := tool.Definition()
	handler := s.auditedHandler(definition.Name, price, tool.Handle)
	addToolWithSchemaValidation(s.sdk, s.logger, definition, handler)
	s.toolHandlers[definition.Name] = handler
}

// logInvalidArrayItemSchemas emits debug logs when an array input property has no items schema.
func logInvalidArrayItemSchemas(logger logSDK.Logger, definition mcp.Tool) {
	if logger == nil {
		return
	}

	for propertyName, propertyAny := range definition.InputSchema.Properties {
		property, ok := propertyAny.(map[string]any)
		if !ok {
			continue
		}

		if propertyType, _ := property["type"].(string); propertyType != "array" {
			continue
		}

		if _, ok := property["items"]; ok {
			continue
		}

		logger.Debug(
			"tool definition array property missing items schema",
			zap.String("tool", definition.Name),
			zap.String("property", propertyName),
		)
	}
}

// Server wraps the MCP server state for the HTTP transport.
type Server struct {
	handler http.Handler
	// sdk is the MCP SDK server behind the transport wrappers; dispatch-level
	// checks (such as the verified-caller tool middleware) are tested on it.
	sdk             *srv.MCPServer
	logger          logSDK.Logger
	billingReporter externalBillingReporter

	getUserRequest *tools.GetUserRequestTool

	callLogger  callRecorder
	holdManager *userrequests.HoldManager
	// toolHandlers maps tool names to their handler functions,
	// enabling mcp_pipe to dynamically invoke any registered tool.
	toolHandlers map[string]srv.ToolHandlerFunc
}

// NewServer constructs an MCP HTTP server.
// searchProvider enables the web_search tool when not nil and toolsSettings.WebSearchEnabled is true.
// askUserService enables the ask_user tool when not nil and toolsSettings.AskUserEnabled is true.
// rdb enables the web_fetch tool when not nil and toolsSettings.WebFetchEnabled is true.
// userRequestService enables the get_user_request tool when not nil and toolsSettings.GetUserRequestEnabled is true.
// ragService enables the extract_key_info tool when not nil and toolsSettings.ExtractKeyInfoEnabled is true.
// callLogger records tool invocations for auditing when provided.
// logger overrides the default logger when provided.
// It returns the configured server or an error if no capability is available.
//
//nolint:gocognit,maintidx // factory function with many optional capabilities
func NewServer(
	searchProvider searchlib.Provider,
	askUserService *askuser.Service,
	userRequestService *userrequests.Service,
	ragService *rag.Service,
	ragSettings rag.Settings,
	fileService mcpplugin.Plugin,
	memoryService *mcpmemory.Service,
	rdb *rlibs.DB,
	callLogger callRecorder,
	toolsSettings ToolsSettings,
	logger logSDK.Logger,
	options ...ServerOption,
) (*Server, error) {
	shared := sharedServerServices{}
	for _, option := range options {
		if option != nil {
			option(&shared)
		}
	}
	if searchProvider == nil && askUserService == nil && userRequestService == nil && ragService == nil && fileService == nil && memoryService == nil && rdb == nil && !toolsSettings.MCPPipeEnabled && !toolsSettings.FindToolEnabled {
		return nil, errors.New("at least one MCP capability must be enabled")
	}
	if logger == nil {
		logger = log.Logger
	}

	hooks := newMCPHooks(logger.Named(log.MCPHooksLoggerScope))
	addToolListPreferences(hooks, userRequestService, logger.Named("mcp.tools_list_filter"))

	mcpServer := srv.NewMCPServer(
		"LAISKY MCP SERVER",
		"1.0.0",
		srv.WithToolCapabilities(true),
		srv.WithInstructions("Use web_search for Google Programmable Search queries and web_fetch to retrieve dynamic web pages."),
		srv.WithRecovery(),
		srv.WithHooks(hooks),
		// No tool runs for a caller the bearer gate did not verify, whichever
		// transport path delivered the call (see server_ingress_anonymous.go).
		srv.WithToolHandlerMiddleware(requireVerifiedToolCaller),
	)

	serverLogger := logger.Named("mcp")
	resolveAuthenticator := func() *mcpauth.Authenticator {
		if shared.authenticator != nil {
			return shared.authenticator
		}
		return mcpauth.Installed()
	}
	consumeBaseURL := oneapi.BillingAPI
	consume := consumeAt(consumeBaseURL)
	if shared.consume != nil {
		consume, consumeBaseURL = shared.consume, shared.consumeBaseURL
	}
	// Accepted consumes refresh the caller's API key verdict, so active keys
	// revalidate through the calls they already make.
	billingReporter := observeAuthorityAcceptance(consume, consumeBaseURL, resolveAuthenticator)
	// Every paid tool shares this reporter, so the classification happens once
	// instead of each tool remembering to record it.
	trackedBillingReporter := trackBillingOutcome(billingReporter)

	streamable := srv.NewStreamableHTTPServer(
		mcpServer,
		srv.WithSessionIdManagerResolver(requestSessionIDResolver{}),
		srv.WithHTTPContextFunc(func(ctx context.Context, r *http.Request) context.Context {
			// The bearer gate already installed the verified auth context on
			// r.Context(), from which ctx derives. The raw header is kept only
			// for tools that re-read it through the same verified context.
			authHeader, authSource := resolveRequestAuthorizationHeader(r)
			ctx = context.WithValue(ctx, keyAuthorization, authHeader)
			if authSource != "header" {
				serverLogger.Debug("mcp authorization source resolved",
					zap.String("auth_source", authSource),
					zap.Bool("has_session_header", strings.TrimSpace(r.Header.Get(srv.HeaderKeySessionID)) != ""),
				)
			}

			// Create a per-request logger with request-specific context
			requestID := gutils.UUID7()
			ctx = context.WithValue(ctx, ctxkeys.RequestID, requestID)
			reqLogger := serverLogger.With(
				zap.String("request_id", requestID),
				zap.String("remote_addr", r.RemoteAddr),
				zap.String("client_ip", clientip.FromRequest(r)),
				zap.String("method", r.Method),
				zap.String("path", r.URL.Path),
			)
			ctx = context.WithValue(ctx, keyLogger, reqLogger)
			ctx = context.WithValue(ctx, ctxkeys.Logger, reqLogger)
			return ctx
		}),
	)

	bodyBudget := shared.bodyBudget.normalized()
	// Order matters: the body budget precedes every body reader (the logger
	// previews it), the credential gate precedes sessions, preference lookups
	// and tools. The SDK applies discovery preferences only to verified callers.
	handler := withAuthorizationHeaderNormalization(streamable, serverLogger.Named("auth"))
	handler = withBearerAuthentication(handler, resolveAuthenticator, bodyBudget.AnonymousMaxBytes, shared.resourceMetadataURL, serverLogger.Named("auth_gate"))
	handler = withHTTPLogging(handler, serverLogger.Named("http"))
	handler = withRequestBodyBudget(handler, bodyBudget, serverLogger.Named("body_budget"))
	s := &Server{
		handler:         handler,
		sdk:             mcpServer,
		logger:          serverLogger,
		billingReporter: billingReporter,
		callLogger:      callLogger,
		toolHandlers:    make(map[string]srv.ToolHandlerFunc),
	}

	apiKeyProvider := func(ctx context.Context) string {
		return apiKeyFromContext(ctx)
	}
	headerProvider := func(ctx context.Context) string {
		authHeader, _ := ctx.Value(keyAuthorization).(string)
		return authHeader
	}

	if searchProvider != nil && toolsSettings.WebSearchEnabled {
		webSearchTool, err := tools.NewWebSearchTool(
			searchProvider,
			serverLogger.Named("web_search"),
			apiKeyProvider,
			trackedBillingReporter,
		)
		if err != nil {
			return nil, errors.Wrap(err, "init web_search tool")
		}

		s.registerTool(webSearchTool, oneapi.PriceWebSearch)
	} else if searchProvider != nil && !toolsSettings.WebSearchEnabled {
		serverLogger.Info("web_search tool disabled by configuration")
	}

	if rdb != nil && toolsSettings.WebFetchEnabled {
		webFetchTool, err := tools.NewWebFetchTool(
			rdb,
			serverLogger.Named("web_fetch"),
			apiKeyProvider,
			trackedBillingReporter,
			searchlib.FetchDynamicURLContent,
		)
		if err != nil {
			return nil, errors.Wrap(err, "init web_fetch tool")
		}

		s.registerTool(webFetchTool, oneapi.PriceWebFetch)
	} else if rdb != nil && !toolsSettings.WebFetchEnabled {
		serverLogger.Info("web_fetch tool disabled by configuration")
	}

	if askUserService != nil && toolsSettings.AskUserEnabled {
		askUserTool, err := tools.NewAskUserTool(
			askUserService,
			serverLogger.Named("ask_user"),
			headerProvider,
			askuser.ParseAuthorizationFromContext,
			0,
		)
		if err != nil {
			return nil, errors.Wrap(err, "init ask_user tool")
		}

		s.registerTool(askUserTool, 0)
	} else if askUserService != nil && !toolsSettings.AskUserEnabled {
		serverLogger.Info("ask_user tool disabled by configuration")
	}

	if userRequestService != nil && toolsSettings.GetUserRequestEnabled {
		// The application owns holds when HTTP and MCP share the user-request service.
		holdMgr := shared.holds
		if holdMgr == nil {
			holdMgr = userrequests.NewHoldManager(userRequestService, serverLogger.Named("hold_manager"), nil)
		}
		s.holdManager = holdMgr

		getUserRequestTool, err := tools.NewGetUserRequestTool(
			userRequestService,
			holdMgr,
			serverLogger.Named("get_user_request"),
			headerProvider,
			askuser.ParseAuthorizationFromContext,
		)
		if err != nil {
			return nil, errors.Wrap(err, "init get_user_request tool")
		}

		s.getUserRequest = getUserRequestTool
		s.registerTool(getUserRequestTool, 0)
	} else if userRequestService != nil && !toolsSettings.GetUserRequestEnabled {
		serverLogger.Info("get_user_request tool disabled by configuration")
	}

	if ragService != nil && toolsSettings.ExtractKeyInfoEnabled {
		ragTool, err := tools.NewExtractKeyInfoTool(
			ragService,
			serverLogger.Named("extract_key_info"),
			headerProvider,
			trackedBillingReporter,
			ragSettings,
		)
		if err != nil {
			return nil, errors.Wrap(err, "init extract_key_info tool")
		}

		s.registerTool(ragTool, oneapi.PriceExtractKeyInfo)
	} else if ragService != nil && !toolsSettings.ExtractKeyInfoEnabled {
		serverLogger.Info("extract_key_info tool disabled by configuration")
	}

	if fileService != nil && toolsSettings.FileIOEnabled {
		fileStatTool, err := tools.NewFileStatTool(fileService)
		if err != nil {
			return nil, errors.Wrap(err, "init file_stat tool")
		}

		s.registerTool(fileStatTool, 0)

		fileReadTool, err := tools.NewFileReadTool(fileService)
		if err != nil {
			return nil, errors.Wrap(err, "init file_read tool")
		}

		s.registerTool(fileReadTool, 0)

		fileWriteTool, err := tools.NewFileWriteTool(fileService)
		if err != nil {
			return nil, errors.Wrap(err, "init file_write tool")
		}

		s.registerTool(fileWriteTool, 0)

		fileDeleteTool, err := tools.NewFileDeleteTool(fileService)
		if err != nil {
			return nil, errors.Wrap(err, "init file_delete tool")
		}

		s.registerTool(fileDeleteTool, 0)

		fileRenameTool, err := tools.NewFileRenameTool(fileService)
		if err != nil {
			return nil, errors.Wrap(err, "init file_rename tool")
		}

		s.registerTool(fileRenameTool, 0)

		fileListTool, err := tools.NewFileListTool(fileService)
		if err != nil {
			return nil, errors.Wrap(err, "init file_list tool")
		}

		s.registerTool(fileListTool, 0)

		fileSearchTool, err := tools.NewFileSearchTool(fileService)
		if err != nil {
			return nil, errors.Wrap(err, "init file_search tool")
		}

		s.registerTool(fileSearchTool, 0)
		s.registerAtomicFileTools(shared.atomicFile)
		if err := s.registerFileHistoryTools(fileService, shared.history); err != nil {
			return nil, err
		}
	} else if fileService != nil && !toolsSettings.FileIOEnabled {
		serverLogger.Info("file tools disabled by configuration")
	}

	if memoryService != nil && toolsSettings.MemoryEnabled {
		memoryBeforeTurnTool, err := tools.NewMemoryBeforeTurnTool(memoryService)
		if err != nil {
			return nil, errors.Wrap(err, "init memory_before_turn tool")
		}

		s.registerTool(memoryBeforeTurnTool, 0)

		memoryAfterTurnTool, err := tools.NewMemoryAfterTurnTool(memoryService)
		if err != nil {
			return nil, errors.Wrap(err, "init memory_after_turn tool")
		}

		s.registerTool(memoryAfterTurnTool, 0)

		memoryMaintenanceTool, err := tools.NewMemoryRunMaintenanceTool(memoryService)
		if err != nil {
			return nil, errors.Wrap(err, "init memory_run_maintenance tool")
		}

		s.registerTool(memoryMaintenanceTool, 0)

		memoryListTool, err := tools.NewMemoryListDirWithAbstractTool(memoryService)
		if err != nil {
			return nil, errors.Wrap(err, "init memory_list_dir_with_abstract tool")
		}

		s.registerTool(memoryListTool, 0)
	} else if memoryService != nil && !toolsSettings.MemoryEnabled {
		serverLogger.Info("memory tools disabled by configuration")
	}

	if toolsSettings.MCPPipeEnabled {
		pipeTool, err := tools.NewMCPPipeTool(
			serverLogger.Named("mcp_pipe"),
			func(ctx context.Context, toolName string, args any) (*mcp.CallToolResult, error) {
				// Prevent direct recursion; nested pipelines should use the 'pipe' step type.
				if toolName == "mcp_pipe" {
					return mcp.NewToolResultError("mcp_pipe cannot invoke itself"), nil
				}

				handler, ok := s.toolHandlers[toolName]
				if !ok {
					return mcp.NewToolResultError(fmt.Sprintf("unknown tool: %s", toolName)), nil
				}

				req := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: toolName, Arguments: args}}
				return handler(ctx, req)
			},
			tools.PipeLimits{},
		)
		if err != nil {
			return nil, errors.Wrap(err, "init mcp_pipe tool")
		}

		s.registerTool(pipeTool, 0)
	} else {
		serverLogger.Info("mcp_pipe tool disabled by configuration")
	}

	if toolsSettings.FindToolEnabled && ragSettings.OpenAIBaseURL != "" && ragSettings.EmbeddingModel != "" {
		embedder := rag.NewOpenAIEmbedder(ragSettings.OpenAIBaseURL, ragSettings.EmbeddingModel, nil,
			rag.WithLogger(serverLogger.Named("embedder")))
		findToolInstance, err := tools.NewFindToolTool(
			embedder,
			serverLogger.Named("find_tool"),
			headerProvider,
			trackedBillingReporter,
			ragSettings,
		)
		if err != nil {
			return nil, errors.Wrap(err, "init find_tool tool")
		}

		s.registerTool(findToolInstance, oneapi.PriceFindTool)

		// Collect all registered tool definitions (excluding find_tool itself)
		// and provide them to the find_tool for indexing.
		registered := s.sdk.ListTools()
		allTools := make([]mcp.Tool, 0, len(registered))
		for name, entry := range registered {
			if name == "find_tool" {
				continue
			}
			allTools = append(allTools, entry.Tool)
		}
		findToolInstance.SetTools(allTools)
	} else if toolsSettings.FindToolEnabled {
		serverLogger.Info("find_tool disabled: missing embedding configuration")
	}

	return s, nil
}

// Handler returns the HTTP handler that should be mounted to serve MCP traffic.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// HoldManager returns the HoldManager instance for the user requests feature.
// Returns nil if the get_user_request tool is not enabled.
func (s *Server) HoldManager() *userrequests.HoldManager {
	return s.holdManager
}

// AttachImageIssuer wires an image issuer into the get_user_request tool so
// the MCP response can include ImageContent / ResourceLink attachments. It is
// safe to call when the tool is disabled (no-op).
func (s *Server) AttachImageIssuer(issuer tools.ImageIssuer) {
	if s == nil || s.getUserRequest == nil {
		return
	}
	s.getUserRequest.WithImageIssuer(issuer)
}

// AvailableToolNames returns all MCP tool names currently registered by the server.
func (s *Server) AvailableToolNames() []string {
	if s == nil {
		return []string{}
	}

	toolNames := make([]string, 0, len(s.toolHandlers))
	for name := range s.toolHandlers {
		toolNames = append(toolNames, name)
	}

	sort.Strings(toolNames)
	return toolNames
}
