package gitview_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/gitview"
	"github.com/example/gemini-workspace/internal/testutil"
	"github.com/example/gemini-workspace/internal/workspace"
)

func openClient(t *testing.T, root string, opts gitview.Options) (*workspace.Workspace, *gitview.Client) {
	t.Helper()
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return ws, gitview.New(ws, opts)
}

func findEntry(t *testing.T, st *gitview.Status, path string) gitview.Entry {
	t.Helper()
	for _, e := range st.Entries {
		if e.Path == path {
			return e
		}
	}
	t.Fatalf("path %q not in status: %+v", path, st.Entries)
	return gitview.Entry{}
}

func TestStatusEmptyRepoAndClassifications(t *testing.T) {
	root := testutil.EmptyRepo(t)
	ws, c := openClient(t, root, gitview.Options{})
	_ = ws
	ctx := context.Background()
	st, err := c.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Empty || st.Branch != "main" || len(st.Entries) != 0 {
		t.Fatalf("unexpected empty status: %+v", st)
	}
	// Untracked Chinese path, binary, symlink, executable file.
	testutil.WriteFile(t, root, "中文 文件.txt", []byte("你好 😀\n"), 0o644)
	testutil.WriteFile(t, root, "bin.dat", []byte{0x00, 0x01, 0x02, 'x'}, 0o644)
	testutil.WriteFile(t, root, "run.sh", []byte("#!/bin/sh\necho hi\n"), 0o755)
	if err := os.Symlink("中文 文件.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	st, err = c.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Entries) != 4 {
		t.Fatalf("unexpected entries: %+v", st.Entries)
	}
	zh := findEntry(t, st, "中文 文件.txt")
	if zh.Status != "untracked" || zh.Kind != "file" || zh.Binary || zh.New.Size == 0 || zh.New.SHA256 == "" {
		t.Fatalf("bad untracked entry: %+v", zh)
	}
	bin := findEntry(t, st, "bin.dat")
	if !bin.Binary || bin.Status != "untracked" {
		t.Fatalf("binary not detected: %+v", bin)
	}
	link := findEntry(t, st, "link")
	if link.Kind != "symlink" || link.Status != "untracked" {
		t.Fatalf("symlink not classified: %+v", link)
	}
}

func TestStatusStagedUnstagedRenameDeleteBinary(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "a.txt", []byte("one\n"), 0o644)
	testutil.WriteFile(t, root, "b.txt", []byte("two\n"), 0o644)
	testutil.WriteFile(t, root, "bin.dat", []byte{0, 1, 2}, 0o644)
	testutil.WriteFile(t, root, "old name.txt", []byte("rename me\n"), 0o644)
	testutil.WriteFile(t, root, "del.txt", []byte("delete me\n"), 0o644)
	testutil.CommitAll(t, root, "base")

	// a.txt: staged change plus further unstaged change (MM).
	testutil.WriteFile(t, root, "a.txt", []byte("ONE staged\n"), 0o644)
	testutil.RunGit(t, root, "add", "a.txt")
	testutil.WriteFile(t, root, "a.txt", []byte("ONE staged plus worktree\n"), 0o644)
	// rename with git mv (staged rename).
	testutil.RunGit(t, root, "mv", "old name.txt", "new name.txt")
	// unstaged deletion.
	if err := os.Remove(filepath.Join(root, "del.txt")); err != nil {
		t.Fatal(err)
	}
	// binary modification.
	testutil.WriteFile(t, root, "bin.dat", []byte{0, 9, 8, 7}, 0o644)

	_, c := openClient(t, root, gitview.Options{})
	st, err := c.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a := findEntry(t, st, "a.txt")
	if !a.Staged || !a.Unstaged || a.Status != "modified" || a.IndexStatus == "" || a.WorktreeStatus == "" {
		t.Fatalf("a.txt staged/unstaged wrong: %+v", a)
	}
	ren := findEntry(t, st, "new name.txt")
	if ren.Status != "renamed" || ren.OldPath != "old name.txt" || !ren.Staged {
		t.Fatalf("rename wrong: %+v", ren)
	}
	del := findEntry(t, st, "del.txt")
	if del.Status != "deleted" || !del.Unstaged {
		t.Fatalf("delete wrong: %+v", del)
	}
	bin := findEntry(t, st, "bin.dat")
	if !bin.Binary || bin.Status != "modified" {
		t.Fatalf("binary modification wrong: %+v", bin)
	}
	// Index fingerprint changes when staging a different content.
	fp1, err := c.IndexFingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, root, "add", "a.txt")
	fp2, err := c.IndexFingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fp1 == fp2 {
		t.Fatal("index fingerprint did not change after staging")
	}
	// HeadFile and HeadDiff.
	data, exists, err := c.HeadFile(context.Background(), "a.txt", -1)
	if err != nil || !exists || string(data) != "one\n" {
		t.Fatalf("HeadFile: data=%q exists=%v err=%v", data, exists, err)
	}
	if _, exists, err := c.HeadFile(context.Background(), "nope.txt", -1); err != nil || exists {
		t.Fatalf("missing HeadFile: exists=%v err=%v", exists, err)
	}
	diff, err := c.HeadDiff(context.Background(), "a.txt")
	if err != nil || !strings.Contains(string(diff), "ONE staged plus worktree") {
		t.Fatalf("HeadDiff: %q err=%v", diff, err)
	}
	if _, _, err := c.HeadFile(context.Background(), "../x", -1); err == nil {
		t.Fatal("HeadFile accepted traversal path")
	}
}

