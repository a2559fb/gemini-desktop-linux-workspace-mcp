// Package gitview provides bounded, argument-array Git queries with strict
// environment isolation. It never invokes a shell.
package gitview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/workspace"
)

// SizeSummary is the before/after summary for a changed path.
type SizeSummary struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Binary bool   `json:"binary"`
}

// Entry is one changed path in the worktree.
type Entry struct {
	FileID         string      `json:"file_id,omitempty"`
	Path           string      `json:"path"`
	OldPath        string      `json:"old_path,omitempty"`
	Status         string      `json:"status"` // added, modified, deleted, renamed, untracked, conflicted
	IndexStatus    string      `json:"index_status,omitempty"`
	WorktreeStatus string      `json:"worktree_status,omitempty"`
	Staged         bool        `json:"staged"`
	Unstaged       bool        `json:"unstaged"`
	Kind           string      `json:"kind"` // file, symlink, submodule, other
	Binary         bool        `json:"binary"`
	Old            SizeSummary `json:"old"`
	New            SizeSummary `json:"new"`
}

// Status is the full repository status relative to HEAD.
type Status struct {
	Branch  string  `json:"branch"`
	Head    string  `json:"head"`
	Empty   bool    `json:"empty"`
	Entries []Entry `json:"entries"`
}

// Options controls resource limits.
type Options struct {
	Timeout      time.Duration
	MaxFileBytes int64
	MaxOutput    int
}

type Client struct {
	ws           *workspace.Workspace
	timeout      time.Duration
	maxFileBytes int64
	maxOutput    int
}

func New(ws *workspace.Workspace, opts Options) *Client {
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Second
	}
	if opts.MaxFileBytes <= 0 {
		opts.MaxFileBytes = 8 << 20
	}
	if opts.MaxOutput <= 0 {
		opts.MaxOutput = 16 << 20
	}
	return &Client{ws: ws, timeout: opts.Timeout, maxFileBytes: opts.MaxFileBytes, maxOutput: opts.MaxOutput}
}

func minimalPath() string {
	if p := os.Getenv("PATH"); p != "" {
		return p
	}
	return "/usr/local/bin:/usr/bin:/bin"
}

func minimalEnv() []string {
	return []string{
		"PATH=" + minimalPath(),
		"LC_ALL=C",
		"LANG=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_PAGER=cat",
		"PAGER=cat",
		"GIT_TERMINAL_PROMPT=0",
	}
}

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	if len(p) > rem {
		b.exceeded = true
	}
	return len(p), nil
}

// Run executes git with a fixed argument array, minimal environment and a
// bounded timeout/output.
func (c *Client) Run(ctx context.Context, args ...string) ([]byte, error) {
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	full := []string{
		"--no-optional-locks",
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.pager=cat",
		"-c", "core.quotepath=false",
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = c.ws.RootPath()
	cmd.Env = minimalEnv()
	cmd.Stdin = nil
	var out, errb limitedBuffer
	out.limit = c.maxOutput
	errb.limit = 4096
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, errcode.E(errcode.Timeout, "git %s timed out", gitLabel(args))
	}
	if out.exceeded {
		return nil, errcode.E(errcode.Unavailable, "git %s output exceeded limit", gitLabel(args))
	}
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, errcode.E(errcode.Unavailable, "git executable not found")
		}
		// Never include raw stderr (it may contain paths or repository data).
		return nil, errcode.E(errcode.Unavailable, "git %s failed", gitLabel(args))
	}
	return out.buf.Bytes(), nil
}

func gitLabel(args []string) string {
	if len(args) == 0 {
		return "command"
	}
	switch args[0] {
	case "status", "rev-parse", "symbolic-ref", "ls-files", "ls-tree", "cat-file", "diff":
		return args[0]
	default:
		return "command"
	}
}

type treeEntry struct {
	mode uint32
	oid  string
}

