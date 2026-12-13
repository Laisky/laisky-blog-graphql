package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	errors "github.com/Laisky/errors/v2"
	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	mcp "github.com/mark3labs/mcp-go/mcp"
	srv "github.com/mark3labs/mcp-go/server"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/calllog"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/ctxkeys"
	"github.com/Laisky/laisky-blog-graphql/library/billing/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/log"
)

// apiKeyFromContext returns the API key the transport gate verified for this
// request, or empty when the caller presented none. A raw header is never
// trusted here: billing and audit must follow the verified credential.
func apiKeyFromContext(ctx context.Context) string {
	if authCtx, ok := mcpauth.FromContext(ctx); ok {
		return authCtx.APIKey
	}

	return ""
}

type billingAttemptContextKey struct{}

type billingAttemptState struct {
	attempted bool
	// outcome is the classification of the consume call this invocation made.
	// It is what the audit row must follow, because the tool result says
	// whether the operation succeeded, not whether quota was spent.
	outcome oneapi.BillingOutcome
}

// withBillingAttemptTracking attaches mutable billing attempt state to one tool invocation.
// Parameters:
//   - ctx: request context passed through MCP tool execution.
//
// Returns:
//   - child context carrying centralized billing attempt state for the current tool invocation.
func withBillingAttemptTracking(ctx context.Context) context.Context {
	return context.WithValue(ctx, billingAttemptContextKey{}, &billingAttemptState{})
}

// markBillingOutcome records both the attempt and its classified result.
// Parameters:
//   - ctx: request context carrying billing attempt state.
//   - outcome: classification of the consume call.
func markBillingOutcome(ctx context.Context, outcome oneapi.BillingOutcome) {
	tracker, ok := ctx.Value(billingAttemptContextKey{}).(*billingAttemptState)
	if !ok || tracker == nil {
		return
	}

	tracker.attempted = true
	tracker.outcome = outcome
}

// billingOutcomeFromContext returns the classified consume outcome for this
// invocation, and whether one was recorded at all.
// Parameters:
//   - ctx: request context carrying billing attempt state.
//
// Returns:
//   - the recorded outcome and true, or the zero value and false when this
//     invocation never reached centralized billing.
func billingOutcomeFromContext(ctx context.Context) (oneapi.BillingOutcome, bool) {
	tracker, ok := ctx.Value(billingAttemptContextKey{}).(*billingAttemptState)
	if !ok || tracker == nil || tracker.outcome == "" {
		return "", false
	}

	return tracker.outcome, true
}

// trackBillingOutcome wraps the shared billing reporter so every paid tool
// classifies its consume result in one place instead of each tool remembering.
// Parameters:
//   - reporter: the underlying centralized billing reporter.
//
// Returns:
//   - a reporter that records the classified outcome before returning.
func trackBillingOutcome(reporter func(context.Context, string, oneapi.Price, string) error,
) func(context.Context, string, oneapi.Price, string) error {
	return func(ctx context.Context, apiKey string, price oneapi.Price, toolName string) error {
		err := reporter(ctx, apiKey, price, toolName)
		markBillingOutcome(ctx, oneapi.ClassifyBillingOutcome(err))
		return err
	}
}

// billingMetadataForInvocation classifies one invocation for its audit row.
//
// An invocation that never reached centralized billing spent nothing, so it is
// recorded as not_attempted with the configured price for reference. Otherwise
// the recorded outcome decides whether the price counts as charged.
func billingMetadataForInvocation(ctx context.Context, baseCost int) *calllog.BillingMetadata {
	outcome, ok := billingOutcomeFromContext(ctx)
	if !ok {
		outcome = oneapi.BillingNotAttempted
	}
	return &calllog.BillingMetadata{Outcome: string(outcome), Price: baseCost,
		Charged: outcome.Charged(), Indeterminate: outcome.Indeterminate()}
}

// billingAttemptRecorded reports whether centralized billing was already invoked.
// Parameters:
//   - ctx: request context carrying billing attempt state.
//
// Returns:
//   - true when the invocation already hit centralized billing; otherwise false.
func billingAttemptRecorded(ctx context.Context) bool {
	tracker, ok := ctx.Value(billingAttemptContextKey{}).(*billingAttemptState)
	if !ok || tracker == nil {
		return false
	}

	return tracker.attempted
}

// reportMissingCentralizedBilling launches a zero-cost audit event when no prior billing call happened.
// Parameters:
//   - ctx: request context carrying billing attempt state.
//   - apiKey: request API key used for centralized billing auth.
//   - toolName: MCP tool name in snake_case.
func (s *Server) reportMissingCentralizedBilling(ctx context.Context, apiKey string, toolName string) {
	if s == nil || s.billingReporter == nil || apiKey == "" || toolName == "" || billingAttemptRecorded(ctx) {
		return
	}

	reportCtx := context.WithoutCancel(ctx)
	go func() {
		if err := s.billingReporter(reportCtx, apiKey, 0, toolName); err != nil {
			logger := s.logger
			if logger == nil {
				logger = log.Logger.Named("mcp")
			}

			logger.Warn("report tool usage to centralized billing",
				zap.Error(err),
				zap.String("tool", toolName),
			)
		}
	}()
}

