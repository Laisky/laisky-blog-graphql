package tools

import (
	"context"
	"encoding/json"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
)

const (
	atomicStringSchema  = "string"
	atomicIntegerSchema = "integer"
	// FileSnapshotAtomicToolName returns physical namespace metadata and a revision.
	FileSnapshotAtomicToolName = "file_snapshot_atomic"
	// FileCommitAtomicToolName applies a conditional atomic physical batch.
	FileCommitAtomicToolName = "file_commit_atomic"
)

// AtomicFileService is the physical FileIO backend used by the batch tools.
type AtomicFileService interface {
	SupportsAtomic() bool
	SnapshotAtomic(context.Context, files.AuthContext, string, string) (files.AtomicSnapshot, error)
	CommitAtomic(context.Context, files.AuthContext, string, string, string, string, []files.AtomicMutation) error
}

// FileAtomicTool implements one of the two native FileIO batch operations.
type FileAtomicTool struct {
	service AtomicFileService
	write   bool
}

// NewFileAtomicTools returns no tools for backends without native support.
func NewFileAtomicTools(service AtomicFileService) []FileAtomicTool {
	if service == nil || !service.SupportsAtomic() {
		return nil
	}
	return []FileAtomicTool{{service: service}, {service: service, write: true}}
}

// Definition describes the physical batch protocol and its replay contract.
func (t FileAtomicTool) Definition() mcp.Tool {
	project := mcp.WithString("project", mcp.Required(), mcp.Description("Physical project owned by the caller. Does not include inherited defaults."))
	root := mcp.WithString("root", mcp.Required(), mcp.Description("Absolute path of the physical namespace."))
	if !t.write {
		return mcp.NewTool(FileSnapshotAtomicToolName, mcp.WithDescription("Read versioned physical file metadata and an atomic namespace revision."),
			project, root, mcp.WithReadOnlyHintAnnotation(true), mcp.WithIdempotentHintAnnotation(true))
	}
	return mcp.NewTool(FileCommitAtomicToolName,
		mcp.WithDescription("Apply required exact-file mutations atomically (up to 256 required, 16 optional, 4 MB content and 4 MB file processing). Reuse the same request_id and arguments after a lost acknowledgement."),
		project, root,
		mcp.WithString("revision", mcp.Required(), mcp.Description("Opaque revision returned by file_snapshot_atomic; valid for one hour for new work.")),
		mcp.WithString("request_id", mcp.Required(), mcp.Description("Unique transaction id for durable replay.")),
		mcp.WithArray("operations", mcp.Required(), mcp.MaxItems(files.MaxAtomicOperations), mcp.Items(map[string]any{
			schemaTypeKey: schemaTypeObject, schemaRequiredKey: []string{"path", "operation"}, "additionalProperties": false,
			schemaPropertiesKey: map[string]any{
				"path":      map[string]any{schemaTypeKey: atomicStringSchema},
				"operation": map[string]any{schemaTypeKey: atomicStringSchema, "enum": []string{"append", "overwrite", "truncate", "delete"}},
				contentKey:  map[string]any{schemaTypeKey: atomicStringSchema},
				"offset":    map[string]any{schemaTypeKey: atomicIntegerSchema, "minimum": 0},
				"optional":  map[string]any{schemaTypeKey: "boolean", "description": "May be omitted by the server without failing required writes."},
			},
		})), mcp.WithDestructiveHintAnnotation(true), mcp.WithIdempotentHintAnnotation(true))
}

type fileAtomicArguments struct {
	Project    string                 `json:"project"`
	Root       string                 `json:"root"`
	Revision   string                 `json:"revision"`
	RequestID  string                 `json:"request_id"`
	Operations []files.AtomicMutation `json:"operations"`
}

// Handle checks verified authority and dispatches to the native FileIO boundary.
func (t FileAtomicTool) Handle(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	auth, ok := fileAuthFromContext(ctx)
	if !ok {
		return fileToolErrorResult(files.ErrCodePermissionDenied, "missing authorization", false), nil
	}
	var args fileAtomicArguments
	if err := req.BindArguments(&args); err != nil || args.Project == "" || args.Root == "" {
		return fileToolErrorResult(files.ErrCodeInvalidArgument, "project and root are required", false), nil //nolint:nilerr // failure encoded in the result
	}
	var out any
	if t.write {
		if args.Operations == nil || args.Revision == "" || args.RequestID == "" {
			return fileToolErrorResult(files.ErrCodeInvalidArgument, "operations, revision and request_id are required", false), nil
		}
		err := t.service.CommitAtomic(ctx, auth, args.Project, args.Root, args.Revision, args.RequestID, args.Operations)
		if err != nil {
			return fileToolErrorFromErr(err), nil //nolint:nilerr // failure encoded in the result
		}
		out = map[string]bool{"committed": true}
	} else {
		result, err := t.service.SnapshotAtomic(ctx, auth, args.Project, args.Root)
		if err != nil {
			return fileToolErrorFromErr(err), nil //nolint:nilerr // failure encoded in the result
		}
		out = result
	}
	result, err := json.Marshal(out)
	if err != nil {
		return fileToolErrorResult(files.ErrCodeSearchBackend, "failed to encode response", true), nil //nolint:nilerr // failure encoded in the result
	}
	return mcp.NewToolResultText(string(result)), nil
}
