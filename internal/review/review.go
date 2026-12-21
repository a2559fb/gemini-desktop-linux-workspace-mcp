// Package review implements the local review, restore and recovery operations
// that work even after Gemini has exited. Restore execution is only reachable
// from this local CLI with explicit approval.
package review

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/events"
	"github.com/example/gemini-workspace/internal/gitview"
	"github.com/example/gemini-workspace/internal/service"
	"github.com/example/gemini-workspace/internal/snapshots"
	"github.com/example/gemini-workspace/internal/workspace"
)

type Options struct {
	Root          string
	StateDir      string
	Now           func() time.Time
	GitTimeout    time.Duration
	MaxFileBytes  int64
	MaxEntries    int
	MaxTotalBytes int64
	Warnf         func(format string, args ...any)
}

type Engine struct {
	opts            Options
	ws              *workspace.Workspace
	git             *gitview.Client
	snap            *snapshots.Store
	ev              *events.Store
	evReadOnly      bool
	latestSessionID string
}

func Open(opts Options) (*Engine, error) {
	if opts.Root == "" {
		return nil, fmt.Errorf("--root is required")
	}
	if opts.StateDir == "" {
		opts.StateDir = service.DefaultStateDir()
	}
	stateDir, err := filepath.Abs(opts.StateDir)
	if err != nil {
		return nil, err
	}
	opts.StateDir = stateDir
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Warnf == nil {
		opts.Warnf = func(string, ...any) {}
	}
	ws, err := workspace.Open(opts.Root)
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = ws.Close() }
	var ev *events.Store
	evPath := filepath.Join(stateDir, "state.db")
	evReadOnly := false
	if _, statErr := os.Stat(evPath); statErr == nil {
		ev, err = events.Open(events.Options{Path: evPath, Now: opts.Now})
		if err != nil {
			// Migration failure: keep review usable read-only over the old DB.
			ro, roErr := events.Open(events.Options{Path: evPath, ReadOnly: true, Now: opts.Now})
			if roErr != nil {
				_ = ws.Close()
				return nil, fmt.Errorf("open state database: %v (read-only fallback failed: %v)", err, roErr)
			}
			opts.Warnf("state database opened read-only after migration/read error: %v", err)
			ev = ro
			evReadOnly = true
		}
	}
	latest := ""
	if ev != nil {
		if sessions, serr := ev.ListSessions(ws.WorkspaceID()); serr == nil && len(sessions) > 0 {
			latest = sessions[0].ID
		}
	}
	snap, err := snapshots.NewStore(ws, snapshots.Options{
		StateDir: stateDir, SessionID: latest,
		MaxFileBytes: opts.MaxFileBytes, MaxEntries: opts.MaxEntries, MaxTotalBytes: opts.MaxTotalBytes, Now: opts.Now,
	})
	if err != nil {
		if ev != nil {
			_ = ev.Close()
		}
		cleanup()
		return nil, err
	}
	return &Engine{
		opts: opts, ws: ws, git: gitview.New(ws, gitview.Options{Timeout: opts.GitTimeout, MaxFileBytes: opts.MaxFileBytes}),
		snap: snap, ev: ev, evReadOnly: evReadOnly, latestSessionID: latest,
	}, nil
}

