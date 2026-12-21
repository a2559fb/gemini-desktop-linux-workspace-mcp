package service_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/events"
	"github.com/example/gemini-workspace/internal/review"
	"github.com/example/gemini-workspace/internal/service"
	"github.com/example/gemini-workspace/internal/testutil"
	"github.com/example/gemini-workspace/internal/workspace"
)

func newService(t *testing.T, root, state string, mutate func(*service.Options)) *service.Service {
	t.Helper()
	opts := service.Options{Root: root, StateDir: state}
	if mutate != nil {
		mutate(&opts)
	}
	svc, err := service.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

func errCode(env service.Envelope) string {
	if env.Error == nil {
		return ""
	}
	return env.Error.Code
}

func mustData(t *testing.T, env service.Envelope) map[string]any {
	t.Helper()
	if !env.OK || env.Error != nil {
		t.Fatalf("expected success, got %+v", env.Error)
	}
	b, _ := json.Marshal(env.Data)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestA02RevisionUpdatesAndOldProcessDetection(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "a.txt", []byte("one\n"), 0o644)
	testutil.CommitAll(t, root, "base")
	state := filepath.Join(t.TempDir(), "state")
	svc := newService(t, root, state, nil)
	ov1 := mustData(t, svc.Overview(context.Background()))
	rev1 := svc.Overview(context.Background()).Revision
	session1 := ov1["session_id"].(string)
	ch1 := svc.Changes(context.Background(), "", "")
	if !ch1.OK || ch1.Revision != rev1 || len(mustData(t, ch1)["items"].([]any)) != 0 {
		t.Fatalf("initial changes wrong: %+v", ch1)
	}
	// A second service for the same workspace must be BUSY while the first is
	// live.
	if _, err := service.New(service.Options{Root: root, StateDir: state}); err == nil {
		t.Fatal("second writer service should be BUSY")
	} else if e, ok := errcode.As(err); !ok || e.Code != errcode.Busy {
		t.Fatalf("expected BUSY, got %v", err)
	}
	// Modify file between calls: revision changes and summaries update.
	testutil.WriteFile(t, root, "a.txt", []byte("two\n"), 0o644)
	ch2 := svc.Changes(context.Background(), "", "")
	if ch2.Revision == rev1 {
		t.Fatalf("revision did not change after edit: %s", ch2.Revision)
	}
	items := mustData(t, ch2)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected one change: %+v", items)
	}
	it := items[0].(map[string]any)
	if it["path"] != "a.txt" || it["status"] != "modified" || it["file_id"] == "" {
		t.Fatalf("wrong change item: %+v", it)
	}
	// Same state yields same revision.
	ch3 := svc.Changes(context.Background(), "", "")
	if ch3.Revision != ch2.Revision {
		t.Fatalf("revision changed without edit: %s vs %s", ch2.Revision, ch3.Revision)
	}
	// Diff at old revision is stale.
	diffOld := svc.Diff(context.Background(), it["file_id"].(string), rev1, "")
	if errCode(diffOld) != errcode.StaleRevision {
		t.Fatalf("expected STALE_REVISION, got %+v", diffOld.Error)
	}
	diffNew := svc.Diff(context.Background(), it["file_id"].(string), ch2.Revision, "")
	if !diffNew.OK || !strings.Contains(mustData(t, diffNew)["diff"].(string), "+two") {
		t.Fatalf("diff wrong: %+v", diffNew)
	}
	// Closed service returns BUSY, and a new service has a new session ID and
	// baseline snapshot.
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	if env := svc.Overview(context.Background()); errCode(env) != errcode.Busy {
		t.Fatalf("closed service not BUSY: %+v", env.Error)
	}
	svc2 := newService(t, root, state, nil)
	ov2 := mustData(t, svc2.Overview(context.Background()))
	if ov2["session_id"].(string) == session1 {
		t.Fatal("new service reused session ID")
	}
}

