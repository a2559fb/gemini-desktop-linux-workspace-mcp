// Package service orchestrates workspace authorization, Git observation,
// snapshots, events, memory and LSP for the MCP tool contract.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/events"
	"github.com/example/gemini-workspace/internal/gitview"
	"github.com/example/gemini-workspace/internal/lsp"
	"github.com/example/gemini-workspace/internal/snapshots"
	"github.com/example/gemini-workspace/internal/workspace"
)

const (
	DefaultOverviewBudget = 4096
	DefaultDiffBudget     = 16 * 1024
	DefaultPageSize       = 50
	DefaultChangesBytes   = 64 * 1024
)

type Options struct {
	Root              string
	StateDir          string
	TTL               time.Duration
	ToolVersion       string
	Now               func() time.Time
	GitTimeout        time.Duration
	MaxFileBytes      int64
	MaxEntries        int
	MaxTotalBytes     int64
	OverviewBudget    int
	DiffBudget        int
	ChangesByteBudget int
	LSPCommand        string
	LSPArgs           []string
	LSPTimeout        time.Duration
	DiagnosticsWait   time.Duration
	Warnf             func(format string, args ...any)
}

type Service struct {
	opts             Options
	now              func() time.Time
	ws               *workspace.Workspace
	session          *workspace.Session
	sessionID        string
	stateDir         string
	git              *gitview.Client
	snap             *snapshots.Store
	ev               *events.Store
	lsp              *lsp.Manager
	baselineID       string
	baselineEntries  []snapshots.Entry
	baselineCoverage string

	mu         sync.Mutex
	closed     bool
	rev        string
	revCounter int
	stateFp    string
	indexFp    string
	status     *gitview.Status
	fileMap    map[string]string // opaque file_id -> workspace-relative path

	index *builtinIndex
}

// Envelope is the stable JSON shape shared by MCP content and structuredContent.
type Envelope struct {
	OK         bool           `json:"ok"`
	Revision   string         `json:"revision"`
	Data       any            `json:"data"`
	Truncated  bool           `json:"truncated"`
	NextCursor *string        `json:"next_cursor"`
	Error      *errcode.Error `json:"error,omitempty"`
}

func DefaultStateDir() string {
	if x := os.Getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "gemini-workspace")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "gemini-workspace")
}