// recordAndReportToolInvocation records local MCP call logs and emits centralized zero-cost audits when needed.
// Parameters:
//   - ctx: request context carrying billing attempt state.
//   - toolName: MCP tool name in snake_case.
//   - apiKey: request API key used for centralized billing auth.
//   - args: tool arguments for local call logging.
//   - startedAt: time when tool handling started.
//   - duration: elapsed tool execution time.
//   - baseCost: configured tool cost in OneAPI quota units.
//   - result: MCP tool result.
//   - invokeErr: Go error returned by the tool handler.
func (s *Server) recordAndReportToolInvocation(ctx context.Context, toolName string, apiKey string, args map[string]any, startedAt time.Time, duration time.Duration, baseCost int, result *mcp.CallToolResult, invokeErr error) {
	s.recordToolInvocation(ctx, toolName, apiKey, args, startedAt, duration, baseCost, result, invokeErr)
	s.reportMissingCentralizedBilling(ctx, apiKey, toolName)
}

// auditedHandler adds invocation-level logging and billing to a configured tool.
func (s *Server) auditedHandler(toolName string, price oneapi.Price, exec srv.ToolHandlerFunc) srv.ToolHandlerFunc {
	baseCost := price.Int()
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		apiKey := apiKeyFromContext(ctx)
		trackedCtx := withBillingAttemptTracking(ctx)
		start := time.Now().UTC()
		result, err := exec(trackedCtx, req)
		duration := time.Since(start)
		s.recordAndReportToolInvocation(trackedCtx, toolName, apiKey, argumentsMap(req.Params.Arguments), start, duration, baseCost, result, err)
		return result, errors.WithStack(err)
	}
}

// LoggerFromContext retrieves the per-request logger from the MCP context.
// Falls back to a shared logger if none is present in context.
func LoggerFromContext(ctx context.Context) logSDK.Logger {
	if logger, ok := ctx.Value(ctxkeys.Logger).(logSDK.Logger); ok && logger != nil {
		return logger
	}
	if logger, ok := ctx.Value(keyLogger).(logSDK.Logger); ok && logger != nil {
		return logger
	}
	return log.Logger.Named("mcp_fallback")
}

// recordToolInvocation writes one local audit row for a tool invocation. The
// recorded cost follows the classified billing outcome rather than the tool
// result, so an accepted consume is not hidden by a later provider failure.
func (s *Server) recordToolInvocation(ctx context.Context, toolName string, apiKey string, args map[string]any, startedAt time.Time, duration time.Duration, baseCost int, result *mcp.CallToolResult, invokeErr error) {
	if s.callLogger == nil {
		if s.logger != nil {
			s.logger.Debug("call logger is nil, skipping record", zap.String("tool", toolName))
		}
		return
	}

	params := redactToolAuditParameters(toolName, args)
	status := calllog.StatusSuccess
	errorMessage := ""

	if invokeErr != nil {
		status = calllog.StatusError
		errorMessage = invokeErr.Error()
	}

	if result != nil && result.IsError {
		status = calllog.StatusError
		if msg := toolErrorMessage(result); msg != "" {
			if errorMessage == "" {
				errorMessage = msg
			} else {
				errorMessage = fmt.Sprintf("%s | %s", errorMessage, msg)
			}
		}
	}

	// The recorded cost follows the billing outcome, not the tool result: a
	// consume that was accepted spent the quota even when the provider then
	// failed, and recording zero there would hide a real charge.
	billing := billingMetadataForInvocation(ctx, baseCost)
	costValue := 0
	if billing.Charged {
		costValue = baseCost
	}

	if duration < 0 {
		duration = 0
	}

	occurredAt := startedAt.UTC()
	if startedAt.IsZero() {
		occurredAt = time.Now().UTC()
	}

	input := calllog.RecordInput{
		ToolName:     toolName,
		APIKey:       apiKey,
		Status:       status,
		Cost:         costValue,
		Duration:     duration,
		Parameters:   params,
		ErrorMessage: errorMessage,
		OccurredAt:   occurredAt,
		Billing:      billing,
	}

	if err := s.callLogger.Record(ctx, input); err != nil {
		logger := s.logger
		if logger == nil {
			logger = log.Logger.Named("mcp")
		}
		logger.Warn("record call log", zap.Error(err), zap.String("tool", toolName))
	}
}

// argumentsMap normalizes MCP tool arguments into a string-keyed map.
func argumentsMap(raw any) map[string]any {
	switch value := raw.(type) {
	case nil:
		return nil
	case map[string]any:
		return value
	case map[string]string:
		result := make(map[string]any, len(value))
		for key, item := range value {
			result[key] = item
		}
		return result
	default:
		return map[string]any{"value": value}
	}
}

// toolErrorMessage extracts the human-readable text of an error tool result.
func toolErrorMessage(result *mcp.CallToolResult) string {
	if result == nil {
		return ""
	}
	if !result.IsError {
		return ""
	}
	for _, content := range result.Content {
		if textContent, ok := mcp.AsTextContent(content); ok {
			txt := strings.TrimSpace(textContent.Text)
			if txt != "" {
				return txt
			}
		}
	}
	if result.StructuredContent != nil {
		return fmt.Sprint(result.StructuredContent)
	}
	return ""
}
