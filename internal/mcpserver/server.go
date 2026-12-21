// Package mcpserver exposes the workspace tool contract over the official MCP
// Go SDK with strict JSON Schema input validation and JSON-RPC param errors.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example/gemini-workspace/internal/service"
)

type Server struct {
	svc   *service.Service
	inner *mcp.Server
}

func invalidParams(format string, args ...any) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

func decodeArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		raw = json.RawMessage(`{}`)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected trailing data in arguments")
	}
	return nil
}

func toResult(env service.Envelope) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("marshal tool result: %w", err)
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(b)}},
		StructuredContent: json.RawMessage(append([]byte(nil), b...)),
		IsError:           !env.OK,
	}, nil
}

var envelopeOutputSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"ok":        map[string]any{"type": "boolean"},
		"revision":  map[string]any{"type": "string"},
		"data":      map[string]any{},
		"truncated": map[string]any{"type": "boolean"},
		"next_cursor": map[string]any{
			"type": []string{"string", "null"},
		},
		"error": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code":    map[string]any{"type": "string"},
				"message": map[string]any{"type": "string"},
				"details": map[string]any{},
			},
			"required":             []string{"code", "message"},
			"additionalProperties": false,
		},
	},
	"required":             []string{"ok", "revision", "data", "truncated", "next_cursor"},
	"additionalProperties": false,
}

func objectSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func boolPtr(b bool) *bool { return &b }

func readonlyAnnotations() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false), DestructiveHint: boolPtr(false)}
}

func previewAnnotations() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: false, OpenWorldHint: boolPtr(false), DestructiveHint: boolPtr(false), IdempotentHint: false}
}

