package lsp_test

import (
	"testing"

	"github.com/example/gemini-workspace/internal/lsp"
)

func TestPositionConversionsCJKAndEmoji(t *testing.T) {
	line := "a😀中b" // runes: a(1) 😀(1 rune / 2 UTF-16 / 4 UTF-8) 中(1/1/3) b(1/1/1)
	cases := []struct {
		enc  string
		rune int
		want int
	}{
		{lsp.EncUTF16, 0, 0}, {lsp.EncUTF16, 1, 1}, {lsp.EncUTF16, 2, 3}, {lsp.EncUTF16, 3, 4}, {lsp.EncUTF16, 4, 5},
		{lsp.EncUTF8, 0, 0}, {lsp.EncUTF8, 1, 1}, {lsp.EncUTF8, 2, 5}, {lsp.EncUTF8, 3, 8}, {lsp.EncUTF8, 4, 9},
		{lsp.EncUTF32, 2, 2}, {lsp.EncUTF32, 4, 4},
	}
	for _, c := range cases {
		got := lsp.RuneColToUnits(line, c.rune, c.enc)
		if got != c.want {
			t.Errorf("RuneColToUnits(%s, %d)=%d want %d", c.enc, c.rune, got, c.want)
		}
		if back := lsp.UnitsToRuneCol(line, got, c.enc); back != c.rune {
			t.Errorf("UnitsToRuneCol(%s, %d)=%d want %d", c.enc, got, back, c.rune)
		}
	}
	// Position inside a surrogate pair clamps to the character boundary before it.
	if got := lsp.UnitsToRuneCol(line, 2, lsp.EncUTF16); got != 1 {
		t.Errorf("mid-surrogate clamp=%d want 1", got)
	}
	// UTF-8 position inside multi-byte character clamps.
	if got := lsp.UnitsToRuneCol(line, 3, lsp.EncUTF8); got != 1 {
		t.Errorf("mid-UTF8 clamp=%d want 1", got)
	}
	// Validate ranges.
	if err := lsp.Validate("a😀中b\nline2\n", lsp.Position{Line: 0, Column: 4}); err != nil {
		t.Errorf("valid position rejected: %v", err)
	}
	for _, p := range []lsp.Position{{Line: 0, Column: 5}, {Line: 3, Column: 0}, {Line: -1, Column: 0}, {Line: 1, Column: -1}} {
		if err := lsp.Validate("a😀中b\nline2\n", p); err == nil {
			t.Errorf("invalid position accepted: %+v", p)
		}
	}
	if _, ok := lsp.LineAt("a\r\nb", 0); !ok {
		t.Error("LineAt failed")
	}
	line0, _ := lsp.LineAt("a\r\nb", 0)
	if line0 != "a" {
		t.Errorf("CRLF line=%q", line0)
	}
}

func TestFileURIAndRangeConversion(t *testing.T) {
	paths := []string{"/tmp/a b/中文.go", "/home/u/文件😀.txt"}
	for _, p := range paths {
		uri := lsp.FileURI(p)
		back, ok := lsp.URIPath(uri)
		if !ok || back != p {
			t.Errorf("URI roundtrip %q -> %q -> %q ok=%v", p, uri, back, ok)
		}
	}
	content := "a😀中b\nsecond\n"
	r := lsp.ConvertRangeFromLSP(content, 0, 3, 1, 2, lsp.EncUTF16)
	if r.Start.Column != 2 || r.End.Line != 1 || r.End.Column != 2 {
		t.Fatalf("range conversion wrong: %+v", r)
	}
}
