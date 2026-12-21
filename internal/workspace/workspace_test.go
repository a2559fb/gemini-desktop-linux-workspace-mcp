package workspace_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/testutil"
	"github.com/example/gemini-workspace/internal/workspace"
)

func TestSecureReadWriteAndTraversal(t *testing.T) {
	root := testutil.Repo(t)
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	created, err := ws.WriteAtomic("dir/a.txt", []byte("hello 中文 😀"), 0o600, nil)
	if err != nil || !created {
		t.Fatalf("WriteAtomic: created=%v err=%v", created, err)
	}
	data, meta, err := ws.ReadFile("dir/a.txt", -1)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello 中文 😀" || meta.Mode != 0o600 {
		t.Fatalf("unexpected read: %q mode=%o", data, meta.Mode)
	}
	// Invalid paths and escapes.
	for _, p := range []string{"../outside", "/etc/passwd", "dir/../a.txt", ".git/config", "", "a//b", "a/\x00b"} {
		if _, _, err := ws.ReadFile(p, -1); err == nil {
			t.Errorf("expected rejection for %q", p)
		}
	}
	// Symlink target must never be followed or overwritten.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.ReadFile("link.txt", -1); !errors.Is(err, workspace.ErrSymlink) {
		t.Fatalf("expected symlink rejection, got %v", err)
	}
	if _, err := ws.WriteAtomic("link.txt", []byte("pwned"), 0o600, nil); err == nil {
		t.Fatal("expected symlink write rejection")
	}
	if got, _ := os.ReadFile(outsideFile); string(got) != "outside" {
		t.Fatalf("outside file changed: %q", got)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.ReadFile("linkdir/secret.txt", -1); err == nil {
		t.Fatal("expected symlinked parent rejection")
	}
	if _, err := ws.WriteAtomic("linkdir/new.txt", []byte("x"), 0o600, nil); err == nil {
		t.Fatal("expected symlinked parent write rejection")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "new.txt")); !os.IsNotExist(err) {
		t.Fatal("outside file was created")
	}
	// Special files are listed and not readable as regular files.
	fifo := filepath.Join(root, "pipe.fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	meta, err = ws.Lstat("pipe.fifo")
	if err != nil || meta.Kind != "special" {
		t.Fatalf("fifo meta=%+v err=%v", meta, err)
	}
	if _, _, err := ws.ReadFile("pipe.fifo", -1); err == nil {
		t.Fatal("expected special file read rejection")
	}
	// Walk reports symlinks/submodules and skips nested directories.
	nested := filepath.Join(root, "nested")
	if err := os.MkdirAll(filepath.Join(nested, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	var kinds = map[string]string{}
	if err := ws.Walk(func(m workspace.FileMeta) error {
		kinds[m.Path] = m.Kind
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if kinds["link.txt"] != "symlink" || kinds["linkdir"] != "symlink" {
		t.Fatalf("symlink kinds wrong: %+v", kinds)
	}
	if kinds["nested"] != "submodule" {
		t.Fatalf("nested repo not classified as submodule: %+v", kinds)
	}
	if _, ok := kinds["dir/a.txt"]; !ok {
		t.Fatal("regular file missing from walk")
	}
	// Limit and precheck behavior.
	if _, _, err := ws.ReadFile("dir/a.txt", 3); !errors.Is(err, workspace.ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}
	err = func() error {
		_, werr := ws.WriteAtomic("dir/a.txt", []byte("new"), 0o600, func(existing []byte, exists bool) error {
			if !exists || string(existing) != "hello 中文 😀" {
				return errors.New("precheck mismatch")
			}
			return errors.New("blocked")
		})
		return werr
	}()
	if err == nil {
		t.Fatal("expected precheck failure")
	}
	data, _, _ = ws.ReadFile("dir/a.txt", -1)
	if string(data) != "hello 中文 😀" {
		t.Fatalf("precheck failure modified file: %q", data)
	}
}

func TestRootReplacementAndRevocation(t *testing.T) {
	root := testutil.Repo(t)
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	moved := root + ".moved"
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	err = ws.VerifyRoot()
	e, ok := errcode.As(err)
	if !ok || e.Code != errcode.OutOfScope {
		t.Fatalf("expected OUT_OF_SCOPE on root replacement, got %v", err)
	}
	if _, err := ws.WriteAtomic("x.txt", []byte("x"), 0o644, nil); err == nil {
		t.Fatal("revoked workspace still allowed writes")
	}
}

func TestSessionLockExpiryAndClose(t *testing.T) {
	root := testutil.Repo(t)
	state := t.TempDir()
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	ws1, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws1.Close()
	s1, err := ws1.StartSession(workspace.SessionOptions{TTL: 10 * time.Second, StateDir: state, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws2.Close()
	if _, err := ws2.StartSession(workspace.SessionOptions{StateDir: state, Now: clock}); err == nil {
		t.Fatal("expected BUSY for second writer")
	} else if e, ok := errcode.As(err); !ok || e.Code != errcode.Busy {
		t.Fatalf("expected BUSY, got %v", err)
	}
	now = now.Add(11 * time.Second)
	err = s1.Check()
	if e, ok := errcode.As(err); !ok || e.Code != errcode.OutOfScope {
		t.Fatalf("expected OUT_OF_SCOPE on expiry, got %v", err)
	}
	if _, _, err := ws1.ReadFile("x", -1); err == nil || !strings.Contains(err.Error(), "OUT_OF_SCOPE") {
		// open uses revoked check, which returns errcode error text.
		if e, ok := errcode.As(err); !ok || e.Code != errcode.OutOfScope {
			t.Fatalf("revoked workspace read not rejected: %v", err)
		}
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	// After closing session, a new session can be created on ws2.
	s2, err := ws2.StartSession(workspace.SessionOptions{StateDir: state, Now: clock})
	if err != nil {
		t.Fatalf("new session after close: %v", err)
	}
	defer s2.Close()
}

func TestOpenRejectsUnsafeRoots(t *testing.T) {
	plain := t.TempDir()
	if _, err := workspace.Open(plain); err == nil {
		t.Fatal("expected non-git directory rejection")
	}
	if _, err := workspace.Open("/"); err == nil {
		t.Fatal("expected / rejection")
	}
}
