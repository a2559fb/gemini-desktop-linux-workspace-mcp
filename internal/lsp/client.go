package lsp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/workspace"
)

type Options struct {
	Command         string
	Args            []string
	Root            string
	Ws              *workspace.Workspace
	Timeout         time.Duration
	DiagnosticsWait time.Duration
}

type Manager struct {
	opts      Options
	mu        sync.Mutex
	c         *client
	resolved  string
	available bool
	reason    string
	started   bool
}

func NewManager(opts Options) *Manager {
	if opts.Timeout <= 0 {
		opts.Timeout = 8 * time.Second
	}
	if opts.DiagnosticsWait <= 0 {
		opts.DiagnosticsWait = 2 * time.Second
	}
	m := &Manager{opts: opts}
	cmd := opts.Command
	if cmd == "" {
		cmd = "gopls"
	}
	path, err := exec.LookPath(cmd)
	if err != nil {
		m.reason = "LSP command not found: " + cmd
		return m
	}
	m.resolved = path
	m.available = true
	return m
}

func (m *Manager) Available() bool { return m.available }
func (m *Manager) Reason() string  { return m.reason }
func (m *Manager) Command() string { return m.resolved }

func (m *Manager) ensureStarted(ctx context.Context) (*client, error) {
	if err := ctx.Err(); err != nil {
		return nil, errcode.E(errcode.Timeout, "LSP request cancelled")
	}
	if !m.available {
		return nil, errcode.E(errcode.Unavailable, "%s", m.reason)
	}
	if m.c != nil && !m.c.isDead() {
		return m.c, nil
	}
	if m.c != nil {
		m.c.forceCleanup()
		m.c = nil
	}
	c, err := startClient(ctx, m.resolved, m.opts.Args, m.opts.Root, m.opts.Ws, m.opts.Timeout)
	if err != nil {
		m.reason = err.Error()
		return nil, errcode.E(errcode.Unavailable, "LSP start failed: %v", err)
	}
	m.c = c
	m.started = true
	return c, nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.c != nil {
		m.c.close()
		m.c = nil
	}
}

// Symbol returns up to max workspace symbols.
func (m *Manager) Symbol(ctx context.Context, query, language string, max int) ([]Symbol, string, error) {
	if max <= 0 || max > 100 {
		max = 20
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.ensureStarted(ctx)
	if err != nil {
		return nil, "unavailable", err
	}
	syms, err := c.symbols(ctx, query, language, max)
	if err != nil {
		return nil, "unavailable", err
	}
	return syms, "ready", nil
}

func (m *Manager) References(ctx context.Context, relPath string, pos Position) ([]Reference, string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.ensureStarted(ctx)
	if err != nil {
		return nil, "unavailable", "", err
	}
	refs, err := c.references(ctx, relPath, pos)
	if err != nil {
		return nil, "unavailable", c.encoding, err
	}
	return refs, "ready", c.encoding, nil
}

func (m *Manager) Diagnostics(ctx context.Context, relPath string) ([]Diagnostic, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.ensureStarted(ctx)
	if err != nil {
		return nil, "unavailable", err
	}
	return c.diagnostics(ctx, relPath, m.opts.DiagnosticsWait)
}

type Symbol struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	FileID        string `json:"file_id"`
	Path          string `json:"path"`
	Range         Range  `json:"range"`
	ContainerName string `json:"container_name,omitempty"`
}

type Reference struct {
	FileID string `json:"file_id"`
	Path   string `json:"path"`
	Range  Range  `json:"range"`
}

type Diagnostic struct {
	Severity string `json:"severity"`
	Source   string `json:"source,omitempty"`
	Message  string `json:"message"`
	Range    Range  `json:"range"`
}

type lspPosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start lspPosition `json:"start"`
	End   lspPosition `json:"end"`
}

type rawLocation struct {
	URI   string   `json:"uri"`
	Range lspRange `json:"range"`
}

type rawDiagnostic struct {
	Range    lspRange `json:"range"`
	Severity int      `json:"severity"`
	Source   string   `json:"source"`
	Message  string   `json:"message"`
}

