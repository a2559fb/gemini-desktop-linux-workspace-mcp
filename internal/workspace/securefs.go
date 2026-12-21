package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/example/gemini-workspace/internal/errcode"
)

// FileMeta is metadata obtained without following symlinks.
type FileMeta struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"` // file, dir, symlink, submodule, special
	Mode       uint32 `json:"mode"`
	Size       int64  `json:"size"`
	Dev        uint64 `json:"dev"`
	Ino        uint64 `json:"ino"`
	LinkTarget string `json:"link_target,omitempty"`
}

var (
	ErrUnsafePath = errors.New("unsafe path")
	ErrTooLarge   = errors.New("file too large")
	ErrNotRegular = errors.New("not a regular file")
	ErrSymlink    = errors.New("symlink is not allowed")
)

// Resolve flags used by openat2. They prevent directory escapes and symlink
// traversal, including magic links.
const resolveFlags = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_SYMLINKS

func validateRel(rel string) error {
	if rel == "" || strings.IndexByte(rel, 0) >= 0 {
		return fmt.Errorf("%w: empty or NUL path", ErrUnsafePath)
	}
	if filepath.IsAbs(rel) || rel[0] == '/' {
		return fmt.Errorf("%w: absolute path", ErrUnsafePath)
	}
	clean := filepath.Clean(rel)
	if clean != rel || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("%w: path traversal or unclean path", ErrUnsafePath)
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("%w: bad path component", ErrUnsafePath)
		}
	}
	return nil
}

func (w *Workspace) checkRel(rel string) error {
	w.mu.Lock()
	revoked, reason := w.revoked, w.reason
	w.mu.Unlock()
	if revoked {
		if reason == "" {
			reason = "workspace session was revoked"
		}
		return errcode.E(errcode.OutOfScope, "%s", reason)
	}
	if err := validateRel(rel); err != nil {
		return err
	}
	// Never allow operations inside the Git metadata directory.
	if rel == ".git" || strings.HasPrefix(rel, ".git/") {
		return fmt.Errorf("%w: .git is managed by Git", ErrUnsafePath)
	}
	return nil
}

// openatRead opens rel beneath the workspace root without following symlinks.
func (w *Workspace) openatRead(rel string) (int, error) {
	if err := w.checkRel(rel); err != nil {
		return -1, err
	}
	fd, err := unix.Openat2(w.rootFd, rel, &unix.OpenHow{
		Flags:   uint64(unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK),
		Resolve: resolveFlags,
	})
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			return -1, fmt.Errorf("%w: %s", ErrSymlink, rel)
		}
		if errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.ENOENT) {
			return -1, err
		}
		return -1, err
	}
	return fd, nil
}

// Lstat returns metadata for rel without following symlinks. Missing paths
// return os.ErrNotExist wrapped.
func (w *Workspace) Lstat(rel string) (FileMeta, error) {
	if err := w.checkRel(rel); err != nil {
		return FileMeta{}, err
	}
	dirfd, base, err := w.openParentNoCreate(rel)
	if err != nil {
		return FileMeta{}, err
	}
	defer unix.Close(dirfd)
	return w.fstatatMeta(dirfd, base, rel)
}

func (w *Workspace) fstatatMeta(dirfd int, name, rel string) (FileMeta, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return FileMeta{}, err
	}
	m := FileMeta{
		Path: rel,
		Mode: st.Mode & 0o7777,
		Size: st.Size,
		Dev:  uint64(st.Dev),
		Ino:  st.Ino,
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		m.Kind = "file"
	case unix.S_IFDIR:
		m.Kind = "dir"
	case unix.S_IFLNK:
		m.Kind = "symlink"
		buf := make([]byte, 4096)
		n, err := unix.Readlinkat(dirfd, name, buf)
		if err == nil && n > 0 {
			m.LinkTarget = string(buf[:n])
		}
		m.Size = int64(len(m.LinkTarget))
	default:
		m.Kind = "special"
	}
	return m, nil
}

// openParentNoCreate walks the parent components with O_NOFOLLOW.
func (w *Workspace) openParentNoCreate(rel string) (int, string, error) {
	parts := strings.Split(rel, "/")
	dirfd, err := unix.Dup(w.rootFd)
	if err != nil {
		return -1, "", err
	}
	unix.CloseOnExec(dirfd)
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(dirfd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			unix.Close(dirfd)
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				return -1, "", fmt.Errorf("%w: %s", ErrSymlink, rel)
			}
			return -1, "", err
		}
		unix.Close(dirfd)
		dirfd = next
	}
	return dirfd, parts[len(parts)-1], nil
}