// Status returns the repository status and bounded before/after summaries for
// every changed path.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	client := c
	if client == nil || client.ws == nil {
		return nil, errcode.E(errcode.Unavailable, "git client not configured")
	}
	st := &Status{}
	branchOut, err := client.Run(ctx, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		// Detached HEAD or empty repository with no ref.
		if b2, err2 := client.Run(ctx, "rev-parse", "--abbrev-ref", "HEAD"); err2 == nil {
			branchOut = b2
		} else {
			return nil, err
		}
	}
	st.Branch = sanitizeBranch(strings.TrimSpace(string(branchOut)))
	if st.Branch == "HEAD" {
		st.Branch = "HEAD"
	}
	if headOut, err := client.Run(ctx, "rev-parse", "--verify", "HEAD"); err == nil {
		st.Head = strings.TrimSpace(string(headOut))
	} else {
		st.Empty = true
		// An empty repository still has HEAD pointing at an unborn branch.
		if st.Branch == "" || st.Branch == "HEAD" {
			if b, err2 := client.Run(ctx, "rev-parse", "--abbrev-ref", "HEAD"); err2 == nil {
				st.Branch = sanitizeBranch(strings.TrimSpace(string(b)))
			}
		}
	}
	raw, err := client.Run(ctx, "status", "--porcelain=v2", "-z", "--untracked-files=all", "--renames")
	if err != nil {
		return nil, err
	}
	parsed, err := parsePorcelainV2(raw)
	if err != nil {
		return nil, errcode.E(errcode.Unavailable, "cannot parse git status: %v", err)
	}
	if len(parsed) == 0 {
		st.Entries = []Entry{}
		return st, nil
	}
	// Collect paths for batched tree/index lookups.
	pathSet := map[string]bool{}
	for _, e := range parsed {
		pathSet[e.Path] = true
		if e.OldPath != "" {
			pathSet[e.OldPath] = true
		}
	}
	paths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		paths = append(paths, p)
	}
	indexMap, _ := client.lsFiles(ctx, paths)
	headMap := map[string]treeEntry{}
	if !st.Empty {
		headMap, _ = client.lsTree(ctx, "HEAD", paths)
	}
	fp := sha256.New()
	for _, pe := range parsed {
		if err := validateGitPath(pe.Path); err != nil {
			return nil, errcode.E(errcode.Unavailable, "unsafe path from git status")
		}
		if pe.OldPath != "" {
			if err := validateGitPath(pe.OldPath); err != nil {
				return nil, errcode.E(errcode.Unavailable, "unsafe path from git status")
			}
		}
		entry, err := client.buildEntry(ctx, pe, indexMap, headMap)
		if err != nil {
			return nil, err
		}
		st.Entries = append(st.Entries, entry)
		// Fingerprint includes all observations that affect changes/diff.
		fmt.Fprintf(fp, "%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%s\x00%s\x00",
			entry.Path, entry.OldPath, entry.Status, entry.Kind, entry.IndexStatus,
			entry.Old.Size, entry.New.Size, entry.Old.SHA256, entry.New.SHA256)
		if entry.Binary {
			fp.Write([]byte{1})
		} else {
			fp.Write([]byte{0})
		}
		fmt.Fprintf(fp, "\x00%s\x00%s\x00", entry.IndexStatus, entry.WorktreeStatus)
	}
	fmt.Fprintf(fp, "head:%s\x00branch:%s\x00empty:%v\x00", st.Head, st.Branch, st.Empty)
	return st, nil
}

func sanitizeBranch(b string) string {
	b = strings.ReplaceAll(b, "\x00", "")
	if len(b) > 256 {
		b = b[:256]
	}
	return b
}

func validateGitPath(p string) error {
	if p == "" || strings.IndexByte(p, 0) >= 0 || strings.HasPrefix(p, "/") {
		return fmt.Errorf("bad path")
	}
	clean := filepath.Clean(p)
	if clean != p || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("bad path")
	}
	if p == ".git" || strings.HasPrefix(p, ".git/") {
		return fmt.Errorf("bad path")
	}
	return nil
}

type parsedEntry struct {
	Path      string
	OldPath   string
	XY        string
	Sub       string
	Type      byte // '1', '2', 'u', '?'
	Untracked bool
}