func New(opts Options) (*Service, error) {
	if opts.StateDir == "" {
		opts.StateDir = DefaultStateDir()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ToolVersion == "" {
		opts.ToolVersion = "0.2.0"
	}
	if opts.OverviewBudget <= 0 {
		opts.OverviewBudget = DefaultOverviewBudget
	}
	if opts.DiffBudget <= 0 {
		opts.DiffBudget = DefaultDiffBudget
	}
	if opts.ChangesByteBudget <= 0 {
		opts.ChangesByteBudget = DefaultChangesBytes
	}
	if opts.Warnf == nil {
		opts.Warnf = func(string, ...any) {}
	}
	stateDir, err := filepath.Abs(opts.StateDir)
	if err != nil {
		return nil, err
	}
	opts.StateDir = stateDir
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(stateDir, 0o700)

	ws, err := workspace.Open(opts.Root)
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		_ = ws.Close()
	}
	var sess *workspace.Session
	var ev *events.Store
	var snap *snapshots.Store
	fail := func(err error) (*Service, error) {
		if snap != nil {
			// snapshots.Store has no open descriptors to close.
		}
		if ev != nil {
			_ = ev.Close()
		}
		if sess != nil {
			_ = sess.Close()
		}
		cleanup()
		return nil, err
	}
	sessionID := workspace.RandomID(16)
	sess, err = ws.StartSession(workspace.SessionOptions{ID: sessionID, TTL: opts.TTL, StateDir: stateDir, Now: opts.Now})
	if err != nil {
		return fail(err)
	}
	git := gitview.New(ws, gitview.Options{Timeout: opts.GitTimeout, MaxFileBytes: opts.MaxFileBytes})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, err := git.Status(ctx)
	if err != nil {
		return fail(err)
	}
	indexFp, err := git.IndexFingerprint(ctx)
	if err != nil {
		return fail(err)
	}
	ev, err = events.Open(events.Options{Path: filepath.Join(stateDir, "state.db"), Now: opts.Now})
	if err != nil {
		return fail(err)
	}
	snap, err = snapshots.NewStore(ws, snapshots.Options{
		StateDir: stateDir, SessionID: sessionID,
		MaxFileBytes: opts.MaxFileBytes, MaxEntries: opts.MaxEntries, MaxTotalBytes: opts.MaxTotalBytes, Now: opts.Now,
	})
	if err != nil {
		return fail(err)
	}
	manifest, err := snap.CreateSnapshot(ctx, snapshots.SnapshotMeta{
		Branch: status.Branch, Head: status.Head, IndexFingerprint: indexFp,
	})
	if err != nil {
		return fail(err)
	}
	if err := ev.StartSession(sessionID, ws.WorkspaceID(), status.Branch, status.Head, opts.ToolVersion, os.Getpid()); err != nil {
		return fail(errcode.E(errcode.Unavailable, "state database write failed: %v", err))
	}
	if err := ev.RecordSnapshot(events.SnapshotRecord{
		ID: manifest.ID, SessionID: sessionID, WorkspaceID: ws.WorkspaceID(),
		ManifestHash: manifest.ManifestHash, Coverage: manifest.Coverage,
		CreatedAt: manifest.CreatedAt, EntryCount: len(manifest.Entries), UncoveredCount: len(manifest.Uncovered),
	}); err != nil {
		return fail(errcode.E(errcode.Unavailable, "state database write failed: %v", err))
	}
	lspArgs := opts.LSPArgs
	lspMgr := lsp.NewManager(lsp.Options{
		Command: opts.LSPCommand, Args: lspArgs, Root: ws.RootPath(), Ws: ws,
		Timeout: opts.LSPTimeout, DiagnosticsWait: opts.DiagnosticsWait,
	})
	s := &Service{
		opts: opts, now: opts.Now, ws: ws, session: sess, sessionID: sessionID, stateDir: stateDir,
		git: git, snap: snap, ev: ev, lsp: lspMgr,
		baselineID: manifest.ID, baselineEntries: manifest.Entries, baselineCoverage: manifest.Coverage,
		rev: "r1", revCounter: 1, stateFp: status.Fingerprint(), indexFp: indexFp, status: status,
		fileMap: map[string]string{}, index: newBuiltinIndex(),
	}
	s.rebuildFileMapLocked()
	return s, nil
}

func (s *Service) SessionID() string   { return s.sessionID }
func (s *Service) BaselineID() string  { return s.baselineID }
func (s *Service) WorkspaceID() string { return s.ws.WorkspaceID() }
func (s *Service) StateDir() string    { return s.stateDir }
func (s *Service) LSPAvailable() bool  { return s.lsp.Available() }
func (s *Service) LSPReason() string   { return s.lsp.Reason() }

// Close releases LSP, database, session lock and workspace fd. Cleanup
// failures are reported, never fatal to recovered state.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var firstErr error
	note := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.lsp.Close()
	if s.ev != nil {
		note(s.ev.CloseSession(s.sessionID, "closed"))
		note(s.ev.Close())
	}
	if s.session != nil {
		note(s.session.Close())
	}
	if s.ws != nil {
		note(s.ws.Close())
	}
	return firstErr
}

func (s *Service) warnf(format string, args ...any) {
	if s.opts.Warnf != nil {
		s.opts.Warnf(format, args...)
	}
}

func (s *Service) registerPathLocked(path string) {
	if path == "" {
		return
	}
	s.fileMap[workspace.FileIDForPath(path)] = path
}

func (s *Service) rebuildFileMapLocked() {
	m := map[string]string{}
	for _, e := range s.baselineEntries {
		m[workspace.FileIDForPath(e.Path)] = e.Path
	}
	if s.status != nil {
		for _, e := range s.status.Entries {
			m[workspace.FileIDForPath(e.Path)] = e.Path
			if e.OldPath != "" {
				m[workspace.FileIDForPath(e.OldPath)] = e.OldPath
			}
		}
	}
	s.fileMap = m
}

