package service_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/example/gemini-workspace/internal/service"
	"github.com/example/gemini-workspace/internal/testutil"
)

func TestServiceWithConfiguredLSP(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fakelsp")
	build := exec.Command("go", "build", "-o", bin, "../../testdata/fakelsp")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fakelsp: %v\n%s", err, out)
	}
	root := testutil.Repo(t)
	mainGo := "package main\n\nvar x = \"中文😀\"\n\nfunc Hello() {}\n"
	testutil.WriteFile(t, root, "main.go", []byte(mainGo), 0o644)
	testutil.CommitAll(t, root, "base")
	state := filepath.Join(t.TempDir(), "state")
	svc := newService(t, root, state, func(o *service.Options) {
		o.LSPCommand = bin
		o.LSPTimeout = 5 * time.Second
		o.DiagnosticsWait = 2 * time.Second
	})
	ctx := context.Background()
	ov := mustData(t, svc.Overview(ctx))
	if ov["capabilities"].(map[string]any)["lsp"] != "available" {
		t.Fatalf("lsp capability not available: %+v", ov["capabilities"])
	}
	env := svc.CodeSymbol(ctx, "Hello", "go")
	if !env.OK {
		t.Fatalf("code_symbol: %+v", env.Error)
	}
	data := mustData(t, env)
	if data["source"] != "lsp" || data["index_state"] != "ready" {
		t.Fatalf("LSP symbol state wrong: %+v", data)
	}
	syms := data["symbols"].([]any)
	if len(syms) != 1 || syms[0].(map[string]any)["path"] != "main.go" {
		t.Fatalf("symbols wrong: %+v", syms)
	}
	sym := syms[0].(map[string]any)
	rng := sym["range"].(map[string]any)
	start := rng["start"].(map[string]any)
	if start["line"].(float64) != 4 || start["column"].(float64) != 5 {
		t.Fatalf("utf-8 -> rune conversion wrong: %+v", rng)
	}
	fileID := sym["file_id"].(string)
	rev := env.Revision
	// References for "中" on line 2 (rune col 9) convert both directions.
	ref := svc.CodeReferences(ctx, fileID, 2, 9)
	if !ref.OK {
		t.Fatalf("code_references: %+v", ref.Error)
	}
	rd := mustData(t, ref)
	if rd["lsp_encoding"] != "utf-8" || rd["index_state"] != "ready" {
		t.Fatalf("refs metadata wrong: %+v", rd)
	}
	refs := rd["references"].([]any)
	if len(refs) != 1 {
		t.Fatalf("refs wrong: %+v", refs)
	}
	rr := refs[0].(map[string]any)["range"].(map[string]any)
	rs := rr["start"].(map[string]any)
	re := rr["end"].(map[string]any)
	if rs["column"].(float64) != 9 || re["column"].(float64) != 12 {
		t.Fatalf("reference rune conversion wrong: %+v", rr)
	}
	// Diagnostics conversion.
	diag := svc.CodeDiagnostics(ctx, fileID, rev)
	if !diag.OK {
		t.Fatalf("code_diagnostics: %+v", diag.Error)
	}
	dd := mustData(t, diag)
	if dd["index_state"] != "indexed" {
		t.Fatalf("diag state wrong: %+v", dd)
	}
	diags := dd["diagnostics"].([]any)
	if len(diags) != 1 {
		t.Fatalf("diags wrong: %+v", diags)
	}
	d0 := diags[0].(map[string]any)
	dr := d0["range"].(map[string]any)
	if d0["severity"] != "error" || dr["start"].(map[string]any)["column"].(float64) != 9 || dr["end"].(map[string]any)["column"].(float64) != 12 {
		t.Fatalf("diagnostic range wrong: %+v", d0)
	}
	// Invalid position rejected locally without leaking outside content.
	bad := svc.CodeReferences(ctx, fileID, 999, 0)
	if errCode(bad) != "OUT_OF_SCOPE" {
		t.Fatalf("expected OUT_OF_SCOPE for bad line, got %+v", bad.Error)
	}
	// Stale revision diagnostics rejected.
	stale := svc.CodeDiagnostics(ctx, fileID, "r1-wrong")
	if errCode(stale) != "STALE_REVISION" {
		t.Fatalf("expected STALE_REVISION, got %+v", stale.Error)
	}
	// Close kills LSP process.
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	_ = strings.Contains
}