// openParentCreate walks/creates parent directories with O_NOFOLLOW.
func (w *Workspace) openParentCreate(rel string) (int, string, error) {
	parts := strings.Split(rel, "/")
	dirfd, err := unix.Dup(w.rootFd)
	if err != nil {
		return -1, "", err
	}
	unix.CloseOnExec(dirfd)
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(dirfd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, syscall.ENOENT) {
			if err := unix.Mkdirat(dirfd, part, 0o755); err != nil && !errors.Is(err, syscall.EEXIST) {
				unix.Close(dirfd)
				return -1, "", err
			}
			next, err = unix.Openat(dirfd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if err != nil {
			unix.Close(dirfd)
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				return -1, "", fmt.Errorf("%w: %s", ErrSymlink, rel)
			}
			return -1, "", err
		}
		unix.Close(dirfd)
		dirfd = next
	}
	return dirfd, parts[len(parts)-1], nil
}

// ReadFile reads a regular file without following symlinks. Files larger than
// limit return ErrTooLarge (with no partial content).
func (w *Workspace) ReadFile(rel string, limit int64) ([]byte, FileMeta, error) {
	fd, err := w.openatRead(rel)
	if err != nil {
		return nil, FileMeta{}, err
	}
	f := os.NewFile(uintptr(fd), rel)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, FileMeta{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, FileMeta{}, fmt.Errorf("%w: %s", ErrNotRegular, rel)
	}
	meta := FileMeta{Path: rel, Kind: "file", Mode: st.Mode & 0o7777, Size: st.Size, Dev: uint64(st.Dev), Ino: st.Ino}
	if limit >= 0 && st.Size > limit {
		return nil, meta, fmt.Errorf("%w: %s (%d bytes)", ErrTooLarge, rel, st.Size)
	}
	var data []byte
	if limit < 0 {
		data, err = io.ReadAll(f)
	} else {
		data, err = io.ReadAll(io.LimitReader(f, limit+1))
	}
	if err != nil {
		return nil, meta, err
	}
	if limit >= 0 && int64(len(data)) > limit {
		return nil, meta, fmt.Errorf("%w: %s", ErrTooLarge, rel)
	}
	return data, meta, nil
}

// ReadPrefix reads at most n bytes from the start of a regular file without
// following symlinks. It is used for binary detection on large files.
func (w *Workspace) ReadPrefix(rel string, n int) ([]byte, error) {
	fd, err := w.openatRead(rel)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), rel)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("%w: %s", ErrNotRegular, rel)
	}
	buf := make([]byte, n)
	got := 0
	for got < n {
		m, err := f.Read(buf[got:])
		got += m
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if m == 0 {
			break
		}
	}
	return buf[:got], nil
}

// WriteAtomic writes rel via a temporary file in the same directory, fsyncs
// it, and renames it into place. It refuses symlinks, directories and special
// files. precheck, if non-nil, is called with the current regular file content
// immediately before writing; an error aborts the write without touching the
// target.
func (w *Workspace) WriteAtomic(rel string, data []byte, mode uint32, precheck func(existing []byte, exists bool) error) (bool, error) {
	if err := w.checkRel(rel); err != nil {
		return false, err
	}
	if mode == 0 {
		mode = 0o644
	}
	dirfd, base, err := w.openParentCreate(rel)
	if err != nil {
		return false, err
	}
	defer unix.Close(dirfd)

	exists := false
	var existing []byte
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		exists = true
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return false, fmt.Errorf("%w: target %s is not a regular file", ErrUnsafePath, rel)
		}
		// Read the current bytes through openat2 for the precheck.
		fd, err := w.openatRead(rel)
		if err != nil {
			return false, err
		}
		f := os.NewFile(uintptr(fd), rel)
		existing, err = io.ReadAll(f)
		f.Close()
		if err != nil {
			return false, err
		}
	} else if !errors.Is(err, syscall.ENOENT) {
		return false, err
	}
	if precheck != nil {
		if err := precheck(existing, exists); err != nil {
			return false, err
		}
	}

	tmp := ".gemini-ws-tmp-" + randomHex(8)
	tfd, err := unix.Openat(dirfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return false, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = unix.Unlinkat(dirfd, tmp, 0)
		}
	}()
	written := 0
	for written < len(data) {
		n, err := unix.Write(tfd, data[written:])
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			unix.Close(tfd)
			return false, err
		}
		written += n
	}
	if err := unix.Fchmod(tfd, mode); err != nil {
		unix.Close(tfd)
		return false, err
	}
	if err := unix.Fsync(tfd); err != nil {
		unix.Close(tfd)
		return false, err
	}
	if err := unix.Close(tfd); err != nil {
		return false, err
	}
	if err := unix.Renameat(dirfd, tmp, dirfd, base); err != nil {
		return false, err
	}
	cleanup = false
	// Best-effort directory sync for crash consistency.
	_ = unix.Fsync(dirfd)
	return !exists, nil
}

