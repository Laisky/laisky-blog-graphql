package tools

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpmemory "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory"
	mcpplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugin"
)

const (
	defaultMemoryProject   = "default"
	defaultMemorySessionID = "default"
	defaultMaxInputTok     = 120000
	defaultListDepth       = 8
	defaultListLimit       = 200
)

// memoryResponseItemSchema returns a permissive JSON schema for one Responses-style item.
func memoryResponseItemSchema() map[string]any {
	return map[string]any{
		schemaTypeKey:          schemaTypeObject,
		"additionalProperties": true,
	}
}

// MemoryService exposes memory lifecycle operations for MCP tools.
type MemoryService interface {
	BeforeTurn(context.Context, files.AuthContext, mcpmemory.BeforeTurnRequest) (mcpmemory.BeforeTurnResponse, error)
	AfterTurn(context.Context, files.AuthContext, mcpmemory.AfterTurnRequest) error
	RunMaintenance(context.Context, files.AuthContext, mcpmemory.SessionRequest) error
	ListDirWithAbstract(context.Context, files.AuthContext, mcpmemory.ListDirWithAbstractRequest) (mcpmemory.ListDirWithAbstractResponse, error)
}

// memoryAuthFromContext extracts memory auth from request context.
func memoryAuthFromContext(ctx context.Context) (files.AuthContext, bool) {
	auth, ok := fileAuthFromContext(ctx)
	if !ok {
		return files.AuthContext{}, false
	}
	return auth, true
}

