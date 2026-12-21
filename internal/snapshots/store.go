// Package snapshots implements content-addressed workspace baselines, local
// restore previews, atomic per-file restore and recovery journals.
package snapshots

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/workspace"
)

const (
	ManifestVersion = 1
	PreviewVersion  = 1
)

var ErrIntegrity = errors.New("snapshot integrity failure")

type Limits struct {
	MaxFileBytes  int64 `json:"max_file_bytes"`
	MaxEntries    int   `json:"max_entries"`
	MaxTotalBytes int64 `json:"max_total_bytes"`
}

type Entry struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	Mode       uint32 `json:"mode"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256,omitempty"`
	LinkTarget string `json:"link_target,omitempty"`
	Binary     bool   `json:"binary,omitempty"`
	Stored     bool   `json:"stored"`
	Reason     string `json:"reason,omitempty"`
}

type Uncovered struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type Manifest struct {
	Version          int         `json:"version"`
	ID               string      `json:"id"`
	WorkspaceID      string      `json:"workspace_id"`
	SessionID        string      `json:"session_id"`
	CreatedAt        time.Time   `json:"created_at"`
	Branch           string      `json:"branch"`
	Head             string      `json:"head"`
	IndexFingerprint string      `json:"index_fingerprint"`
	Coverage         string      `json:"coverage"` // complete or incomplete
	Entries          []Entry     `json:"entries"`
	Uncovered        []Uncovered `json:"uncovered"`
	Limits           Limits      `json:"limits"`
	ManifestHash     string      `json:"manifest_hash"`
}

type SnapshotMeta struct {
	Branch           string
	Head             string
	IndexFingerprint string
}

type Options struct {
	StateDir      string
	SessionID     string
	MaxFileBytes  int64
	MaxEntries    int
	MaxTotalBytes int64
	Now           func() time.Time
}

type Store struct {
	ws            *workspace.Workspace
	stateDir      string
	storeDir      string
	blobsDir      string
	manifestsDir  string
	previewsDir   string
	journalsDir   string
	quarantineDir string
	limits        Limits
	sessionID     string
	now           func() time.Time
}

const defaultMaxCurrentHash = 64 << 20

func NewStore(ws *workspace.Workspace, opts Options) (*Store, error) {
	if ws == nil {
		return nil, fmt.Errorf("workspace is required")
	}
	if opts.StateDir == "" {
		return nil, fmt.Errorf("state dir is required")
	}
	stateDir, err := filepath.Abs(opts.StateDir)
	if err != nil {
		return nil, err
	}
	storeDir := filepath.Join(stateDir, "store")
	if within(storeDir, ws.RootPath()) {
		return nil, fmt.Errorf("snapshot store must be outside the workspace to avoid recursion")
	}
	limits := Limits{MaxFileBytes: opts.MaxFileBytes, MaxEntries: opts.MaxEntries, MaxTotalBytes: opts.MaxTotalBytes}
	if limits.MaxFileBytes <= 0 {
		limits.MaxFileBytes = 8 << 20
	}
	if limits.MaxEntries <= 0 {
		limits.MaxEntries = 20000
	}
	if limits.MaxTotalBytes <= 0 {
		limits.MaxTotalBytes = 512 << 20
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	s := &Store{
		ws:            ws,
		stateDir:      stateDir,
		storeDir:      storeDir,
		blobsDir:      filepath.Join(storeDir, "blobs"),
		manifestsDir:  filepath.Join(storeDir, "manifests"),
		previewsDir:   filepath.Join(storeDir, "previews"),
		journalsDir:   filepath.Join(storeDir, "journals"),
		quarantineDir: filepath.Join(storeDir, "quarantine"),
		limits:        limits,
		sessionID:     opts.SessionID,
		now:           now,
	}
	for _, d := range []string{stateDir, storeDir, s.blobsDir, s.manifestsDir, s.previewsDir, s.journalsDir, s.quarantineDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
		_ = os.Chmod(d, 0o700)
	}
	return s, nil
}

func within(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, "../"))
}