func parsePorcelainV2(raw []byte) ([]parsedEntry, error) {
	tokens := bytes.Split(raw, []byte{0})
	var out []parsedEntry
	for i := 0; i < len(tokens); i++ {
		tok := string(tokens[i])
		if tok == "" {
			continue
		}
		switch {
		case strings.HasPrefix(tok, "1 "):
			parts := strings.SplitN(tok, " ", 9)
			if len(parts) != 9 {
				return nil, fmt.Errorf("short ordinary status record")
			}
			out = append(out, parsedEntry{Type: '1', XY: parts[1], Sub: parts[2], Path: parts[8]})
		case strings.HasPrefix(tok, "2 "):
			parts := strings.SplitN(tok, " ", 10)
			if len(parts) != 10 {
				return nil, fmt.Errorf("short rename status record")
			}
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("missing rename source path")
			}
			i++
			out = append(out, parsedEntry{Type: '2', XY: parts[1], Sub: parts[2], Path: parts[9], OldPath: string(tokens[i])})
		case strings.HasPrefix(tok, "u "):
			parts := strings.SplitN(tok, " ", 11)
			if len(parts) != 11 {
				return nil, fmt.Errorf("short unmerged status record")
			}
			out = append(out, parsedEntry{Type: 'u', XY: parts[1], Sub: parts[2], Path: parts[10]})
		case strings.HasPrefix(tok, "? "):
			out = append(out, parsedEntry{Type: '?', Path: tok[2:], Untracked: true})
		case strings.HasPrefix(tok, "! "):
			continue
		case strings.HasPrefix(tok, "# "):
			continue
		default:
			return nil, fmt.Errorf("unknown status record type")
		}
	}
	return out, nil
}

func (c *Client) lsFiles(ctx context.Context, paths []string) (map[string]treeEntry, error) {
	res := map[string]treeEntry{}
	for start := 0; start < len(paths); start += 200 {
		end := start + 200
		if end > len(paths) {
			end = len(paths)
		}
		args := append([]string{"ls-files", "-s", "-z", "--"}, paths[start:end]...)
		raw, err := c.Run(ctx, args...)
		if err != nil {
			return res, err
		}
		for _, tok := range bytes.Split(raw, []byte{0}) {
			if len(tok) == 0 {
				continue
			}
			tab := bytes.IndexByte(tok, '\t')
			if tab < 0 {
				continue
			}
			meta := strings.Fields(string(tok[:tab]))
			if len(meta) < 3 {
				continue
			}
			mode, err := strconv.ParseUint(meta[0], 8, 32)
			if err != nil {
				continue
			}
			res[string(tok[tab+1:])] = treeEntry{mode: uint32(mode), oid: meta[1]}
		}
	}
	return res, nil
}

func (c *Client) lsTree(ctx context.Context, rev string, paths []string) (map[string]treeEntry, error) {
	res := map[string]treeEntry{}
	for start := 0; start < len(paths); start += 200 {
		end := start + 200
		if end > len(paths) {
			end = len(paths)
		}
		args := append([]string{"ls-tree", "-z", rev, "--"}, paths[start:end]...)
		raw, err := c.Run(ctx, args...)
		if err != nil {
			return res, err
		}
		for _, tok := range bytes.Split(raw, []byte{0}) {
			if len(tok) == 0 {
				continue
			}
			tab := bytes.IndexByte(tok, '\t')
			if tab < 0 {
				continue
			}
			meta := strings.Fields(string(tok[:tab]))
			if len(meta) < 3 {
				continue
			}
			mode, err := strconv.ParseUint(meta[0], 8, 32)
			if err != nil {
				continue
			}
			res[string(tok[tab+1:])] = treeEntry{mode: uint32(mode), oid: meta[2]}
		}
	}
	return res, nil
}

func (c *Client) blobSize(ctx context.Context, oid string) (int64, error) {
	out, err := c.Run(ctx, "cat-file", "-s", oid)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
}