// decodeMemoryRequest decodes tool arguments into request DTO.
func decodeMemoryRequest(req mcp.CallToolRequest, out any) error {
	if req.Params.Arguments == nil {
		data, marshalErr := json.Marshal(map[string]any{})
		if marshalErr != nil {
			return marshalErr
		}
		return json.Unmarshal(data, out)
	}

	data, err := json.Marshal(req.Params.Arguments)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// decodeMemoryBeforeTurnRequest decodes memory_before_turn arguments into request DTO.
// It accepts the tool request and target request DTO pointer, and returns a validation/decoding error when payload cannot be normalized.
func decodeMemoryBeforeTurnRequest(req mcp.CallToolRequest, out *mcpmemory.BeforeTurnRequest) error {
	arguments := map[string]any{}
	if req.Params.Arguments != nil {
		typedArguments, ok := req.Params.Arguments.(map[string]any)
		if ok {
			arguments = typedArguments
		} else {
			data, err := json.Marshal(req.Params.Arguments)
			if err != nil {
				return mcpmemory.NewError(mcpmemory.ErrCodeInvalidArgument, "invalid request payload", false)
			}
			if err = json.Unmarshal(data, &arguments); err != nil {
				return mcpmemory.NewError(mcpmemory.ErrCodeInvalidArgument, "invalid request payload", false)
			}
		}
	}

	normalizedArguments, err := normalizeBeforeTurnArguments(arguments)
	if err != nil {
		return err
	}

	data, err := json.Marshal(normalizedArguments)
	if err != nil {
		return err
	}

	if err = json.Unmarshal(data, out); err != nil {
		return mcpmemory.NewError(mcpmemory.ErrCodeInvalidArgument, "invalid request payload", false)
	}

	return nil
}

// normalizeBeforeTurnArguments normalizes memory_before_turn payload into decode-friendly JSON arguments.
// It accepts raw tool arguments and returns a cloned argument map with compatibility coercions applied.
func normalizeBeforeTurnArguments(arguments map[string]any) (map[string]any, error) {
	normalized := make(map[string]any, len(arguments))
	for key, value := range arguments {
		normalized[key] = value
	}

	if _, exists := normalized["current_input"]; !exists {
		if currentInputText, textExists := normalized["current_input_text"]; textExists {
			normalized["current_input"] = currentInputText
		}
	}

	currentInput, exists := normalized["current_input"]
	if !exists {
		return normalized, nil
	}

	normalizedCurrentInput, err := normalizeCurrentInputArgument(currentInput)
	if err != nil {
		return nil, err
	}

	normalized["current_input"] = normalizedCurrentInput
	return normalized, nil
}

// normalizeCurrentInputArgument normalizes a current_input argument into an array payload.
// It accepts a raw current_input value and returns either an array-compatible value or a typed validation error.
func normalizeCurrentInputArgument(value any) (any, error) {
	switch typedValue := value.(type) {
	case nil:
		return []any{}, nil
	case string:
		return []any{buildCurrentInputTextItem(typedValue)}, nil
	case map[string]any:
		return []any{typedValue}, nil
	case []any:
		return typedValue, nil
	default:
		return nil, mcpmemory.NewError(mcpmemory.ErrCodeInvalidArgument, "current_input must be an array of response items or a string", false)
	}
}

// buildCurrentInputTextItem builds one user message item for plain-text current_input compatibility.
// It accepts plain user text and returns a single Responses-style message item.
func buildCurrentInputTextItem(text string) map[string]any {
	return map[string]any{
		schemaTypeKey: itemTypeMessage,
		"role":        "user",
		contentKey: []map[string]any{{
			schemaTypeKey: "input_text",
			"text":        text,
		}},
	}
}

// memoryToolErrorResult builds structured tool errors for memory tools.
func memoryToolErrorResult(code mcpmemory.ErrorCode, message string, retryable bool) *mcp.CallToolResult {
	return memoryToolErrorResultWithExtras(code, message, retryable, nil)
}

// memoryToolErrorResultWithExtras builds structured tool errors for memory tools with additional metadata.
func memoryToolErrorResultWithExtras(code mcpmemory.ErrorCode, message string, retryable bool, extras map[string]any) *mcp.CallToolResult {
	payload := map[string]any{
		"code":      string(code),
		messageKey:  message,
		"retryable": retryable,
	}
	for key, value := range extras {
		payload[key] = value
	}
	result, err := mcp.NewToolResultJSON(payload)
	if err != nil {
		return mcp.NewToolResultError(message)
	}
	result.IsError = true
	return result
}

// memoryToolErrorFromErr maps service errors to structured tool results.
func memoryToolErrorFromErr(err error) *mcp.CallToolResult {
	if err == nil {
		return nil
	}
	if resolveErr, ok := mcpplugin.AsResolveError(err); ok {
		return memoryToolErrorResultWithExtras(
			mcpmemory.ErrCodeInvalidArgument,
			resolveErr.Error(),
			false,
			map[string]any{"available_plugins": resolveErr.Available},
		)
	}
	typed, ok := mcpmemory.AsError(err)
	if ok {
		return memoryToolErrorResult(typed.Code, typed.Message, typed.Retryable)
	}

	if fileErr, fileErrOK := files.AsError(err); fileErrOK {
		if fileErr.Code == files.ErrCodeVersionConflict {
			// This high-level lifecycle request has no stale precondition from
			// the caller; retry reruns its plan against the current snapshot.
			return memoryToolErrorResult(mcpmemory.ErrCodeResourceBusy, fileErr.Message, true)
		}
		return memoryToolErrorResult(mapFileErrorCodeToMemory(fileErr.Code), fileErr.Message, fileErr.Retryable)
	}

	return memoryToolErrorResult(mcpmemory.ErrCodeInternal, "internal error", true)
}

// mapFileErrorCodeToMemory maps file-layer error codes into memory-tool error categories.
func mapFileErrorCodeToMemory(code files.ErrorCode) mcpmemory.ErrorCode {
	switch code {
	case files.ErrCodePermissionDenied:
		return mcpmemory.ErrCodePermissionDenied
	case files.ErrCodeResourceBusy, files.ErrCodeRateLimited:
		return mcpmemory.ErrCodeResourceBusy
	case files.ErrCodeInvalidPath,
		files.ErrCodeInvalidOffset,
		files.ErrCodeInvalidQuery,
		files.ErrCodeNotDirectory,
		files.ErrCodeIsDirectory,
		files.ErrCodePayloadTooLarge,
		files.ErrCodeQuotaExceeded,
		files.ErrCodeAlreadyExists,
		files.ErrCodeNotFound,
		files.ErrCodeNotEmpty:
		return mcpmemory.ErrCodeInvalidArgument
	default:
		return mcpmemory.ErrCodeInternal
	}
}

// applyMemoryDefaultsBeforeTurn fills optional memory_before_turn fields with defaults.
func applyMemoryDefaultsBeforeTurn(request *mcpmemory.BeforeTurnRequest) {
	request.Project = normalizeMemoryStringDefault(request.Project, defaultMemoryProject)
	request.SessionID = normalizeMemoryStringDefault(request.SessionID, defaultMemorySessionID)
	request.TurnID = normalizeMemoryTurnID(request.TurnID)
	if request.MaxInputTok <= 0 {
		request.MaxInputTok = defaultMaxInputTok
	}
}

// applyMemoryDefaultsAfterTurn fills optional memory_after_turn fields with defaults.
func applyMemoryDefaultsAfterTurn(request *mcpmemory.AfterTurnRequest) {
	request.Project = normalizeMemoryStringDefault(request.Project, defaultMemoryProject)
	request.SessionID = normalizeMemoryStringDefault(request.SessionID, defaultMemorySessionID)
	request.TurnID = normalizeMemoryTurnID(request.TurnID)
}

// applyMemoryDefaultsSession fills optional session-scoped request fields with defaults.
func applyMemoryDefaultsSession(request *mcpmemory.SessionRequest) {
	request.Project = normalizeMemoryStringDefault(request.Project, defaultMemoryProject)
	request.SessionID = normalizeMemoryStringDefault(request.SessionID, defaultMemorySessionID)
}

// applyMemoryDefaultsListDir fills optional list_dir_with_abstract fields with defaults.
func applyMemoryDefaultsListDir(request *mcpmemory.ListDirWithAbstractRequest) {
	request.Project = normalizeMemoryStringDefault(request.Project, defaultMemoryProject)
	request.SessionID = normalizeMemoryStringDefault(request.SessionID, defaultMemorySessionID)
	if request.Depth <= 0 {
		request.Depth = defaultListDepth
	}
	if request.Limit <= 0 {
		request.Limit = defaultListLimit
	}
}

// normalizeMemoryStringDefault trims value and returns fallback when empty.
func normalizeMemoryStringDefault(value string, fallback string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}

	return trimmed
}

// normalizeMemoryTurnID trims turnID and generates a default one when empty.
func normalizeMemoryTurnID(turnID string) string {
	trimmed := strings.TrimSpace(turnID)
	if trimmed != "" {
		return trimmed
	}

	return generateMemoryTurnID(time.Now().UTC())
}

// generateMemoryTurnID builds a monotonic turn identifier with short random suffix.
func generateMemoryTurnID(now time.Time) string {
	return "turn-" + strconv.FormatInt(now.UTC().UnixMilli(), 10) + "-" + generateMemoryTurnIDSuffix()
}

// generateMemoryTurnIDSuffix creates a short random lowercase hex suffix.
func generateMemoryTurnIDSuffix() string {
	randomBytes := make([]byte, 3)
	if _, err := rand.Read(randomBytes); err == nil {
		return hex.EncodeToString(randomBytes)
	}

	fallback := time.Now().UTC().UnixNano()
	return hex.EncodeToString([]byte{byte(fallback), byte(fallback >> 8), byte(fallback >> 16)}) //nolint:gosec // G115 intentional truncation for random suffix
}