func (s *Store) StateDir() string { return s.stateDir }
func (s *Store) StoreDir() string { return s.storeDir }
func (s *Store) Limits() Limits   { return s.limits }

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func sensitive(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	if base == ".env" || strings.HasPrefix(base, ".env.") || base == ".git-credentials" ||
		base == "credentials.json" || base == "credentials" || base == "id_rsa" ||
		strings.HasPrefix(base, "id_rsa.") || base == "id_ed25519" || strings.HasPrefix(base, "id_ed25519.") ||
		base == "id_ecdsa" || strings.HasPrefix(base, "id_ecdsa.") {
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".kdbx"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	return false
}

func manifestHash(m *Manifest) (string, error) {
	c := *m
	c.ManifestHash = ""
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Store) blobPath(sha string) string {
	if len(sha) < 4 {
		return filepath.Join(s.blobsDir, "invalid")
	}
	return filepath.Join(s.blobsDir, sha[:2], sha)
}

func (s *Store) putBlob(sha string, data []byte) error {
	p := s.blobPath(sha)
	if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Size() == int64(len(data)) {
		return nil
	}
	return atomicWriteFile(p, data, 0o600)
}

func (s *Store) ReadBlob(sha string) ([]byte, error) {
	if len(sha) != 64 {
		return nil, fmt.Errorf("%w: bad blob id", ErrIntegrity)
	}
	p := s.blobPath(sha)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("%w: missing blob %s: %v", ErrIntegrity, sha, err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != sha {
		return nil, fmt.Errorf("%w: blob %s content hash mismatch", ErrIntegrity, sha)
	}
	return data, nil
}

// CreateSnapshot captures the worktree baseline. Blobs are written before the
// manifest is registered, so a failed snapshot never appears complete.
func (s *Store) CreateSnapshot(ctx context.Context, meta SnapshotMeta) (*Manifest, error) {
	if err := ctx.Err(); err != nil {
		return nil, errcode.E(errcode.Timeout, "snapshot cancelled")
	}
	now := s.now()
	m := &Manifest{
		Version:          ManifestVersion,
		ID:               fmt.Sprintf("s_%d_%s", now.UnixNano(), workspace.RandomID(4)),
		WorkspaceID:      s.ws.WorkspaceID(),
		SessionID:        s.sessionID,
		CreatedAt:        now,
		Branch:           meta.Branch,
		Head:             meta.Head,
		IndexFingerprint: meta.IndexFingerprint,
		Coverage:         "complete",
		Entries:          []Entry{},
		Uncovered:        []Uncovered{},
		Limits:           s.limits,
	}
	var uncovered []Uncovered
	var totalBytes int64
	var stopped bool
	err := s.ws.Walk(func(fm workspace.FileMeta) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if stopped {
			return nil
		}
		if len(m.Entries) >= s.limits.MaxEntries {
			uncovered = append(uncovered, Uncovered{Path: fm.Path, Reason: "too_many_files"})
			m.Coverage = "incomplete"
			stopped = true
			return nil
		}
		e := Entry{Path: fm.Path, Kind: fm.Kind, Mode: fm.Mode, Size: fm.Size, LinkTarget: fm.LinkTarget}
		switch fm.Kind {
		case "file":
			if sensitive(fm.Path) {
				e.Reason = "sensitive"
				uncovered = append(uncovered, Uncovered{Path: fm.Path, Reason: e.Reason})
				m.Entries = append(m.Entries, e)
				m.Coverage = "incomplete"
				return nil
			}
			if fm.Size > s.limits.MaxFileBytes {
				e.Reason = "too_large"
				uncovered = append(uncovered, Uncovered{Path: fm.Path, Reason: e.Reason})
				m.Entries = append(m.Entries, e)
				m.Coverage = "incomplete"
				return nil
			}
			if totalBytes+fm.Size > s.limits.MaxTotalBytes {
				e.Reason = "total_limit"
				uncovered = append(uncovered, Uncovered{Path: fm.Path, Reason: e.Reason})
				m.Entries = append(m.Entries, e)
				m.Coverage = "incomplete"
				return nil
			}
			data, actual, err := s.ws.ReadFile(fm.Path, s.limits.MaxFileBytes)
			if err != nil {
				e.Reason = "unreadable"
				if errors.Is(err, workspace.ErrTooLarge) {
					e.Reason = "too_large"
				}
				uncovered = append(uncovered, Uncovered{Path: fm.Path, Reason: e.Reason})
				m.Entries = append(m.Entries, e)
				m.Coverage = "incomplete"
				return nil
			}
			sum := sha256.Sum256(data)
			e.SHA256 = hex.EncodeToString(sum[:])
			e.Size = int64(len(data))
			e.Mode = actual.Mode
			e.Binary = isBinaryData(data)
			if err := s.putBlob(e.SHA256, data); err != nil {
				return fmt.Errorf("snapshot store write failed for %s: %w", fm.Path, err)
			}
			e.Stored = true
			totalBytes += int64(len(data))
		case "symlink":
			e.Reason = "symlink"
			uncovered = append(uncovered, Uncovered{Path: fm.Path, Reason: e.Reason})
			m.Coverage = "incomplete"
		case "submodule":
			e.Reason = "submodule"
			uncovered = append(uncovered, Uncovered{Path: fm.Path, Reason: e.Reason})
			m.Coverage = "incomplete"
		default:
			e.Reason = "special"
			uncovered = append(uncovered, Uncovered{Path: fm.Path, Reason: e.Reason})
			m.Coverage = "incomplete"
		}
		m.Entries = append(m.Entries, e)
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, errcode.E(errcode.Timeout, "snapshot cancelled")
		}
		return nil, errcode.E(errcode.Unavailable, "%v", err)
	}
	if stopped {
		uncovered = append(uncovered[:0], append([]Uncovered{{Path: "(remaining paths not walked)", Reason: "too_many_files"}}, uncovered...)...)
		if len(uncovered) > 100 {
			uncovered = uncovered[:100]
		}
	}
	m.Uncovered = uncovered
	h, err := manifestHash(m)
	if err != nil {
		return nil, err
	}
	m.ManifestHash = h
	if err := s.saveManifest(m); err != nil {
		return nil, errcode.E(errcode.Unavailable, "save snapshot manifest: %v", err)
	}
	return m, nil
}

func validSnapshotID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func validPreviewID(id string) bool { return validSnapshotID(id) }

func (s *Store) saveManifest(m *Manifest) error {
	if !validSnapshotID(m.ID) {
		return fmt.Errorf("invalid snapshot id")
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicWriteFile(filepath.Join(s.manifestsDir, m.ID+".json"), b, 0o600)
}

func (s *Store) LoadManifest(id string) (*Manifest, error) {
	if !validSnapshotID(id) {
		return nil, errcode.E(errcode.OutOfScope, "invalid checkpoint id")
	}
	b, err := os.ReadFile(filepath.Join(s.manifestsDir, id+".json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errcode.E(errcode.StaleRevision, "checkpoint not found")
		}
		return nil, errcode.E(errcode.Unavailable, "read checkpoint: %v", err)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%w: manifest JSON: %v", ErrIntegrity, err)
	}
	if m.Version != ManifestVersion {
		return nil, fmt.Errorf("%w: unsupported manifest version", ErrIntegrity)
	}
	want, err := manifestHash(&m)
	if err != nil {
		return nil, err
	}
	if m.ManifestHash == "" || m.ManifestHash != want {
		return nil, fmt.Errorf("%w: manifest hash mismatch", ErrIntegrity)
	}
	if m.WorkspaceID != s.ws.WorkspaceID() {
		return nil, errcode.E(errcode.OutOfScope, "checkpoint belongs to another workspace")
	}
	return &m, nil
}

type Checkpoint struct {
	ID             string      `json:"id"`
	SessionID      string      `json:"session_id"`
	CreatedAt      time.Time   `json:"created_at"`
	Scope          string      `json:"scope"`
	Coverage       string      `json:"coverage"`
	Integrity      string      `json:"integrity"`
	Branch         string      `json:"branch"`
	Head           string      `json:"head"`
	Files          int         `json:"files"`
	StoredFiles    int         `json:"stored_files"`
	Uncovered      int         `json:"uncovered"`
	UncoveredPaths []Uncovered `json:"uncovered_paths,omitempty"`
}

// ListCheckpoints returns snapshots for the session (or workspace if
// sessionID is empty), newest first, with manifest/blob integrity status.
func (s *Store) ListCheckpoints(sessionID string) ([]Checkpoint, error) {
	entries, err := os.ReadDir(s.manifestsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Checkpoint{}, nil
		}
		return nil, errcode.E(errcode.Unavailable, "list checkpoints: %v", err)
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		ids = append(ids, strings.TrimSuffix(e.Name(), ".json"))
	}
	sort.Strings(ids)
	var out []Checkpoint
	for _, id := range ids {
		m, err := s.LoadManifest(id)
		if err != nil {
			if e, ok := errcode.As(err); ok && (e.Code == errcode.OutOfScope || e.Code == errcode.StaleRevision) {
				continue
			}
			if sessionID != "" && s.sessionID != sessionID {
				continue
			}
			out = append(out, Checkpoint{ID: id, Scope: "session", Coverage: "unknown", Integrity: "corrupt"})
			continue
		}
		if sessionID != "" && m.SessionID != sessionID {
			continue
		}
		integrity := "ok"
		stored := 0
		for _, e := range m.Entries {
			if !e.Stored {
				continue
			}
			stored++
			data, err := s.ReadBlob(e.SHA256)
			if err != nil || shaHex(data) != e.SHA256 {
				integrity = "corrupt"
				break
			}
		}
		up := m.Uncovered
		if len(up) > 20 {
			up = up[:20]
		}
		out = append(out, Checkpoint{
			ID: m.ID, SessionID: m.SessionID, CreatedAt: m.CreatedAt, Scope: "session",
			Coverage: m.Coverage, Integrity: integrity, Branch: m.Branch, Head: m.Head,
			Files: len(m.Entries), StoredFiles: stored, Uncovered: len(m.Uncovered),
			UncoveredPaths: up,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func isBinaryData(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	for i := 0; i < n; i++ {
		if b[i] == 0 {
			return true
		}
	}
	return false
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type CleanupReport struct {
	RemovedManifests []string `json:"removed_manifests"`
	RemovedBlobs     int      `json:"removed_blobs"`
	KeptManifests    int      `json:"kept_manifests"`
	Warnings         []string `json:"warnings"`
}

// CleanupSnapshots removes snapshot manifests older than grace and then
// garbage-collects unreferenced blobs. Deletion failures are warnings and never
// remove the only recoverable copy.
func (s *Store) CleanupSnapshots(now time.Time, grace time.Duration, protected map[string]bool, apply bool) (CleanupReport, error) {
	rep := CleanupReport{RemovedManifests: []string{}, Warnings: []string{}}
	entries, err := os.ReadDir(s.manifestsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return rep, nil
		}
		return rep, err
	}
	keep := map[string]*Manifest{}
	corruptSeen := false
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(ent.Name(), ".json")
		m, err := s.LoadManifest(id)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("keeping unreadable manifest %s", id))
			corruptSeen = true
			continue
		}
		if !protected[id] && now.Sub(m.CreatedAt) >= grace {
			if apply {
				if err := os.Remove(filepath.Join(s.manifestsDir, id+".json")); err != nil {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("remove manifest %s: %v", id, err))
					keep[id] = m
				} else {
					rep.RemovedManifests = append(rep.RemovedManifests, id)
				}
			} else {
				rep.RemovedManifests = append(rep.RemovedManifests, id)
			}
		} else {
			keep[id] = m
		}
	}
	rep.KeptManifests = len(keep)
	if !apply {
		return rep, nil
	}
	if corruptSeen {
		rep.Warnings = append(rep.Warnings, "skipping blob garbage collection because a manifest is unreadable")
		return rep, nil
	}
	refs := map[string]bool{}
	for _, m := range keep {
		for _, e := range m.Entries {
			if e.Stored && e.SHA256 != "" {
				refs[e.SHA256] = true
			}
		}
	}
	_ = filepath.Walk(s.blobsDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		sha := filepath.Base(path)
		if strings.HasPrefix(info.Name(), ".tmp-") || refs[sha] {
			return nil
		}
		if err := os.Remove(path); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("remove blob %s: %v", sha, err))
		} else {
			rep.RemovedBlobs++
		}
		return nil
	})
	return rep, nil
}