type docState struct {
	version int
	hash    string
	open    bool
}

type diagState struct {
	hasVersion bool
	version    int
	diags      []rawDiagnostic
}

type client struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	root    string
	ws      *workspace.Workspace
	timeout time.Duration

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan rpcMessage
	docs    map[string]*docState
	diags   map[string]diagState
	waiters map[string][]chan struct{}

	encoding string
	rootURI  string

	dead      bool
	exitErr   error
	done      chan struct{}
	closeOnce sync.Once
	failOnce  sync.Once
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func defaultPath() string {
	if p := os.Getenv("PATH"); p != "" {
		return p
	}
	return "/usr/local/bin:/usr/bin:/bin"
}

func lspEnv() []string {
	keys := []string{"PATH", "HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "GOCACHE", "GOPATH", "GOMODCACHE", "GOROOT", "GOFLAGS", "TMPDIR"}
	var env []string
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	if len(env) == 0 {
		env = []string{"PATH=" + defaultPath()}
	}
	return env
}

func startClient(ctx context.Context, command string, args []string, root string, ws *workspace.Workspace, timeout time.Duration) (*client, error) {
	cmd := exec.Command(command, args...)
	cmd.Dir = root
	cmd.Env = lspEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = &boundedDiscard{limit: 4096}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &client{
		cmd: cmd, stdin: stdin, stdout: stdout, root: root, ws: ws, timeout: timeout,
		pending: map[int64]chan rpcMessage{}, docs: map[string]*docState{},
		diags: map[string]diagState{}, waiters: map[string][]chan struct{}{},
		encoding: EncUTF16, rootURI: (&url.URL{Scheme: "file", Path: root}).String(),
		done: make(chan struct{}),
	}
	go c.readLoop()
	initCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var initRes struct {
		Capabilities struct {
			PositionEncoding  string   `json:"positionEncoding"`
			PositionEncodings []string `json:"positionEncodings"`
		} `json:"capabilities"`
	}
	params := map[string]any{
		"processId":        os.Getpid(),
		"rootUri":          c.rootURI,
		"rootPath":         root,
		"workspaceFolders": []map[string]string{{"uri": c.rootURI, "name": filepath.Base(root)}},
		"capabilities": map[string]any{
			"workspace": map[string]any{
				"symbol":           map[string]any{},
				"configuration":    true,
				"workspaceFolders": true,
			},
			"textDocument": map[string]any{
				"synchronization":    map[string]any{"didSave": true, "dynamicRegistration": false},
				"definition":         map[string]any{"linkSupport": false},
				"references":         map[string]any{"dynamicRegistration": false},
				"publishDiagnostics": map[string]any{"relatedInformation": false},
			},
			"general": map[string]any{"positionEncodings": []string{EncUTF16, EncUTF8, EncUTF32}},
		},
		"clientInfo": map[string]string{"name": "gemini-workspace-mcp", "version": "0.2.0"},
	}
	if err := c.request(initCtx, "initialize", params, &initRes); err != nil {
		c.forceCleanup()
		return nil, err
	}
	enc := initRes.Capabilities.PositionEncoding
	if enc == "" && len(initRes.Capabilities.PositionEncodings) > 0 {
		for _, candidate := range []string{EncUTF16, EncUTF8, EncUTF32} {
			for _, got := range initRes.Capabilities.PositionEncodings {
				if got == candidate {
					enc = candidate
				}
				if enc != "" {
					break
				}
			}
			if enc != "" {
				break
			}
		}
	}
	switch enc {
	case EncUTF16, EncUTF8, EncUTF32:
		c.encoding = enc
	default:
		c.encoding = EncUTF16
	}
	if err := c.notify("initialized", map[string]any{}); err != nil {
		c.forceCleanup()
		return nil, err
	}
	return c, nil
}

type boundedDiscard struct {
	limit int
	n     int
}

func (b *boundedDiscard) Write(p []byte) (int, error) {
	b.n += len(p)
	return len(p), nil
}

func (c *client) isDead() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dead
}

