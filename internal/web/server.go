// Package web gin server
package web

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/99designs/gqlgen/graphql/playground"
	"github.com/Laisky/errors/v2"
	ginMw "github.com/Laisky/gin-middlewares/v7"
	gconfig "github.com/Laisky/go-config/v2"
	glog "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.opentelemetry.io/otel/trace"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp"
	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
	blog "github.com/Laisky/laisky-blog-graphql/internal/web/blog/controller"
	"github.com/Laisky/laisky-blog-graphql/library/billing/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/clientip"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
	"github.com/Laisky/laisky-blog-graphql/library/log"
)

const defaultURLPrefix = "/mcp"

type urlPrefixConfig struct {
	internal string
	public   string
}

// newURLPrefixConfig resolves the internal mount prefix and the public prefix
// a reverse proxy exposes. They differ when a proxy strips or adds a path.
func newURLPrefixConfig() urlPrefixConfig {
	rawInternal := strings.TrimSpace(gconfig.Shared.GetString("settings.web.url_prefix"))
	internal := normalizeBasePath(rawInternal)
	if rawInternal == "" && internal == "" {
		internal = normalizeBasePath(defaultURLPrefix)
	}

	rawPublic := strings.TrimSpace(gconfig.Shared.GetString("settings.web.public_url_prefix"))
	public := normalizeBasePath(rawPublic)
	if rawPublic == "" {
		public = internal
	}

	return urlPrefixConfig{internal: internal, public: public}
}

// join prefixes an absolute server path with the internal mount prefix.
func (c urlPrefixConfig) join(path string) string {
	if path == "" {
		if c.internal == "" {
			return "/"
		}
		return c.internal
	}

	if path == "/" {
		if c.internal == "" {
			return "/"
		}
		return c.internal + "/"
	}

	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if c.internal == "" {
		return path
	}
	return c.internal + path
}

// rootVariants lists every path that addresses the deployment root, so both
// the internal and the public prefix resolve to the same handler.
func (c urlPrefixConfig) rootVariants() []string {
	add := func(set map[string]struct{}, values ...string) {
		for _, v := range values {
			if v == "" {
				v = "/"
			}
			set[v] = struct{}{}
		}
	}

	paths := make(map[string]struct{})
	if c.internal == "" {
		add(paths, "/")
	} else {
		add(paths, c.internal, c.internal+"/")
	}

	if c.public == "" {
		add(paths, "/")
	} else if c.public != c.internal {
		add(paths, c.public, c.public+"/")
	}

	result := make([]string, 0, len(paths))
	for path := range paths {
		result = append(result, path)
	}

	return result
}

// matches reports whether a request path falls under either prefix.
func (c urlPrefixConfig) matches(path string) bool {
	if path == "" || !strings.HasPrefix(path, "/") {
		return false
	}

	check := func(base string) bool {
		if base == "" {
			return true
		}
		if path == base {
			return true
		}
		return strings.HasPrefix(path, base+"/")
	}

	if check(c.internal) {
		return true
	}
	if c.public != c.internal && check(c.public) {
		return true
	}

	return false
}

// display renders an empty prefix as "/" for logging.
func (c urlPrefixConfig) display(value string) string {
	if value == "" {
		return "/"
	}
	return value
}

// RunServer serves the API with a background lifetime for existing callers.
func RunServer(addr string, resolver *Resolver) {
	if err := RunServerContext(context.Background(), addr, resolver); err != nil {
		log.Logger.Panic("HTTP server exit", zap.Error(err))
	}
}