// RemoveVerified removes a regular file after verify checks its current
// content. It refuses symlinks and non-regular files.
func (w *Workspace) RemoveVerified(rel string, verify func([]byte, FileMeta) error) error {
	if err := w.checkRel(rel); err != nil {
		return err
	}
	dirfd, base, err := w.openParentNoCreate(rel)
	if err != nil {
		return err
	}
	defer unix.Close(dirfd)
	meta, err := w.fstatatMeta(dirfd, base, rel)
	if err != nil {
		return err
	}
	if meta.Kind != "file" {
		return fmt.Errorf("%w: target %s is %s", ErrUnsafePath, rel, meta.Kind)
	}
	if verify != nil {
		data, m, err := w.ReadFile(rel, -1)
		if err != nil {
			return err
		}
		if err := verify(data, m); err != nil {
			return err
		}
	}
	return unix.Unlinkat(dirfd, base, 0)
}

// Walk visits every entry under the workspace root (excluding .git) without
// following symlinks. Directories are not reported; nested directories that
// contain .git are reported as submodules and not descended into.
func (w *Workspace) Walk(fn func(FileMeta) error) error {
	if err := w.VerifyRoot(); err != nil {
		return err
	}
	// Open a fresh directory description for the root: dup(2) shares the
	// directory seek offset with rootFd, which would make subsequent walks
	// silently return zero entries.
	fd, err := unix.Openat(w.rootFd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return w.walkDir(fd, "", true, fn)
}

func (w *Workspace) walkDir(dirfd int, prefix string, isRoot bool, fn func(FileMeta) error) error {
	dup, err := unix.Dup(dirfd)
	if err != nil {
		return err
	}
	unix.CloseOnExec(dup)
	f := os.NewFile(uintptr(dup), prefix)
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, ent := range entries {
		name := ent.Name()
		if name == ".git" {
			continue
		}
		rel := name
		if prefix != "" {
			rel = prefix + "/" + name
		}
		var st unix.Stat_t
		if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		meta := FileMeta{Path: rel, Mode: st.Mode & 0o7777, Size: st.Size, Dev: uint64(st.Dev), Ino: st.Ino}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			meta.Kind = "file"
			if err := fn(meta); err != nil {
				return err
			}
		case unix.S_IFDIR:
			childfd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				if errors.Is(err, syscall.ELOOP) {
					meta.Kind = "symlink"
					if err := fn(meta); err != nil {
						return err
					}
					continue
				}
				return err
			}
			// A nested directory with .git is a submodule or embedded repo.
			var gst unix.Stat_t
			if err := unix.Fstatat(childfd, ".git", &gst, unix.AT_SYMLINK_NOFOLLOW); err == nil {
				meta.Kind = "submodule"
				unix.Close(childfd)
				if err := fn(meta); err != nil {
					return err
				}
				continue
			}
			if err := w.walkDir(childfd, rel, false, fn); err != nil {
				unix.Close(childfd)
				return err
			}
			unix.Close(childfd)
		case unix.S_IFLNK:
			meta.Kind = "symlink"
			buf := make([]byte, 4096)
			if n, err := unix.Readlinkat(dirfd, name, buf); err == nil && n > 0 {
				meta.LinkTarget = string(buf[:n])
				meta.Size = int64(n)
			}
			if err := fn(meta); err != nil {
				return err
			}
		default:
			meta.Kind = "special"
			if err := fn(meta); err != nil {
				return err
			}
		}
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", os.Getpid())
	}
	return hex.EncodeToString(b)
}