func (c *client) fail(err error) {
	c.failOnce.Do(func() {
		c.mu.Lock()
		c.dead = true
		c.exitErr = err
		waiters := c.waiters
		c.waiters = map[string][]chan struct{}{}
		c.mu.Unlock()
		close(c.done)
		for _, chs := range waiters {
			for _, ch := range chs {
				close(ch)
			}
		}
	})
}

func (c *client) readLoop() {
	err := c.readMessages()
	waitErr := c.cmd.Wait()
	if err == nil {
		err = waitErr
	}
	if err == nil {
		err = io.EOF
	}
	c.fail(err)
}

func (c *client) readMessages() error {
	br := bufio.NewReaderSize(c.stdout, 64*1024)
	for {
		contentLength := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return err
			}
			if len(line) > 8192 {
				return fmt.Errorf("LSP header too long")
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				val := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(line), "content-length:"))
				var n int
				if _, err := fmt.Sscanf(val, "%d", &n); err == nil {
					contentLength = n
				}
			}
		}
		if contentLength < 0 || contentLength > 16<<20 {
			return fmt.Errorf("invalid LSP content length")
		}
		buf := make([]byte, contentLength)
		if _, err := io.ReadFull(br, buf); err != nil {
			return err
		}
		var msg rpcMessage
		if err := json.Unmarshal(buf, &msg); err != nil {
			continue
		}
		c.handleMessage(msg)
	}
}