// RunServerContext serves the API until cancellation, then drains HTTP requests.
//
//nolint:gocognit,maintidx,contextcheck // server setup inherently involves many configuration steps; handlers use request contexts
func RunServerContext(ctx context.Context, addr string, resolver *Resolver) error {
	prefix := newURLPrefixConfig()
	log.Logger.Info("configuring web url prefix",
		zap.String("internal_prefix", prefix.display(prefix.internal)),
		zap.String("public_prefix", prefix.display(prefix.public)),
	)
	siteConfigs := loadSiteConfigSet(log.Logger.Named("site_config"), prefix)

	gin.SetMode(gin.ReleaseMode)
	if gconfig.Shared.GetBool("debug") {
		err := log.Logger.ChangeLevel(glog.LevelDebug)
		if err != nil {
			log.Logger.Panic("change logger level", zap.Error(err))
		}

		log.Logger.Info("debug mode enabled")
	}

	identityPolicy, err := clientip.LoadPolicy(gconfig.Shared.Get)
	if err != nil {
		return errors.Wrap(err, "load client identity policy")
	}
	if warning := identityPolicy.StartupWarning(); warning != "" {
		log.Logger.Warn(warning, identityPolicy.LogFields()...)
	} else {
		log.Logger.Info("configured client identity policy", identityPolicy.LogFields()...)
	}

	// Every MCP entrypoint (transport, console APIs, GraphQL shared fields)
	// validates bearers with this one authenticator.
	authenticator, err := configureMCPAuthentication(log.Logger.Named("mcp_auth"))
	if err != nil {
		return errors.Wrap(err, "configure mcp api key validation")
	}
	bodySettings := loadRequestBodySettingsFromConfig()
	// Bearer challenges advertise the metadata document of the configured
	// public origin, never one derived from a request's Host header.
	publicOrigin, err := mcpauth.LoadPublicOrigin(gconfig.Shared.Get)
	if err != nil {
		return errors.Wrap(err, "load mcp public origin")
	}
	resourceMetadataURL := mcpauth.ResourceMetadataURL(publicOrigin)
	log.Logger.Info("mcp protected-resource metadata", zap.String("public_origin", publicOrigin),
		zap.String("resource_metadata", resourceMetadataURL))

	server, err := newServerEngine(identityPolicy, prefix)
	if err != nil {
		return errors.Wrap(err, "build http engine")
	}

	frontendSPA := newFrontendSPAHandler(log.Logger.Named("frontend_spa"), prefix.internal, publicOrigin)

	if err := enableWebMetrics(server, siteConfigs, publicOrigin); err != nil {
		log.Logger.Panic("enable metric server", zap.Error(err))
	}

	registerOneapiProxyRoutes(server, prefix)
	registerSSOCodeRoutes(server, prefix, resolver)
	registerCloudMonitoringAlertRoutes(server, prefix, resolver)
	registerAlertJournalRoutes(server, prefix, resolver, authenticator)

	// Shared application state exists independently of transport registration.
	var activeMCP *mcp.Server
	var sharedHolds *userrequests.HoldManager
	if resolver != nil && resolver.args.UserRequestService != nil {
		sharedHolds = userrequests.NewHoldManager(resolver.args.UserRequestService, log.Logger.Named("hold_manager"), nil)
	}

	if resolver != nil && (resolver.args.WebSearchProvider != nil ||
		resolver.args.AskUserService != nil ||
		resolver.args.UserRequestService != nil ||
		resolver.args.RAGService != nil ||
		resolver.args.MCPFileService != nil ||
		resolver.args.MemoryService != nil ||
		resolver.args.Rdb != nil ||
		resolver.args.MCPToolsSettings.MCPPipeEnabled ||
		resolver.args.MCPToolsSettings.FindToolEnabled) {
		options := []mcp.ServerOption{
			mcp.WithUserRequestHoldManager(sharedHolds),
			mcp.WithAuthenticator(authenticator),
			mcp.WithRequestBodyBudget(bodySettings.MCP),
			mcp.WithResourceMetadataURL(resourceMetadataURL),
		}
		if resolver.args.FilesService != nil {
			options = append(options, mcp.WithFileHistoryReader(resolver.args.FilesService),
				mcp.WithAtomicFileService(resolver.args.FilesService))
		}
		mcpServer, err := mcp.NewServer(
			resolver.args.WebSearchProvider,
			resolver.args.AskUserService,
			resolver.args.UserRequestService,
			resolver.args.RAGService,
			resolver.args.RAGSettings,
			resolver.args.MCPFileService,
			resolver.args.MemoryService,
			resolver.args.Rdb,
			resolver.args.CallLogService,
			resolver.args.MCPToolsSettings,
			log.Logger,
			options...,
		)
		if err != nil {
			log.Logger.Error("init mcp server", zap.Error(err))
		} else {
			activeMCP = mcpServer
			if resolver.args.UserRequestImages != nil {
				mcpServer.AttachImageIssuer(resolver.args.UserRequestImages)
			}
			mcpHandler := mcpServer.Handler()
			rootHandler := func(ctx *gin.Context) {
				if frontendSPA != nil && shouldServeFrontend(ctx.Request) {
					frontendSPA.ServeHTTP(ctx.Writer, ctx.Request)
					return
				}
				mcpHandler.ServeHTTP(ctx.Writer, ctx.Request)
			}
			// The same helper classifies these routes for the request-body budget.
			for _, rootPath := range prefix.rootVariants() {
				server.Any(rootPath, rootHandler)
			}
			mcpDiscoveryHandler := func(ctx *gin.Context) {
				if ctx.Request.Method == http.MethodGet || ctx.Request.Method == http.MethodHead {
					if frontendSPA != nil {
						frontendSPA.ServeHTTP(ctx.Writer, ctx.Request)
						return
					}
					ctx.AbortWithStatus(http.StatusNotFound)
					return
				}
				serveMCPTransportRoot(ctx, mcpHandler)
			}
			server.Any(mcpDiscoveryPath, mcpDiscoveryHandler)
		}
	} else {
		searchNil := resolver != nil && resolver.args.WebSearchProvider == nil
		askNil := resolver != nil && resolver.args.AskUserService == nil
		userReqNil := resolver != nil && resolver.args.UserRequestService == nil
		log.Logger.Warn("skip mcp server initialization",
			zap.Bool("resolver_nil", resolver == nil),
			zap.Bool("web_search_provider_nil", searchNil),
			zap.Bool("ask_user_service_nil", askNil),
			zap.Bool("user_request_service_nil", userReqNil),
			zap.String("internal_prefix", prefix.display(prefix.internal)),
		)
	}

	registeredToolNames := func() []string {
		if activeMCP == nil {
			return []string{}
		}
		return activeMCP.AvailableToolNames()
	}
	// The HTTP registrar is outside both the MCP factory and its success branch.
	registerToolHTTPRoutes(server, prefix, resolver, sharedHolds, registeredToolNames)

	server.Any("/health", func(ctx *gin.Context) {
		ctx.String(http.StatusOK, "hello, world")
	})

	statusHandler := newStatusHandler()
	statusPath := prefix.join("/status")
	server.GET(statusPath, statusHandler)
	server.HEAD(statusPath, statusHandler)
	server.OPTIONS(statusPath, statusHandler)
	if trimmed := strings.TrimSuffix(statusPath, "/"); trimmed != statusPath {
		server.GET(trimmed, statusHandler)
		server.HEAD(trimmed, statusHandler)
		server.OPTIONS(trimmed, statusHandler)
	}
	if prefix.public == "" {
		server.GET("/status", statusHandler)
		server.HEAD("/status", statusHandler)
		server.OPTIONS("/status", statusHandler)
	}

	h := handler.New(NewExecutableSchema(Config{Resolvers: resolver}))
	h.AddTransport(transport.Websocket{
		KeepAlivePingInterval: 10 * time.Second,
	})
	h.AddTransport(transport.GET{})
	h.AddTransport(transport.POST{})
	h.AddTransport(transport.Options{})
	h.AddTransport(transport.MultipartForm{})
	h.Use(extension.Introspection{})
	h.SetErrorPresenter(func(ctx context.Context, e error) *gqlerror.Error {
		presentedErr := graphql.DefaultErrorPresenter(ctx, e)
		logger := ginMw.GetLogger(ctx).Named("graphql")

		originErr := presentedErr.Err
		if originErr == nil {
			originErr = e
		}

		errMsg := originErr.Error()
		isClientSideErr, reason := classifyGraphQLPresentedError(originErr)
		fields := []zap.Field{
			zap.Error(originErr),
			zap.String("classification", reason),
			zap.String("error_message", errMsg),
		}

		if opCtx := graphql.GetOperationContext(ctx); opCtx != nil {
			fields = append(fields,
				zap.String("operation_name", opCtx.OperationName),
			)
		}

		if ginCtx, ok := ginMw.GetGinCtxFromStdCtx(ctx); ok && ginCtx != nil && ginCtx.Request != nil {
			fields = append(fields,
				zap.String("http_method", ginCtx.Request.Method),
				zap.String("http_path", ginCtx.Request.URL.Path),
			)
		}

		if isClientSideErr {
			logger.Warn("graphql request failed by client input", fields...)
		} else {
			logger.Error("graphql server", fields...)
		}

		return presentedErr
	})

	graphqlHandler := ginMw.FromStd(h.ServeHTTP)
	queryPath := prefix.join("/query/")
	// The same helper classifies these routes for the request-body budget.
	for _, path := range graphqlRoutePaths(prefix) {
		server.Any(path, graphqlHandler)
	}

	playgroundHandler := ginMw.FromStd(playground.Handler("GraphQL playground", queryPath))
	uiPath := prefix.join("/ui/")
	server.Any(uiPath, playgroundHandler)
	if trimmed := strings.TrimSuffix(uiPath, "/"); trimmed != uiPath {
		server.Any(trimmed, playgroundHandler)
	}
	if prefix.public == "" {
		server.Any("/ui/", playgroundHandler)
		server.Any("/ui", playgroundHandler)
	}

	runtimeConfigHandler := func(ctx *gin.Context) {
		logger := ginMw.GetLogger(ctx).Named("runtime_config")
		switch ctx.Request.Method {
		case http.MethodGet, http.MethodHead:
		default:
			ctx.AbortWithStatus(http.StatusMethodNotAllowed)
			return
		}

		ctx.Header("Cache-Control", "no-store")
		ctx.Header("Pragma", "no-cache")
		if ctx.Request.Method == http.MethodHead {
			ctx.Status(http.StatusOK)
			return
		}

		// Report independently configured adapters, not flags or static examples.
		catalog := buildInterfaceCatalog(interfaceSourcesFromResolver(resolver, registeredToolNames()))
		toolsConfig := mcpToolGroups(catalog)
		consoleTools := consoleGroups(catalog)

		siteConfig := withTurnstileSiteKey(siteConfigs.resolveForRequest(ctx.Request), ctx.Request)
		if siteConfig.PublicBasePath == "" {
			siteConfig.PublicBasePath = prefix.public
		}
		logger.Debug("runtime config resolved",
			zap.String("host", requestHost(ctx.Request)),
			zap.String("site_id", siteConfig.ID),
		)
		ssoJWTInfo, err := jwt.SSOJWTInfo()
		if err != nil {
			logger.Warn("load sso jwt metadata", zap.Error(err))
			ssoJWTInfo = nil
		}

		ctx.JSON(http.StatusOK, gin.H{
			"urlPrefix":                prefix.internal,
			"publicBasePath":           siteConfig.PublicBasePath,
			"publicApiBasePath":        prefix.public,
			"site":                     siteConfig,
			"tools":                    toolsConfig,
			"consoleTools":             consoleTools,
			runtimeConfigInterfacesKey: catalog,
			"pricing":                  oneapi.SharedToolPrices(),
			"githubOAuthEnabled":       blog.IsGithubOAuthConfigured(),
			"ssoJwt":                   ssoJWTInfo,
			// The issuer frontend enforces this policy; an invalid configuration is published fail-closed.
			"ssoRedirect": loadSSORedirectPolicy(ctx),
		})
	}

	runtimeConfigPath := prefix.join("/runtime-config.json")
	server.Any(runtimeConfigPath, runtimeConfigHandler)
	if runtimeConfigPath != "/runtime-config.json" {
		server.Any("/runtime-config.json", runtimeConfigHandler)
	}

	registerAgentAPIProbeRoutes(server, resourceMetadataURL)

	if frontendSPA != nil {
		server.NoRoute(func(ctx *gin.Context) {
			if ctx.Request.Method != http.MethodGet && ctx.Request.Method != http.MethodHead {
				ctx.AbortWithStatus(http.StatusNotFound)
				return
			}

			requestPath := ctx.Request.URL.Path
			if !prefix.matches(requestPath) {
				if prefix.internal != "" && allowUnprefixedAsset(requestPath) {
					ctx.Request.URL.Path = prefix.join(requestPath)
					requestPath = ctx.Request.URL.Path
				} else {
					ctx.AbortWithStatus(http.StatusNotFound)
					return
				}
			}

			if strings.Contains(requestPath, ".") {
				ctx.Status(http.StatusOK)
				frontendSPA.ServeHTTP(ctx.Writer, ctx.Request)
				return
			}

			accept := ctx.Request.Header.Get("Accept")
			if accept != "" && !strings.Contains(accept, "text/html") && !strings.Contains(accept, "*/*") {
				ctx.AbortWithStatus(http.StatusNotFound)
				return
			}

			ctx.Status(http.StatusOK)
			frontendSPA.ServeHTTP(ctx.Writer, ctx.Request)
		})
	}

	log.Logger.Info("listening on http", zap.String("addr", addr))
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return errors.Wrap(err, "listen HTTP")
	}
	idleTimeout := configDuration(gconfig.Shared.Get("settings.web.idle_timeout"), defaultHTTPIdleTimeout)
	return serveHTTP(ctx, newHTTPServer(addr, server, idleTimeout), listener)
}

