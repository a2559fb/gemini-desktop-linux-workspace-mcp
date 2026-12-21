package service

import (
	"context"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/lsp"
	"github.com/example/gemini-workspace/internal/workspace"
)

type builtinSymbol struct {
	Name   string    `json:"name"`
	Kind   string    `json:"kind"`
	FileID string    `json:"file_id"`
	Path   string    `json:"path"`
	Range  lsp.Range `json:"range"`
}

type builtinIndex struct {
	rev     string
	built   bool
	symbols []builtinSymbol
}

func newBuiltinIndex() *builtinIndex { return &builtinIndex{} }

func (b *builtinIndex) invalidate() {
	b.built = false
	b.symbols = nil
	b.rev = ""
}

type linePattern struct {
	re      *regexp.Regexp
	nameGrp int
	kind    string
	kindGrp int
	fixed   string
	lang    string
}

var builtinPatterns = []linePattern{
	{re: regexp.MustCompile(`^\s*func\s+(\([^)]*\)\s*)?([A-Za-z_][A-Za-z0-9_]*)\s*(?:\[[^\]]*\])?\s*\(`), nameGrp: 2, fixed: "function", lang: "go"},
	{re: regexp.MustCompile(`^\s*type\s+([A-Za-z_][A-Za-z0-9_]*)\s+(struct|interface)\b`), nameGrp: 1, kindGrp: 2, lang: "go"},
	{re: regexp.MustCompile(`^\s*type\s+([A-Za-z_][A-Za-z0-9_]*)\b`), nameGrp: 1, fixed: "type", lang: "go"},
	{re: regexp.MustCompile(`^\s*var\s+([A-Za-z_][A-Za-z0-9_]*)\b`), nameGrp: 1, fixed: "variable", lang: "go"},
	{re: regexp.MustCompile(`^\s*const\s+([A-Za-z_][A-Za-z0-9_]*)\b`), nameGrp: 1, fixed: "constant", lang: "go"},
	{re: regexp.MustCompile(`^\s*(?:async\s+)?def\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`), nameGrp: 1, fixed: "function", lang: "python"},
	{re: regexp.MustCompile(`^\s*class\s+([A-Za-z_][A-Za-z0-9_]*)\b`), nameGrp: 1, fixed: "class", lang: "python"},
	{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`), nameGrp: 1, fixed: "function", lang: "javascript"},
	{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?class\s+([A-Za-z_$][A-Za-z0-9_$]*)`), nameGrp: 1, fixed: "class", lang: "javascript"},
	{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*(?:async\s*)?(?:\([^)]*\)|[A-Za-z_$][A-Za-z0-9_$]*)\s*=>`), nameGrp: 1, fixed: "function", lang: "typescript"},
	{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)`), nameGrp: 1, fixed: "variable", lang: "javascript"},
	{re: regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?fn\s+([A-Za-z_][A-Za-z0-9_]*)`), nameGrp: 1, fixed: "function", lang: "rust"},
	{re: regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(struct|enum|trait|type)\s+([A-Za-z_][A-Za-z0-9_]*)`), nameGrp: 2, kindGrp: 1, lang: "rust"},
}

func fileLang(rel string) string {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".js", ".mjs", ".cjs", ".jsx":
		return "javascript"
	case ".ts", ".tsx":
		return "typescript"
	case ".rs":
		return "rust"
	default:
		return ""
	}
}

func matchesLanguageService(rel, language string) bool {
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
	fl := fileLang(rel)
	if fl == "" {
		return false
	}
	if fl == lang {
		return true
	}
	if lang == "typescript" && fl == "typescript" {
		return true
	}
	if lang == "javascript" && fl == "javascript" {
		return true
	}
	return false
}