// refresh verifies the session and updates the revision when any observed
// file, index or HEAD state changed. Caller must hold s.mu.
func (s *Service) refresh(ctx context.Context) (*gitview.Status, error) {
	if err := s.session.Check(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, errcode.E(errcode.Timeout, "request cancelled")
	}
	status, err := s.git.Status(ctx)
	if err != nil {
		return nil, err
	}
	indexFp, err := s.git.IndexFingerprint(ctx)
	if err != nil {
		return nil, err
	}
	fp := status.Fingerprint()
	if s.stateFp == "" || fp != s.stateFp || indexFp != s.indexFp {
		s.revCounter++
		s.rev = fmt.Sprintf("r%d", s.revCounter)
		s.stateFp = fp
		s.indexFp = indexFp
		s.status = status
		s.rebuildFileMapLocked()
		if s.index != nil {
			s.index.invalidate()
		}
	} else {
		s.status = status
	}
	return status, nil
}

func (s *Service) previewContext(status *gitview.Status) snapshots.PreviewContext {
	return snapshots.PreviewContext{
		Head: status.Head, IndexFingerprint: s.indexFp, StatusFingerprint: status.Fingerprint(),
	}
}

func (s *Service) resolveFileIDLocked(fileID string) (string, error) {
	if fileID == "" {
		return "", errcode.E(errcode.OutOfScope, "file_id is required")
	}
	path, ok := s.fileMap[fileID]
	if !ok {
		return "", errcode.E(errcode.OutOfScope, "unknown file_id; list workspace_changes again")
	}
	if !strings.HasPrefix(path, "/") && !strings.Contains(path, "..") && path != ".git" && !strings.HasPrefix(path, ".git/") {
		return path, nil
	}
	return "", errcode.E(errcode.OutOfScope, "file_id resolves outside the authorized workspace")
}

func (s *Service) errorEnvelope(err error) Envelope {
	e, ok := errcode.As(err)
	if !ok {
		s.warnf("internal tool error: %v", err)
		e = errcode.E(errcode.Unavailable, "internal error")
	}
	return Envelope{OK: false, Revision: s.rev, Data: nil, Truncated: false, NextCursor: nil, Error: e}
}

func envelopeBytes(env Envelope) int {
	b, err := json.Marshal(env)
	if err != nil {
		return 0
	}
	return len(b)
}

// runTool serializes tool execution, converts errors to envelopes, and records
// redacted L1 metadata (no arguments, no output, no raw commands).
func (s *Service) runTool(ctx context.Context, tool string, fn func() (Envelope, error)) Envelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := s.now()
	var env Envelope
	var err error
	if s.closed {
		err = errcode.E(errcode.Busy, "service is closed")
	} else {
		env, err = fn()
	}
	status := "ok"
	code := ""
	if err != nil {
		env = s.errorEnvelope(err)
		status = "error"
		if env.Error != nil {
			code = env.Error.Code
			switch code {
			case errcode.Timeout:
				status = "timeout"
			case errcode.Busy:
				status = "busy"
			}
		}
	} else {
		env.OK = true
		env.Error = nil
	}
	if env.Revision == "" {
		env.Revision = s.rev
	}
	dur := s.now().Sub(start).Milliseconds()
	if dur < 0 {
		dur = 0
	}
	if _, eerr := s.ev.RecordEvent(s.sessionID, events.EventInput{
		Source: "mcp", Tool: tool, DurationMS: dur, Bytes: int64(envelopeBytes(env)),
		Status: status, ErrorCode: code,
	}); eerr != nil {
		s.warnf("record event failed: %v", eerr)
	}
	return env
}

func wrapSnapshotErr(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errcode.As(err); ok {
		return err
	}
	if errors.Is(err, snapshots.ErrIntegrity) {
		return errcode.E(errcode.Unavailable, "snapshot integrity failure")
	}
	return err
}
