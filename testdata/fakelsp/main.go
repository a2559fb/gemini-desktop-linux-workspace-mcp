// Command fakelsp is a minimal LSP stdio server used only by tests. It speaks
// utf-8 positions and reports fixed symbols/references/diagnostics computed
// from the test files.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

type msg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type pos struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type rng struct {
	Start pos `json:"start"`
	End   pos `json:"end"`
}

func main() {
	br := bufio.NewReaderSize(os.Stdin, 64<<10)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n", len(b))
		_, _ = os.Stdout.Write(b)
	}
	var root string
	for {
		contentLen := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				contentLen, _ = strconv.Atoi(strings.TrimSpace(strings.SplitN(line, ":", 2)[1]))
			}
		}
		if contentLen < 0 {
			return
		}
		buf := make([]byte, contentLen)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
		var m msg
		if json.Unmarshal(buf, &m) != nil {
			continue
		}
		switch m.Method {
		case "initialize":
			var p struct {
				RootURI string `json:"rootUri"`
			}
			_ = json.Unmarshal(m.Params, &p)
			if u, err := url.Parse(p.RootURI); err == nil {
				root = u.Path
			}
			send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{
				"capabilities": map[string]any{"positionEncoding": "utf-8"},
				"serverInfo":   map[string]string{"name": "fakelsp", "version": "1"},
			}})
		case "initialized":
		case "shutdown":
			send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": nil})
		case "exit":
			return
		case "workspace/symbol":
			data, _ := os.ReadFile(root + "/main.go")
			lineNo, byteCol, ok := findBytes(string(data), "Hello")
			if !ok {
				lineNo, byteCol = 0, 0
			}
			send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": []map[string]any{{
				"name": "Hello", "kind": 12,
				"location": map[string]any{"uri": "file://" + root + "/main.go", "range": rng{
					Start: pos{Line: lineNo, Character: byteCol},
					End:   pos{Line: lineNo, Character: byteCol + len("Hello")},
				}},
			}}})
		case "textDocument/references":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Position pos `json:"position"`
			}
			_ = json.Unmarshal(m.Params, &p)
			u, _ := url.Parse(p.TextDocument.URI)
			data, _ := os.ReadFile(u.Path)
			line := lineAt(string(data), p.Position.Line)
			wantStart := byteColForRune(line, 9)
			wantEnd := byteColForRune(line, 12)
			if p.Position.Character != wantStart {
				send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32602, "message": fmt.Sprintf("position got %d want %d", p.Position.Character, wantStart)}})
				continue
			}
			send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": []map[string]any{{
				"uri": p.TextDocument.URI,
				"range": rng{
					Start: pos{Line: p.Position.Line, Character: wantStart},
					End:   pos{Line: p.Position.Line, Character: wantEnd},
				},
			}}})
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
			_ = json.Unmarshal(m.Params, &p)
			text := p.TextDocument.Text
			if len(p.ContentChanges) > 0 {
				text = p.ContentChanges[0].Text
			}
			line := lineAt(text, 2)
			start := byteColForRune(line, 9)
			end := byteColForRune(line, 12)
			send(map[string]any{
				"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics",
				"params": map[string]any{
					"uri": p.TextDocument.URI, "version": p.TextDocument.Version,
					"diagnostics": []map[string]any{{
						"range":    rng{Start: pos{Line: 2, Character: start}, End: pos{Line: 2, Character: end}},
						"severity": 1, "source": "fakelsp", "message": "错误 😀 diagnostic",
					}},
				},
			})
		}
	}
}

func lineAt(content string, line int) string {
	lines := strings.Split(content, "\n")
	if line < 0 || line >= len(lines) {
		return ""
	}
	return strings.TrimSuffix(lines[line], "\r")
}

func findBytes(content, needle string) (int, int, bool) {
	idx := strings.Index(content, needle)
	if idx < 0 {
		return 0, 0, false
	}
	before := content[:idx]
	line := strings.Count(before, "\n")
	last := strings.LastIndex(before, "\n")
	lineBefore := before
	if last >= 0 {
		lineBefore = before[last+1:]
	}
	return line, len(lineBefore), true
}

func byteColForRune(line string, runeCol int) int {
	if runeCol < 0 {
		return 0
	}
	i := 0
	for byteIdx := range line {
		if i == runeCol {
			return byteIdx
		}
		i++
	}
	if i == runeCol {
		return len(line)
	}
	return len(line)
}

var _ = utf8.RuneLen
