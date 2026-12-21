package mcpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/events"
	"github.com/example/gemini-workspace/internal/mcpserver"
	"github.com/example/gemini-workspace/internal/service"
	"github.com/example/gemini-workspace/internal/testutil"
	"github.com/example/gemini-workspace/internal/workspace"
)

type harness struct {
	svc    *service.Service
	srv    *mcpserver.Server
	client *mcp.ClientSession
	state  string
	root   string
}

func newHarness(t *testing.T, setup func(root string), mutate func(*service.Options)) *harness {
	t.Helper()
	root := testutil.Repo(t)
	if setup != nil {
		setup(root)
	}
	state := filepath.Join(t.TempDir(), "state")
	opts := service.Options{Root: root, StateDir: state}
	if mutate != nil {
		mutate(&opts)
	}
	svc, err := service.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := mcpserver.New(svc)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		_ = ss.Close()
		t.Fatal(err)
	}
	h := &harness{svc: svc, srv: srv, client: cs, state: state, root: root}
	t.Cleanup(func() {
		_ = cs.Close()
		_ = ss.Close()
		_ = svc.Close()
	})
	return h
}

func call(t *testing.T, h *harness, name string, args any) (*mcp.CallToolResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return h.client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

type envelope struct {
	OK         bool            `json:"ok"`
	Revision   string          `json:"revision"`
	Data       map[string]any  `json:"data"`
	Truncated  bool            `json:"truncated"`
	NextCursor *string         `json:"next_cursor"`
	Error      *errcode.Error  `json:"error"`
	Raw        json.RawMessage `json:"-"`
}

func parseEnv(t *testing.T, res *mcp.CallToolResult) envelope {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("empty tool result")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("unexpected content type %T", res.Content[0])
	}
	var env envelope
	env.Raw = json.RawMessage(tc.Text)
	if err := json.Unmarshal([]byte(tc.Text), &env); err != nil {
		t.Fatalf("invalid envelope JSON: %v (%s)", err, tc.Text)
	}
	// structuredContent must be consistent with content when present.
	if res.StructuredContent != nil {
		sb, _ := json.Marshal(res.StructuredContent)
		var a, b any
		_ = json.Unmarshal([]byte(tc.Text), &a)
		_ = json.Unmarshal(sb, &b)
		ab, _ := json.Marshal(a)
		bb, _ := json.Marshal(b)
		if string(ab) != string(bb) {
			t.Fatalf("structuredContent differs from content:\n%s\n%s", ab, bb)
		}
	}
	return env
}

func TestToolListStrictSchemasAndParamErrors(t *testing.T) {
	h := newHarness(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("one\n"), 0o644)
		testutil.CommitAll(t, root, "base")
	}, nil)
	ctx := context.Background()
	tools, err := h.client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantNames := map[string]bool{
		"workspace_overview": true, "workspace_changes": true, "workspace_diff": true,
		"code_symbol": true, "code_references": true, "code_diagnostics": true,
		"checkpoint_list": true, "restore_preview": true, "memory_search": true,
	}
	if len(tools.Tools) != len(wantNames) {
		t.Fatalf("expected %d tools, got %d", len(wantNames), len(tools.Tools))
	}
	for _, tool := range tools.Tools {
		if !wantNames[tool.Name] {
			t.Errorf("unexpected tool %q", tool.Name)
		}
		b, _ := json.Marshal(tool.InputSchema)
		var schema map[string]any
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatalf("%s schema invalid: %v", tool.Name, err)
		}
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Errorf("%s schema is not strict: %s", tool.Name, b)
		}
		if tool.OutputSchema == nil {
			t.Errorf("%s missing output schema", tool.Name)
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint && tool.Name != "restore_preview" {
			t.Errorf("%s annotations wrong: %+v", tool.Name, tool.Annotations)
		}
	}
	// Unknown fields -> JSON-RPC invalid params (-32602).
	_, err = call(t, h, "workspace_overview", map[string]any{"extra": 1})
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
		t.Fatalf("expected -32602 for unknown field, got %v (%T)", err, err)
	}
	// Missing required args.
	_, err = call(t, h, "workspace_diff", map[string]any{"file_id": "x"})
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
		t.Fatalf("expected -32602 for missing revision, got %v", err)
	}
	// Wrong type for line.
	_, err = call(t, h, "code_references", map[string]any{"file_id": "x", "line": "not-an-int", "column": 0})
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
		t.Fatalf("expected -32602 for wrong type, got %v", err)
	}
	// Non-object arguments.
	_, err = call(t, h, "memory_search", []any{"x"})
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
		t.Fatalf("expected -32602 for non-object args, got %v", err)
	}
	// limit out of range.
	_, err = call(t, h, "memory_search", map[string]any{"query": "x", "limit": 51})
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
		t.Fatalf("expected -32602 for limit>50, got %v", err)
	}
}

