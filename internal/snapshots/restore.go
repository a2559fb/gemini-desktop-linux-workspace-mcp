package snapshots

import (
	"bufio"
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

const PreviewTTL = 10 * time.Minute

type PreviewContext struct {
	Head              string `json:"head"`
	IndexFingerprint  string `json:"index_fingerprint"`
	StatusFingerprint string `json:"status_fingerprint"`
}

// Target is a resolved (opaque file_id -> path) restore target. The store
// verifies the file_id matches the path so callers cannot smuggle paths.
type Target struct {
	FileID string
	Path   string
}

type PreviewItem struct {
	FileID             string `json:"file_id"`
	Path               string `json:"path"`
	Action             string `json:"action"` // restore, quarantine, noop
	CurrentExists      bool   `json:"current_exists"`
	ExpectedCurrentSHA string `json:"expected_current_sha,omitempty"`
	TargetSHA          string `json:"target_sha,omitempty"`
	TargetSize         int64  `json:"target_size,omitempty"`
	TargetMode         uint32 `json:"target_mode,omitempty"`
}

type PreviewConflict struct {
	FileID  string `json:"file_id"`
	Path    string `json:"path"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type Preview struct {
	Version           int               `json:"version"`
	ID                string            `json:"id"`
	WorkspaceID       string            `json:"workspace_id"`
	SessionID         string            `json:"session_id"`
	CheckpointID      string            `json:"checkpoint_id"`
	CreatedAt         time.Time         `json:"created_at"`
	ExpiresAt         time.Time         `json:"expires_at"`
	RootDev           uint64            `json:"root_dev"`
	RootIno           uint64            `json:"root_ino"`
	Head              string            `json:"head"`
	IndexFingerprint  string            `json:"index_fingerprint"`
	StatusFingerprint string            `json:"status_fingerprint"`
	Items             []PreviewItem     `json:"items"`
	Conflicts         []PreviewConflict `json:"conflicts"`
	Allowed           bool              `json:"allowed"`
	UsedAt            *time.Time        `json:"used_at,omitempty"`
}

func (s *Store) previewPath(id string) string {
	return filepath.Join(s.previewsDir, id+".json")
}

func (s *Store) savePreview(p *Preview) error {
	if !validPreviewID(p.ID) {
		return fmt.Errorf("invalid preview id")
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicWriteFile(s.previewPath(p.ID), b, 0o600)
}

func (s *Store) LoadPreview(id string) (*Preview, error) {
	if !validPreviewID(id) {
		return nil, errcode.E(errcode.OutOfScope, "invalid preview id")
	}
	b, err := os.ReadFile(s.previewPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errcode.E(errcode.StaleRevision, "restore preview not found")
		}
		return nil, errcode.E(errcode.Unavailable, "read restore preview: %v", err)
	}
	var p Preview
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, errcode.E(errcode.Unavailable, "invalid restore preview")
	}
	if p.Version != PreviewVersion || p.ID != id {
		return nil, errcode.E(errcode.Unavailable, "invalid restore preview")
	}
	if p.WorkspaceID != s.ws.WorkspaceID() {
		return nil, errcode.E(errcode.OutOfScope, "preview belongs to another workspace")
	}
	return &p, nil
}

// CreatePreview computes a restore plan without writing to the workspace.
func (s *Store) CreatePreview(checkpointID string, targets []Target, ctx PreviewContext) (*Preview, error) {
	if len(targets) == 0 {
		return nil, errcode.E(errcode.OutOfScope, "file_ids must not be empty")
	}
	if err := s.ws.VerifyRoot(); err != nil {
		return nil, err
	}
	m, err := s.LoadManifest(checkpointID)
	if err != nil {
		return nil, err
	}
	if m.Coverage != "complete" {
		up := m.Uncovered
		if len(up) > 20 {
			up = up[:20]
		}
		return nil, &errcode.Error{
			Code:    errcode.IncompleteSnapshot,
			Message: "snapshot coverage is incomplete; one-click restore is disabled",
			Details: map[string]any{"checkpoint_id": checkpointID, "uncovered_count": len(m.Uncovered), "uncovered": up},
		}
	}
	entryByPath := map[string]Entry{}
	for _, e := range m.Entries {
		entryByPath[e.Path] = e
	}
	seen := map[string]bool{}
	now := s.now()
	p := &Preview{
		Version:     PreviewVersion,
		ID:          "p_" + workspace.RandomID(12),
		WorkspaceID: s.ws.WorkspaceID(), SessionID: m.SessionID, CheckpointID: checkpointID,
		CreatedAt: now, ExpiresAt: now.Add(PreviewTTL),
		RootDev: s.ws.RootDev(), RootIno: s.ws.RootIno(),
		Head: ctx.Head, IndexFingerprint: ctx.IndexFingerprint, StatusFingerprint: ctx.StatusFingerprint,
		Items: []PreviewItem{}, Conflicts: []PreviewConflict{},
	}
	for _, t := range targets {
		if err := validateStorePath(t.Path); err != nil {
			p.Conflicts = append(p.Conflicts, PreviewConflict{FileID: t.FileID, Path: t.Path, Reason: "invalid_path", Message: "invalid target path"})
			continue
		}
		if t.FileID != workspace.FileIDForPath(t.Path) {
			p.Conflicts = append(p.Conflicts, PreviewConflict{FileID: t.FileID, Path: t.Path, Reason: "file_id_mismatch", Message: "file_id does not match target path"})
			continue
		}
		if seen[t.Path] {
			continue
		}
		seen[t.Path] = true
		item := PreviewItem{FileID: t.FileID, Path: t.Path}
		curExists, curHash, curKind, curErr := s.currentFile(t.Path)
		if curErr != nil {
			p.Conflicts = append(p.Conflicts, PreviewConflict{FileID: t.FileID, Path: t.Path, Reason: "target_unreadable", Message: curErr.Error()})
			continue
		}
		if curExists && curKind != "file" {
			p.Conflicts = append(p.Conflicts, PreviewConflict{FileID: t.FileID, Path: t.Path, Reason: "unsupported_target_type", Message: "target is not a regular file"})
			continue
		}
		entry, inSnapshot := entryByPath[t.Path]
		if !inSnapshot {
			if curExists {
				item.Action = "quarantine"
				item.CurrentExists = true
				item.ExpectedCurrentSHA = curHash
			} else {
				item.Action = "noop"
			}
			p.Items = append(p.Items, item)
			continue
		}
		if !entry.Stored {
			p.Conflicts = append(p.Conflicts, PreviewConflict{FileID: t.FileID, Path: t.Path, Reason: "snapshot_entry_not_stored", Message: "snapshot entry was not stored: " + entry.Reason})
			continue
		}
		if entry.Kind != "file" {
			p.Conflicts = append(p.Conflicts, PreviewConflict{FileID: t.FileID, Path: t.Path, Reason: "unsupported_snapshot_type", Message: "only regular files can be restored"})
			continue
		}
		if _, err := s.ReadBlob(entry.SHA256); err != nil {
			p.Conflicts = append(p.Conflicts, PreviewConflict{FileID: t.FileID, Path: t.Path, Reason: "missing_blob", Message: "snapshot content is missing or corrupt"})
			continue
		}
		item.Action = "restore"
		item.CurrentExists = curExists
		item.ExpectedCurrentSHA = curHash
		item.TargetSHA = entry.SHA256
		item.TargetSize = entry.Size
		item.TargetMode = entry.Mode
		p.Items = append(p.Items, item)
	}
	p.Allowed = len(p.Conflicts) == 0
	if err := s.savePreview(p); err != nil {
		return nil, errcode.E(errcode.Unavailable, "save preview: %v", err)
	}
	return p, nil
}

func validateStorePath(p string) error {
	if p == "" || strings.IndexByte(p, 0) >= 0 || strings.HasPrefix(p, "/") {
		return fmt.Errorf("invalid path")
	}
	clean := filepath.Clean(p)
	if clean != p || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("invalid path")
	}
	if p == ".git" || strings.HasPrefix(p, ".git/") || p == ".gemini-ws-tmp" {
		return fmt.Errorf("invalid path")
	}
	return nil
}

func (s *Store) currentFile(path string) (exists bool, hash string, kind string, err error) {
	meta, err := s.ws.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, "", "", nil
		}
		// Treat symlink/traversal rejection as a kind error, not I/O error.
		if errors.Is(err, workspace.ErrSymlink) || errors.Is(err, workspace.ErrUnsafePath) {
			return true, "", "unsupported", nil
		}
		return false, "", "", err
	}
	if meta.Kind != "file" {
		return true, "", meta.Kind, nil
	}
	data, _, err := s.ws.ReadFile(path, defaultMaxCurrentHash)
	if err != nil {
		if errors.Is(err, workspace.ErrTooLarge) {
			return true, "", "too_large", nil
		}
		return true, "", meta.Kind, err
	}
	return true, shaHex(data), "file", nil
}

type ExecuteOptions struct {
	VerifyContext func() (PreviewContext, error)
}

type RestoreItemResult struct {
	FileID string `json:"file_id"`
	Path   string `json:"path"`
	Action string `json:"action"`
	Status string `json:"status"` // restored, quarantined, skipped, failed
	Reason string `json:"reason,omitempty"`
}

type RestoreResult struct {
	RestoreID   string              `json:"restore_id"`
	PreviewID   string              `json:"preview_id"`
	JournalPath string              `json:"journal_path"`
	Status      string              `json:"status"` // complete or failed
	Items       []RestoreItemResult `json:"items"`
}

type JournalLine struct {
	Time               int64  `json:"t"`
	WorkspaceID        string `json:"workspace_id,omitempty"`
	PreviewID          string `json:"preview_id,omitempty"`
	RestoreID          string `json:"restore_id,omitempty"`
	Op                 string `json:"op"`    // operation or item
	State              string `json:"state"` // begin, done, failed, complete
	Path               string `json:"path,omitempty"`
	Action             string `json:"action,omitempty"`
	ExpectedCurrentSHA string `json:"expected_current_sha,omitempty"`
	CurrentSHA         string `json:"current_sha,omitempty"`
	TargetSHA          string `json:"target_sha,omitempty"`
	Bytes              int    `json:"bytes,omitempty"`
	QuarantinePath     string `json:"quarantine_path,omitempty"`
	ErrorCode          string `json:"error_code,omitempty"`
	ErrorMessage       string `json:"error_message,omitempty"`
}

type journalWriter struct {
	f *os.File
}

func (j *journalWriter) write(line JournalLine) error {
	b, err := json.Marshal(line)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err := j.f.Write(b); err != nil {
		return err
	}
	return j.f.Sync()
}

// ExecutePreview performs a local restore. It acquires the workspace write
// lock, re-verifies the preview and every target hash, journals each file
// operation, and leaves failed/partial operations inspectable.
func (s *Store) ExecutePreview(previewID string, opts ExecuteOptions) (*RestoreResult, error) {
	p, err := s.LoadPreview(previewID)
	if err != nil {
		return nil, err
	}
	if err := s.ws.VerifyRoot(); err != nil {
		return nil, err
	}
	if p.RootDev != s.ws.RootDev() || p.RootIno != s.ws.RootIno() {
		return nil, errcode.E(errcode.OutOfScope, "workspace root identity changed since preview")
	}
	now := s.now()
	if p.UsedAt != nil {
		return nil, errcode.E(errcode.Conflict, "preview was already executed")
	}
	if !now.Before(p.ExpiresAt) {
		return nil, errcode.E(errcode.Conflict, "preview expired; create a new preview")
	}
	if !p.Allowed || len(p.Conflicts) > 0 {
		return nil, &errcode.Error{Code: errcode.Conflict, Message: "preview has unresolved conflicts", Details: p.Conflicts}
	}
	if opts.VerifyContext != nil {
		cur, err := opts.VerifyContext()
		if err != nil {
			return nil, err
		}
		if cur.Head != p.Head || cur.IndexFingerprint != p.IndexFingerprint || cur.StatusFingerprint != p.StatusFingerprint {
			return nil, errcode.E(errcode.Conflict, "workspace state changed since preview; create a new preview")
		}
	}
	// Acquire exclusive write lock. If another live process (for example the
	// MCP server) holds it, refuse rather than racing.
	sess, err := s.ws.StartSession(workspace.SessionOptions{
		ID: "restore_" + workspace.RandomID(8), StateDir: s.stateDir, Now: s.now,
	})
	if err != nil {
		return nil, err
	}
	defer sess.Close()
	if err := sess.Check(); err != nil {
		return nil, err
	}

	restoreID := "r_" + workspace.RandomID(12)
	journalPath := filepath.Join(s.journalsDir, restoreID+".jsonl")
	jf, err := os.OpenFile(journalPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, errcode.E(errcode.Unavailable, "create restore journal: %v", err)
	}
	jw := &journalWriter{f: jf}
	defer jf.Close()
	res := &RestoreResult{RestoreID: restoreID, PreviewID: previewID, JournalPath: journalPath, Status: "failed", Items: []RestoreItemResult{}}
	_ = jw.write(JournalLine{
		Time: now.Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
		Op: "operation", State: "begin",
	})
	failOp := func(err error) (*RestoreResult, error) {
		code, msg := errcode.Unavailable, err.Error()
		if e, ok := errcode.As(err); ok {
			code, msg = e.Code, e.Message
		}
		_ = jw.write(JournalLine{
			Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
			Op: "operation", State: "failed", ErrorCode: code, ErrorMessage: msg,
		})
		res.Status = "failed"
		return res, err
	}

	for _, item := range p.Items {
		r := RestoreItemResult{FileID: item.FileID, Path: item.Path, Action: item.Action}
		_ = jw.write(JournalLine{
			Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
			Op: "item", State: "begin", Path: item.Path, Action: item.Action,
			ExpectedCurrentSHA: item.ExpectedCurrentSHA, TargetSHA: item.TargetSHA,
		})
		switch item.Action {
		case "noop":
			r.Status = "skipped"
			r.Reason = "nothing to restore or quarantine"
			_ = jw.write(JournalLine{
				Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
				Op: "item", State: "done", Path: item.Path, Action: item.Action,
			})
		case "restore":
			blob, berr := s.ReadBlob(item.TargetSHA)
			if berr != nil {
				r.Status = "failed"
				r.Reason = "snapshot blob missing or corrupt"
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Conflict, "restore %s: %s", item.Path, r.Reason))
			}
			exists, curHash, kind, cerr := s.currentFile(item.Path)
			if cerr != nil {
				r.Status = "failed"
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Unavailable, "inspect %s: %v", item.Path, cerr))
			}
			if exists && kind != "file" {
				r.Status = "failed"
				r.Reason = "target is not a regular file"
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Conflict, "restore %s: target is not a regular file", item.Path))
			}
			if exists && curHash == item.TargetSHA {
				r.Status = "skipped"
				r.Reason = "already at target content"
				res.Items = append(res.Items, r)
				_ = jw.write(JournalLine{
					Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
					Op: "item", State: "done", Path: item.Path, Action: item.Action,
					CurrentSHA: curHash, TargetSHA: item.TargetSHA, Bytes: len(blob),
				})
				continue
			}
			if exists && curHash != item.ExpectedCurrentSHA {
				r.Status = "failed"
				r.Reason = "current content changed since preview"
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Conflict, "restore %s: current content changed since preview", item.Path))
			}
			if !exists && item.ExpectedCurrentSHA != "" {
				r.Status = "failed"
				r.Reason = "target missing since preview"
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Conflict, "restore %s: target missing since preview", item.Path))
			}
			mode := item.TargetMode & 0o777
			if mode == 0 {
				mode = 0o644
			}
			_, werr := s.ws.WriteAtomic(item.Path, blob, mode, func(existing []byte, ex bool) error {
				if !ex {
					if item.ExpectedCurrentSHA != "" {
						return errcode.E(errcode.Conflict, "target state changed")
					}
					return nil
				}
				h := shaHex(existing)
				if h == item.TargetSHA {
					return nil
				}
				if h != item.ExpectedCurrentSHA {
					return errcode.E(errcode.Conflict, "target content changed")
				}
				return nil
			})
			if werr != nil {
				r.Status = "failed"
				r.Reason = werr.Error()
				res.Items = append(res.Items, r)
				if e, ok := errcode.As(werr); ok {
					return failOp(e)
				}
				return failOp(errcode.E(errcode.Unavailable, "restore %s failed", item.Path))
			}
			r.Status = "restored"
			res.Items = append(res.Items, r)
			_ = jw.write(JournalLine{
				Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
				Op: "item", State: "done", Path: item.Path, Action: item.Action,
				CurrentSHA: item.ExpectedCurrentSHA, TargetSHA: item.TargetSHA, Bytes: len(blob),
			})
		case "quarantine":
			data, meta, rerr := s.ws.ReadFile(item.Path, defaultMaxCurrentHash)
			if rerr != nil {
				if errors.Is(rerr, os.ErrNotExist) {
					r.Status = "skipped"
					r.Reason = "target already absent"
					res.Items = append(res.Items, r)
					_ = jw.write(JournalLine{
						Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
						Op: "item", State: "done", Path: item.Path, Action: item.Action,
					})
					continue
				}
				r.Status = "failed"
				r.Reason = rerr.Error()
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Unavailable, "quarantine %s: cannot read target", item.Path))
			}
			if meta.Kind != "file" {
				r.Status = "failed"
				r.Reason = "target is not a regular file"
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Conflict, "quarantine %s: target is not a regular file", item.Path))
			}
			h := shaHex(data)
			if h != item.ExpectedCurrentSHA {
				r.Status = "failed"
				r.Reason = "current content changed since preview"
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Conflict, "quarantine %s: current content changed since preview", item.Path))
			}
			qpath := filepath.Join(s.quarantineDir, restoreID, filepath.FromSlash(item.Path))
			if !within(qpath, s.quarantineDir) {
				r.Status = "failed"
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.OutOfScope, "invalid quarantine path"))
			}
			if qerr := atomicWriteFile(qpath, data, 0o600); qerr != nil {
				r.Status = "failed"
				r.Reason = qerr.Error()
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Unavailable, "quarantine %s: cannot save copy", item.Path))
			}
			_ = jw.write(JournalLine{
				Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
				Op: "item", State: "quarantined", Path: item.Path, Action: item.Action,
				CurrentSHA: h, QuarantinePath: qpath, Bytes: len(data),
			})
			if uerr := s.ws.RemoveVerified(item.Path, func(cur []byte, _ workspace.FileMeta) error {
				if shaHex(cur) != h {
					return errcode.E(errcode.Conflict, "target content changed")
				}
				return nil
			}); uerr != nil {
				r.Status = "failed"
				r.Reason = "quarantined copy saved but original could not be removed"
				res.Items = append(res.Items, r)
				return failOp(errcode.E(errcode.Conflict, "quarantine %s: original not removed; copy preserved", item.Path))
			}
			r.Status = "quarantined"
			res.Items = append(res.Items, r)
			_ = jw.write(JournalLine{
				Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
				Op: "item", State: "done", Path: item.Path, Action: item.Action,
				CurrentSHA: h, QuarantinePath: qpath, Bytes: len(data),
			})
		default:
			r.Status = "failed"
			r.Reason = "unknown action"
			res.Items = append(res.Items, r)
			return failOp(errcode.E(errcode.Conflict, "unknown preview action"))
		}
	}
	// Only mark the preview used after all items succeeded.
	doneAt := s.now()
	p.UsedAt = &doneAt
	if err := s.savePreview(p); err != nil {
		_ = jw.write(JournalLine{
			Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
			Op: "operation", State: "failed", ErrorCode: errcode.Unavailable, ErrorMessage: "files restored but preview status not persisted",
		})
		return res, errcode.E(errcode.Unavailable, "files restored but preview status could not be saved; inspect journal")
	}
	_ = jw.write(JournalLine{
		Time: s.now().Unix(), WorkspaceID: s.ws.WorkspaceID(), PreviewID: previewID, RestoreID: restoreID,
		Op: "operation", State: "complete",
	})
	res.Status = "complete"
	return res, nil
}

type JournalItemState struct {
	Path   string `json:"path"`
	Action string `json:"action"`
	State  string `json:"state"` // target, original, absent, changed, missing, unreadable, noop
}

type JournalReport struct {
	RestoreID string             `json:"restore_id"`
	PreviewID string             `json:"preview_id"`
	Complete  bool               `json:"complete"`
	Failed    bool               `json:"failed"`
	LastState string             `json:"last_state"`
	Journal   string             `json:"journal"`
	Items     []JournalItemState `json:"items"`
}

// InspectJournals summarizes every restore journal for this workspace and
// checks each touched path against the recorded hashes. It never mutates the
// workspace.
func (s *Store) InspectJournals() ([]JournalReport, error) {
	entries, err := os.ReadDir(s.journalsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []JournalReport{}, nil
		}
		return nil, err
	}
	var reports []JournalReport
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(s.journalsDir, ent.Name())
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		rep := JournalReport{RestoreID: strings.TrimSuffix(ent.Name(), ".jsonl"), Journal: path, Items: []JournalItemState{}}
		type latest struct {
			action, expected, target string
		}
		items := map[string]latest{}
		order := []string{}
		workspaceMatch := true
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			var line JournalLine
			if json.Unmarshal(sc.Bytes(), &line) != nil {
				continue
			}
			if line.WorkspaceID != "" && line.WorkspaceID != s.ws.WorkspaceID() {
				workspaceMatch = false
				break
			}
			if line.PreviewID != "" {
				rep.PreviewID = line.PreviewID
			}
			if line.Op == "operation" {
				rep.LastState = line.State
				if line.State == "complete" {
					rep.Complete = true
				}
				if line.State == "failed" {
					rep.Failed = true
				}
			}
			if line.Op == "item" && line.State == "begin" && line.Path != "" {
				if _, ok := items[line.Path]; !ok {
					order = append(order, line.Path)
				}
				items[line.Path] = latest{action: line.Action, expected: line.ExpectedCurrentSHA, target: line.TargetSHA}
			}
		}
		f.Close()
		if !workspaceMatch {
			continue
		}
		for _, p := range order {
			it := items[p]
			st := JournalItemState{Path: p, Action: it.action}
			exists, hash, kind, err := s.currentFile(p)
			switch {
			case err != nil:
				st.State = "unreadable"
			case it.action == "noop":
				st.State = "noop"
			case !exists:
				if it.action == "quarantine" {
					st.State = "absent"
				} else if it.target == "" && it.expected == "" {
					st.State = "absent"
				} else {
					st.State = "missing"
				}
			case kind != "file":
				st.State = "unreadable"
			case it.target != "" && hash == it.target:
				st.State = "target"
			case it.expected != "" && hash == it.expected:
				st.State = "original"
			default:
				st.State = "changed"
			}
			rep.Items = append(rep.Items, st)
		}
		reports = append(reports, rep)
	}
	sort.Slice(reports, func(i, j int) bool { return reports[i].RestoreID < reports[j].RestoreID })
	return reports, nil
}

// ProtectedCheckpoints returns checkpoint IDs referenced by an unexecuted
// preview or an incomplete/failed restore journal.
func (s *Store) ProtectedCheckpoints() map[string]bool {
	out := map[string]bool{}
	entries, _ := os.ReadDir(s.previewsDir)
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(ent.Name(), ".json")
		p, err := s.LoadPreview(id)
		if err != nil {
			continue
		}
		if p.UsedAt == nil && s.now().Before(p.ExpiresAt) {
			out[p.CheckpointID] = true
		}
	}
	reports, _ := s.InspectJournals()
	for _, r := range reports {
		if r.Complete {
			continue
		}
		if r.PreviewID == "" {
			continue
		}
		if p, err := s.LoadPreview(r.PreviewID); err == nil {
			out[p.CheckpointID] = true
		}
	}
	return out
}