func TestGitTimeoutAndCancellation(t *testing.T) {
	root := testutil.Repo(t)
	_, c := openClient(t, root, gitview.Options{Timeout: time.Nanosecond})
	_, err := c.Status(context.Background())
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Timeout {
		// A 1ns timeout can occasionally fail before mapping; accept only TIMEOUT.
		t.Fatalf("expected TIMEOUT, got %v", err)
	}
}

func TestUnifiedDiff(t *testing.T) {
	diff := gitview.UnifiedDiff("a.txt", "a.txt", []byte("one\ntwo\nthree\n"), []byte("one\nTWO\nthree\nfour\n"), 3)
	if !strings.Contains(diff, "--- a/a.txt\n+++ b/a.txt\n") {
		t.Fatalf("headers missing:\n%s", diff)
	}
	if !strings.Contains(diff, "-two\n+TWO\n") || !strings.Contains(diff, "+four") {
		t.Fatalf("changes missing:\n%s", diff)
	}
	// CJK and emoji remain valid UTF-8.
	diff = gitview.UnifiedDiff("中文.txt", "中文.txt", []byte("你好 😀\n"), []byte("你好 🌍\n"), 3)
	if !strings.Contains(diff, "😀") || !strings.Contains(diff, "🌍") {
		t.Fatalf("unicode diff wrong:\n%s", diff)
	}
	// Added file uses /dev/null and handles missing final newline.
	diff = gitview.UnifiedDiff("", "new.txt", nil, []byte("line without newline"), 3)
	if !strings.Contains(diff, "--- /dev/null") || !strings.Contains(diff, "\\ No newline at end of file") {
		t.Fatalf("added/no-newline diff wrong:\n%s", diff)
	}
	// Empty unchanged diff.
	if d := gitview.UnifiedDiff("x", "x", []byte("same\n"), []byte("same\n"), 3); d != "" {
		t.Fatalf("unchanged diff not empty: %q", d)
	}
	// Large diff remains bounded by caller paging; just ensure it does not panic.
	var bigOld, bigNew []byte
	for i := 0; i < 500; i++ {
		bigOld = append(bigOld, []byte("old line\n")...)
		bigNew = append(bigNew, []byte("new line\n")...)
	}
	d := gitview.UnifiedDiff("big", "big", bigOld, bigNew, 3)
	if len(d) == 0 {
		t.Fatal("expected large diff output")
	}
}

func TestEmptyRepoDiffHelpers(t *testing.T) {
	root := testutil.EmptyRepo(t)
	_, c := openClient(t, root, gitview.Options{})
	ctx := context.Background()
	if _, exists, err := c.HeadFile(ctx, "a.txt", -1); err != nil || exists {
		// HeadFile with unborn HEAD returns unavailable from git; callers skip on Empty.
		if err != nil {
			if e, ok := errcode.As(err); !ok || e.Code != errcode.Unavailable {
				t.Fatalf("unexpected empty HeadFile error: %v", err)
			}
		}
	}
	_ = errors.Is
}