func TestToolsEndToEndOverMCP(t *testing.T) {
	h := newHarness(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("one\n"), 0o644)
		testutil.WriteFile(t, root, "AGENTS.md", []byte("rules\n"), 0o644)
		testutil.CommitAll(t, root, "base")
	}, func(o *service.Options) { o.DiffBudget = 1024 })
	// Overview.
	res, err := call(t, h, "workspace_overview", map[string]any{})
	if err != nil || res.IsError {
		t.Fatalf("overview: res=%+v err=%v", res, err)
	}
	env := parseEnv(t, res)
	if !env.OK || env.Data["branch"] != "main" || env.Error != nil {
		t.Fatalf("overview envelope wrong: %+v", env)
	}
	rev := env.Revision
	baseline := env.Data["baseline_id"].(string)
	if rules := env.Data["rules"].([]any); len(rules) != 1 || rules[0] != "AGENTS.md" {
		t.Fatalf("rules missing: %+v", env.Data["rules"])
	}
	// User-fixable error is isError with OUT_OF_SCOPE.
	res, err = call(t, h, "workspace_diff", map[string]any{"file_id": "bogus", "revision": rev})
	if err != nil {
		t.Fatalf("expected tool error result, got protocol error %v", err)
	}
	env = parseEnv(t, res)
	if !res.IsError || env.OK || env.Error == nil || env.Error.Code != errcode.OutOfScope {
		t.Fatalf("expected OUT_OF_SCOPE isError, got %+v", env)
	}
	// Changes lists the modified file.
	testutil.WriteFile(t, h.root, "a.txt", []byte("two\n"), 0o644)
	res, err = call(t, h, "workspace_changes", map[string]any{})
	if err != nil || res.IsError {
		t.Fatalf("changes: %+v err=%v", res, err)
	}
	env = parseEnv(t, res)
	items := env.Data["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("changes items: %+v", items)
	}
	it := items[0].(map[string]any)
	fileID := it["file_id"].(string)
	rev = env.Revision
	// Diff with returned revision.
	res, err = call(t, h, "workspace_diff", map[string]any{"file_id": fileID, "revision": rev})
	if err != nil || res.IsError {
		t.Fatalf("diff: %+v err=%v", res, err)
	}
	env = parseEnv(t, res)
	if env.Data["diff"].(string) == "" || !strings.Contains(env.Data["diff"].(string), "+two") {
		t.Fatalf("diff content wrong: %+v", env.Data)
	}
	// Stale revision -> isError STALE_REVISION.
	res, err = call(t, h, "workspace_diff", map[string]any{"file_id": fileID, "revision": "r1"})
	if err != nil {
		t.Fatal(err)
	}
	env = parseEnv(t, res)
	if !res.IsError || env.Error == nil || env.Error.Code != errcode.StaleRevision {
		t.Fatalf("expected STALE_REVISION, got %+v", env)
	}
	// checkpoint_list.
	res, err = call(t, h, "checkpoint_list", map[string]any{})
	if err != nil || res.IsError {
		t.Fatalf("checkpoint_list: %+v err=%v", res, err)
	}
	env = parseEnv(t, res)
	cps := env.Data["checkpoints"].([]any)
	if len(cps) != 1 || cps[0].(map[string]any)["coverage"] != "complete" {
		t.Fatalf("checkpoints wrong: %+v", cps)
	}
	// restore_preview (plan only).
	res, err = call(t, h, "restore_preview", map[string]any{"checkpoint_id": baseline, "file_ids": []string{fileID}})
	if err != nil || res.IsError {
		t.Fatalf("restore_preview: %+v err=%v", res, err)
	}
	env = parseEnv(t, res)
	if env.Data["allowed"] != true || env.Data["preview_id"] == "" {
		t.Fatalf("preview wrong: %+v", env.Data)
	}
	// restore_preview with unknown id -> OUT_OF_SCOPE.
	res, _ = call(t, h, "restore_preview", map[string]any{"checkpoint_id": baseline, "file_ids": []string{"bogus"}})
	env = parseEnv(t, res)
	if env.Error == nil || env.Error.Code != errcode.OutOfScope {
		t.Fatalf("expected OUT_OF_SCOPE, got %+v", env)
	}
	// code_symbol fallback.
	testutil.WriteFile(t, h.root, "main.go", []byte("package main\nfunc Hello() {}\n"), 0o644)
	res, err = call(t, h, "code_symbol", map[string]any{"query": "hello"})
	if err != nil || res.IsError {
		t.Fatalf("code_symbol: %+v err=%v", res, err)
	}
	env = parseEnv(t, res)
	if env.Data["source"] != "builtin" || env.Data["index_state"] != "partial" || len(env.Data["symbols"].([]any)) != 1 {
		t.Fatalf("fallback symbols wrong: %+v", env.Data)
	}
	// LSP-only tools unavailable (no gopls/fake lsp command).
	symID := env.Data["symbols"].([]any)[0].(map[string]any)["file_id"].(string)
	newRev := env.Revision
	res, err = call(t, h, "code_references", map[string]any{"file_id": symID, "line": 0, "column": 0})
	if err != nil {
		t.Fatal(err)
	}
	env = parseEnv(t, res)
	if !res.IsError || env.Error == nil || env.Error.Code != errcode.Unavailable {
		t.Fatalf("expected UNAVAILABLE refs, got %+v", env)
	}
	res, err = call(t, h, "code_diagnostics", map[string]any{"file_id": symID, "revision": newRev})
	if err != nil {
		t.Fatal(err)
	}
	env = parseEnv(t, res)
	if !res.IsError || env.Error == nil || env.Error.Code != errcode.Unavailable {
		t.Fatalf("expected UNAVAILABLE diags, got %+v", env)
	}
	// memory_search roundtrip.
	ev, err := events.Open(events.Options{Path: filepath.Join(h.state, "state.db")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ev.AddDecision(h.svc.WorkspaceID(), "Use official MCP SDK and strict schemas", "user", "abc", ""); err != nil {
		t.Fatal(err)
	}
	ev.Close()
	res, err = call(t, h, "memory_search", map[string]any{"query": "official MCP"})
	if err != nil || res.IsError {
		t.Fatalf("memory_search: %+v err=%v", res, err)
	}
	env = parseEnv(t, res)
	if env.Data["count"].(float64) != 1 || len(env.Data["hits"].([]any)) != 1 {
		t.Fatalf("memory hits wrong: %+v", env.Data)
	}
}

func TestIncompleteSnapshotOverMCP(t *testing.T) {
	h := newHarness(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("one\n"), 0o644)
		testutil.WriteFile(t, root, ".env", []byte("SECRET=1\n"), 0o600)
		testutil.CommitAll(t, root, "base")
	}, nil)
	res, err := call(t, h, "workspace_overview", map[string]any{})
	if err != nil || res.IsError {
		t.Fatal(err)
	}
	env := parseEnv(t, res)
	if env.Data["baseline_coverage"] != "incomplete" {
		t.Fatalf("expected incomplete coverage: %+v", env.Data)
	}
	baseline := env.Data["baseline_id"].(string)
	// Same file_id as workspace_changes would return; preview is blocked.
	id := workspace.FileIDForPath("a.txt")
	res, err = call(t, h, "restore_preview", map[string]any{"checkpoint_id": baseline, "file_ids": []string{id}})
	if err != nil {
		t.Fatal(err)
	}
	env = parseEnv(t, res)
	if !res.IsError || env.Error == nil || env.Error.Code != errcode.IncompleteSnapshot {
		t.Fatalf("expected INCOMPLETE_SNAPSHOT, got %+v", env)
	}
}