// configureMCPAuthentication builds the API key authenticator from
// settings.mcp.auth.validation.* (one-api validation enabled by default) and
// installs it process-wide for the console APIs and GraphQL shared fields.
// Disabled validation is refused unless the server runs with --debug, and
// budgets outside CheckValidationBounds are refused.
func configureMCPAuthentication(logger glog.Logger) (*mcpauth.Authenticator, error) {
	settings := mcpauth.LoadValidationSettingsFromConfig()
	if err := mcpauth.CheckValidationMode(settings, gconfig.Shared.GetBool("debug")); err != nil {
		return nil, errors.WithStack(err)
	}
	if err := mcpauth.CheckValidationBounds(settings); err != nil {
		return nil, errors.WithStack(err)
	}
	authenticator, err := mcpauth.NewAuthenticatorFromSettings(settings, logger)
	if err != nil {
		return nil, errors.Wrap(err, "build mcp api key authenticator")
	}
	mcpauth.Install(authenticator)
	return authenticator, nil
}

// newServerEngine builds the gin engine every route is served by. It applies
// the client-identity policy before any handler can read a client address and
// installs the shared middleware chain, so tests drive the same initialization
// path as production.
func newServerEngine(policy clientip.Policy, prefix urlPrefixConfig) (*gin.Engine, error) {
	return newServerEngineWithTracer(policy, prefix, log.RequestTracer())
}

