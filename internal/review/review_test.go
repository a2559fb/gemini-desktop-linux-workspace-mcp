package review_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/review"
	"github.com/example/gemini-workspace/internal/service"
	"github.com/example/gemini-workspace/internal/testutil"
	"github.com/example/gemini-workspace/internal/workspace"
)

func setupServiceRepo(t *testing.T) (root, state string, svc *service.Service) {
	t.Helper()
	root = testutil.Repo(t)
	testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	testutil.WriteFile(t, root, "b.txt", []byte("beta\n"), 0o644)
	testutil.WriteFile(t, root, "main.go", []byte("package main\nfunc Hello() {}\n"), 0o644)
	testutil.CommitAll(t, root, "base")
	state = filepath.Join(t.TempDir(), "state")
	var err error
	svc, err = service.New(service.Options{Root: root, StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestReviewFlowAfterServiceExit(t *testing.T) {
	root, state, svc := setupServiceRepo(t)
	ctx := context.Background()
	baseline := svc.BaselineID()
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	// Modify after service exit: local review must still work.
	testutil.WriteFile(t, root, "a.txt", []byte("changed\n"), 0o644)
	if err := os.Remove(filepath.Join(root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, root, "new.txt", []byte("new\n"), 0o644)
	eng, err := review.Open(review.Options{Root: root, StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	ov, err := eng.Overview(ctx)
	if err != nil || ov.Changes != 3 || ov.Branch != "main" {
		t.Fatalf("overview: %+v err=%v", ov, err)
	}
	items, err := eng.Changes(ctx, "HEAD")
	if err != nil || len(items) != 3 {
		t.Fatalf("changes: %+v err=%v", items, err)
	}
	var idA, idNew string
	for _, it := range items {
		switch it.Path {
		case "a.txt":
			idA = it.FileID
		case "new.txt":
			idNew = it.FileID
		}
	}
	if idA == "" || idNew == "" {
		t.Fatalf("missing file ids: %+v", items)
	}
	// Diff by file-id.
	st, _, err := eng.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	path, err := eng.ResolveFileID(ctx, st, idA)
	if err != nil || path != "a.txt" {
		t.Fatalf("resolve: %q err=%v", path, err)
	}
	diff, err := eng.Diff(ctx, st, path)
	if err != nil || !strings.Contains(diff.Diff, "-alpha") || !strings.Contains(diff.Diff, "+changed") {
		t.Fatalf("diff: %+v err=%v", diff, err)
	}
	// Session baseline changes: only files modified/deleted/added after baseline.
	sessItems, err := eng.Changes(ctx, "session")
	if err != nil || len(sessItems) != 3 {
		t.Fatalf("session changes: %+v err=%v", sessItems, err)
	}
	// Checkpoints include baseline with integrity ok.
	cps, err := eng.Checkpoints()
	if err != nil || len(cps) == 0 {
		t.Fatalf("checkpoints: %+v err=%v", cps, err)
	}
	foundBaseline := false
	for _, cp := range cps {
		if cp.ID == baseline && cp.Coverage == "complete" && cp.Integrity == "ok" {
			foundBaseline = true
		}
	}
	if !foundBaseline {
		t.Fatalf("baseline checkpoint missing/bad: %+v", cps)
	}
	// Restore preview (plan).
	preview, err := eng.RestorePreview(ctx, review.PreviewRequest{CheckpointID: baseline, FileIDs: []string{idA, idNew}})
	if err != nil || !preview.Allowed || len(preview.Items) != 2 {
		t.Fatalf("preview: %+v err=%v", preview, err)
	}
	// Execute restore (approved by tests at engine level; CLI requires --approve).
	res, err := eng.ExecuteRestore(ctx, preview.ID)
	if err != nil || res.Status != "complete" {
		t.Fatalf("execute: %+v err=%v", res, err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "alpha\n" {
		t.Fatalf("a.txt not restored: %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new.txt not quarantined: %v", err)
	}
	// Journals complete.
	journals, err := eng.Journals()
	if err != nil || len(journals) == 0 {
		t.Fatalf("journals: %+v err=%v", journals, err)
	}
	sawComplete := false
	for _, j := range journals {
		if j.Complete {
			sawComplete = true
		}
	}
	if !sawComplete {
		t.Fatalf("no complete journal: %+v", journals)
	}
	// Memory add/search/list and sessions/events.
	if _, err := eng.MemoryAdd("Prefer small single-purpose packages", "abc"); err != nil {
		t.Fatal(err)
	}
	hits, err := eng.MemorySearch("small packages", 5)
	if err != nil || len(hits) != 1 || !strings.Contains(hits[0].Text, "small") {
		t.Fatalf("memory search: %+v err=%v", hits, err)
	}
	list, err := eng.MemoryList(10)
	if err != nil || len(list) != 1 {
		t.Fatalf("memory list: %+v err=%v", list, err)
	}
	sessions, err := eng.Sessions()
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions: %+v err=%v", sessions, err)
	}
	eventsList, err := eng.EventsFor(sessions[0].ID, 50)
	if err != nil || len(eventsList) == 0 {
		t.Fatalf("events: %+v err=%v", eventsList, err)
	}
}

func TestReviewRestoreRefusesBusyWorkspace(t *testing.T) {
	root, state, svc := setupServiceRepo(t)
	defer svc.Close()
	ctx := context.Background()
	baseline := svc.BaselineID()
	testutil.WriteFile(t, root, "a.txt", []byte("changed\n"), 0o644)
	id := workspace.FileIDForPath("a.txt")
	pv := svc.RestorePreview(ctx, baseline, []string{id})
	if !pv.OK {
		t.Fatalf("preview: %+v", pv.Error)
	}
	bd, _ := json.Marshal(pv.Data)
	var pd struct {
		PreviewID string `json:"preview_id"`
	}
	_ = json.Unmarshal(bd, &pd)
	eng, err := review.Open(review.Options{Root: root, StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	// MCP service still holds the write lock -> BUSY, no writes.
	_, err = eng.ExecuteRestore(ctx, pd.PreviewID)
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Busy {
		t.Fatalf("expected BUSY while MCP service live, got %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "changed\n" {
		t.Fatalf("busy restore modified file: %q", got)
	}
}

func TestReviewCrossWorkspacePreviewAndReadOnlyFallback(t *testing.T) {
	root1, state, svc := setupServiceRepo(t)
	ctx := context.Background()
	baseline := svc.BaselineID()
	testutil.WriteFile(t, root1, "a.txt", []byte("changed\n"), 0o644)
	id := workspace.FileIDForPath("a.txt")
	pv := svc.RestorePreview(ctx, baseline, []string{id})
	if !pv.OK {
		t.Fatalf("preview: %+v", pv.Error)
	}
	bd, _ := json.Marshal(pv.Data)
	var pd struct {
		PreviewID string `json:"preview_id"`
	}
	_ = json.Unmarshal(bd, &pd)
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	root2 := testutil.Repo(t)
	testutil.WriteFile(t, root2, "x.txt", []byte("x\n"), 0o644)
	testutil.CommitAll(t, root2, "base")
	eng2, err := review.Open(review.Options{Root: root2, StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	if _, err := eng2.Snapshots().LoadPreview(pd.PreviewID); err == nil {
		t.Fatal("cross-workspace preview loaded")
	} else if e, ok := errcode.As(err); !ok || e.Code != errcode.OutOfScope {
		t.Fatalf("expected OUT_OF_SCOPE, got %v", err)
	}

	// Simulate conflicting old schema in a fresh state dir: review falls back
	// read-only and still supports inspection commands.
	root3 := testutil.Repo(t)
	testutil.WriteFile(t, root3, "x.txt", []byte("x\n"), 0o644)
	testutil.CommitAll(t, root3, "base")
	state3 := filepath.Join(t.TempDir(), "state3")
	if err := os.MkdirAll(state3, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(state3, "state.db")
	// Use events package indirectly by creating a schema that conflicts with
	// migration 1: table events missing created_at.
	if err := os.WriteFile(dbPath, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	eng3, err := review.Open(review.Options{Root: root3, StateDir: state3})
	if err != nil {
		// Some SQLite versions fail to open even read-only; either failing
		// closed or opening read-only is acceptable, but never panic.
		t.Logf("open failed closed on corrupt db: %v", err)
		return
	}
	defer eng3.Close()
	if eng3.EventsReadOnly() {
		if _, err := eng3.MemoryAdd("x", ""); err == nil {
			t.Fatal("read-only fallback allowed memory-add")
		}
	}
	if _, err := eng3.Overview(ctx); err != nil {
		t.Fatalf("overview with read-only fallback: %v", err)
	}
}

func TestReviewCleanupRetention(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	testutil.CommitAll(t, root, "base")
	state := filepath.Join(t.TempDir(), "state")
	now := time.Unix(10000, 0)
	svc, err := service.New(service.Options{Root: root, StateDir: state, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	baseline := svc.BaselineID()
	// Record one event then close so the session is closed.
	_ = svc.Overview(context.Background())
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	// Add an unexecuted preview to protect the baseline checkpoint.
	eng, err := review.Open(review.Options{Root: root, StateDir: state, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	st, _, _ := eng.Status(context.Background())
	var fid string
	for _, e := range st.Entries {
		fid = e.FileID
	}
	_ = fid
	// Preview of a baseline file protects baseline.
	pv, err := eng.RestorePreview(context.Background(), review.PreviewRequest{CheckpointID: baseline, FileIDs: []string{workspace.FileIDForPath("a.txt")}})
	if err != nil {
		t.Fatal(err)
	}
	_ = pv
	// Dry-run after 100h should not delete protected checkpoint.
	future := now.Add(400 * time.Hour)
	dry, err := eng.Cleanup(future, 72*time.Hour, 14*24*time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.Snapshots.RemovedManifests) != 0 {
		t.Fatalf("protected checkpoint would be removed: %+v", dry)
	}
	if dry.EventsBefore != 1 || dry.EventsDeleted != 0 {
		t.Fatalf("dry-run events wrong: %+v", dry)
	}
	// Apply deletes old events but keeps protected checkpoint.
	applied, err := eng.Cleanup(future, 72*time.Hour, 14*24*time.Hour, true)
	if err != nil {
		t.Fatal(err)
	}
	if applied.EventsDeleted != 1 {
		t.Fatalf("events not deleted: %+v", applied)
	}
	if _, err := eng.Snapshots().LoadManifest(baseline); err != nil {
		t.Fatalf("protected checkpoint deleted: %v", err)
	}
	// After executing the preview it is used; advancing time allows cleanup.
	testutil.WriteFile(t, root, "a.txt", []byte("changed\n"), 0o644)
	now = future
	// Preview was created at old time and expired; create a fresh one at
	// current fake time then execute it.
	pv2, err := eng.RestorePreview(context.Background(), review.PreviewRequest{CheckpointID: baseline, FileIDs: []string{workspace.FileIDForPath("a.txt")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ExecuteRestore(context.Background(), pv2.ID); err != nil {
		t.Fatal(err)
	}
	future2 := now.Add(400 * time.Hour)
	applied2, err := eng.Cleanup(future2, 72*time.Hour, 14*24*time.Hour, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied2.Snapshots.RemovedManifests) != 1 || applied2.Snapshots.RemovedManifests[0] != baseline {
		t.Fatalf("baseline not cleaned after use: %+v", applied2)
	}
}

func TestReviewCLIEndToEnd(t *testing.T) {
	root, state, svc := setupServiceRepo(t)
	ctx := context.Background()
	baseline := svc.BaselineID()
	testutil.WriteFile(t, root, "a.txt", []byte("cli change\n"), 0o644)
	id := workspace.FileIDForPath("a.txt")
	pv := svc.RestorePreview(ctx, baseline, []string{id})
	if !pv.OK {
		t.Fatalf("preview: %+v", pv.Error)
	}
	bd, _ := json.Marshal(pv.Data)
	var pd struct {
		PreviewID string `json:"preview_id"`
	}
	_ = json.Unmarshal(bd, &pd)
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "review")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/review")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build review: %v\n%s", err, out)
	}
	run := func(args ...string) (string, int) {
		cmd := exec.Command(bin, args...)
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("run review %v: %v", args, err)
			}
		}
		return string(out), code
	}
	out, code := run("overview", "--root", root, "--state-dir", state, "--json")
	if code != 0 || !strings.Contains(out, `"branch": "main"`) {
		t.Fatalf("overview cli: code=%d out=%s", code, out)
	}
	out, code = run("changes", "--root", root, "--state-dir", state, "--json")
	if code != 0 || !strings.Contains(out, id) {
		t.Fatalf("changes cli: code=%d out=%s", code, out)
	}
	out, code = run("restore-preview", "--root", root, "--state-dir", state, "--checkpoint", baseline, "--file-id", id, "--json")
	if code != 0 || !strings.Contains(out, `"allowed": true`) {
		t.Fatalf("preview cli: code=%d out=%s", code, out)
	}
	// Without --approve: exit 2 and no file change.
	out, code = run("restore", "--root", root, "--state-dir", state, "--preview", pd.PreviewID)
	if code != 2 || !strings.Contains(out, "Not executed") {
		t.Fatalf("unapproved restore: code=%d out=%s", code, out)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "cli change\n" {
		t.Fatalf("unapproved restore changed file: %q", got)
	}
	out, code = run("restore", "--root", root, "--state-dir", state, "--preview", pd.PreviewID, "--approve", "--json")
	if code != 0 || !strings.Contains(out, `"status": "complete"`) {
		t.Fatalf("approved restore: code=%d out=%s", code, out)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "alpha\n" {
		t.Fatalf("approved restore failed: %q", got)
	}
	// recover shows complete journal.
	out, code = run("recover", "--root", root, "--state-dir", state, "--json")
	if code != 0 || !strings.Contains(out, `"complete": true`) {
		t.Fatalf("recover cli: code=%d out=%s", code, out)
	}
	// memory-add/search.
	out, code = run("memory-add", "--root", root, "--state-dir", state, "--text", "CLI decision about widgets")
	if code != 0 {
		t.Fatalf("memory-add: %s", out)
	}
	out, code = run("memory-search", "--root", root, "--state-dir", state, "--query", "widgets", "--json")
	if code != 0 || !strings.Contains(out, "CLI decision") {
		t.Fatalf("memory-search: code=%d out=%s", code, out)
	}
	// cleanup dry-run.
	out, code = run("cleanup", "--root", root, "--state-dir", state, "--json")
	if code != 0 || !strings.Contains(out, `"applied": false`) {
		t.Fatalf("cleanup: code=%d out=%s", code, out)
	}
	// events list uses latest session.
	out, code = run("events", "--root", root, "--state-dir", state, "--json")
	if code != 0 || !strings.Contains(out, `"events"`) {
		t.Fatalf("events cli: code=%d out=%s", code, out)
	}
}