// New creates the MCP server with all nine documented tools.
func New(svc *service.Service) *Server {
	s := &Server{svc: svc}
	s.inner = mcp.NewServer(&mcp.Implementation{Name: "workspace-mcp", Version: "0.2.0"}, &mcp.ServerOptions{
		Instructions: "Read-only workspace tools for one explicitly authorized Git repository. Use workspace_overview at task start, workspace_changes for file lists, workspace_diff for content, and restore_preview for plans. Restores are executed only with the local review CLI.",
	})
	s.inner.AddTool(&mcp.Tool{
		Name:         "workspace_overview",
		Title:        "Workspace overview",
		Description:  "Return branch, HEAD, change counts, rule paths, capabilities and the session baseline ID. No file contents are returned. Default output budget 4 KiB.",
		InputSchema:  objectSchema(map[string]any{}),
		OutputSchema: envelopeOutputSchema,
		Annotations:  readonlyAnnotations(),
	}, s.handleOverview)
	s.inner.AddTool(&mcp.Tool{
		Name:        "workspace_changes",
		Title:       "Workspace changes",
		Description: "List changed files with before/after summaries, paginated to at most 50 items. baseline is optional: omit or use HEAD for changes relative to HEAD, or pass the overview baseline_id/session for changes since this session started. Pass next_cursor unchanged to continue. Stale cursors return STALE_REVISION.",
		InputSchema: objectSchema(map[string]any{
			"baseline": map[string]any{"type": "string", "description": "Optional baseline: HEAD (default), session, or a checkpoint ID from overview/checkpoint_list."},
			"cursor":   map[string]any{"type": "string", "description": "Opaque next_cursor from the previous page."},
		}),
		OutputSchema: envelopeOutputSchema,
		Annotations:  readonlyAnnotations(),
	}, s.handleChanges)
	s.inner.AddTool(&mcp.Tool{
		Name:        "workspace_diff",
		Title:       "Workspace diff",
		Description: "Return a unified diff for one file_id from workspace_changes at the given revision. Default output budget 16 KiB; use next_cursor to continue a truncated diff. Binary files, symlinks, submodules and oversized files return metadata only. Stale revisions and cursors return STALE_REVISION.",
		InputSchema: objectSchema(map[string]any{
			"file_id":  map[string]any{"type": "string", "minLength": 1},
			"revision": map[string]any{"type": "string", "minLength": 1, "description": "revision from workspace_overview/workspace_changes."},
			"cursor":   map[string]any{"type": "string", "description": "Opaque next_cursor from the previous diff chunk."},
		}, "file_id", "revision"),
		OutputSchema: envelopeOutputSchema,
		Annotations:  readonlyAnnotations(),
	}, s.handleDiff)
	s.inner.AddTool(&mcp.Tool{
		Name:        "code_symbol",
		Title:       "Code symbol search",
		Description: "Search workspace symbols (maximum 20 matches). Uses LSP when available, otherwise a rebuildable built-in lexical index with index_state=partial. Range coordinates are 0-based line and 0-based Unicode code point column.",
		InputSchema: objectSchema(map[string]any{
			"query":    map[string]any{"type": "string", "minLength": 1},
			"language": map[string]any{"type": "string", "description": "Optional language filter, e.g. go or python."},
		}, "query"),
		OutputSchema: envelopeOutputSchema,
		Annotations:  readonlyAnnotations(),
	}, s.handleSymbol)
	s.inner.AddTool(&mcp.Tool{
		Name:        "code_references",
		Title:       "Code references",
		Description: "Find references for a symbol position via LSP. line and column are 0-based; column counts Unicode code points in the line and is converted to the negotiated LSP encoding. Returns UNAVAILABLE when no LSP is configured.",
		InputSchema: objectSchema(map[string]any{
			"file_id": map[string]any{"type": "string", "minLength": 1},
			"line":    map[string]any{"type": "integer", "minimum": 0},
			"column":  map[string]any{"type": "integer", "minimum": 0},
		}, "file_id", "line", "column"),
		OutputSchema: envelopeOutputSchema,
		Annotations:  readonlyAnnotations(),
	}, s.handleReferences)
	s.inner.AddTool(&mcp.Tool{
		Name:        "code_diagnostics",
		Title:       "Code diagnostics",
		Description: "Return LSP diagnostics for a file at a specific revision. index_state=indexing with an empty list means results are not ready and must not be read as no errors. Stale revisions return STALE_REVISION.",
		InputSchema: objectSchema(map[string]any{
			"file_id":  map[string]any{"type": "string", "minLength": 1},
			"revision": map[string]any{"type": "string", "minLength": 1},
		}, "file_id", "revision"),
		OutputSchema: envelopeOutputSchema,
		Annotations:  readonlyAnnotations(),
	}, s.handleDiagnostics)
	s.inner.AddTool(&mcp.Tool{
		Name:         "checkpoint_list",
		Title:        "Checkpoint list",
		Description:  "List this session's snapshots with time, scope, coverage and integrity status.",
		InputSchema:  objectSchema(map[string]any{}),
		OutputSchema: envelopeOutputSchema,
		Annotations:  readonlyAnnotations(),
	}, s.handleCheckpoints)
	s.inner.AddTool(&mcp.Tool{
		Name:        "restore_preview",
		Title:       "Restore preview",
		Description: "Create a local restore preview (plan) for checkpoint_id and file_ids. Never modifies workspace files. Execution requires the local review CLI with explicit approval. Incomplete snapshots return INCOMPLETE_SNAPSHOT; conflicts reject execution.",
		InputSchema: objectSchema(map[string]any{
			"checkpoint_id": map[string]any{"type": "string", "minLength": 1},
			"file_ids": map[string]any{
				"type": "array", "minItems": 1, "maxItems": 200, "uniqueItems": true,
				"items": map[string]any{"type": "string", "minLength": 1},
			},
		}, "checkpoint_id", "file_ids"),
		OutputSchema: envelopeOutputSchema,
		Annotations:  previewAnnotations(),
	}, s.handleRestorePreview)
	s.inner.AddTool(&mcp.Tool{
		Name:        "memory_search",
		Title:       "Memory search",
		Description: "Search reviewed L3 project decisions for this workspace. Returns matching summaries with source, date and related commit (default limit 5).",
		InputSchema: objectSchema(map[string]any{
			"query": map[string]any{"type": "string", "minLength": 1},
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "default": 5},
		}, "query"),
		OutputSchema: envelopeOutputSchema,
		Annotations:  readonlyAnnotations(),
	}, s.handleMemorySearch)
	return s
}

func (s *Server) Run(ctx context.Context, transport mcp.Transport) error {
	return s.inner.Run(ctx, transport)
}