func newServerEngineWithTracer(policy clientip.Policy, prefix urlPrefixConfig, tracer trace.Tracer) (*gin.Engine, error) {
	engine := gin.New()
	if err := policy.Apply(engine); err != nil {
		return nil, errors.Wrap(err, "apply client identity policy")
	}

	accessLogger := log.Logger.Named("gin")
	if tracer != nil {
		// This must enclose recovery so panic responses are observed as HTTP 500.
		engine.Use(requestTracing(tracer))
	}
	engine.Use(
		gin.Recovery(),
		// The body budget precedes every middleware and handler that reads a body.
		newRequestBodyPolicy(prefix, loadRequestBodySettingsFromConfig()).middleware(),
		requestIdentity(policy, accessLogger),
		ginMw.NewLoggerMiddleware(
			ginMw.WithLoggerMwColored(),
			ginMw.WithLevel(log.Logger.Level().String()),
			ginMw.WithLogger(accessLogger),
		),
		addSecurityHeaders,
		ssoCodeTransport(prefix),
		allowCORS,
	)

	return engine, nil
}

// requestIdentity resolves the client address once with the engine's
// trusted-proxy policy, records the forwarded host and scheme only when a
// trusted proxy reported them, and seeds the request logger with the address,
// so the access log and every handler log carry the identity the risk
// controls use. It runs before the logger middleware, which adopts a logger
// already in the context.
func requestIdentity(policy clientip.Policy, base glog.Logger) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ip := policy.Attach(ctx)
		ginMw.SetLogger(ctx, log.WithRequestTrace(base.With(zap.String("client_ip", ip)), ctx.Request.Context()))
		ctx.Next()
	}
}