func parseBuiltinFile(rel, content string) []builtinSymbol {
	lang := fileLang(rel)
	if lang == "" {
		return nil
	}
	var out []builtinSymbol
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		for _, p := range builtinPatterns {
			// JS/TS patterns match both; prefer the more specific function
			// pattern for JS files too.
			if p.lang != lang && !(p.lang == "javascript" && lang == "typescript") && !(p.lang == "typescript" && lang == "javascript") {
				continue
			}
			m := p.re.FindStringSubmatchIndex(line)
			if m == nil {
				continue
			}
			ng := 2 * p.nameGrp
			if ng+1 >= len(m) || m[ng] < 0 {
				continue
			}
			name := line[m[ng]:m[ng+1]]
			kind := p.fixed
			if p.kindGrp > 0 {
				kg := 2 * p.kindGrp
				if kg+1 < len(m) && m[kg] >= 0 {
					kind = line[m[kg]:m[kg+1]]
				}
			}
			if lang == "go" && p.fixed == "function" && strings.HasPrefix(strings.TrimSpace(line), "func ") {
				// Inspect the receiver capture: a non-empty receiver means method.
				if len(m) > 3 && m[2] >= 0 {
					kind = "method"
				}
			}
			// Python indented defs are methods.
			if lang == "python" && p.fixed == "function" && len(line)-len(strings.TrimLeft(line, " \t")) > 0 {
				kind = "method"
			}
			col := utf8.RuneCountInString(line[:m[ng]])
			endCol := col + utf8.RuneCountInString(name)
			out = append(out, builtinSymbol{
				Name: name, Kind: kind, FileID: workspace.FileIDForPath(rel), Path: rel,
				Range: lsp.Range{
					Start: lsp.Position{Line: i, Column: col},
					End:   lsp.Position{Line: i, Column: endCol},
				},
			})
			break
		}
	}
	return out
}

func (s *Service) ensureBuiltinIndexLocked(ctx context.Context) error {
	if s.index.built && s.index.rev == s.rev {
		return nil
	}
	s.index.invalidate()
	var syms []builtinSymbol
	files := 0
	err := s.ws.Walk(func(fm workspace.FileMeta) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if fm.Kind != "file" || fileLang(fm.Path) == "" || sensitivePath(fm.Path) {
			return nil
		}
		if fm.Size > 1<<20 {
			return nil
		}
		files++
		if files > 5000 {
			return nil
		}
		data, _, err := s.ws.ReadFile(fm.Path, 1<<20)
		if err != nil {
			return nil
		}
		s.registerPathLocked(fm.Path)
		syms = append(syms, parseBuiltinFile(fm.Path, string(data))...)
		return nil
	})
	if err != nil {
		return err
	}
	s.index.symbols = syms
	s.index.rev = s.rev
	s.index.built = true
	return nil
}

