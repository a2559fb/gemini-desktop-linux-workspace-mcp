// Package workspace implements bounded, explicit workspace authorization and
// Linux fd-based file access for workspace-mcp.
package workspace

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/example/gemini-workspace/internal/errcode"
)

// Workspace is a single explicit, trusted repository root. It never follows
// user supplied absolute paths; all tool paths are relative and confined with
// openat2.
type Workspace struct {
	rootPath    string
	rootDev     uint64
	rootIno     uint64
	workspaceID string
	rootFd      int

	mu      sync.Mutex
	revoked bool
	reason  string
}

// Open validates root and opens an fd-bound workspace. It does not acquire a
// write lock; call StartSession for that.
func Open(root string) (*Workspace, error) {
	if root == "" {
		return nil, fmt.Errorf("workspace root is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	if resolved == "/" || resolved == filepath.Clean(os.Getenv("HOME")) {
		return nil, fmt.Errorf("refusing to use / or home as workspace root")
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("workspace root is not a directory")
	}
	// A git repository, worktree or empty repo all have .git (dir or file).
	if _, err := os.Lstat(filepath.Join(resolved, ".git")); err != nil {
		return nil, fmt.Errorf("workspace root is not a git repository: %w", err)
	}
	fd, err := unix.Open(resolved, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	var fst unix.Stat_t
	if err := unix.Fstat(fd, &fst); err != nil {
		unix.Close(fd)
		return nil, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || uint64(sys.Dev) != uint64(fst.Dev) || sys.Ino != fst.Ino {
		unix.Close(fd)
		return nil, fmt.Errorf("workspace root changed while opening")
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d", resolved, uint64(fst.Dev), fst.Ino)))
	return &Workspace{
		rootPath:    resolved,
		rootDev:     uint64(fst.Dev),
		rootIno:     fst.Ino,
		workspaceID: hex.EncodeToString(sum[:]),
		rootFd:      fd,
	}, nil
}

func (w *Workspace) RootPath() string    { return w.rootPath }
func (w *Workspace) WorkspaceID() string { return w.workspaceID }
func (w *Workspace) RootDev() uint64     { return w.rootDev }
func (w *Workspace) RootIno() uint64     { return w.rootIno }

// Close releases the root descriptor.
func (w *Workspace) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.rootFd >= 0 {
		err := unix.Close(w.rootFd)
		w.rootFd = -1
		return err
	}
	return nil
}

// Revoke permanently disables this handle. Used when the root is replaced,
// the session expires, or the local user ends the session.
func (w *Workspace) Revoke(reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.revoked {
		w.revoked = true
		w.reason = reason
	}
}

// VerifyRoot checks that the root path still refers to the same device and
// inode as when opened. A replaced root revokes the handle.
func (w *Workspace) VerifyRoot() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.revoked {
		msg := w.reason
		if msg == "" {
			msg = "workspace session was revoked"
		}
		return errcode.E(errcode.OutOfScope, "%s", msg)
	}
	var pst unix.Stat_t
	if err := unix.Lstat(w.rootPath, &pst); err != nil {
		w.revoked = true
		w.reason = "workspace root is no longer accessible"
		return errcode.E(errcode.OutOfScope, "workspace root is no longer accessible")
	}
	if pst.Mode&unix.S_IFMT != unix.S_IFDIR || uint64(pst.Dev) != w.rootDev || pst.Ino != w.rootIno {
		w.revoked = true
		w.reason = "workspace root was replaced"
		return errcode.E(errcode.OutOfScope, "workspace root was replaced; local re-authorization is required")
	}
	var fst unix.Stat_t
	if w.rootFd < 0 || unix.Fstat(w.rootFd, &fst) != nil || uint64(fst.Dev) != w.rootDev || fst.Ino != w.rootIno {
		w.revoked = true
		w.reason = "workspace root descriptor is stale"
		return errcode.E(errcode.OutOfScope, "workspace root descriptor is stale")
	}
	return nil
}

// FileExists reports whether rel exists (without following symlinks).
func (w *Workspace) FileExists(rel string) (bool, error) {
	_, err := w.Lstat(rel)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, unix.ENOTDIR) {
		return false, nil
	}
	return false, err
}

// Session is a short-lived local authorization bound to one workspace.
type SessionOptions struct {
	ID       string
	TTL      time.Duration
	StateDir string
	Now      func() time.Time
}

type Session struct {
	ID          string
	WorkspaceID string
	ExpiresAt   time.Time
	lockPath    string
	now         func() time.Time
	ws          *Workspace

	mu     sync.Mutex
	closed bool
}

// StartSession acquires the single-writer lock and creates a session. A second
// live writer for the same workspace is rejected with BUSY.
func (w *Workspace) StartSession(opts SessionOptions) (*Session, error) {
	if opts.StateDir == "" {
		return nil, fmt.Errorf("state dir is required")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	id := opts.ID
	if id == "" {
		id = randomHex(16)
	}
	lockDir := filepath.Join(opts.StateDir, "locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(lockDir, 0o700)
	lockPath := filepath.Join(lockDir, w.workspaceID+".lock")
	payload, _ := json.Marshal(map[string]any{
		"pid":        os.Getpid(),
		"session_id": id,
		"started_at": now().Unix(),
	})
	var lockFile *os.File
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			lockFile = f
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		// Inspect the existing lock. If the owner is alive, it is BUSY.
		raw, rerr := os.ReadFile(lockPath)
		if rerr == nil {
			var old struct {
				PID       int    `json:"pid"`
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal(raw, &old) == nil && old.PID > 0 && processAlive(old.PID) {
				return nil, errcode.E(errcode.Busy, "workspace already has an active write session (pid %d)", old.PID)
			}
		}
		_ = os.Remove(lockPath)
	}
	if lockFile == nil {
		return nil, errcode.E(errcode.Busy, "workspace write lock is busy")
	}
	_ = lockFile.Chmod(0o600)
	if _, err := lockFile.Write(payload); err != nil {
		lockFile.Close()
		_ = os.Remove(lockPath)
		return nil, err
	}
	if err := lockFile.Sync(); err != nil {
		lockFile.Close()
		_ = os.Remove(lockPath)
		return nil, err
	}
	lockFile.Close()
	s := &Session{ID: id, WorkspaceID: w.workspaceID, lockPath: lockPath, now: now, ws: w}
	if opts.TTL > 0 {
		s.ExpiresAt = now().Add(opts.TTL)
	}
	return s, nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := unix.Kill(pid, 0)
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

// Check verifies expiry and root identity, revoking the workspace handle on
// failure.
func (s *Session) Check() error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return errcode.E(errcode.OutOfScope, "session ended; local re-authorization is required")
	}
	now := s.now()
	if !s.ExpiresAt.IsZero() && !now.Before(s.ExpiresAt) {
		s.ws.Revoke("session expired")
		return errcode.E(errcode.OutOfScope, "session expired; local re-authorization is required")
	}
	if err := s.ws.VerifyRoot(); err != nil {
		return err
	}
	return nil
}

// Close releases the write lock. It is idempotent.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	raw, err := os.ReadFile(s.lockPath)
	if err == nil {
		var cur struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(raw, &cur) == nil && cur.SessionID != s.ID {
			return nil // lock now belongs to another session
		}
	}
	if err := os.Remove(s.lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// RandomID returns a cryptographically random hex identifier.
func RandomID(bytes int) string {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// FileIDForPath returns the opaque, deterministic file identifier used by MCP
// tool results. Tool inputs never accept raw paths, only these IDs resolved
// against the authorized workspace.
func FileIDForPath(path string) string {
	sum := sha256.Sum256([]byte(path))
	return "f_" + hex.EncodeToString(sum[:8])
}
