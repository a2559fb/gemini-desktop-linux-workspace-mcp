package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/gitview"
	"github.com/example/gemini-workspace/internal/snapshots"
	"github.com/example/gemini-workspace/internal/workspace"
)

type Summary struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type ChangeItem struct {
	FileID         string  `json:"file_id"`
	Path           string  `json:"path"`
	OldPath        string  `json:"old_path,omitempty"`
	Status         string  `json:"status"`
	IndexStatus    string  `json:"index_status,omitempty"`
	WorktreeStatus string  `json:"worktree_status,omitempty"`
	Staged         bool    `json:"staged"`
	Unstaged       bool    `json:"unstaged"`
	Kind           string  `json:"kind"`
	Binary         bool    `json:"binary"`
	Old            Summary `json:"old"`
	New            Summary `json:"new"`
	Note           string  `json:"note,omitempty"`
}

type baselineData struct {
	key      string
	mode     string // head or snapshot
	coverage string
	entries  []snapshots.Entry
	limits   snapshots.Limits
}

func (s *Service) rulePathsLocked() []string {
	candidates := []string{"AGENTS.md", "GEMINI.md", ".gemini/AGENTS.md", ".agents/AGENTS.md"}
	out := []string{}
	for _, c := range candidates {
		meta, err := s.ws.Lstat(c)
		if err == nil && meta.Kind == "file" {
			out = append(out, c)
		}
	}
	return out
}

// Overview implements workspace_overview.
func (s *Service) Overview(ctx context.Context) Envelope {
	return s.runTool(ctx, "workspace_overview", func() (Envelope, error) {
		status, err := s.refresh(ctx)
		if err != nil {
			return Envelope{}, err
		}
		tracked, staged, unstaged, untracked, conflicted := 0, 0, 0, 0, 0
		for _, e := range status.Entries {
			if e.Status != "untracked" {
				tracked++
			}
			if e.Staged {
				staged++
			}
			if e.Unstaged {
				unstaged++
			}
			if e.Status == "untracked" {
				untracked++
			}
			if e.Status == "conflicted" {
				conflicted++
			}
		}
		lspState := "unavailable"
		lspReason := ""
		if s.lsp.Available() {
			lspState = "available"
		} else {
			lspReason = s.lsp.Reason()
		}
		caps := map[string]any{
			"git":                  true,
			"snapshots":            true,
			"memory_search":        true,
			"code_symbol":          true,
			"code_symbol_fallback": "builtin",
			"lsp":                  lspState,
			"restore_execution":    "local_review_cli_only",
		}
		if lspReason != "" {
			caps["lsp_reason"] = lspReason
		}
		rules := s.rulePathsLocked()
		data := map[string]any{
			"branch":             status.Branch,
			"head":               status.Head,
			"empty_repo":         status.Empty,
			"tracked_changes":    tracked,
			"total_changes":      len(status.Entries),
			"staged_changes":     staged,
			"unstaged_changes":   unstaged,
			"untracked_changes":  untracked,
			"conflicted_changes": conflicted,
			"baseline_id":        s.baselineID,
			"baseline_coverage":  s.baselineCoverage,
			"session_id":         s.sessionID,
			"rules":              rules,
			"capabilities":       caps,
		}
		env := Envelope{OK: true, Revision: s.rev, Data: data, Truncated: false, NextCursor: nil}
		if envelopeBytes(env) > s.opts.OverviewBudget {
			env.Truncated = true
			data["rules"] = []string{}
			data["capabilities"] = map[string]any{"git": true, "snapshots": true, "lsp": lspState}
			if envelopeBytes(env) > s.opts.OverviewBudget {
				data["capabilities"] = map[string]any{}
			}
		}
		return env, nil
	})
}

type changesCursor struct {
	V        int    `json:"v"`
	Rev      string `json:"rev"`
	Baseline string `json:"b"`
	Offset   int    `json:"o"`
}