// serveMCPTransportRoot dispatches a request to the MCP streamable transport
// mounted at the deployment root.
func serveMCPTransportRoot(ctx *gin.Context, handler http.Handler) {
	if ctx == nil || ctx.Request == nil {
		return
	}

	req := ctx.Request.Clone(ctx.Request.Context())
	if req.URL != nil {
		urlCopy := *req.URL
		urlCopy.Path = "/"
		urlCopy.RawPath = ""
		req.URL = &urlCopy
		req.RequestURI = "/"
		if req.URL.RawQuery != "" {
			req.RequestURI += "?" + req.URL.RawQuery
		}
	}

	handler.ServeHTTP(ctx.Writer, req)
}

// shouldServeFrontend reports whether a request should receive the SPA shell
// rather than an API response.
func shouldServeFrontend(r *http.Request) bool {
	if r == nil {
		return false
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
	default:
		return false
	}

	accept := r.Header.Get("Accept")
	if accept == "" {
		return true
	}
	accept = strings.ToLower(accept)
	if strings.Contains(accept, "text/html") ||
		strings.Contains(accept, "text/markdown") ||
		strings.Contains(accept, "application/xhtml+xml") ||
		strings.Contains(accept, "*/*") {
		return true
	}

	return false
}

// registerAgentAPIProbeRoutes publishes the agent discovery probe endpoints,
// which point to the RFC 9728 metadata document at metadataURL.
func registerAgentAPIProbeRoutes(router gin.IRouter, metadataURL string) {
	handler := newAgentAPIProbeHandler(metadataURL)
	for _, route := range []string{"/api", "/api/v1", "/v1", "/v2", "/agent/auth"} {
		router.Any(route, handler)
	}
}