func TestE2EStdioProcessAndCleanup(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "a.txt", []byte("one\n"), 0o644)
	testutil.CommitAll(t, root, "base")
	state := filepath.Join(t.TempDir(), "state")
	bin := filepath.Join(t.TempDir(), "workspace-mcp")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/workspace-mcp")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build binary: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "--root", root, "--state-dir", state)
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "workspace_overview", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("e2e overview: res=%+v err=%v", res, err)
	}
	env := parseEnv(t, res)
	if env.Data["branch"] != "main" {
		t.Fatalf("e2e overview data: %+v", env.Data)
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	// Wait briefly for process cleanup and verify no lock file remains.
	deadline := time.Now().Add(5 * time.Second)
	for {
		matches, _ := filepath.Glob(filepath.Join(state, "locks", "*.lock"))
		if len(matches) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lock file not cleaned up: %v", matches)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Verify session was closed in the state DB.
	ev, err := events.Open(events.Options{Path: filepath.Join(state, "state.db"), ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	sessions, err := ev.ListSessions(envWorkspaceID(t, root))
	if err != nil || len(sessions) == 0 || sessions[0].Status != "closed" {
		t.Fatalf("session not closed: %+v err=%v", sessions, err)
	}
}

func envWorkspaceID(t *testing.T, root string) string {
	t.Helper()
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	return ws.WorkspaceID()
}
