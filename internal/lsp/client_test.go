package lsp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/lsp"
	"github.com/example/gemini-workspace/internal/testutil"
	"github.com/example/gemini-workspace/internal/workspace"
)

// TestMain lets the test binary act as a fake LSP server when invoked by the
// manager as a child process.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && strings.Contains(strings.Join(os.Args[1:], " "), "-test.run=TestFakeLSPHelper") {
		runFakeLSP()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestFakeLSPHelper is only executed as a child process by the LSP client.
func TestFakeLSPHelper(t *testing.T) {
	// If reached as a normal test, do nothing. TestMain intercepts child mode
	// via -test.run and runs runFakeLSP before the test runner.
	t.Skip("helper process only")
}

type fakeConfig struct {
	Encoding         string `json:"encoding"`
	UseEncodingArray bool   `json:"use_encoding_array"`
	DiagDelayMs      int    `json:"diag_delay_ms"`
	HangReferences   bool   `json:"hang_references"`
	HangSymbols      bool   `json:"hang_symbols"`
	CrashSymbols     bool   `json:"crash_symbols"`
}

func fakeReadConfig(root string) fakeConfig {
	cfg := fakeConfig{Encoding: "utf-16"}
	b, err := os.ReadFile(filepath.Join(root, ".fake-lsp.json"))
	if err == nil {
		_ = json.Unmarshal(b, &cfg)
	}
	if cfg.Encoding == "" {
		cfg.Encoding = "utf-16"
	}
	return cfg
}

type fakeMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func runFakeLSP() {
	br := bufio.NewReaderSize(os.Stdin, 64*1024)
	var wmu sync.Mutex
	send := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		defer wmu.Unlock()
		fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n", len(b))
		_, _ = os.Stdout.Write(b)
	}
	var root string
	cfg := fakeConfig{Encoding: "utf-16"}
	enc := "utf-16"
	readMsg := func() (*fakeMsg, error) {
		contentLength := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return nil, err
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				n, _ := strconv.Atoi(strings.TrimSpace(strings.SplitN(line, ":", 2)[1]))
				contentLength = n
			}
		}
		if contentLength < 0 {
			return nil, fmt.Errorf("no content length")
		}
		buf := make([]byte, contentLength)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		var m fakeMsg
		if err := json.Unmarshal(buf, &m); err != nil {
			return nil, err
		}
		return &m, nil
	}
	for {
		msg, err := readMsg()
		if err != nil {
			return
		}
		switch msg.Method {
		case "initialize":
			var p struct {
				RootURI string `json:"rootUri"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			if abs, ok := lsp.URIPath(p.RootURI); ok {
				root = abs
				cfg = fakeReadConfig(root)
			}
			enc = cfg.Encoding
			caps := map[string]any{}
			if cfg.UseEncodingArray {
				caps["positionEncodings"] = []string{enc}
			} else {
				caps["positionEncoding"] = enc
			}
			send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{
				"capabilities": caps,
				"serverInfo":   map[string]string{"name": "fake-lsp", "version": "1"},
			}})
		case "initialized":
		case "shutdown":
			send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": nil})
		case "exit":
			return
		case "workspace/symbol":
			if cfg.CrashSymbols {
				os.Exit(1)
			}
			if cfg.HangSymbols {
				time.Sleep(20 * time.Second)
			}
			mainPath := filepath.Join(root, "main.go")
			appPath := filepath.Join(root, "app.py")
			mainData, _ := os.ReadFile(mainPath)
			appData, _ := os.ReadFile(appPath)
			mainLine, mainCol := findRunePos(string(mainData), "Hello")
			appLine, appCol := findRunePos(string(appData), "bar")
			mainText, _ := os.ReadFile(mainPath)
			appText, _ := os.ReadFile(appPath)
			mainLineText := lineOf(string(mainText), mainLine)
			appLineText := lineOf(string(appText), appLine)
			syms := []map[string]any{
				{
					"name": "Hello", "kind": 12, "containerName": "main",
					"location": map[string]any{"uri": lsp.FileURI(mainPath), "range": map[string]any{
						"start": map[string]int{"line": mainLine, "character": lsp.RuneColToUnits(mainLineText, mainCol, enc)},
						"end":   map[string]int{"line": mainLine, "character": lsp.RuneColToUnits(mainLineText, mainCol+5, enc)},
					}},
				},
				{
					"name": "bar", "kind": 12,
					"location": map[string]any{"uri": lsp.FileURI(appPath), "range": map[string]any{
						"start": map[string]int{"line": appLine, "character": lsp.RuneColToUnits(appLineText, appCol, enc)},
						"end":   map[string]int{"line": appLine, "character": lsp.RuneColToUnits(appLineText, appCol+3, enc)},
					}},
				},
			}
			send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": syms})
		case "textDocument/references":
			if cfg.HangReferences {
				time.Sleep(20 * time.Second)
			}
			var p struct {
				TextDocument struct{ URI string } `json:"textDocument"`
				Position     struct {
					Line      int `json:"line"`
					Character int `json:"character"`
				} `json:"position"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			abs, _ := lsp.URIPath(p.TextDocument.URI)
			content, _ := os.ReadFile(abs)
			line := lineOf(string(content), p.Position.Line)
			// ref.txt line 0 is "a😀中b"; requested rune column is 2 (中).
			wantChar := lsp.RuneColToUnits(line, 2, enc)
			if p.Position.Character != wantChar {
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32602, "message": fmt.Sprintf("bad encoding position got %d want %d", p.Position.Character, wantChar)}})
				continue
			}
			start := lsp.RuneColToUnits(line, 2, enc)
			end := lsp.RuneColToUnits(line, 3, enc)
			send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": []map[string]any{
				{"uri": p.TextDocument.URI, "range": map[string]any{
					"start": map[string]int{"line": p.Position.Line, "character": start},
					"end":   map[string]int{"line": p.Position.Line, "character": end},
				}},
			}})
		case "textDocument/didOpen", "textDocument/didChange":
			var p struct {
				TextDocument struct {
					URI     string `json:"uri"`
					Version int    `json:"version"`
					Text    string `json:"text"`
				} `json:"textDocument"`
				ContentChanges []struct {
					Text string `json:"text"`
				} `json:"contentChanges"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			uri := p.TextDocument.URI
			version := p.TextDocument.Version
			text := p.TextDocument.Text
			if len(p.ContentChanges) > 0 {
				text = p.ContentChanges[0].Text
			}
			delay := time.Duration(cfg.DiagDelayMs) * time.Millisecond
			diagText := text
			go func() {
				if delay > 0 {
					time.Sleep(delay)
				}
				// Diagnostic on line 2 of main.go around 中文😀 (rune cols 9..12).
				line := lineOf(diagText, 2)
				start := lsp.RuneColToUnits(line, 9, enc)
				end := lsp.RuneColToUnits(line, 12, enc)
				send(map[string]any{
					"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics",
					"params": map[string]any{
						"uri": uri, "version": version,
						"diagnostics": []map[string]any{{
							"range": map[string]any{
								"start": map[string]int{"line": 2, "character": start},
								"end":   map[string]int{"line": 2, "character": end},
							},
							"severity": 1, "source": "fake", "message": "错误 😀 test diagnostic",
						}},
					},
				})
			}()
		default:
			if len(msg.ID) > 0 {
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": nil})
			}
		}
	}
}

func findRunePos(content, needle string) (int, int) {
	idx := strings.Index(content, needle)
	if idx < 0 {
		return 0, 0
	}
	before := content[:idx]
	line := strings.Count(before, "\n")
	lastNL := strings.LastIndex(before, "\n")
	lineBefore := before
	if lastNL >= 0 {
		lineBefore = before[lastNL+1:]
	}
	return line, len([]rune(lineBefore))
}

func lineOf(content string, line int) string {
	lines := strings.Split(content, "\n")
	if line < 0 || line >= len(lines) {
		return ""
	}
	return strings.TrimSuffix(lines[line], "\r")
}

func setupLSPFixture(t *testing.T, cfg fakeConfig) (string, *workspace.Workspace) {
	t.Helper()
	root := testutil.Repo(t)
	mainGo := "package main\n\nvar x = \"中文😀\"\n\nfunc Hello() {}\n"
	testutil.WriteFile(t, root, "main.go", []byte(mainGo), 0o644)
	testutil.WriteFile(t, root, "app.py", []byte("def bar():\n    pass\n"), 0o644)
	testutil.WriteFile(t, root, "ref.txt", []byte("a😀中b\n"), 0o644)
	b, _ := json.Marshal(cfg)
	testutil.WriteFile(t, root, ".fake-lsp.json", b, 0o644)
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return root, ws
}

func newFakeManager(t *testing.T, root string, ws *workspace.Workspace, diagWait time.Duration) *lsp.Manager {
	t.Helper()
	return lsp.NewManager(lsp.Options{
		Command: os.Args[0], Args: []string{"-test.run=TestFakeLSPHelper"},
		Root: root, Ws: ws, Timeout: 5 * time.Second, DiagnosticsWait: diagWait,
	})
}

func TestManagerWithFakeLSPEncodings(t *testing.T) {
	for _, enc := range []string{lsp.EncUTF16, lsp.EncUTF8, lsp.EncUTF32} {
		t.Run(enc, func(t *testing.T) {
			cfg := fakeConfig{Encoding: enc, UseEncodingArray: enc == lsp.EncUTF8, DiagDelayMs: 10}
			root, ws := setupLSPFixture(t, cfg)
			m := newFakeManager(t, root, ws, time.Second)
			defer m.Close()
			if !m.Available() {
				t.Fatalf("manager unavailable: %s", m.Reason())
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// Symbol search with language filter.
			syms, state, err := m.Symbol(ctx, "o", "go", 20)
			if err != nil {
				t.Fatalf("Symbol: %v", err)
			}
			if state != "ready" || len(syms) != 1 || syms[0].Name != "Hello" || syms[0].Path != "main.go" {
				t.Fatalf("unexpected symbols: state=%s syms=%+v", state, syms)
			}
			if syms[0].Range.Start.Line != 4 || syms[0].Range.Start.Column != 5 || syms[0].Kind != "function" {
				t.Fatalf("symbol range/kind wrong: %+v", syms[0])
			}
			// References conversion both directions (request and response).
			refs, rstate, gotEnc, err := m.References(ctx, "ref.txt", lsp.Position{Line: 0, Column: 2})
			if err != nil {
				t.Fatalf("References: %v", err)
			}
			if rstate != "ready" || gotEnc != enc {
				t.Fatalf("state=%s enc=%q want %q", rstate, gotEnc, enc)
			}
			if len(refs) != 1 || refs[0].Path != "ref.txt" || refs[0].Range.Start.Line != 0 || refs[0].Range.Start.Column != 2 || refs[0].Range.End.Column != 3 {
				t.Fatalf("references wrong: %+v", refs)
			}
			// Diagnostics conversion.
			diags, dstate, err := m.Diagnostics(ctx, "main.go")
			if err != nil {
				t.Fatalf("Diagnostics: %v", err)
			}
			if dstate != "indexed" || len(diags) != 1 {
				t.Fatalf("diagnostics: state=%s diags=%+v", dstate, diags)
			}
			d := diags[0]
			if d.Severity != "error" || d.Range.Start.Line != 2 || d.Range.Start.Column != 9 || d.Range.End.Column != 12 || !strings.Contains(d.Message, "错误") {
				t.Fatalf("diagnostic range/message wrong: %+v", d)
			}
		})
	}
}

func TestDiagnosticsIndexingNotNoErrors(t *testing.T) {
	cfg := fakeConfig{Encoding: "utf-16", DiagDelayMs: 500}
	root, ws := setupLSPFixture(t, cfg)
	m := newFakeManager(t, root, ws, 50*time.Millisecond)
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	diags, state, err := m.Diagnostics(ctx, "main.go")
	if err != nil {
		t.Fatalf("Diagnostics: %v", err)
	}
	if state != "indexing" || len(diags) != 0 {
		t.Fatalf("expected indexing state without false error list: state=%s diags=%+v", state, diags)
	}
}

func TestLSPTimeoutCrashAndUnavailable(t *testing.T) {
	// Timeout on hung request.
	cfg := fakeConfig{Encoding: "utf-16", HangReferences: true}
	root, ws := setupLSPFixture(t, cfg)
	m := newFakeManager(t, root, ws, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, _, _, err := m.References(ctx, "ref.txt", lsp.Position{Line: 0, Column: 2})
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Timeout {
		t.Fatalf("expected TIMEOUT, got %v", err)
	}
	m.Close()

	// Child process crash returns UNAVAILABLE without leaving a live process.
	cfg2 := fakeConfig{Encoding: "utf-16", CrashSymbols: true}
	root2, ws2 := setupLSPFixture(t, cfg2)
	m2 := newFakeManager(t, root2, ws2, time.Second)
	defer m2.Close()
	_, _, err = m2.Symbol(context.Background(), "o", "go", 20)
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Unavailable {
		t.Fatalf("expected UNAVAILABLE after crash, got %v", err)
	}
	// Next call restarts the LSP process (and crashes again) rather than
	// hanging forever.
	ctx3, cancel3 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel3()
	_, _, err = m2.Symbol(ctx3, "o", "go", 20)
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Unavailable {
		t.Fatalf("expected UNAVAILABLE after restart, got %v", err)
	}

	// Missing executable.
	missing := lsp.NewManager(lsp.Options{Command: "definitely-not-a-real-lsp-binary", Root: root, Ws: ws})
	if missing.Available() {
		t.Fatal("missing binary reported available")
	}
	_, _, err = missing.Symbol(context.Background(), "o", "", 20)
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Unavailable {
		t.Fatalf("expected UNAVAILABLE for missing LSP, got %v", err)
	}
	_ = exec.ErrNotFound
}