// newAgentAPIProbeHandler answers agent capability probes with the configured
// endpoint metadata; an empty metadataURL uses mcpauth.DefaultResourceMetadataURL.
func newAgentAPIProbeHandler(metadataURL string) gin.HandlerFunc {
	if metadataURL == "" {
		metadataURL = mcpauth.DefaultResourceMetadataURL
	}
	return func(ctx *gin.Context) {
		ctx.Header("Allow", "GET, HEAD, OPTIONS, POST")
		ctx.Header("WWW-Authenticate", `Bearer resource_metadata="`+metadataURL+`"`)

		switch ctx.Request.Method {
		case http.MethodOptions:
			ctx.Status(http.StatusNoContent)
			return
		case http.MethodGet, http.MethodHead, http.MethodPost:
			ctx.JSON(http.StatusUnauthorized, newAgentAPIProbeChallenge(metadataURL))
		default:
			ctx.AbortWithStatus(http.StatusMethodNotAllowed)
		}
	}
}

// allowCORS applies the shared cross-origin headers for browser clients.
func allowCORS(ctx *gin.Context) {
	// Scoped code transport already enforces its fixed origin and POST-only policy.
	if ctx.GetBool(ssoCodeTransportContextKey) {
		ctx.Next()
		return
	}

	logger := ginMw.GetLogger(ctx).Named("cors")
	origin := strings.TrimSpace(ctx.Request.Header.Get("Origin"))
	allowedOrigin := ""

	// Always add debug logging for CORS requests
	logger.Debug("CORS request",
		zap.String("method", ctx.Request.Method),
		zap.String("origin", origin),
		zap.String("user-agent", ctx.Request.Header.Get("User-Agent")))

	if origin != "" {
		allowed, host, reason, err := evaluateCORSOrigin(origin)
		if err != nil {
			// Add debug logging for parsing errors
			logger.Debug("CORS: failed to parse origin",
				zap.String("origin", origin),
				zap.Error(err))
		} else if allowed {
			allowedOrigin = origin
			logger.Debug("CORS: origin allowed",
				zap.String("origin", origin),
				zap.String("host", host),
				zap.String("rule", reason))
		} else {
			logger.Debug("CORS: origin denied",
				zap.String("origin", origin),
				zap.String("host", host),
				zap.String("reason", reason))
		}
	}

	// Set CORS headers
	if allowedOrigin != "" {
		ctx.Header("Access-Control-Allow-Origin", allowedOrigin)
		setToolCORSHeaders(ctx.Writer.Header(), ctx.GetHeader("Access-Control-Request-Headers"))
		ctx.Header("Access-Control-Allow-Credentials", "true")
		ctx.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, HEAD")
		ctx.Header("Access-Control-Max-Age", "86400") // 24 hours
		ctx.Writer.Header().Add("Vary", "Origin")     // Indicate that the response varies based on the Origin header

		if ctx.Request.Method == http.MethodOptions {
			logger.Debug("CORS: handling preflight request", zap.String("origin", origin))
			ctx.AbortWithStatus(http.StatusNoContent)
			return
		}
	} else if origin != "" && ctx.Request.Method == http.MethodOptions {
		// If Origin is present, but not allowed, and it's an OPTIONS request (preflight)
		// Deny the preflight request from disallowed origins.
		logger.Debug("CORS: denying preflight for disallowed origin",
			zap.String("origin", origin))
		ctx.AbortWithStatus(http.StatusForbidden)
		return
	} else if origin == "" && ctx.Request.Method == http.MethodOptions {
		// Handle OPTIONS requests without Origin header (some tools/browsers)
		logger.Debug("CORS: OPTIONS request without Origin header")
		ctx.Header("Access-Control-Allow-Origin", "*")
		setToolCORSHeaders(ctx.Writer.Header(), ctx.GetHeader("Access-Control-Request-Headers"))
		ctx.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, HEAD")
		ctx.Header("Access-Control-Max-Age", "86400")
		ctx.AbortWithStatus(http.StatusNoContent)
		return
	}

	ctx.Next()
}

