// Package lsp provides a bounded JSON-RPC LSP client for Go (gopls) and
// position encoding conversions that are tested with CJK and emoji.
package lsp

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	EncUTF16 = "utf-16"
	EncUTF8  = "utf-8"
	EncUTF32 = "utf-32"
)

// Position is 0-based line and 0-based Unicode code point (rune) column.
type Position struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// LineAt returns the line without its trailing newline and whether the line
// exists.
func LineAt(content string, line int) (string, bool) {
	if line < 0 {
		return "", false
	}
	cur := 0
	start := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			if cur == line {
				end := i
				if end > start && content[end-1] == '\r' {
					end--
				}
				return content[start:end], true
			}
			cur++
			start = i + 1
		}
	}
	if cur == line {
		end := len(content)
		if end > start && content[end-1] == '\r' {
			end--
		}
		return content[start:end], true
	}
	return "", false
}

func runeCount(line string) int { return utf8.RuneCountInString(line) }

// Validate checks a rune-column position against content. A column equal to
// the rune length of the line is valid (end-of-line insert position).
func Validate(content string, pos Position) error {
	line, ok := LineAt(content, pos.Line)
	if !ok {
		return fmt.Errorf("line %d out of range", pos.Line)
	}
	if pos.Column < 0 || pos.Column > runeCount(line) {
		return fmt.Errorf("column %d out of range for line %d", pos.Column, pos.Line)
	}
	return nil
}

// RuneColToUnits converts a rune column on one line to LSP code units for the
// negotiated encoding.
func RuneColToUnits(line string, runeCol int, encoding string) int {
	if runeCol < 0 {
		runeCol = 0
	}
	units := 0
	idx := 0
	for _, r := range line {
		if idx >= runeCol {
			break
		}
		units += runeUnits(r, encoding)
		idx++
	}
	return units
}

// UnitsToRuneCol converts LSP code units on one line back to a rune column.
// Positions that fall inside a multi-unit character are clamped to the
// character boundary before it.
func UnitsToRuneCol(line string, units int, encoding string) int {
	if units <= 0 {
		return 0
	}
	consumed := 0
	idx := 0
	for _, r := range line {
		w := runeUnits(r, encoding)
		if consumed+w > units {
			return idx
		}
		consumed += w
		idx++
		if consumed == units {
			return idx
		}
	}
	return idx
}

func runeUnits(r rune, encoding string) int {
	switch encoding {
	case EncUTF8:
		return utf8.RuneLen(r)
	case EncUTF32:
		return 1
	default: // UTF-16
		if r > 0xFFFF {
			return 2
		}
		return 1
	}
}

func ConvertPositionFromLSP(line string, col int, encoding string) int {
	return UnitsToRuneCol(line, col, encoding)
}

func ConvertPositionToLSP(line string, runeCol int, encoding string) int {
	return RuneColToUnits(line, runeCol, encoding)
}

// ConvertRangeFromLSP converts a raw LSP range (line, character) to our
// rune-column range using the file content.
func ConvertRangeFromLSP(content string, startLine, startCol, endLine, endCol int, encoding string) Range {
	lineFor := func(n int) string {
		l, _ := LineAt(content, n)
		return l
	}
	return Range{
		Start: Position{Line: startLine, Column: UnitsToRuneCol(lineFor(startLine), startCol, encoding)},
		End:   Position{Line: endLine, Column: UnitsToRuneCol(lineFor(endLine), endCol, encoding)},
	}
}

// FileURI converts an absolute local path to a file:// URI.
func FileURI(path string) string {
	// Percent-encode only characters that need it in a URI path.
	var b strings.Builder
	b.WriteString("file://")
	for _, r := range path {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '/' || r == '-' || r == '_' || r == '.' || r == '~' {
			b.WriteRune(r)
		} else {
			for _, c := range []byte(string(r)) {
				b.WriteString(fmt.Sprintf("%%%02X", c))
			}
		}
	}
	return b.String()
}

// URIPath converts a file:// URI back to a local path.
func URIPath(uri string) (string, bool) {
	if !strings.HasPrefix(uri, "file://") {
		return "", false
	}
	p := strings.TrimPrefix(uri, "file://")
	// Decode percent escapes.
	var out strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] == '%' && i+2 < len(p) {
			v, err := strconv.ParseUint(p[i+1:i+3], 16, 8)
			if err == nil {
				out.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		out.WriteByte(p[i])
	}
	return out.String(), true
}