func (c *Client) blobFull(ctx context.Context, oid string) ([]byte, error) {
	out, err := c.Run(ctx, "cat-file", "blob", oid)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// blobPrefix returns the first n bytes of a blob without requiring git to emit
// the whole object.
func (c *Client) blobPrefix(ctx context.Context, oid string, n int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "-c", "core.pager=cat", "cat-file", "blob", oid)
	cmd.Dir = c.ws.RootPath()
	cmd.Env = minimalEnv()
	cmd.Stdin = nil
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var errb limitedBuffer
	errb.limit = 1024
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	got := 0
	for got < n {
		m, rerr := stdout.Read(buf[got:])
		got += m
		if rerr != nil {
			break
		}
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, errcode.E(errcode.Timeout, "git cat-file timed out")
	}
	return buf[:got], nil
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func isBinary(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	return bytes.IndexByte(b[:n], 0) >= 0
}

func (c *Client) blobSummary(ctx context.Context, oid string) (SizeSummary, error) {
	if oid == "" {
		return SizeSummary{}, nil
	}
	size, err := c.blobSize(ctx, oid)
	if err != nil {
		return SizeSummary{}, err
	}
	sum := SizeSummary{Size: size}
	if size <= c.maxFileBytes {
		data, err := c.blobFull(ctx, oid)
		if err != nil {
			return SizeSummary{}, err
		}
		sum.SHA256 = shaHex(data)
		sum.Binary = isBinary(data)
		return sum, nil
	}
	prefix, err := c.blobPrefix(ctx, oid, 8000)
	if err != nil {
		return SizeSummary{}, err
	}
	sum.Binary = isBinary(prefix)
	return sum, nil
}

// linkTargetBlob reads a symlink blob's small target string.
func (c *Client) linkTargetBlob(ctx context.Context, oid string) (string, error) {
	data, err := c.blobFull(ctx, oid)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (c *Client) buildEntry(ctx context.Context, pe parsedEntry, indexMap, headMap map[string]treeEntry) (Entry, error) {
	e := Entry{Path: pe.Path, OldPath: pe.OldPath, Kind: "file"}
	if pe.XY != "" && len(pe.XY) == 2 {
		x, y := pe.XY[0], pe.XY[1]
		e.IndexStatus = charStatus(x)
		e.WorktreeStatus = charStatus(y)
		if x != '.' && x != '?' && x != '!' && x != ' ' {
			e.Staged = true
		}
		if y != '.' && y != ' ' {
			e.Unstaged = true
		}
		switch {
		case pe.Type == 'u':
			e.Status = "conflicted"
		case pe.Type == '?':
			e.Status = "untracked"
		case x == 'A':
			e.Status = "added"
		case x == 'D' || y == 'D':
			e.Status = "deleted"
		case pe.Type == '2':
			e.Status = "renamed"
		default:
			e.Status = "modified"
		}
	} else {
		e.Status = "untracked"
	}
	// Index or HEAD mode for deleted/renamed files.
	oldPath := pe.Path
	if pe.OldPath != "" {
		oldPath = pe.OldPath
	}
	headRef, hasHead := headMap[oldPath]
	indexRef, hasIndex := indexMap[oldPath]
	mode := uint64(0)
	if hasHead {
		mode = uint64(headRef.mode)
	} else if hasIndex {
		mode = uint64(indexRef.mode)
	}
	if pe.Sub != "" && strings.HasPrefix(pe.Sub, "S") {
		e.Kind = "submodule"
	}
	if mode == 0o160000 {
		e.Kind = "submodule"
	}
	if mode == 0o120000 {
		e.Kind = "symlink"
	}

	// Current (new) observation via secure no-follow access.
	curMeta, curErr := c.ws.Lstat(pe.Path)
	currentExists := curErr == nil
	if currentExists {
		e.Kind = curMeta.Kind
		if curMeta.Kind == "submodule" {
			// Walk marks nested repo directory entries as submodule only when
			// visiting; Lstat reports dir. Keep submodule flag from git.
			if !(mode == 0o160000 || strings.HasPrefix(pe.Sub, "S")) {
				e.Kind = "dir"
			}
		}
	} else if pe.Type == '1' && !pe.Untracked && strings.Contains(pe.XY, "D") {
		// keep kind derived from git metadata
	}
	if e.Kind == "dir" {
		e.Kind = "other"
	}

	switch e.Kind {
	case "submodule":
		e.Binary = false
		e.New = SizeSummary{}
		e.Old = SizeSummary{}
		if hasHead {
			e.Old.SHA256 = headRef.oid
		}
		return e, nil
	case "symlink":
		if hasHead && headRef.oid != "" {
			target, err := c.linkTargetBlob(ctx, headRef.oid)
			if err == nil {
				e.Old = SizeSummary{Size: int64(len(target)), SHA256: shaHex([]byte(target))}
			} else {
				e.Old = SizeSummary{}
			}
		}
		if currentExists && curMeta.Kind == "symlink" {
			e.New = SizeSummary{Size: int64(len(curMeta.LinkTarget)), SHA256: shaHex([]byte(curMeta.LinkTarget))}
		}
		return e, nil
	}

	// Regular files (and missing targets).
	if hasHead && headRef.oid != "" {
		sum, err := c.blobSummary(ctx, headRef.oid)
		if err != nil {
			return e, err
		}
		e.Old = sum
		e.Binary = e.Binary || sum.Binary
	}
	if currentExists && curMeta.Kind == "file" {
		e.New.Size = curMeta.Size
		if curMeta.Size <= c.maxFileBytes {
			data, _, err := c.ws.ReadFile(pe.Path, c.maxFileBytes)
			if err == nil {
				e.New.SHA256 = shaHex(data)
				e.New.Binary = isBinary(data)
			} else if errors.Is(err, workspace.ErrTooLarge) {
				// fall through to prefix read
			} else {
				return e, err
			}
		}
		if e.New.SHA256 == "" {
			prefix, err := c.ws.ReadPrefix(pe.Path, 8000)
			if err != nil {
				return e, err
			}
			e.New.Binary = isBinary(prefix)
		}
		e.Binary = e.Binary || e.New.Binary
	}
	return e, nil
}

func charStatus(c byte) string {
	switch c {
	case '.':
		return ""
	case 'M':
		return "modified"
	case 'T':
		return "typechange"
	case 'A':
		return "added"
	case 'D':
		return "deleted"
	case 'R':
		return "renamed"
	case 'C':
		return "copied"
	case 'U':
		return "unmerged"
	case '?':
		return "untracked"
	default:
		return string(c)
	}
}

// Empty returns a zero status (used for error paths in tests).
var _ = io.EOF

// Fingerprint hashes all observed status fields. It changes whenever any
// tracked, staged, unstaged or untracked file summary changes.
func (st *Status) Fingerprint() string {
	h := sha256.New()
	fmt.Fprintf(h, "head:%s\x00branch:%s\x00empty:%v\x00", st.Head, st.Branch, st.Empty)
	for _, e := range st.Entries {
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%v\x00%v\x00%v\x00",
			e.Path, e.OldPath, e.Status, e.IndexStatus, e.WorktreeStatus, e.Kind, e.Staged, e.Unstaged, e.Binary)
		fmt.Fprintf(h, "%d\x00%s\x00%v\x00%d\x00%s\x00%v\x00",
			e.Old.Size, e.Old.SHA256, e.Old.Binary, e.New.Size, e.New.SHA256, e.New.Binary)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// IndexFingerprint hashes the full Git index (staged state including modes and
// blob ids). It detects staged changes without considering worktree content.
func (c *Client) IndexFingerprint(ctx context.Context) (string, error) {
	raw, err := c.Run(ctx, "ls-files", "-s", "-z")
	if err != nil {
		return "", err
	}
	return shaHex(raw), nil
}

// HeadFile reads a file blob from HEAD, bounded by limit.
func (c *Client) HeadFile(ctx context.Context, path string, limit int64) ([]byte, bool, error) {
	if err := validateGitPath(path); err != nil {
		return nil, false, errcode.E(errcode.OutOfScope, "invalid path")
	}
	m, err := c.lsTree(ctx, "HEAD", []string{path})
	if err != nil {
		return nil, false, err
	}
	ent, ok := m[path]
	if !ok || ent.oid == "" {
		return nil, false, nil
	}
	if ent.mode == 0o160000 {
		return nil, true, errcode.E(errcode.OutOfScope, "submodule content is not a blob")
	}
	size, err := c.blobSize(ctx, ent.oid)
	if err != nil {
		return nil, true, err
	}
	if limit >= 0 && size > limit {
		return nil, true, workspace.ErrTooLarge
	}
	data, err := c.blobFull(ctx, ent.oid)
	if err != nil {
		return nil, true, err
	}
	return data, true, nil
}

// HeadDiff returns git's unified diff for one path relative to HEAD, bounded
// by the client's output limit.
func (c *Client) HeadDiff(ctx context.Context, path string) ([]byte, error) {
	if err := validateGitPath(path); err != nil {
		return nil, errcode.E(errcode.OutOfScope, "invalid path")
	}
	return c.Run(ctx, "diff", "--no-color", "--no-ext-diff", "--unified=3", "HEAD", "--", path)
}