// evaluateCORSOrigin parses an Origin header, extracts its hostname, and reports whether it is allowed.
// Parameters: origin is the raw Origin header value from the request.
// Returns: allowed reports whether the origin is permitted, host is the parsed lowercase hostname when available, reason describes the allow or deny rule, and err reports URL parsing failures.
func evaluateCORSOrigin(origin string) (allowed bool, host string, reason string, err error) {
	parsedOriginURL, err := url.Parse(origin)
	if err != nil {
		return false, "", "invalid_origin", err
	}

	host = strings.ToLower(parsedOriginURL.Hostname())
	if host == "" {
		return false, "", "missing_host", nil
	}

	allowed, reason = classifyCORSHost(host)
	return allowed, host, reason, nil
}

// classifyCORSHost reports whether a hostname matches the supported production or development allowlist.
// Parameters: host is the lowercase hostname extracted from the Origin header.
// Returns: allowed reports whether the host is trusted, and reason describes the matched allow or deny rule.
func classifyCORSHost(host string) (allowed bool, reason string) {
	switch {
	case strings.HasSuffix(host, ".laisky.com"):
		return true, "laisky_subdomain"
	case host == "laisky.com":
		return true, "laisky_root_domain"
	case host == "localhost":
		return true, "localhost"
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return false, "host_not_allowed"
	}

	return isAllowedDevelopmentIP(ip)
}

// isAllowedDevelopmentIP reports whether an IP address belongs to the supported local development ranges.
// Parameters: ip is the parsed IP address from the Origin hostname.
// Returns: allowed reports whether the IP is trusted for development, and reason describes the matched allow or deny rule.
func isAllowedDevelopmentIP(ip net.IP) (allowed bool, reason string) {
	ipv4 := ip.To4()
	if ipv4 == nil {
		return false, "ip_not_allowed"
	}

	switch {
	case ipv4[0] == 127 && ipv4[1] == 0 && ipv4[2] == 0 && ipv4[3] == 1:
		return true, "loopback_ipv4"
	case ipv4[0] == 192 && ipv4[1] == 168:
		return true, "private_ipv4_192_168"
	case ipv4[0] == 10:
		return true, "private_ipv4_10"
	case isCarrierGradeNatIPv4(ipv4):
		return true, "carrier_grade_nat_ipv4"
	default:
		return false, "ip_not_allowed"
	}
}