func encodeCursor(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string, out any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func (s *Service) resolveBaselineLocked(param string) (*baselineData, error) {
	if param == "" || param == "HEAD" {
		return &baselineData{key: "HEAD", mode: "head"}, nil
	}
	if param == "session" || param == s.baselineID {
		return &baselineData{
			key: s.baselineID, mode: "snapshot", coverage: s.baselineCoverage,
			entries: s.baselineEntries, limits: snapshots.Limits{MaxFileBytes: s.opts.MaxFileBytes, MaxEntries: s.opts.MaxEntries, MaxTotalBytes: s.opts.MaxTotalBytes},
		}, nil
	}
	m, err := s.snap.LoadManifest(param)
	if err != nil {
		if e, ok := errcode.As(err); ok && e.Code == errcode.OutOfScope {
			return nil, err
		}
		return nil, errcode.E(errcode.StaleRevision, "unknown baseline; call workspace_overview again")
	}
	return &baselineData{key: m.ID, mode: "snapshot", coverage: m.Coverage, entries: m.Entries, limits: m.Limits}, nil
}

func (s *Service) collectChangesLocked(ctx context.Context, bm *baselineData, status *gitview.Status) ([]ChangeItem, error) {
	var items []ChangeItem
	if bm.mode == "head" {
		items = make([]ChangeItem, 0, len(status.Entries))
		for _, e := range status.Entries {
			items = append(items, changeFromGit(e))
		}
		return items, nil
	}
	items, err := s.collectSnapshotChanges(ctx, bm, status)
	if err != nil {
		return nil, err
	}
	return items, nil
}

func changeFromGit(e gitview.Entry) ChangeItem {
	return ChangeItem{
		FileID: workspace.FileIDForPath(e.Path), Path: e.Path, OldPath: e.OldPath,
		Status: e.Status, IndexStatus: e.IndexStatus, WorktreeStatus: e.WorktreeStatus,
		Staged: e.Staged, Unstaged: e.Unstaged, Kind: e.Kind, Binary: e.Binary,
		Old: Summary{Size: e.Old.Size, SHA256: e.Old.SHA256},
		New: Summary{Size: e.New.Size, SHA256: e.New.SHA256},
	}
}

func sensitivePath(path string) bool {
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

func (s *Service) currentSnapshotEntries(ctx context.Context, limits snapshots.Limits) (map[string]snapshots.Entry, error) {
	if limits.MaxFileBytes <= 0 {
		limits.MaxFileBytes = 8 << 20
	}
	if limits.MaxEntries <= 0 {
		limits.MaxEntries = 20000
	}
	if limits.MaxTotalBytes <= 0 {
		limits.MaxTotalBytes = 512 << 20
	}
	out := map[string]snapshots.Entry{}
	var total int64
	count := 0
	err := s.ws.Walk(func(fm workspace.FileMeta) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if count >= limits.MaxEntries {
			return nil
		}
		count++
		e := snapshots.Entry{Path: fm.Path, Kind: fm.Kind, Mode: fm.Mode, Size: fm.Size, LinkTarget: fm.LinkTarget}
		switch fm.Kind {
		case "file":
			if sensitivePath(fm.Path) {
				e.Reason = "sensitive"
			} else if fm.Size > limits.MaxFileBytes {
				e.Reason = "too_large"
			} else if total+fm.Size > limits.MaxTotalBytes {
				e.Reason = "total_limit"
			} else {
				data, actual, err := s.ws.ReadFile(fm.Path, limits.MaxFileBytes)
				if err != nil {
					e.Reason = "unreadable"
				} else {
					e.SHA256 = shaBytes(data)
					e.Size = int64(len(data))
					e.Mode = actual.Mode
					e.Binary = dataBinary(data)
					e.Stored = true
					total += int64(len(data))
				}
			}
		case "symlink":
			e.Reason = "symlink"
		case "submodule":
			e.Reason = "submodule"
		default:
			e.Reason = "special"
		}
		out[fm.Path] = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func shaBytes(b []byte) string {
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

func entriesEqual(a, b snapshots.Entry) bool {
	if a.Kind != b.Kind || a.Mode&0o111 != b.Mode&0o111 || a.Size != b.Size {
		return false
	}
	if a.Stored && b.Stored {
		return a.SHA256 == b.SHA256
	}
	if !a.Stored && !b.Stored {
		return a.Reason == b.Reason
	}
	return false
}

func (s *Service) collectSnapshotChanges(ctx context.Context, bm *baselineData, status *gitview.Status) ([]ChangeItem, error) {
	current, err := s.currentSnapshotEntries(ctx, bm.limits)
	if err != nil {
		return nil, err
	}
	oldMap := map[string]snapshots.Entry{}
	for _, e := range bm.entries {
		oldMap[e.Path] = e
	}
	statusByPath := map[string]gitview.Entry{}
	for _, e := range status.Entries {
		statusByPath[e.Path] = e
	}
	type candidate struct {
		path string
		old  snapshots.Entry
		new  snapshots.Entry
	}
	var deleted, added []candidate
	items := []ChangeItem{}
	paths := make([]string, 0, len(oldMap)+len(current))
	seen := map[string]bool{}
	for p := range oldMap {
		paths = append(paths, p)
		seen[p] = true
	}
	for p := range current {
		if !seen[p] {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		o, inOld := oldMap[p]
		c, inCur := current[p]
		switch {
		case inOld && inCur:
			if entriesEqual(o, c) {
				continue
			}
			it := ChangeItem{
				FileID: workspace.FileIDForPath(p), Path: p, Status: "modified", Kind: c.Kind,
				Binary: o.Binary || c.Binary,
				Old:    Summary{Size: o.Size, SHA256: o.SHA256}, New: Summary{Size: c.Size, SHA256: c.SHA256},
			}
			applyGitStatus(&it, statusByPath[p])
			items = append(items, it)
		case inOld && !inCur:
			deleted = append(deleted, candidate{path: p, old: o})
		case !inOld && inCur:
			added = append(added, candidate{path: p, new: c})
		}
	}
	// Pair same-content deletes/adds as renames.
	oldByContent := map[string][]candidate{}
	for _, d := range deleted {
		if d.old.SHA256 != "" {
			key := d.old.SHA256 + ":" + itoa(d.old.Size) + ":" + d.old.Kind
			oldByContent[key] = append(oldByContent[key], d)
		}
	}
	usedNew := map[int]bool{}
	usedOld := map[string]bool{}
	for i, a := range added {
		if a.new.SHA256 == "" {
			continue
		}
		key := a.new.SHA256 + ":" + itoa(a.new.Size) + ":" + a.new.Kind
		if olds := oldByContent[key]; len(olds) > 0 {
			o := olds[0]
			oldByContent[key] = olds[1:]
			usedNew[i] = true
			usedOld[o.path] = true
			it := ChangeItem{
				FileID: workspace.FileIDForPath(a.path), Path: a.path, OldPath: o.path, Status: "renamed", Kind: a.new.Kind,
				Binary: o.old.Binary || a.new.Binary,
				Old:    Summary{Size: o.old.Size, SHA256: o.old.SHA256}, New: Summary{Size: a.new.Size, SHA256: a.new.SHA256},
			}
			applyGitStatus(&it, statusByPath[a.path])
			it.Status = "renamed"
			it.OldPath = o.path
			items = append(items, it)
		}
	}
	for _, d := range deleted {
		if usedOld[d.path] {
			continue
		}
		it := ChangeItem{
			FileID: workspace.FileIDForPath(d.path), Path: d.path, Status: "deleted", Kind: d.old.Kind,
			Binary: d.old.Binary, Old: Summary{Size: d.old.Size, SHA256: d.old.SHA256},
		}
		applyGitStatus(&it, statusByPath[d.path])
		it.Status = "deleted"
		items = append(items, it)
	}
	for i, a := range added {
		if usedNew[i] {
			continue
		}
		it := ChangeItem{
			FileID: workspace.FileIDForPath(a.path), Path: a.path, Status: "added", Kind: a.new.Kind,
			Binary: a.new.Binary, New: Summary{Size: a.new.Size, SHA256: a.new.SHA256},
		}
		applyGitStatus(&it, statusByPath[a.path])
		if it.Status == "" || it.Status == "modified" || it.Status == "added" {
			if st, ok := statusByPath[a.path]; ok && st.Status == "untracked" {
				it.Status = "untracked"
			} else {
				it.Status = "added"
			}
		}
		items = append(items, it)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Path != items[j].Path {
			return items[i].Path < items[j].Path
		}
		return items[i].OldPath < items[j].OldPath
	})
	return items, nil
}

func itoa(n int64) string {
	return strconv.FormatInt(n, 10)
}

func applyGitStatus(it *ChangeItem, e gitview.Entry) {
	if e.Path == "" {
		return
	}
	it.IndexStatus = e.IndexStatus
	it.WorktreeStatus = e.WorktreeStatus
	it.Staged = e.Staged
	it.Unstaged = e.Unstaged
	if e.Status == "conflicted" {
		it.Status = "conflicted"
	}
	if e.Status == "untracked" && it.Status == "added" {
		it.Status = "untracked"
	}
}

// Changes implements workspace_changes with cursor pagination (max 50 items).
func (s *Service) Changes(ctx context.Context, baseline, cursor string) Envelope {
	return s.runTool(ctx, "workspace_changes", func() (Envelope, error) {
		status, err := s.refresh(ctx)
		if err != nil {
			return Envelope{}, err
		}
		bm, err := s.resolveBaselineLocked(baseline)
		if err != nil {
			return Envelope{}, err
		}
		items, err := s.collectChangesLocked(ctx, bm, status)
		if err != nil {
			return Envelope{}, err
		}
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].Path != items[j].Path {
				return items[i].Path < items[j].Path
			}
			return items[i].OldPath < items[j].OldPath
		})
		offset := 0
		if cursor != "" {
			var c changesCursor
			if err := decodeCursor(cursor, &c); err != nil || c.V != 1 {
				return Envelope{}, errcode.E(errcode.StaleRevision, "invalid cursor; re-list changes")
			}
			if c.Rev != s.rev || c.Baseline != bm.key {
				return Envelope{}, errcode.E(errcode.StaleRevision, "cursor is stale; re-list changes")
			}
			if c.Offset < 0 || c.Offset > len(items) {
				return Envelope{}, errcode.E(errcode.StaleRevision, "cursor offset is stale; re-list changes")
			}
			offset = c.Offset
		}
		page := items[offset:]
		count := len(page)
		if count > DefaultPageSize {
			count = DefaultPageSize
		}
		dataFor := func(n int) map[string]any {
			return map[string]any{
				"baseline": bm.key, "baseline_mode": bm.mode, "baseline_coverage": bm.coverage,
				"total": len(items), "offset": offset, "count": n, "items": page[:n],
			}
		}
		for count > 1 {
			b, _ := json.Marshal(dataFor(count))
			if len(b) <= s.opts.ChangesByteBudget {
				break
			}
			count--
		}
		nextOffset := offset + count
		var next *string
		truncated := false
		if nextOffset < len(items) {
			c := changesCursor{V: 1, Rev: s.rev, Baseline: bm.key, Offset: nextOffset}
			cs := encodeCursor(c)
			next = &cs
			truncated = true
		}
		return Envelope{OK: true, Revision: s.rev, Data: dataFor(count), Truncated: truncated, NextCursor: next}, nil
	})
}

type diffCursor struct {
	V      int    `json:"v"`
	Rev    string `json:"rev"`
	File   string `json:"f"`
	Offset int    `json:"o"`
}

const diffInputLimit = 2 << 20

// Diff implements workspace_diff for one file_id at the current revision.
func (s *Service) Diff(ctx context.Context, fileID, revision, cursor string) Envelope {
	return s.runTool(ctx, "workspace_diff", func() (Envelope, error) {
		status, err := s.refresh(ctx)
		if err != nil {
			return Envelope{}, err
		}
		if revision == "" {
			return Envelope{}, errcode.E(errcode.OutOfScope, "revision is required")
		}
		if revision != s.rev {
			return Envelope{}, errcode.E(errcode.StaleRevision, "revision %s is stale; current revision is %s", revision, s.rev)
		}
		path, err := s.resolveFileIDLocked(fileID)
		if err != nil {
			return Envelope{}, err
		}
		var gitEntry *gitview.Entry
		for i := range status.Entries {
			if status.Entries[i].Path == path {
				gitEntry = &status.Entries[i]
				break
			}
		}
		oldPath := path
		if gitEntry != nil && gitEntry.OldPath != "" {
			oldPath = gitEntry.OldPath
		}
		if path == ".git" || strings.HasPrefix(path, ".git/") {
			return Envelope{}, errcode.E(errcode.OutOfScope, "cannot diff .git metadata")
		}
		// Cursor validation happens after diff is known, but stale revision/file
		// is rejected before any file access.
		var dc diffCursor
		if cursor != "" {
			if err := decodeCursor(cursor, &dc); err != nil || dc.V != 1 {
				return Envelope{}, errcode.E(errcode.StaleRevision, "invalid diff cursor; re-request diff")
			}
			if dc.Rev != s.rev || dc.File != fileID || dc.Offset < 0 {
				return Envelope{}, errcode.E(errcode.StaleRevision, "diff cursor is stale; re-request diff")
			}
		}
		var oldData []byte
		oldExists := false
		var oldErr error
		if !status.Empty {
			oldData, oldExists, oldErr = s.git.HeadFile(ctx, oldPath, diffInputLimit)
		}
		oldTooLarge := false
		if oldErr != nil {
			if errors.Is(oldErr, workspace.ErrTooLarge) {
				oldTooLarge = true
				oldData = nil
			} else if e, ok := errcode.As(oldErr); ok && e.Code == errcode.OutOfScope {
				oldExists = false
				oldErr = nil
			} else {
				return Envelope{}, oldErr
			}
		}
		var newData []byte
		newExists := false
		newTooLarge := false
		kind := "file"
		if gitEntry != nil && gitEntry.Kind != "" {
			kind = gitEntry.Kind
		}
		meta, lerr := s.ws.Lstat(path)
		if lerr == nil {
			kind = meta.Kind
			if meta.Kind == "file" {
				newExists = true
				data, _, rerr := s.ws.ReadFile(path, diffInputLimit)
				if rerr == nil {
					newData = data
				} else if errors.Is(rerr, workspace.ErrTooLarge) {
					newTooLarge = true
				} else if errors.Is(rerr, workspace.ErrNotRegular) || errors.Is(rerr, workspace.ErrSymlink) {
					kind = meta.Kind
				} else if errors.Is(rerr, workspace.ErrUnsafePath) || errors.Is(rerr, workspace.ErrSymlink) {
					return Envelope{}, errcode.E(errcode.OutOfScope, "target path is unsafe")
				} else {
					return Envelope{}, errcode.E(errcode.Unavailable, "cannot read target file")
				}
			}
		} else if !errors.Is(lerr, os.ErrNotExist) {
			if errors.Is(lerr, workspace.ErrSymlink) || errors.Is(lerr, workspace.ErrUnsafePath) {
				return Envelope{}, errcode.E(errcode.OutOfScope, "target path is unsafe")
			}
			return Envelope{}, errcode.E(errcode.Unavailable, "cannot stat target file")
		}
		// Summaries from content when available; otherwise fall back to git
		// metadata (never read omitted content into the diff).
		oldSum, newSum := Summary{}, Summary{}
		binary := false
		if oldExists && !oldTooLarge {
			oldSum = Summary{Size: int64(len(oldData)), SHA256: shaBytes(oldData)}
			binary = binary || dataBinary(oldData)
		} else if gitEntry != nil {
			oldSum = Summary{Size: gitEntry.Old.Size, SHA256: gitEntry.Old.SHA256}
			binary = binary || gitEntry.Binary
		}
		if newExists && !newTooLarge {
			newSum = Summary{Size: int64(len(newData)), SHA256: shaBytes(newData)}
			binary = binary || dataBinary(newData)
		} else if gitEntry != nil {
			newSum = Summary{Size: gitEntry.New.Size, SHA256: gitEntry.New.SHA256}
			binary = binary || gitEntry.Binary
		}
		statusName := "unchanged"
		switch {
		case !oldExists && newExists:
			statusName = "added"
		case oldExists && !newExists:
			statusName = "deleted"
		case oldExists && newExists:
			if oldSum.SHA256 != newSum.SHA256 || oldSum.Size != newSum.Size {
				statusName = "modified"
			}
		}
		if gitEntry != nil && gitEntry.Status != "" {
			statusName = gitEntry.Status
		}
		diffText := ""
		note := ""
		if kind == "symlink" {
			note = "symlink: metadata only"
		} else if kind == "submodule" {
			note = "submodule: metadata only"
		} else if kind == "special" || kind == "other" {
			note = kind + ": metadata only"
		} else if oldTooLarge || newTooLarge {
			note = "file too large for inline diff; metadata only"
		} else if binary {
			note = "binary file: metadata only"
		} else if oldExists || newExists {
			oldName, newName := "", ""
			if oldExists {
				oldName = oldPath
			}
			if newExists {
				newName = path
			}
			diffText = gitview.UnifiedDiff(oldName, newName, oldData, newData, 3)
			diffText = strings.ToValidUTF8(diffText, "\uFFFD")
		}
		offset := 0
		if cursor != "" {
			if dc.Offset > len(diffText) || (dc.Offset == len(diffText) && len(diffText) > 0) {
				return Envelope{}, errcode.E(errcode.StaleRevision, "diff cursor is stale; re-request diff")
			}
			offset = dc.Offset
		}
		if offset == len(diffText) && offset > 0 {
			return Envelope{}, errcode.E(errcode.StaleRevision, "diff cursor is exhausted")
		}
		remaining := diffText[offset:]
		data := map[string]any{
			"file_id": fileID, "path": path, "status": statusName, "kind": kind, "binary": binary,
			"old": oldSum, "new": newSum, "diff": "", "diff_total_bytes": len(diffText), "offset": offset,
			"encoding": "utf-8",
		}
		if oldPath != path {
			data["old_path"] = oldPath
		}
		if note != "" {
			data["note"] = note
		}
		env := Envelope{OK: true, Revision: s.rev, Data: data, Truncated: false, NextCursor: nil}
		cut := len(remaining)
		start := offset
		if cut > s.opts.DiffBudget {
			cut = s.opts.DiffBudget
		}
		cut = utf8Boundary(remaining, cut)
		chunk := remaining[:cut]
		var nextCursor *string
		truncated := false
		for {
			data["diff"] = chunk
			nextOffset := start + len(chunk)
			if nextOffset < len(diffText) {
				c := diffCursor{V: 1, Rev: s.rev, File: fileID, Offset: nextOffset}
				cs := encodeCursor(c)
				nextCursor = &cs
				truncated = true
			} else {
				nextCursor = nil
				truncated = false
			}
			env.NextCursor = nextCursor
			env.Truncated = truncated
			b, _ := json.Marshal(env)
			if len(b) <= s.opts.DiffBudget || len(chunk) == 0 {
				break
			}
			excess := len(b) - s.opts.DiffBudget
			newCut := len(chunk) - excess - 8
			if newCut < 1 {
				_, size := utf8.DecodeRuneInString(remaining)
				if size <= 0 {
					size = 1
				}
				newCut = size
			}
			newCut = utf8Boundary(remaining, newCut)
			if newCut >= len(chunk) {
				// Cannot shrink below one rune; keep progress and accept the
				// minimal envelope overhead.
				break
			}
			cut = newCut
			chunk = remaining[:cut]
		}
		return env, nil
	})
}

func utf8Boundary(s string, cut int) int {
	if cut >= len(s) {
		return len(s)
	}
	if cut < 0 {
		return 0
	}
	for cut > 0 && cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return cut
}

// Checkpoints implements checkpoint_list.
func (s *Service) Checkpoints(ctx context.Context) Envelope {
	return s.runTool(ctx, "checkpoint_list", func() (Envelope, error) {
		if err := s.session.Check(); err != nil {
			return Envelope{}, err
		}
		cps, err := s.snap.ListCheckpoints(s.sessionID)
		if err != nil {
			return Envelope{}, wrapSnapshotErr(err)
		}
		if len(cps) > 50 {
			cps = cps[:50]
		}
		data := map[string]any{
			"session_id": s.sessionID, "baseline_id": s.baselineID, "checkpoints": cps,
		}
		return Envelope{OK: true, Revision: s.rev, Data: data, Truncated: false, NextCursor: nil}, nil
	})
}

// RestorePreview implements restore_preview. Execution is only allowed through
// the local review CLI.
func (s *Service) RestorePreview(ctx context.Context, checkpointID string, fileIDs []string) Envelope {
	return s.runTool(ctx, "restore_preview", func() (Envelope, error) {
		status, err := s.refresh(ctx)
		if err != nil {
			return Envelope{}, err
		}
		if len(fileIDs) == 0 {
			return Envelope{}, errcode.E(errcode.OutOfScope, "file_ids must contain at least one id")
		}
		targets := make([]snapshots.Target, 0, len(fileIDs))
		for _, id := range fileIDs {
			path, err := s.resolveFileIDLocked(id)
			if err != nil {
				return Envelope{}, err
			}
			targets = append(targets, snapshots.Target{FileID: id, Path: path})
		}
		preview, err := s.snap.CreatePreview(checkpointID, targets, s.previewContext(status))
		if err != nil {
			return Envelope{}, wrapSnapshotErr(err)
		}
		data := map[string]any{
			"preview_id": preview.ID, "checkpoint_id": preview.CheckpointID,
			"allowed": preview.Allowed, "items": preview.Items, "conflicts": preview.Conflicts,
			"expires_at": preview.ExpiresAt, "execution": "local_review_cli_only",
		}
		return Envelope{OK: true, Revision: s.rev, Data: data, Truncated: false, NextCursor: nil}, nil
	})
}

// MemorySearch implements memory_search over L3 project decisions.
func (s *Service) MemorySearch(ctx context.Context, query string, limit int) Envelope {
	return s.runTool(ctx, "memory_search", func() (Envelope, error) {
		if err := s.session.Check(); err != nil {
			return Envelope{}, err
		}
		if limit <= 0 {
			limit = 5
		}
		if limit > 50 {
			limit = 50
		}
		hits, err := s.ev.SearchDecisions(s.ws.WorkspaceID(), query, limit)
		if err != nil {
			return Envelope{}, errcode.E(errcode.Unavailable, "memory search failed")
		}
		data := map[string]any{"query": query, "count": len(hits), "hits": hits, "limit": limit}
		return Envelope{OK: true, Revision: s.rev, Data: data, Truncated: false, NextCursor: nil}, nil
	})
}