// Connect attaches the MCP server to a transport (used by in-memory tests).
func (s *Server) Connect(ctx context.Context, transport mcp.Transport) (*mcp.ServerSession, error) {
	return s.inner.Connect(ctx, transport, nil)
}

func (s *Server) handleOverview(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct{}
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return nil, invalidParams("%v", err)
	}
	return toResult(s.svc.Overview(ctx))
}

func (s *Server) handleChanges(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		Baseline string `json:"baseline"`
		Cursor   string `json:"cursor"`
	}
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return nil, invalidParams("%v", err)
	}
	return toResult(s.svc.Changes(ctx, args.Baseline, args.Cursor))
}

func (s *Server) handleDiff(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		FileID   string `json:"file_id"`
		Revision string `json:"revision"`
		Cursor   string `json:"cursor"`
	}
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return nil, invalidParams("%v", err)
	}
	if strings.TrimSpace(args.FileID) == "" || strings.TrimSpace(args.Revision) == "" {
		return nil, invalidParams("file_id and revision are required")
	}
	return toResult(s.svc.Diff(ctx, args.FileID, args.Revision, args.Cursor))
}

func (s *Server) handleSymbol(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		Query    string `json:"query"`
		Language string `json:"language"`
	}
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return nil, invalidParams("%v", err)
	}
	if strings.TrimSpace(args.Query) == "" {
		return nil, invalidParams("query must not be empty")
	}
	return toResult(s.svc.CodeSymbol(ctx, args.Query, args.Language))
}

func (s *Server) handleReferences(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		FileID string      `json:"file_id"`
		Line   json.Number `json:"line"`
		Column json.Number `json:"column"`
	}
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return nil, invalidParams("%v", err)
	}
	if strings.TrimSpace(args.FileID) == "" || args.Line == "" || args.Column == "" {
		return nil, invalidParams("file_id, line and column are required")
	}
	line, err := args.Line.Int64()
	if err != nil || line < 0 {
		return nil, invalidParams("line must be a non-negative integer")
	}
	col, err := args.Column.Int64()
	if err != nil || col < 0 {
		return nil, invalidParams("column must be a non-negative integer")
	}
	return toResult(s.svc.CodeReferences(ctx, args.FileID, int(line), int(col)))
}

func (s *Server) handleDiagnostics(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		FileID   string `json:"file_id"`
		Revision string `json:"revision"`
	}
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return nil, invalidParams("%v", err)
	}
	if strings.TrimSpace(args.FileID) == "" || strings.TrimSpace(args.Revision) == "" {
		return nil, invalidParams("file_id and revision are required")
	}
	return toResult(s.svc.CodeDiagnostics(ctx, args.FileID, args.Revision))
}

func (s *Server) handleCheckpoints(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct{}
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return nil, invalidParams("%v", err)
	}
	return toResult(s.svc.Checkpoints(ctx))
}

func (s *Server) handleRestorePreview(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		CheckpointID string   `json:"checkpoint_id"`
		FileIDs      []string `json:"file_ids"`
	}
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return nil, invalidParams("%v", err)
	}
	if strings.TrimSpace(args.CheckpointID) == "" || len(args.FileIDs) == 0 {
		return nil, invalidParams("checkpoint_id and non-empty file_ids are required")
	}
	if len(args.FileIDs) > 200 {
		return nil, invalidParams("file_ids exceeds maximum of 200 items")
	}
	for _, id := range args.FileIDs {
		if strings.TrimSpace(id) == "" {
			return nil, invalidParams("file_ids items must be non-empty strings")
		}
	}
	return toResult(s.svc.RestorePreview(ctx, args.CheckpointID, args.FileIDs))
}

func (s *Server) handleMemorySearch(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		Query string      `json:"query"`
		Limit json.Number `json:"limit"`
	}
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return nil, invalidParams("%v", err)
	}
	if strings.TrimSpace(args.Query) == "" {
		return nil, invalidParams("query must not be empty")
	}
	limit := 5
	if args.Limit != "" {
		n, err := args.Limit.Int64()
		if err != nil || n < 1 || n > 50 {
			return nil, invalidParams("limit must be an integer between 1 and 50")
		}
		limit = int(n)
	}
	return toResult(s.svc.MemorySearch(ctx, args.Query, limit))
}
