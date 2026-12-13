package mcp

import (
	errors "github.com/Laisky/errors/v2"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugin"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/tools"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
)

// ServerOption injects shared application services without letting MCP own another interface.
type ServerOption func(*sharedServerServices)

type sharedServerServices struct {
	history       files.HistoryReader
	atomicFile    tools.AtomicFileService
	holds         *userrequests.HoldManager
	authenticator *mcpauth.Authenticator
	bodyBudget    RequestBodyBudget
	// resourceMetadataURL is the RFC 9728 document advertised in Bearer
	// challenges; empty uses mcpauth.DefaultResourceMetadataURL.
	resourceMetadataURL string
	// consume replaces the one-api consume call and consumeBaseURL names its
	// authority. Production leaves both unset: oneapi.ConsumeAt against
	// oneapi.BillingAPI. Tests point the same call at a fixture.
	consume        consumeCall
	consumeBaseURL string
}

// WithFileHistoryReader enables the history tool adapters when FileIO exposure is enabled.
func WithFileHistoryReader(reader files.HistoryReader) ServerOption {
	return func(services *sharedServerServices) { services.history = reader }
}

// WithUserRequestHoldManager shares the application's hold manager with HTTP and MCP clients.
func WithUserRequestHoldManager(manager *userrequests.HoldManager) ServerOption {
	return func(services *sharedServerServices) { services.holds = manager }
}

// registerFileHistoryTools applies the same audit/billing wrapper and discovery registration as other tools.
func (s *Server) registerFileHistoryTools(writer mcpplugin.Plugin, reader files.HistoryReader) error {
	if reader == nil {
		return nil
	}
	historyTools, err := tools.NewFileHistoryTools(writer, reader)
	if err != nil {
		return errors.Wrap(err, "initialize file history tools")
	}
	for _, tool := range historyTools {
		s.registerTool(tool, 0)
	}
	return nil
}

// WithAtomicFileService registers native batches when both PostgreSQL and regular
// FileIO exposure are enabled.
func WithAtomicFileService(service tools.AtomicFileService) ServerOption {
	return func(shared *sharedServerServices) { shared.atomicFile = service }
}

func (s *Server) registerAtomicFileTools(service tools.AtomicFileService) {
	for _, tool := range tools.NewFileAtomicTools(service) {
		s.registerTool(tool, 0)
	}
}