// CodeSymbol implements code_symbol. It uses LSP (gopls or configured server)
// when available and otherwise a rebuildable built-in lexical index with an
// explicit partial index state.
func (s *Service) CodeSymbol(ctx context.Context, query, language string) Envelope {
	return s.runTool(ctx, "code_symbol", func() (Envelope, error) {
		if _, err := s.refresh(ctx); err != nil {
			return Envelope{}, err
		}
		query = strings.TrimSpace(query)
		if query == "" {
			return Envelope{}, errcode.E(errcode.OutOfScope, "query must not be empty")
		}
		if s.lsp.Available() {
			syms, state, err := s.lsp.Symbol(ctx, query, language, 20)
			if err != nil {
				return Envelope{}, err
			}
			data := map[string]any{
				"query": query, "language": language, "source": "lsp", "index_state": state,
				"symbols": syms, "revision": s.rev,
			}
			return Envelope{OK: true, Revision: s.rev, Data: data, Truncated: false, NextCursor: nil}, nil
		}
		if err := s.ensureBuiltinIndexLocked(ctx); err != nil {
			return Envelope{}, err
		}
		q := strings.ToLower(query)
		type scored struct {
			sym   builtinSymbol
			score int
		}
		var hits []scored
		for _, sym := range s.index.symbols {
			if !matchesLanguageService(sym.Path, language) {
				continue
			}
			n := strings.ToLower(sym.Name)
			score := -1
			switch {
			case n == q:
				score = 0
			case strings.HasPrefix(n, q):
				score = 1
			case strings.Contains(n, q):
				score = 2
			}
			if score >= 0 {
				hits = append(hits, scored{sym: sym, score: score})
			}
		}
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].score != hits[j].score {
				return hits[i].score < hits[j].score
			}
			if hits[i].sym.Name != hits[j].sym.Name {
				return hits[i].sym.Name < hits[j].sym.Name
			}
			if hits[i].sym.Path != hits[j].sym.Path {
				return hits[i].sym.Path < hits[j].sym.Path
			}
			return hits[i].sym.Range.Start.Line < hits[j].sym.Range.Start.Line
		})
		truncated := false
		if len(hits) > 20 {
			hits = hits[:20]
			truncated = true
		}
		out := make([]builtinSymbol, 0, len(hits))
		for _, h := range hits {
			out = append(out, h.sym)
		}
		data := map[string]any{
			"query": query, "language": language, "source": "builtin", "index_state": "partial",
			"symbols": out, "revision": s.rev,
		}
		return Envelope{OK: true, Revision: s.rev, Data: data, Truncated: truncated, NextCursor: nil}, nil
	})
}

// CodeReferences implements code_references. It requires LSP support and
// reports UNAVAILABLE rather than guessing.
func (s *Service) CodeReferences(ctx context.Context, fileID string, line, column int) Envelope {
	return s.runTool(ctx, "code_references", func() (Envelope, error) {
		if _, err := s.refresh(ctx); err != nil {
			return Envelope{}, err
		}
		path, err := s.resolveFileIDLocked(fileID)
		if err != nil {
			return Envelope{}, err
		}
		if !s.lsp.Available() {
			return Envelope{}, errcode.E(errcode.Unavailable, "LSP unavailable: %s", s.lsp.Reason())
		}
		refs, state, encoding, err := s.lsp.References(ctx, path, lsp.Position{Line: line, Column: column})
		if err != nil {
			return Envelope{}, err
		}
		truncated := false
		if len(refs) > 500 {
			refs = refs[:500]
			truncated = true
		}
		data := map[string]any{
			"file_id": fileID, "path": path, "line": line, "column": column,
			"coordinate_encoding": "utf-8-rune-columns-0-based",
			"lsp_encoding":        encoding, "index_state": state, "revision": s.rev, "references": refs,
		}
		return Envelope{OK: true, Revision: s.rev, Data: data, Truncated: truncated, NextCursor: nil}, nil
	})
}

// CodeDiagnostics implements code_diagnostics for a file at a specific
// revision. An empty diagnostic list with index_state=indexing is not reported
// as "no errors".
func (s *Service) CodeDiagnostics(ctx context.Context, fileID, revision string) Envelope {
	return s.runTool(ctx, "code_diagnostics", func() (Envelope, error) {
		if _, err := s.refresh(ctx); err != nil {
			return Envelope{}, err
		}
		if revision == "" || revision != s.rev {
			return Envelope{}, errcode.E(errcode.StaleRevision, "revision %s is stale; current revision is %s", revision, s.rev)
		}
		path, err := s.resolveFileIDLocked(fileID)
		if err != nil {
			return Envelope{}, err
		}
		if !s.lsp.Available() {
			return Envelope{}, errcode.E(errcode.Unavailable, "LSP unavailable: %s", s.lsp.Reason())
		}
		diags, state, err := s.lsp.Diagnostics(ctx, path)
		if err != nil {
			return Envelope{}, err
		}
		data := map[string]any{
			"file_id": fileID, "path": path, "revision": s.rev, "index_state": state,
			"diagnostics": diags,
		}
		return Envelope{OK: true, Revision: s.rev, Data: data, Truncated: false, NextCursor: nil}, nil
	})
}