// newStatusHandler returns a handler that reports MCP service availability.
func newStatusHandler() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Header("Allow", "GET, HEAD, OPTIONS")

		switch ctx.Request.Method {
		case http.MethodGet:
			ctx.String(http.StatusOK, "ok")
		case http.MethodHead, http.MethodOptions:
			ctx.Status(http.StatusOK)
		default:
			ctx.AbortWithStatus(http.StatusMethodNotAllowed)
		}
	}
}

// addSecurityHeaders applies default response headers that harden browser handling without overriding explicit handler values.
// Parameters: ctx is the current Gin request context.
// Returns: This middleware does not return values and forwards the request to the next handler.
func addSecurityHeaders(ctx *gin.Context) {
	setDefaultHeader(ctx, "X-Content-Type-Options", "nosniff")
	setDefaultHeader(ctx, "X-Frame-Options", "SAMEORIGIN")
	setDefaultHeader(ctx, "Referrer-Policy", "strict-origin-when-cross-origin")
	setDefaultHeader(ctx, "Content-Security-Policy", "frame-ancestors 'self'; base-uri 'self'; form-action 'self'")
	ctx.Next()
}

// setDefaultHeader sets a response header only when the current response does not already define it.
// Parameters: ctx is the current Gin request context, key is the response header name, and value is the default header value.
// Returns: This helper does not return values.
func setDefaultHeader(ctx *gin.Context, key string, value string) {
	if ctx.Writer.Header().Get(key) != "" {
		return
	}

	ctx.Header(key, value)
}

// isCarrierGradeNatIPv4 reports whether an IPv4 address falls within the carrier-grade NAT range 100.64.0.0/10.
// Parameters: ip is the IPv4 address to inspect.
// Returns: The return value is true when the IP belongs to the carrier-grade NAT range.
func isCarrierGradeNatIPv4(ip net.IP) bool {
	ip = ip.To4()
	if ip == nil {
		return false
	}

	return ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127
}

// classifyGraphQLPresentedError honors FileIO's typed policy before the
// legacy message classifier for unrelated GraphQL fields.
func classifyGraphQLPresentedError(err error) (bool, string) {
	if typed, ok := files.AsError(err); ok {
		return files.IsExpectedError(typed), string(typed.Code)
	}
	return classifyGraphQLClientError(err.Error())
}

// classifyGraphQLClientError classifies a GraphQL error message into client-side or server-side.
// Parameters: errMsg is the error message to classify.
// Returns: isClientSideErr indicates whether the error is caused by client input, and reason describes the matched rule.
func classifyGraphQLClientError(errMsg string) (isClientSideErr bool, reason string) {
	lowerMsg := strings.ToLower(errMsg)

	if strings.Contains(lowerMsg, "token invalidate for ") ||
		strings.Contains(lowerMsg, "validatetokenforalerttype") {
		return true, "invalid_alert_token"
	}

	if strings.Contains(lowerMsg, "sanitize alert type: ") ||
		strings.Contains(lowerMsg, "sanitize push token: ") {
		return true, "invalid_alert_input"
	}

	if strings.Contains(lowerMsg, "deny by throttle") {
		return true, "throttled_request"
	}

	if strings.Contains(lowerMsg, "totp_required") {
		return true, "totp_required"
	}

	if strings.Contains(lowerMsg, "turnstile_required") {
		return true, "turnstile_required"
	}

	if strings.Contains(lowerMsg, "cannot find post by name") {
		return true, "post_not_found"
	}

	if strings.Contains(lowerMsg, "not found") {
		return true, "resource_not_found"
	}

	return false, "server_error"
}

// allowUnprefixedAsset reports whether a static asset may also be served from
// the unprefixed root, which keeps bundled asset URLs working behind a proxy.
func allowUnprefixedAsset(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}

	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "/assets/") {
		return true
	}

	switch lower {
	case "/vite.svg", "/favicon.ico", "/robots.txt", "/manifest.json", "/llms.txt", "/llms-full.txt", "/index.md", "/auth.md", "/agents.md", "/pricing.md", "/openapi.json", "/sitemap.xml", "/schemamap.xml":
		return true
	default:
		return strings.HasPrefix(lower, "/.well-known/") || strings.HasPrefix(lower, "/api/") || strings.HasPrefix(lower, "/docs/")
	}
}