func (e *Engine) Close() error {
	var first error
	if e.ev != nil {
		if err := e.ev.Close(); err != nil && first == nil {
			first = err
		}
	}
	if e.ws != nil {
		if err := e.ws.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (e *Engine) Workspace() *workspace.Workspace { return e.ws }
func (e *Engine) Snapshots() *snapshots.Store     { return e.snap }
func (e *Engine) Events() *events.Store           { return e.ev }
func (e *Engine) EventsReadOnly() bool            { return e.evReadOnly }
func (e *Engine) LatestSessionID() string         { return e.latestSessionID }

func (e *Engine) Status(ctx context.Context) (*gitview.Status, string, error) {
	if err := e.ws.VerifyRoot(); err != nil {
		return nil, "", err
	}
	st, err := e.git.Status(ctx)
	if err != nil {
		return nil, "", err
	}
	fp, err := e.git.IndexFingerprint(ctx)
	if err != nil {
		return nil, "", err
	}
	return st, fp, nil
}

func (e *Engine) PreviewContext(ctx context.Context) (snapshots.PreviewContext, error) {
	st, fp, err := e.Status(ctx)
	if err != nil {
		return snapshots.PreviewContext{}, err
	}
	return snapshots.PreviewContext{Head: st.Head, IndexFingerprint: fp, StatusFingerprint: st.Fingerprint()}, nil
}

// fileMap resolves opaque file_ids to paths using the current worktree and
// all known changed paths. It never trusts caller-supplied paths directly.
func (e *Engine) fileMap(ctx context.Context, st *gitview.Status) (map[string]string, error) {
	m := map[string]string{}
	add := func(p string) {
		if p != "" && !strings.HasPrefix(p, "/") && !strings.Contains(p, "..") {
			m[workspace.FileIDForPath(p)] = p
		}
	}
	for _, entry := range st.Entries {
		add(entry.Path)
		add(entry.OldPath)
	}
	cps, err := e.snap.ListCheckpoints("")
	if err == nil {
		for _, cp := range cps {
			if man, lerr := e.snap.LoadManifest(cp.ID); lerr == nil {
				for _, ent := range man.Entries {
					add(ent.Path)
				}
			}
		}
	}
	err = e.ws.Walk(func(fm workspace.FileMeta) error {
		add(fm.Path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (e *Engine) ResolveFileID(ctx context.Context, st *gitview.Status, fileID string) (string, error) {
	m, err := e.fileMap(ctx, st)
	if err != nil {
		return "", err
	}
	path, ok := m[fileID]
	if !ok {
		return "", fmt.Errorf("unknown file_id; use 'review changes' to list IDs")
	}
	return path, nil
}

// OverviewData is the local review overview shape.
type OverviewData struct {
	Branch      string   `json:"branch"`
	Head        string   `json:"head"`
	EmptyRepo   bool     `json:"empty_repo"`
	Changes     int      `json:"changes"`
	Tracked     int      `json:"tracked_changes"`
	Untracked   int      `json:"untracked_changes"`
	Staged      int      `json:"staged_changes"`
	Unstaged    int      `json:"unstaged_changes"`
	Conflicted  int      `json:"conflicted_changes"`
	Checkpoints int      `json:"checkpoints"`
	WorkspaceID string   `json:"workspace_id"`
	StateDir    string   `json:"state_dir"`
	SessionID   string   `json:"latest_session_id,omitempty"`
	Rules       []string `json:"rules"`
}

func (e *Engine) Overview(ctx context.Context) (*OverviewData, error) {
	st, _, err := e.Status(ctx)
	if err != nil {
		return nil, err
	}
	d := &OverviewData{
		Branch: st.Branch, Head: st.Head, EmptyRepo: st.Empty, Changes: len(st.Entries),
		WorkspaceID: e.ws.WorkspaceID(), StateDir: e.opts.StateDir, SessionID: e.latestSessionID,
	}
	for _, x := range st.Entries {
		if x.Status != "untracked" {
			d.Tracked++
		}
		if x.Status == "untracked" {
			d.Untracked++
		}
		if x.Staged {
			d.Staged++
		}
		if x.Unstaged {
			d.Unstaged++
		}
		if x.Status == "conflicted" {
			d.Conflicted++
		}
	}
	if cps, err := e.snap.ListCheckpoints(""); err == nil {
		d.Checkpoints = len(cps)
	}
	for _, c := range []string{"AGENTS.md", "GEMINI.md", ".gemini/AGENTS.md", ".agents/AGENTS.md"} {
		if meta, err := e.ws.Lstat(c); err == nil && meta.Kind == "file" {
			d.Rules = append(d.Rules, c)
		}
	}
	if d.Rules == nil {
		d.Rules = []string{}
	}
	return d, nil
}

// Changes computes file changes for review. baseline is "", "HEAD", "session"
// (latest checkpoint) or a checkpoint ID.
func (e *Engine) Changes(ctx context.Context, baseline string) ([]service.ChangeItem, error) {
	st, _, err := e.Status(ctx)
	if err != nil {
		return nil, err
	}
	switch baseline {
	case "", "HEAD":
		return service.ChangesFromGitStatus(st), nil
	case "session":
		cps, err := e.snap.ListCheckpoints("")
		if err != nil {
			return nil, err
		}
		if len(cps) == 0 {
			return nil, fmt.Errorf("no checkpoints available")
		}
		baseline = cps[0].ID
	}
	man, err := e.snap.LoadManifest(baseline)
	if err != nil {
		return nil, err
	}
	items, err := service.ChangesFromSnapshot(ctx, e.ws, man, st)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	return items, nil
}

// DiffResult is the local diff view.
type DiffResult struct {
	FileID string          `json:"file_id"`
	Path   string          `json:"path"`
	Status string          `json:"status"`
	Kind   string          `json:"kind"`
	Binary bool            `json:"binary"`
	Old    service.Summary `json:"old"`
	New    service.Summary `json:"new"`
	Diff   string          `json:"diff"`
	Note   string          `json:"note,omitempty"`
}

const reviewDiffLimit = 2 << 20

// Diff shows a bounded unified diff relative to HEAD (or with --baseline via Changes),
// including metadata-only handling for binary/symlink/submodule/oversized files.
func (e *Engine) Diff(ctx context.Context, st *gitview.Status, path string) (*DiffResult, error) {
	if err := e.ws.VerifyRoot(); err != nil {
		return nil, err
	}
	oldPath := path
	var gitEntry *gitview.Entry
	for i := range st.Entries {
		if st.Entries[i].Path == path {
			gitEntry = &st.Entries[i]
			if st.Entries[i].OldPath != "" {
				oldPath = st.Entries[i].OldPath
			}
			break
		}
	}
	var oldData []byte
	oldExists := false
	var oldErr error
	if !st.Empty {
		oldData, oldExists, oldErr = e.git.HeadFile(ctx, oldPath, reviewDiffLimit)
	}
	oldTooLarge := false
	if oldErr != nil {
		if errors.Is(oldErr, workspace.ErrTooLarge) {
			oldTooLarge = true
			oldData = nil
		} else if ec, ok := errcode.As(oldErr); ok && ec.Code == errcode.OutOfScope {
			oldExists = false
		} else {
			return nil, oldErr
		}
	}
	newData := []byte{}
	newExists := false
	newTooLarge := false
	kind := "file"
	if gitEntry != nil && gitEntry.Kind != "" {
		kind = gitEntry.Kind
	}
	meta, lerr := e.ws.Lstat(path)
	if lerr == nil {
		kind = meta.Kind
		if meta.Kind == "file" {
			newExists = true
			data, _, rerr := e.ws.ReadFile(path, reviewDiffLimit)
			if rerr == nil {
				newData = data
			} else if errors.Is(rerr, workspace.ErrTooLarge) {
				newTooLarge = true
			} else {
				return nil, rerr
			}
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return nil, lerr
	}
	res := &DiffResult{Path: path}
	if oldExists && !oldTooLarge {
		res.Old = service.Summary{Size: int64(len(oldData)), SHA256: shaHex(oldData)}
	}
	if newExists && !newTooLarge {
		res.New = service.Summary{Size: int64(len(newData)), SHA256: shaHex(newData)}
	}
	if gitEntry != nil {
		if res.Old.SHA256 == "" {
			res.Old = service.Summary{Size: gitEntry.Old.Size, SHA256: gitEntry.Old.SHA256}
		}
		if res.New.SHA256 == "" {
			res.New = service.Summary{Size: gitEntry.New.Size, SHA256: gitEntry.New.SHA256}
		}
		res.Status = gitEntry.Status
		res.Binary = gitEntry.Binary
	}
	if res.Status == "" {
		switch {
		case !oldExists && newExists:
			res.Status = "added"
		case oldExists && !newExists:
			res.Status = "deleted"
		case oldExists && newExists && (res.Old.SHA256 != res.New.SHA256 || res.Old.Size != res.New.Size):
			res.Status = "modified"
		default:
			res.Status = "unchanged"
		}
	}
	if dataBinary(oldData) || dataBinary(newData) {
		res.Binary = true
	}
	if kind == "symlink" {
		res.Note = "symlink: metadata only"
	} else if kind == "submodule" {
		res.Note = "submodule: metadata only"
	} else if oldTooLarge || newTooLarge {
		res.Note = "file too large for inline diff; metadata only"
	} else if res.Binary {
		res.Note = "binary file: metadata only"
	} else if oldExists || newExists {
		oldName, newName := "", ""
		if oldExists {
			oldName = oldPath
		}
		if newExists {
			newName = path
		}
		res.Diff = gitview.UnifiedDiff(oldName, newName, oldData, newData, 3)
		res.Diff = strings.ToValidUTF8(res.Diff, "\uFFFD")
	}
	res.FileID = workspace.FileIDForPath(path)
	return res, nil
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func dataBinary(b []byte) bool {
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

func (e *Engine) Checkpoints() ([]snapshots.Checkpoint, error) {
	return e.snap.ListCheckpoints("")
}

func (e *Engine) CreateCheckpoint(ctx context.Context) (*snapshots.Manifest, error) {
	st, fp, err := e.Status(ctx)
	if err != nil {
		return nil, err
	}
	m, err := e.snap.CreateSnapshot(ctx, snapshots.SnapshotMeta{Branch: st.Branch, Head: st.Head, IndexFingerprint: fp})
	if err != nil {
		return nil, err
	}
	if e.ev != nil && !e.evReadOnly {
		sid := m.SessionID
		if sid == "" {
			sid = "review"
		}
		_ = e.ev.RecordSnapshot(events.SnapshotRecord{
			ID: m.ID, SessionID: sid, WorkspaceID: e.ws.WorkspaceID(), ManifestHash: m.ManifestHash,
			Coverage: m.Coverage, CreatedAt: m.CreatedAt, EntryCount: len(m.Entries), UncoveredCount: len(m.Uncovered),
		})
	}
	return m, nil
}

type PreviewRequest struct {
	CheckpointID string
	FileIDs      []string
}

func (e *Engine) RestorePreview(ctx context.Context, req PreviewRequest) (*snapshots.Preview, error) {
	st, _, err := e.Status(ctx)
	if err != nil {
		return nil, err
	}
	if len(req.FileIDs) == 0 {
		return nil, fmt.Errorf("at least one --file-id is required")
	}
	targets := make([]snapshots.Target, 0, len(req.FileIDs))
	for _, id := range req.FileIDs {
		path, err := e.ResolveFileID(ctx, st, id)
		if err != nil {
			return nil, err
		}
		targets = append(targets, snapshots.Target{FileID: id, Path: path})
	}
	pc, err := e.PreviewContext(ctx)
	if err != nil {
		return nil, err
	}
	return e.snap.CreatePreview(req.CheckpointID, targets, pc)
}

// ExecuteRestore performs an explicitly approved local restore.
func (e *Engine) ExecuteRestore(ctx context.Context, previewID string) (*snapshots.RestoreResult, error) {
	p, err := e.snap.LoadPreview(previewID)
	if err != nil {
		return nil, err
	}
	res, err := e.snap.ExecutePreview(previewID, snapshots.ExecuteOptions{
		VerifyContext: func() (snapshots.PreviewContext, error) { return e.PreviewContext(ctx) },
	})
	status := "ok"
	code := ""
	if err != nil {
		status = "error"
		if ec, ok := errcode.As(err); ok {
			code = ec.Code
		}
	}
	if e.ev != nil && !e.evReadOnly && p.SessionID != "" {
		_, _ = e.ev.RecordEvent(p.SessionID, events.EventInput{Source: "restore", Tool: "restore_preview_execute", Bytes: 0, Status: status, ErrorCode: code})
	}
	return res, err
}

func (e *Engine) Journals() ([]snapshots.JournalReport, error) {
	return e.snap.InspectJournals()
}

type CleanupResult struct {
	Snapshots     snapshots.CleanupReport `json:"snapshots"`
	EventsBefore  int64                   `json:"events_before"`
	EventsDeleted int64                   `json:"events_deleted"`
	Applied       bool                    `json:"applied"`
}

func (e *Engine) Cleanup(now time.Time, snapshotGrace time.Duration, eventsRetention time.Duration, apply bool) (*CleanupResult, error) {
	protected := e.snap.ProtectedCheckpoints()
	rep, err := e.snap.CleanupSnapshots(now, snapshotGrace, protected, apply)
	if err != nil {
		return nil, err
	}
	out := &CleanupResult{Snapshots: rep, Applied: apply}
	if e.ev != nil && !e.evReadOnly {
		before := now.Add(-eventsRetention)
		n, cerr := e.ev.CountEventsBefore(before)
		if cerr != nil {
			out.Snapshots.Warnings = append(out.Snapshots.Warnings, "count events: "+cerr.Error())
		} else {
			out.EventsBefore = n
			if apply {
				deleted, derr := e.ev.CleanupEvents(before)
				if derr != nil {
					out.Snapshots.Warnings = append(out.Snapshots.Warnings, "cleanup events: "+derr.Error())
				} else {
					out.EventsDeleted = deleted
				}
			}
		}
	}
	return out, nil
}

func (e *Engine) MemoryAdd(text, head string) (*events.Decision, error) {
	if e.ev == nil {
		return nil, fmt.Errorf("state database not available")
	}
	if e.evReadOnly {
		return nil, fmt.Errorf("state database is read-only")
	}
	return e.ev.AddDecision(e.ws.WorkspaceID(), text, "user", head, "")
}

func (e *Engine) MemorySearch(query string, limit int) ([]events.MemoryHit, error) {
	if e.ev == nil {
		return []events.MemoryHit{}, nil
	}
	return e.ev.SearchDecisions(e.ws.WorkspaceID(), query, limit)
}

func (e *Engine) MemoryList(limit int) ([]events.Decision, error) {
	if e.ev == nil {
		return []events.Decision{}, nil
	}
	return e.ev.ListDecisions(e.ws.WorkspaceID(), limit)
}

func (e *Engine) Sessions() ([]events.Session, error) {
	if e.ev == nil {
		return []events.Session{}, nil
	}
	return e.ev.ListSessions(e.ws.WorkspaceID())
}

func (e *Engine) EventsFor(sessionID string, limit int) ([]events.Event, error) {
	if e.ev == nil {
		return []events.Event{}, nil
	}
	return e.ev.ListEvents(sessionID, limit)
}
