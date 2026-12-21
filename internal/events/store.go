// Package events implements L1 measured event logging, sessions, snapshots
// metadata and L3 project decisions in SQLite.
package events

import (
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/example/gemini-workspace/internal/workspace"
)

type Options struct {
	Path     string
	ReadOnly bool
	Now      func() time.Time
}

type Store struct {
	db   *sql.DB
	path string
	now  func() time.Time
	mu   sync.Mutex
}

type migration struct {
	version int
	sql     string
}

var migrations = []migration{
	{1, `
CREATE TABLE IF NOT EXISTS sessions (
  id TEXT PRIMARY KEY,
  workspace_id TEXT NOT NULL,
  branch TEXT NOT NULL DEFAULT '',
  head TEXT NOT NULL DEFAULT '',
  started_at INTEGER NOT NULL,
  closed_at INTEGER,
  status TEXT NOT NULL,
  pid INTEGER NOT NULL DEFAULT 0,
  tool_version TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS events (
  session_id TEXT NOT NULL,
  seq INTEGER NOT NULL,
  source TEXT NOT NULL,
  tool TEXT NOT NULL,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  exit_code INTEGER,
  bytes INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL,
  error_code TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  PRIMARY KEY (session_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_events_created ON events(created_at);
CREATE TABLE IF NOT EXISTS snapshots (
  id TEXT PRIMARY KEY,
  session_id TEXT NOT NULL,
  workspace_id TEXT NOT NULL,
  manifest_hash TEXT NOT NULL,
  coverage TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  protected INTEGER NOT NULL DEFAULT 0,
  entry_count INTEGER NOT NULL DEFAULT 0,
  uncovered_count INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS decisions (
  id TEXT PRIMARY KEY,
  workspace_id TEXT NOT NULL,
  text TEXT NOT NULL,
  source TEXT NOT NULL,
  head TEXT NOT NULL DEFAULT '',
  reviewed_at INTEGER,
  supersedes TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_decisions_workspace ON decisions(workspace_id);
`},
}

func targetVersion() int {
	v := 0
	for _, m := range migrations {
		if m.version > v {
			v = m.version
		}
	}
	return v
}

// Open opens (and, unless ReadOnly, migrates) the SQLite state database.
// Before any migration on an existing database a timestamped backup is
// written next to it. If a migration fails the caller can reopen the old file
// with ReadOnly=true.
func Open(opts Options) (*Store, error) {
	if opts.Path == "" {
		return nil, fmt.Errorf("event store path is required")
	}
	path, err := filepath.Abs(opts.Path)
	if err != nil {
		return nil, err
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if opts.ReadOnly {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&_busy_timeout=5000&_foreign_keys=on")
		if err != nil {
			return nil, err
		}
		if err := db.Ping(); err != nil {
			db.Close()
			return nil, err
		}
		return &Store{db: db, path: path, now: now}, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	existed := false
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		existed = true
	}
	db, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000&_journal_mode=WAL&_foreign_keys=on&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	s := &Store{db: db, path: path, now: now}
	var ver int
	if err := db.QueryRow("PRAGMA user_version").Scan(&ver); err != nil {
		db.Close()
		return nil, err
	}
	need := ver < targetVersion()
	var backup string
	if need && existed {
		// Flush WAL before copying the database file.
		_, _ = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		backup = fmt.Sprintf("%s.bak.%d", path, now().UnixNano())
		if err := backupFile(path, backup); err != nil {
			db.Close()
			return nil, fmt.Errorf("backup before migration: %w", err)
		}
	}
	if need {
		for _, m := range migrations {
			if m.version <= ver {
				continue
			}
			tx, err := db.Begin()
			if err != nil {
				db.Close()
				return nil, fmt.Errorf("migration %d failed (backup %s): %w", m.version, backup, err)
			}
			if _, err := tx.Exec(m.sql); err != nil {
				_ = tx.Rollback()
				db.Close()
				return nil, fmt.Errorf("migration %d failed (backup %s): %w", m.version, backup, err)
			}
			if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
				_ = tx.Rollback()
				db.Close()
				return nil, fmt.Errorf("migration %d failed (backup %s): %w", m.version, backup, err)
			}
			if err := tx.Commit(); err != nil {
				db.Close()
				return nil, fmt.Errorf("migration %d failed (backup %s): %w", m.version, backup, err)
			}
		}
	}
	return s, nil
}

func backupFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) Path() string { return s.path }

// StartSession records a new session row.
func (s *Store) StartSession(id, workspaceID, branch, head, toolVersion string, pid int) error {
	if id == "" || workspaceID == "" {
		return fmt.Errorf("session id and workspace id are required")
	}
	_, err := s.db.Exec(`INSERT INTO sessions (id, workspace_id, branch, head, started_at, status, pid, tool_version)
		VALUES (?, ?, ?, ?, ?, 'open', ?, ?)`,
		id, workspaceID, branch, head, s.now().Unix(), pid, toolVersion)
	return err
}

func (s *Store) CloseSession(id, status string) error {
	if id == "" {
		return nil
	}
	if status == "" {
		status = "closed"
	}
	_, err := s.db.Exec(`UPDATE sessions SET closed_at = ?, status = ? WHERE id = ?`, s.now().Unix(), status, id)
	return err
}

type Session struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	Branch      string `json:"branch"`
	Head        string `json:"head"`
	StartedAt   int64  `json:"started_at"`
	ClosedAt    *int64 `json:"closed_at,omitempty"`
	Status      string `json:"status"`
	PID         int    `json:"pid"`
	ToolVersion string `json:"tool_version"`
}

func (s *Store) ListSessions(workspaceID string) ([]Session, error) {
	rows, err := s.db.Query(`SELECT id, workspace_id, branch, head, started_at, closed_at, status, pid, tool_version
		FROM sessions WHERE workspace_id = ? ORDER BY started_at DESC, id DESC`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		var x Session
		var closed sql.NullInt64
		if err := rows.Scan(&x.ID, &x.WorkspaceID, &x.Branch, &x.Head, &x.StartedAt, &closed, &x.Status, &x.PID, &x.ToolVersion); err != nil {
			return nil, err
		}
		if closed.Valid {
			v := closed.Int64
			x.ClosedAt = &v
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// EventInput contains only redacted metadata. Raw commands, chat, credentials
// and tool output must never be placed here.
type EventInput struct {
	Source     string
	Tool       string
	DurationMS int64
	ExitCode   *int
	Bytes      int64
	Status     string
	ErrorCode  string
}

type Event struct {
	SessionID  string `json:"session_id"`
	Seq        int64  `json:"seq"`
	Source     string `json:"source"`
	Tool       string `json:"tool"`
	DurationMS int64  `json:"duration_ms"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Bytes      int64  `json:"bytes"`
	Status     string `json:"status"`
	ErrorCode  string `json:"error_code,omitempty"`
	CreatedAt  int64  `json:"created_at"`
}

func safeToken(s string, allowed string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(allowed, r) {
			b.WriteRune(r)
		}
		if b.Len() >= 128 {
			break
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

func normalizeSource(s string) string {
	switch s {
	case "mcp", "file_observer", "connector", "restore", "review":
		return s
	default:
		return "other"
	}
}

func (s *Store) RecordEvent(sessionID string, in EventInput) (int64, error) {
	if sessionID == "" {
		return 0, fmt.Errorf("session id required")
	}
	in.Source = normalizeSource(in.Source)
	in.Tool = safeToken(in.Tool, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-")
	switch in.Status {
	case "ok", "error", "timeout", "cancelled", "busy":
	default:
		in.Status = "error"
	}
	if in.Bytes < 0 {
		in.Bytes = 0
	}
	if in.DurationMS < 0 {
		in.DurationMS = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	var seq int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) + 1 FROM events WHERE session_id = ?`, sessionID).Scan(&seq); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	_, err = tx.Exec(`INSERT INTO events (session_id, seq, source, tool, duration_ms, exit_code, bytes, status, error_code, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, seq, in.Source, in.Tool, in.DurationMS, in.ExitCode, in.Bytes, in.Status, in.ErrorCode, s.now().Unix())
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return seq, nil
}

func (s *Store) ListEvents(sessionID string, limit int) ([]Event, error) {
	if limit <= 0 || limit > 5000 {
		limit = 200
	}
	rows, err := s.db.Query(`SELECT session_id, seq, source, tool, duration_ms, exit_code, bytes, status, error_code, created_at
		FROM events WHERE session_id = ? ORDER BY seq DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var exit sql.NullInt64
		if err := rows.Scan(&e.SessionID, &e.Seq, &e.Source, &e.Tool, &e.DurationMS, &exit, &e.Bytes, &e.Status, &e.ErrorCode, &e.CreatedAt); err != nil {
			return nil, err
		}
		if exit.Valid {
			v := int(exit.Int64)
			e.ExitCode = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type SnapshotRecord struct {
	ID             string
	SessionID      string
	WorkspaceID    string
	ManifestHash   string
	Coverage       string
	CreatedAt      time.Time
	EntryCount     int
	UncoveredCount int
}

func (s *Store) RecordSnapshot(rec SnapshotRecord) error {
	if rec.ID == "" || rec.WorkspaceID == "" {
		return fmt.Errorf("snapshot id and workspace id required")
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO snapshots
		(id, session_id, workspace_id, manifest_hash, coverage, created_at, protected, entry_count, uncovered_count)
		VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		rec.ID, rec.SessionID, rec.WorkspaceID, rec.ManifestHash, rec.Coverage, rec.CreatedAt.Unix(), rec.EntryCount, rec.UncoveredCount)
	return err
}

// Decision is an L3 project decision with provenance.
type Decision struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	Text        string `json:"text"`
	Source      string `json:"source"`
	Head        string `json:"head,omitempty"`
	ReviewedAt  int64  `json:"reviewed_at"`
	Supersedes  string `json:"supersedes,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

func (s *Store) AddDecision(workspaceID, text, source, head, supersedes string) (*Decision, error) {
	text = strings.TrimSpace(text)
	if workspaceID == "" || text == "" {
		return nil, fmt.Errorf("workspace id and decision text are required")
	}
	if len(text) > 4096 {
		text = truncateUTF8(text, 4096)
	}
	if source != "user" && source != "review" {
		source = "user"
	}
	now := s.now().Unix()
	id := "d_" + workspace.RandomID(8)
	if supersedes != "" {
		var exists int
		if err := s.db.QueryRow(`SELECT COUNT(1) FROM decisions WHERE id = ? AND workspace_id = ?`, supersedes, workspaceID).Scan(&exists); err != nil {
			return nil, err
		}
		if exists == 0 {
			return nil, fmt.Errorf("superseded decision not found in this workspace")
		}
	}
	_, err := s.db.Exec(`INSERT INTO decisions (id, workspace_id, text, source, head, reviewed_at, supersedes, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, workspaceID, text, source, head, now, supersedes, now)
	if err != nil {
		return nil, err
	}
	return &Decision{ID: id, WorkspaceID: workspaceID, Text: text, Source: source, Head: head, ReviewedAt: now, Supersedes: supersedes, CreatedAt: now}, nil
}

func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	b := []byte(s)
	cut := n
	for cut > 0 && b[cut]&0xC0 == 0x80 {
		cut--
	}
	return string(b[:cut])
}

type MemoryHit struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	Source     string `json:"source"`
	Date       string `json:"date"`
	Head       string `json:"head,omitempty"`
	Supersedes string `json:"supersedes,omitempty"`
	Score      int    `json:"-"`
}

// SearchDecisions searches L3 decisions for one workspace. Superseded
// decisions are excluded. Matching is deterministic and local.
func (s *Store) SearchDecisions(workspaceID, query string, limit int) ([]MemoryHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("query is required")
	}
	if limit <= 0 {
		limit = 5
	}
	if limit > 50 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id, text, source, head, reviewed_at, supersedes, created_at FROM decisions
		WHERE workspace_id = ? AND id NOT IN (SELECT supersedes FROM decisions WHERE workspace_id = ? AND supersedes != '')
		ORDER BY COALESCE(reviewed_at, created_at) DESC, id`, workspaceID, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	q := strings.ToLower(query)
	qTokens := strings.FieldsFunc(q, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == ',' || r == '，' || r == '。' || r == ';' || r == '；'
	})
	var hits []MemoryHit
	for rows.Next() {
		var d Decision
		var reviewed sql.NullInt64
		if err := rows.Scan(&d.ID, &d.Text, &d.Source, &d.Head, &reviewed, &d.Supersedes, &d.CreatedAt); err != nil {
			return nil, err
		}
		if reviewed.Valid {
			d.ReviewedAt = reviewed.Int64
		} else {
			d.ReviewedAt = d.CreatedAt
		}
		lt := strings.ToLower(d.Text)
		score := 0
		if strings.Contains(lt, q) {
			score += 100
		}
		for _, tok := range qTokens {
			if len(tok) == 0 {
				continue
			}
			if strings.Contains(lt, tok) {
				score += 10
			}
		}
		if score == 0 {
			continue
		}
		hits = append(hits, MemoryHit{
			ID: d.ID, Text: truncateUTF8(d.Text, 512), Source: d.Source,
			Date: time.Unix(d.ReviewedAt, 0).UTC().Format(time.RFC3339),
			Head: d.Head, Supersedes: d.Supersedes, Score: score,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Date > hits[j].Date
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	if hits == nil {
		hits = []MemoryHit{}
	}
	return hits, nil
}

// CleanupEvents removes events older than retention and returns the number of
// deleted rows.
func (s *Store) CleanupEvents(before time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM events WHERE created_at < ?`, before.Unix())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// RedactedConfigHash is a small helper used by tests to assert that no raw
// command/output is ever stored: events only contain metadata columns.
func (s *Store) TableColumns() (map[string][]string, error) {
	rows, err := s.db.Query(`SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols, err := s.db.Query(`PRAGMA table_info(` + name + `)`)
		if err != nil {
			return nil, err
		}
		for cols.Next() {
			var cid int
			var cname, ctype string
			var notnull, pk int
			var dflt any
			if err := cols.Scan(&cid, &cname, &ctype, &notnull, &dflt, &pk); err != nil {
				cols.Close()
				return nil, err
			}
			out[name] = append(out[name], cname)
		}
		cols.Close()
	}
	return out, rows.Err()
}

// ListDecisions returns reviewed decisions for a workspace, newest first.
func (s *Store) ListDecisions(workspaceID string, limit int) ([]Decision, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id, workspace_id, text, source, head, reviewed_at, supersedes, created_at
		FROM decisions WHERE workspace_id = ? ORDER BY COALESCE(reviewed_at, created_at) DESC, id LIMIT ?`, workspaceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Decision{}
	for rows.Next() {
		var d Decision
		var reviewed sql.NullInt64
		if err := rows.Scan(&d.ID, &d.WorkspaceID, &d.Text, &d.Source, &d.Head, &reviewed, &d.Supersedes, &d.CreatedAt); err != nil {
			return nil, err
		}
		if reviewed.Valid {
			d.ReviewedAt = reviewed.Int64
		} else {
			d.ReviewedAt = d.CreatedAt
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// CountEventsBefore counts events that would be removed by retention cleanup.
func (s *Store) CountEventsBefore(before time.Time) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COUNT(1) FROM events WHERE created_at < ?`, before.Unix()).Scan(&n)
	return n, err
}