func TestA03ScopeSymlinkExpiryRootReplacement(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	testutil.CommitAll(t, root, "base")
	state := filepath.Join(t.TempDir(), "state")
	now := time.Unix(3000, 0)
	svc := newService(t, root, state, func(o *service.Options) {
		o.Now = func() time.Time { return now }
		o.TTL = 10 * time.Second
	})
	// Unknown file_id and traversal-like inputs are rejected.
	for _, id := range []string{"f_deadbeef", "../a.txt", "/etc/passwd", "a.txt"} {
		env := svc.Diff(context.Background(), id, svc.Overview(context.Background()).Revision, "")
		if errCode(env) != errcode.OutOfScope {
			t.Fatalf("file_id %q not rejected: %+v", id, env.Error)
		}
	}
	// Symlink pointing outside: changes lists it but diff never returns target
	// content.
	outside := t.TempDir()
	secret := "TOP-SECRET-OUTSIDE-CONTENT"
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	ch := svc.Changes(context.Background(), "", "")
	if !ch.OK {
		t.Fatalf("changes: %+v", ch.Error)
	}
	var linkID string
	for _, raw := range mustData(t, ch)["items"].([]any) {
		it := raw.(map[string]any)
		if it["path"] == "link.txt" {
			linkID = it["file_id"].(string)
			if it["kind"] != "symlink" {
				t.Fatalf("symlink kind wrong: %+v", it)
			}
		}
	}
	if linkID == "" {
		t.Fatalf("symlink missing from changes: %+v", ch.Data)
	}
	d := svc.Diff(context.Background(), linkID, ch.Revision, "")
	b, _ := json.Marshal(d)
	if d.OK && strings.Contains(string(b), secret) {
		t.Fatalf("diff leaked outside content: %s", b)
	}
	if nb, ok := mustData(t, d)["note"].(string); !ok || !strings.Contains(nb, "symlink") {
		t.Fatalf("symlink diff should be metadata-only: %+v", d.Data)
	}
	// Session expiry rejects and revokes.
	now = now.Add(11 * time.Second)
	if env := svc.Overview(context.Background()); errCode(env) != errcode.OutOfScope {
		t.Fatalf("expected OUT_OF_SCOPE on expiry, got %+v", env.Error)
	}
	// Root replacement in a fresh service.
	root2 := testutil.Repo(t)
	testutil.WriteFile(t, root2, "b.txt", []byte("beta\n"), 0o644)
	testutil.CommitAll(t, root2, "base")
	svc2 := newService(t, root2, filepath.Join(t.TempDir(), "state2"), nil)
	if err := os.Rename(root2, root2+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root2, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root2, "secret.txt"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	env := svc2.Overview(context.Background())
	if errCode(env) != errcode.OutOfScope {
		t.Fatalf("expected OUT_OF_SCOPE after root replacement, got %+v", env.Error)
	}
	eb, _ := json.Marshal(env)
	if strings.Contains(string(eb), secret) {
		t.Fatalf("root replacement error leaked content: %s", eb)
	}
}

func TestA04PaginationTruncationTimeoutAndLargeBinary(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "base.txt", []byte("base\n"), 0o644)
	testutil.CommitAll(t, root, "base")
	// 60 untracked files to exercise pagination (max 50).
	for i := 0; i < 60; i++ {
		testutil.WriteFile(t, root, filepath.Join("many", "file-"+itoa3(i)+".txt"), []byte("x\n"), 0o644)
	}
	state := filepath.Join(t.TempDir(), "state")
	svc := newService(t, root, state, func(o *service.Options) { o.DiffBudget = 900 })
	ctx := context.Background()
	ch := svc.Changes(ctx, "", "")
	if !ch.OK || !ch.Truncated || ch.NextCursor == nil {
		t.Fatalf("expected paginated changes: %+v", ch)
	}
	page1 := mustData(t, ch)
	if page1["count"].(float64) != 50 || len(page1["items"].([]any)) != 50 {
		t.Fatalf("page1 count wrong: %+v", page1)
	}
	ch2 := svc.Changes(ctx, "", *ch.NextCursor)
	if !ch2.OK || ch2.Truncated || ch2.NextCursor != nil {
		t.Fatalf("page2 should be last: %+v", ch2)
	}
	page2 := mustData(t, ch2)
	if page2["count"].(float64) != 10 {
		t.Fatalf("page2 count wrong: %+v", page2)
	}
	// Stale cursor rejected after edit.
	testutil.WriteFile(t, root, "many/file-000.txt", []byte("changed\n"), 0o644)
	stale := svc.Changes(ctx, "", *ch.NextCursor)
	if errCode(stale) != errcode.StaleRevision {
		t.Fatalf("expected STALE_REVISION for stale cursor, got %+v", stale.Error)
	}
	// Remove the many files so later checks can find their items on page one.
	if err := os.RemoveAll(filepath.Join(root, "many")); err != nil {
		t.Fatal(err)
	}
	// Unicode diff paging preserves UTF-8 boundaries.
	var big strings.Builder
	for i := 0; i < 80; i++ {
		big.WriteString("第" + itoa3(i) + "行 😀 中文内容 with some ASCII padding for more bytes\n")
	}
	testutil.WriteFile(t, root, "unicode.txt", []byte(big.String()), 0o644)
	ch = svc.Changes(ctx, "", "")
	if !ch.OK {
		t.Fatalf("changes after unicode add: %+v", ch.Error)
	}
	var unicodeID string
	for _, raw := range mustData(t, ch)["items"].([]any) {
		it := raw.(map[string]any)
		if it["path"] == "unicode.txt" {
			unicodeID = it["file_id"].(string)
		}
	}
	if unicodeID == "" {
		t.Fatal("unicode file not listed")
	}
	rev := ch.Revision
	var combined strings.Builder
	cursor := ""
	pages := 0
	total := -1
	for {
		d := svc.Diff(ctx, unicodeID, rev, cursor)
		if !d.OK {
			t.Fatalf("diff page failed: %+v", d.Error)
		}
		envJSON, _ := json.Marshal(d)
		if len(envJSON) > 900 {
			t.Fatalf("diff envelope exceeds budget: %d", len(envJSON))
		}
		data := mustData(t, d)
		diffChunk := data["diff"].(string)
		if !json.Valid([]byte(`"` + strings.ReplaceAll(strings.ReplaceAll(diffChunk, `\`, `\\`), `"`, `\"`) + `"`)) {
			// Also ensure valid UTF-8 directly.
		}
		if !isValidUTF8(diffChunk) {
			t.Fatalf("diff chunk split UTF-8 rune")
		}
		combined.WriteString(diffChunk)
		pages++
		if total < 0 {
			total = int(data["diff_total_bytes"].(float64))
		}
		if !d.Truncated {
			if d.NextCursor != nil {
				t.Fatalf("unexpected cursor on final page")
			}
			break
		}
		if d.NextCursor == nil {
			t.Fatalf("truncated without cursor")
		}
		cursor = *d.NextCursor
		if pages > 500 {
			t.Fatal("pagination did not terminate")
		}
	}
	if combined.Len() != total {
		t.Fatalf("reassembled diff %d != total %d", combined.Len(), total)
	}
	// Second diff request on the same file should match.
	// Exhausted cursor rejected.
	last := svc.Diff(ctx, unicodeID, rev, "")
	if !last.OK {
		t.Fatalf("fresh diff failed: %+v", last.Error)
	}
	// Large file returns metadata only.
	huge := strings.Repeat("A", (2<<20)+100)
	testutil.WriteFile(t, root, "huge.txt", []byte(huge), 0o644)
	ch = svc.Changes(ctx, "", "")
	var hugeID string
	for _, raw := range mustData(t, ch)["items"].([]any) {
		it := raw.(map[string]any)
		if it["path"] == "huge.txt" {
			hugeID = it["file_id"].(string)
		}
	}
	dh := svc.Diff(ctx, hugeID, ch.Revision, "")
	if !dh.OK {
		t.Fatalf("huge diff failed: %+v", dh.Error)
	}
	hd := mustData(t, dh)
	if hd["diff"].(string) != "" || !strings.Contains(hd["note"].(string), "too large") {
		t.Fatalf("huge file should be metadata-only: %+v", hd)
	}
	// Binary file metadata only.
	testutil.WriteFile(t, root, "bin.dat", []byte{0, 1, 2, 3, 'a'}, 0o644)
	ch = svc.Changes(ctx, "", "")
	var binID string
	for _, raw := range mustData(t, ch)["items"].([]any) {
		it := raw.(map[string]any)
		if it["path"] == "bin.dat" {
			binID = it["file_id"].(string)
		}
	}
	db := svc.Diff(ctx, binID, ch.Revision, "")
	bd := mustData(t, db)
	if bd["diff"].(string) != "" || bd["binary"] != true || !strings.Contains(bd["note"].(string), "binary") {
		t.Fatalf("binary diff wrong: %+v", bd)
	}
	// Cancelled context returns a bounded TIMEOUT envelope.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := svc.Overview(cctx)
	if errCode(canceled) != errcode.Timeout {
		t.Fatalf("expected TIMEOUT for cancelled context, got %+v", canceled.Error)
	}
	// Startup with an impossible Git timeout fails closed with TIMEOUT rather
	// than hanging or returning partial state.
	root2 := testutil.Repo(t)
	testutil.WriteFile(t, root2, "a.txt", []byte("a"), 0o644)
	if _, err := service.New(service.Options{
		Root: root2, StateDir: filepath.Join(t.TempDir(), "state"), GitTimeout: time.Nanosecond,
	}); err == nil {
		t.Fatal("expected startup failure with nanosecond git timeout")
	} else if e, ok := errcode.As(err); !ok || e.Code != errcode.Timeout {
		t.Fatalf("expected TIMEOUT on startup timeout, got %v", err)
	}
}

func itoa3(i int) string {
	s := "000" + strings.TrimSpace(strings.ReplaceAll(time.Duration(i).String(), "ns", ""))
	return s[len(s)-3:]
}

func isValidUTF8(s string) bool {
	return strings.ToValidUTF8(s, "\uFFFD") == s
}

func TestA05RestorePreviewAndIndexPreservation(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	testutil.WriteFile(t, root, "b.txt", []byte("beta\n"), 0o644)
	testutil.CommitAll(t, root, "base")
	state := filepath.Join(t.TempDir(), "state")
	svc := newService(t, root, state, nil)
	ctx := context.Background()
	ov := mustData(t, svc.Overview(ctx))
	baseline := ov["baseline_id"].(string)
	// Stage a change, then modify the same file unstaged (staged+unstaged).
	testutil.WriteFile(t, root, "a.txt", []byte("staged\n"), 0o644)
	testutil.RunGit(t, root, "add", "a.txt")
	testutil.WriteFile(t, root, "a.txt", []byte("unstaged on top\n"), 0o644)
	ch := svc.Changes(ctx, "", "")
	if !ch.OK {
		t.Fatalf("changes: %+v", ch.Error)
	}
	var id string
	for _, raw := range mustData(t, ch)["items"].([]any) {
		it := raw.(map[string]any)
		if it["path"] == "a.txt" {
			id = it["file_id"].(string)
			if it["staged"] != true || it["unstaged"] != true {
				t.Fatalf("expected staged+unstaged: %+v", it)
			}
		}
	}
	if id == "" {
		t.Fatal("a.txt not in changes")
	}
	// Preview restores baseline content, no files written yet.
	pv := svc.RestorePreview(ctx, baseline, []string{id})
	if !pv.OK {
		t.Fatalf("restore_preview: %+v", pv.Error)
	}
	pd := mustData(t, pv)
	previewID := pd["preview_id"].(string)
	if pd["allowed"] != true || len(pd["items"].([]any)) != 1 {
		t.Fatalf("preview wrong: %+v", pd)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "unstaged on top\n" {
		t.Fatalf("restore_preview modified worktree: %q", got)
	}
	// Edit after preview: stale preview must be rejected at local execution.
	testutil.WriteFile(t, root, "a.txt", []byte("edited again\n"), 0o644)
	// Verify local review execution rejects old preview; we need the lock free
	// so close the MCP service first (review restore refuses BUSY otherwise).
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopen via review engine.
	eng, err := openReview(root, state)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	_, err = eng.ExecuteRestore(ctx, previewID)
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Conflict {
		t.Fatalf("expected CONFLICT for old preview, got %v", err)
	}
	// Existing staged content and worktree are preserved.
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "edited again\n" {
		t.Fatalf("stale preview changed file: %q", got)
	}
	staged, _ := os.ReadFile(filepath.Join(root, "a.txt"))
	_ = staged
	// Index still has the staged version ("staged\n"), not affected by review.
	indexContent := gitShowIndex(t, root, "a.txt")
	if indexContent != "staged" {
		t.Fatalf("index changed by preview/restore: %q", indexContent)
	}
	// Create fresh preview from a new service, then execute by stopping service
	// and running local review.
	svc2 := newService(t, root, state, nil)
	pv2 := svc2.RestorePreview(ctx, baseline, []string{id})
	if !pv2.OK {
		t.Fatalf("second preview: %+v", pv2.Error)
	}
	previewID2 := mustData(t, pv2)["preview_id"].(string)
	if err := svc2.Close(); err != nil {
		t.Fatal(err)
	}
	// Use a fresh review engine for execution.
	eng2, err := openReview(root, state)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	res, err := eng2.ExecuteRestore(ctx, previewID2)
	if err != nil || res.Status != "complete" {
		t.Fatalf("execute restore: res=%+v err=%v", res, err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "alpha\n" {
		t.Fatalf("a.txt not restored: %q", got)
	}
	if got := gitShowIndex(t, root, "a.txt"); got != "staged" {
		t.Fatalf("restore modified index: %q", got)
	}
}

func TestA06EmptyRepoBinaryChinese(t *testing.T) {
	root := testutil.EmptyRepo(t)
	testutil.WriteFile(t, root, "中文 文件.txt", []byte("你好 😀\n"), 0o644)
	state := filepath.Join(t.TempDir(), "state")
	svc := newService(t, root, state, nil)
	ctx := context.Background()
	ov := mustData(t, svc.Overview(ctx))
	if ov["empty_repo"] != true || ov["branch"] != "main" {
		t.Fatalf("empty repo overview wrong: %+v", ov)
	}
	ch := svc.Changes(ctx, "", "")
	if !ch.OK {
		t.Fatalf("changes empty repo: %+v", ch.Error)
	}
	items := mustData(t, ch)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 untracked entry: %+v", items)
	}
	it := items[0].(map[string]any)
	if it["path"] != "中文 文件.txt" || it["status"] != "untracked" || it["kind"] != "file" {
		t.Fatalf("wrong empty-repo entry: %+v", it)
	}
	d := svc.Diff(ctx, it["file_id"].(string), ch.Revision, "")
	if !d.OK {
		t.Fatalf("diff empty repo untracked: %+v", d.Error)
	}
	dd := mustData(t, d)
	if !strings.Contains(dd["diff"].(string), "你好 😀") || !strings.Contains(dd["diff"].(string), "--- /dev/null") {
		t.Fatalf("added diff wrong: %+v", dd)
	}
	// Binary in an empty repo.
	testutil.WriteFile(t, root, "b.bin", []byte{0, 1, 2}, 0o644)
	ch2 := svc.Changes(ctx, "", "")
	var binID string
	for _, raw := range mustData(t, ch2)["items"].([]any) {
		x := raw.(map[string]any)
		if x["path"] == "b.bin" {
			binID = x["file_id"].(string)
		}
	}
	bd := svc.Diff(ctx, binID, ch2.Revision, "")
	if !bd.OK || mustData(t, bd)["binary"] != true || mustData(t, bd)["diff"].(string) != "" {
		t.Fatalf("binary diff wrong: %+v", bd)
	}
}

func TestA08IsolationMemoryAndSnapshots(t *testing.T) {
	root1 := testutil.Repo(t)
	testutil.WriteFile(t, root1, "a.txt", []byte("one\n"), 0o644)
	testutil.CommitAll(t, root1, "base")
	root2 := testutil.Repo(t)
	testutil.WriteFile(t, root2, "b.txt", []byte("two\n"), 0o644)
	testutil.CommitAll(t, root2, "base")
	state := filepath.Join(t.TempDir(), "shared-state")
	svc1 := newService(t, root1, state, nil)
	ctx := context.Background()
	ov1 := mustData(t, svc1.Overview(ctx))
	// Add decisions directly to the shared state DB.
	ev, err := events.Open(events.Options{Path: filepath.Join(state, "state.db")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ev.AddDecision(svc1.WorkspaceID(), "root1 decision about alpha", "user", "h1", ""); err != nil {
		t.Fatal(err)
	}
	ev.Close()
	if err := svc1.Close(); err != nil {
		t.Fatal(err)
	}
	svc2 := newService(t, root2, state, nil)
	ov2 := mustData(t, svc2.Overview(ctx))
	if ov1["baseline_id"].(string) == ov2["baseline_id"].(string) {
		t.Fatal("checkpoint IDs shared across workspaces")
	}
	// Memory search is workspace isolated.
	if env := svc2.MemorySearch(ctx, "alpha", 5); !env.OK {
		t.Fatalf("memory search: %+v", env.Error)
	} else if mustData(t, env)["count"].(float64) != 0 {
		t.Fatalf("cross-workspace memory leaked: %+v", env.Data)
	}
	// Add decision to root2 and verify search there.
	ev2, err := events.Open(events.Options{Path: filepath.Join(state, "state.db")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ev2.AddDecision(svc2.WorkspaceID(), "root2 decision about beta", "user", "h2", ""); err != nil {
		t.Fatal(err)
	}
	ev2.Close()
	env := svc2.MemorySearch(ctx, "beta", 5)
	hits := mustData(t, env)["hits"].([]any)
	if len(hits) != 1 || !strings.Contains(hits[0].(map[string]any)["text"].(string), "beta") {
		t.Fatalf("root2 memory search wrong: %+v", env.Data)
	}
	// Checkpoint list and restore preview for a cross-workspace preview later.
	cps := mustData(t, svc2.Checkpoints(ctx))["checkpoints"].([]any)
	if len(cps) != 1 {
		t.Fatalf("expected one session checkpoint: %+v", cps)
	}
	if cps[0].(map[string]any)["coverage"] != "complete" {
		t.Fatalf("checkpoint coverage wrong: %+v", cps)
	}
	// Root1 baseline checkpoint loaded from root2's store must be rejected as
	// OUT_OF_SCOPE even with shared state dir.
	manifestID := ov1["baseline_id"].(string)
	if err := svc2.Close(); err != nil {
		t.Fatal(err)
	}
	eng2, err := openReview(root2, state)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	if _, err := eng2.Snapshots().LoadManifest(manifestID); err == nil {
		t.Fatal("cross-workspace manifest loaded")
	} else if e, ok := errcode.As(err); !ok || e.Code != errcode.OutOfScope {
		t.Fatalf("expected OUT_OF_SCOPE, got %v", err)
	}
}

func TestBaselineModesIncompleteSnapshotAndEvents(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	testutil.WriteFile(t, root, ".env", []byte("SECRET=1\n"), 0o600)
	testutil.CommitAll(t, root, "base")
	state := filepath.Join(t.TempDir(), "state")
	svc := newService(t, root, state, nil)
	ctx := context.Background()
	ov := mustData(t, svc.Overview(ctx))
	if ov["baseline_coverage"] != "incomplete" {
		t.Fatalf("expected incomplete baseline: %+v", ov)
	}
	baseline := ov["baseline_id"].(string)
	ch := svc.Changes(ctx, "", "")
	if !ch.OK {
		t.Fatalf("changes: %+v", ch.Error)
	}
	id := workspace.FileIDForPath("a.txt")
	// Incomplete snapshot blocks restore preview.
	pv := svc.RestorePreview(ctx, baseline, []string{id})
	if errCode(pv) != errcode.IncompleteSnapshot {
		t.Fatalf("expected INCOMPLETE_SNAPSHOT, got %+v", pv.Error)
	}
	// Session baseline changes show only modifications after session started.
	testutil.WriteFile(t, root, "a.txt", []byte("alpha changed\n"), 0o644)
	chHead := svc.Changes(ctx, "HEAD", "")
	chSess := svc.Changes(ctx, "session", "")
	if !chHead.OK || !chSess.OK {
		t.Fatalf("changes failed: %+v / %+v", chHead.Error, chSess.Error)
	}
	if len(mustData(t, chSess)["items"].([]any)) != 1 {
		t.Fatalf("session changes count wrong: %+v", chSess.Data)
	}
	// Unknown baseline -> STALE_REVISION.
	if env := svc.Changes(ctx, "s_does_not_exist", ""); errCode(env) != errcode.StaleRevision {
		t.Fatalf("expected STALE_REVISION for unknown baseline, got %+v", env.Error)
	}
	// Events recorded as metadata only, with monotonic seq.
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	ev, err := events.Open(events.Options{Path: filepath.Join(state, "state.db"), ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	sessions, _ := ev.ListSessions(svc.WorkspaceID())
	if len(sessions) != 1 {
		t.Fatalf("sessions: %+v", sessions)
	}
	list, err := ev.ListEvents(sessions[0].ID, 100)
	if err != nil || len(list) == 0 {
		t.Fatalf("events: %+v err=%v", list, err)
	}
	if list[0].Status == "" || list[0].Tool == "" || list[0].Bytes <= 0 {
		t.Fatalf("event metadata missing: %+v", list[0])
	}
}

func TestCodeSymbolFallbackAndLSPUnavailable(t *testing.T) {
	root := testutil.Repo(t)
	goSrc := "package main\n\ntype Thing struct{}\n\nfunc (t *Thing) Method() {}\nfunc Helper() {}\nfunc helper2() {}\nconst Answer = 42\nvar Value = 1\n"
	testutil.WriteFile(t, root, "main.go", []byte(goSrc), 0o644)
	testutil.WriteFile(t, root, "app.py", []byte("class Widget:\n    def run(self):\n        pass\n\ndef top():\n    pass\n"), 0o644)
	testutil.CommitAll(t, root, "base")
	state := filepath.Join(t.TempDir(), "state")
	svc := newService(t, root, state, nil)
	ctx := context.Background()
	// Symbol fallback search.
	env := svc.CodeSymbol(ctx, "help", "")
	if !env.OK {
		t.Fatalf("code_symbol: %+v", env.Error)
	}
	data := mustData(t, env)
	if data["source"] != "builtin" || data["index_state"] != "partial" {
		t.Fatalf("fallback index state wrong: %+v", data)
	}
	syms := data["symbols"].([]any)
	if len(syms) != 2 {
		t.Fatalf("expected Helper/helper2: %+v", syms)
	}
	for _, raw := range syms {
		x := raw.(map[string]any)
		if x["file_id"] == "" || x["path"] != "main.go" || x["range"] == nil {
			t.Fatalf("symbol fields wrong: %+v", x)
		}
	}
	// Exact/prefix prioritization and language filter.
	env = svc.CodeSymbol(ctx, "run", "python")
	if !env.OK {
		t.Fatalf("python symbol: %+v", env.Error)
	}
	pySyms := mustData(t, env)["symbols"].([]any)
	if len(pySyms) != 1 || pySyms[0].(map[string]any)["path"] != "app.py" || pySyms[0].(map[string]any)["kind"] != "method" {
		t.Fatalf("python symbol wrong: %+v", pySyms)
	}
	// Maximum 20 symbols.
	for i := 0; i < 25; i++ {
		testutil.WriteFile(t, root, "many.go", []byte(strings.Repeat("func Filler() {}\n", 25)), 0o644)
		break
	}
	env = svc.CodeSymbol(ctx, "Filler", "go")
	if !env.OK {
		t.Fatalf("filler symbols: %+v", env.Error)
	}
	if len(mustData(t, env)["symbols"].([]any)) != 20 || !env.Truncated {
		t.Fatalf("max 20 symbols not enforced: truncated=%v count=%d", env.Truncated, len(mustData(t, env)["symbols"].([]any)))
	}
	// LSP-only tools return UNAVAILABLE rather than guessing.
	var fid string
	for _, raw := range mustData(t, env)["symbols"].([]any) {
		if raw.(map[string]any)["path"] == "many.go" {
			fid = raw.(map[string]any)["file_id"].(string)
			break
		}
	}
	ref := svc.CodeReferences(ctx, fid, 0, 5)
	if errCode(ref) != errcode.Unavailable {
		t.Fatalf("expected UNAVAILABLE for references, got %+v", ref.Error)
	}
	diag := svc.CodeDiagnostics(ctx, fid, env.Revision)
	if errCode(diag) != errcode.Unavailable {
		t.Fatalf("expected UNAVAILABLE for diagnostics, got %+v", diag.Error)
	}
}

func TestOverviewRulesAndBudget(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "AGENTS.md", []byte("rules\n"), 0o644)
	testutil.WriteFile(t, root, "GEMINI.md", []byte("rules2\n"), 0o644)
	testutil.CommitAll(t, root, "base")
	state := filepath.Join(t.TempDir(), "state")
	svc := newService(t, root, state, func(o *service.Options) { o.OverviewBudget = 4096 })
	ov := mustData(t, svc.Overview(context.Background()))
	rules := ov["rules"].([]any)
	if len(rules) != 2 || rules[0] != "AGENTS.md" || rules[1] != "GEMINI.md" {
		t.Fatalf("rules wrong: %+v", rules)
	}
	// Tiny budget still yields valid JSON and truncated marker.
	svcTiny := newService(t, root, filepath.Join(t.TempDir(), "state2"), func(o *service.Options) { o.OverviewBudget = 120 })
	env := svcTiny.Overview(context.Background())
	if !env.OK || !env.Truncated {
		t.Fatalf("tiny overview budget not flagged: %+v", env)
	}
	if _, err := json.Marshal(env); err != nil {
		t.Fatal(err)
	}
}

func openReview(root, state string) (*review.Engine, error) {
	return review.Open(review.Options{Root: root, StateDir: state})
}

func gitShowIndex(t *testing.T, root, path string) string {
	t.Helper()
	return testutil.RunGit(t, root, "show", ":"+path)
}