func (c *client) handleMessage(msg rpcMessage) {
	// Response to one of our requests.
	if len(msg.ID) > 0 && msg.Method == "" {
		var id int64
		if json.Unmarshal(msg.ID, &id) == nil {
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		}
		return
	}
	// Request from the server: always answer so gopls does not block.
	if len(msg.ID) > 0 && msg.Method != "" {
		var result any
		switch msg.Method {
		case "workspace/configuration":
			var p struct {
				Items []any `json:"items"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			arr := make([]any, len(p.Items))
			result = arr
		case "workspace/workspaceFolders":
			result = []map[string]string{{"uri": c.rootURI, "name": filepath.Base(c.root)}}
		default:
			result = nil
		}
		_ = c.send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(msg.ID), "result": result})
		return
	}
	if msg.Method == "textDocument/publishDiagnostics" {
		var p struct {
			URI         string          `json:"uri"`
			Version     *int            `json:"version"`
			Diagnostics []rawDiagnostic `json:"diagnostics"`
		}
		if json.Unmarshal(msg.Params, &p) != nil {
			return
		}
		c.mu.Lock()
		st := diagState{diags: p.Diagnostics}
		if p.Version != nil {
			st.hasVersion = true
			st.version = *p.Version
		}
		c.diags[p.URI] = st
		chs := c.waiters[p.URI]
		delete(c.waiters, p.URI)
		c.mu.Unlock()
		for _, ch := range chs {
			close(ch)
		}
	}
}

func (c *client) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	dead := c.dead
	c.mu.Unlock()
	if dead {
		return fmt.Errorf("LSP connection closed")
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(b))
	buf := append([]byte(header), b...)
	for len(buf) > 0 {
		n, err := c.stdin.Write(buf)
		if err != nil {
			return err
		}
		buf = buf[n:]
	}
	return nil
}

func (c *client) notify(method string, params any) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *client) request(ctx context.Context, method string, params any, out any) error {
	c.mu.Lock()
	if c.dead {
		err := c.exitErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("LSP process exited")
		}
		return errcode.E(errcode.Unavailable, "LSP unavailable: %v", sanitizeErr(err))
	}
	id := c.nextID + 1
	c.nextID = id
	ch := make(chan rpcMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return errcode.E(errcode.Unavailable, "LSP send failed")
	}
	select {
	case <-ctx.Done():
		go func() { _ = c.notify("$/cancelRequest", map[string]any{"id": id}) }()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errcode.E(errcode.Timeout, "LSP %s timed out", method)
		}
		return errcode.E(errcode.Timeout, "LSP %s cancelled", method)
	case <-c.done:
		c.mu.Lock()
		e := c.exitErr
		c.mu.Unlock()
		return errcode.E(errcode.Unavailable, "LSP unavailable: %v", sanitizeErr(e))
	case resp := <-ch:
		if resp.Error != nil {
			return errcode.E(errcode.Unavailable, "LSP %s error: %s", method, sanitizeText(resp.Error.Message, 200))
		}
		if out != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return errcode.E(errcode.Unavailable, "invalid LSP %s result", method)
			}
		}
		return nil
	}
}

func sanitizeErr(err error) string {
	if err == nil {
		return "process exited"
	}
	return sanitizeText(err.Error(), 120)
}

func sanitizeText(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) > max {
		b := []byte(s)
		cut := max
		for cut > 0 && b[cut]&0xC0 == 0x80 {
			cut--
		}
		s = string(b[:cut])
	}
	return s
}

func (c *client) forceCleanup() {
	if c.cmd != nil && c.cmd.Process != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	}
	_ = c.stdin.Close()
	c.fail(fmt.Errorf("closed"))
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
	}
}

func (c *client) close() {
	c.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = c.request(ctx, "shutdown", nil, nil)
		cancel()
		_ = c.notify("exit", nil)
		_ = c.stdin.Close()
		select {
		case <-c.done:
		case <-time.After(2 * time.Second):
			if c.cmd.Process != nil {
				_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
			}
			select {
			case <-c.done:
			case <-time.After(2 * time.Second):
			}
		}
		_ = c.stdout.Close()
	})
}

func (c *client) relPath(uri string) (string, bool) {
	abs, ok := URIPath(uri)
	if !ok {
		return "", false
	}
	abs = filepath.Clean(abs)
	rel, err := filepath.Rel(c.root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	if rel == ".git" || strings.HasPrefix(rel, ".git/") || strings.Contains(rel, "\x00") {
		return "", false
	}
	return rel, true
}

func (c *client) absPath(rel string) string {
	return filepath.Join(c.root, filepath.FromSlash(rel))
}

func languageID(rel string) string {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".jsx":
		return "javascriptreact"
	case ".ts":
		return "typescript"
	case ".tsx":
		return "typescriptreact"
	case ".rs":
		return "rust"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp":
		return "cpp"
	case ".java":
		return "java"
	case ".rb":
		return "ruby"
	default:
		return "plaintext"
	}
}

func matchesLanguage(rel, language string) bool {
	if language == "" {
		return true
	}
	lang := strings.ToLower(language)
	switch lang {
	case "golang":
		lang = "go"
	case "py":
		lang = "python"
	case "js":
		lang = "javascript"
	case "ts":
		lang = "typescript"
	}
	id := languageID(rel)
	if id == lang {
		return true
	}
	if (lang == "typescriptreact" || lang == "typescript") && strings.HasPrefix(strings.ToLower(filepath.Ext(rel)), ".ts") {
		return true
	}
	if (lang == "javascriptreact" || lang == "javascript") && (strings.HasSuffix(strings.ToLower(filepath.Ext(rel)), ".js") || strings.HasSuffix(strings.ToLower(filepath.Ext(rel)), ".jsx")) {
		return true
	}
	return false
}

func (c *client) readContent(rel string) (string, error) {
	data, _, err := c.ws.ReadFile(rel, 4<<20)
	if err != nil {
		if errors.Is(err, workspace.ErrTooLarge) {
			return "", errcode.E(errcode.Unavailable, "file too large for LSP conversion")
		}
		if errors.Is(err, workspace.ErrSymlink) || errors.Is(err, workspace.ErrUnsafePath) {
			return "", errcode.E(errcode.OutOfScope, "file is outside the authorized workspace")
		}
		if errors.Is(err, os.ErrNotExist) {
			return "", errcode.E(errcode.OutOfScope, "file not found in workspace")
		}
		return "", errcode.E(errcode.Unavailable, "read file for LSP failed")
	}
	return string(data), nil
}

func (c *client) ensureDoc(rel, content string) (int, error) {
	uri := FileURI(c.absPath(rel))
	sum := sha256.Sum256([]byte(content))
	h := hex.EncodeToString(sum[:])
	c.mu.Lock()
	st := c.docs[rel]
	if st == nil {
		st = &docState{}
		c.docs[rel] = st
	}
	var method string
	var params map[string]any
	if !st.open {
		st.open = true
		st.version = 1
		st.hash = h
		method = "textDocument/didOpen"
		params = map[string]any{
			"textDocument": map[string]any{"uri": uri, "languageId": languageID(rel), "version": st.version, "text": content},
		}
	} else if st.hash != h {
		st.version++
		st.hash = h
		method = "textDocument/didChange"
		params = map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": st.version},
			"contentChanges": []map[string]any{{"text": content}},
		}
	}
	version := st.version
	c.mu.Unlock()
	if method == "" {
		return version, nil
	}
	return version, c.notify(method, params)
}

func (c *client) registerDiagWaiter(uri string) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan struct{})
	c.waiters[uri] = append(c.waiters[uri], ch)
	return ch
}

func (c *client) symbols(ctx context.Context, query, language string, max int) ([]Symbol, error) {
	var raw []struct {
		Name          string       `json:"name"`
		Kind          int          `json:"kind"`
		Location      *rawLocation `json:"location"`
		ContainerName string       `json:"containerName"`
	}
	if err := c.request(ctx, "workspace/symbol", map[string]any{"query": query}, &raw); err != nil {
		return nil, err
	}
	contentCache := map[string]string{}
	syms := make([]Symbol, 0, max)
	for _, s := range raw {
		if s.Location == nil || s.Location.URI == "" {
			continue
		}
		rel, ok := c.relPath(s.Location.URI)
		if !ok || !matchesLanguage(rel, language) {
			continue
		}
		content, ok := contentCache[rel]
		if !ok {
			var err error
			content, err = c.readContent(rel)
			if err != nil {
				continue
			}
			contentCache[rel] = content
		}
		rng := ConvertRangeFromLSP(content, s.Location.Range.Start.Line, s.Location.Range.Start.Character,
			s.Location.Range.End.Line, s.Location.Range.End.Character, c.encoding)
		syms = append(syms, Symbol{
			Name: sanitizeText(s.Name, 256), Kind: symbolKindName(s.Kind),
			FileID: workspace.FileIDForPath(rel), Path: rel, Range: rng,
			ContainerName: sanitizeText(s.ContainerName, 256),
		})
		if len(syms) >= max {
			break
		}
	}
	if syms == nil {
		syms = []Symbol{}
	}
	return syms, nil
}

func symbolKindName(k int) string {
	switch k {
	case 1:
		return "file"
	case 2:
		return "module"
	case 3:
		return "namespace"
	case 4:
		return "package"
	case 5:
		return "class"
	case 6:
		return "method"
	case 7:
		return "property"
	case 8:
		return "field"
	case 9:
		return "constructor"
	case 10:
		return "enum"
	case 11:
		return "interface"
	case 12:
		return "function"
	case 13:
		return "variable"
	case 14:
		return "constant"
	case 15:
		return "string"
	case 16:
		return "number"
	case 17:
		return "boolean"
	case 18:
		return "array"
	case 19:
		return "object"
	case 20:
		return "key"
	case 21:
		return "null"
	case 22:
		return "enum_member"
	case 23:
		return "struct"
	case 24:
		return "event"
	case 25:
		return "operator"
	case 26:
		return "type_parameter"
	default:
		return "unknown"
	}
}

func (c *client) references(ctx context.Context, rel string, pos Position) ([]Reference, error) {
	content, err := c.readContent(rel)
	if err != nil {
		return nil, err
	}
	if err := Validate(content, pos); err != nil {
		return nil, errcode.E(errcode.OutOfScope, "%v", err)
	}
	line, _ := LineAt(content, pos.Line)
	lspPos := lspPosition{Line: pos.Line, Character: ConvertPositionToLSP(line, pos.Column, c.encoding)}
	if _, err := c.ensureDoc(rel, content); err != nil {
		return nil, errcode.E(errcode.Unavailable, "LSP document sync failed")
	}
	var raw []rawLocation
	params := map[string]any{
		"textDocument": map[string]any{"uri": FileURI(c.absPath(rel))},
		"position":     lspPos,
		"context":      map[string]any{"includeDeclaration": true},
	}
	if err := c.request(ctx, "textDocument/references", params, &raw); err != nil {
		return nil, err
	}
	contentCache := map[string]string{rel: content}
	refs := make([]Reference, 0, len(raw))
	for _, loc := range raw {
		r, ok := c.relPath(loc.URI)
		if !ok {
			continue
		}
		tc, ok := contentCache[r]
		if !ok {
			tc, err = c.readContent(r)
			if err != nil {
				continue
			}
			contentCache[r] = tc
		}
		rng := ConvertRangeFromLSP(tc, loc.Range.Start.Line, loc.Range.Start.Character,
			loc.Range.End.Line, loc.Range.End.Character, c.encoding)
		refs = append(refs, Reference{FileID: workspace.FileIDForPath(r), Path: r, Range: rng})
	}
	sort.SliceStable(refs, func(i, j int) bool {
		if refs[i].Path != refs[j].Path {
			return refs[i].Path < refs[j].Path
		}
		if refs[i].Range.Start.Line != refs[j].Range.Start.Line {
			return refs[i].Range.Start.Line < refs[j].Range.Start.Line
		}
		return refs[i].Range.Start.Column < refs[j].Range.Start.Column
	})
	if refs == nil {
		refs = []Reference{}
	}
	return refs, nil
}

func (c *client) diagnostics(ctx context.Context, rel string, wait time.Duration) ([]Diagnostic, string, error) {
	content, err := c.readContent(rel)
	if err != nil {
		return nil, "unavailable", err
	}
	uri := FileURI(c.absPath(rel))
	waiter := c.registerDiagWaiter(uri)
	version, err := c.ensureDoc(rel, content)
	if err != nil {
		return nil, "unavailable", errcode.E(errcode.Unavailable, "LSP document sync failed")
	}
	stateFor := func() (diagState, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		st, ok := c.diags[uri]
		return st, ok
	}
	if st, ok := stateFor(); ok && (!st.hasVersion || st.version >= version) {
		return convertDiags(content, st.diags, c.encoding), "indexed", nil
	}
	if wait <= 0 {
		wait = 2 * time.Second
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-waiter:
		if st, ok := stateFor(); ok {
			return convertDiags(content, st.diags, c.encoding), "indexed", nil
		}
		return []Diagnostic{}, "indexing", nil
	case <-timer.C:
		if st, ok := stateFor(); ok && (!st.hasVersion || st.version >= version) {
			return convertDiags(content, st.diags, c.encoding), "indexed", nil
		}
		return []Diagnostic{}, "indexing", nil
	case <-ctx.Done():
		return []Diagnostic{}, "indexing", errcode.E(errcode.Timeout, "diagnostics wait cancelled")
	case <-c.done:
		return nil, "unavailable", errcode.E(errcode.Unavailable, "LSP process exited")
	}
}

func convertDiags(content string, raw []rawDiagnostic, encoding string) []Diagnostic {
	out := make([]Diagnostic, 0, len(raw))
	for _, d := range raw {
		sev := "information"
		switch d.Severity {
		case 1:
			sev = "error"
		case 2:
			sev = "warning"
		case 3:
			sev = "information"
		case 4:
			sev = "hint"
		}
		rng := ConvertRangeFromLSP(content, d.Range.Start.Line, d.Range.Start.Character, d.Range.End.Line, d.Range.End.Character, encoding)
		out = append(out, Diagnostic{Severity: sev, Source: sanitizeText(d.Source, 64), Message: sanitizeText(d.Message, 512), Range: rng})
		if len(out) >= 200 {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Range.Start.Line != out[j].Range.Start.Line {
			return out[i].Range.Start.Line < out[j].Range.Start.Line
		}
		return out[i].Range.Start.Column < out[j].Range.Start.Column
	})
	return out
}
