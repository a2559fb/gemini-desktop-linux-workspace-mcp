package events_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/example/gemini-workspace/internal/events"
)

func TestSessionsEventsRedactionAndCleanup(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, "state.db")
	now := time.Unix(5000, 0)
	clock := func() time.Time { return now }
	st, err := events.Open(events.Options{Path: path, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := os.Chmod(path, 0o600); err != nil { // verify file can be restricted
		t.Fatal(err)
	}
	if err := st.StartSession("s1", "ws1", "main", "abc", "0.2.0", 123); err != nil {
		t.Fatal(err)
	}
	exit := 0
	seq1, err := st.RecordEvent("s1", events.EventInput{Source: "mcp", Tool: "workspace_overview", DurationMS: 5, ExitCode: &exit, Bytes: 100, Status: "ok"})
	if err != nil || seq1 != 1 {
		t.Fatalf("seq1=%d err=%v", seq1, err)
	}
	seq2, err := st.RecordEvent("s1", events.EventInput{Source: "unexpected", Tool: "bad tool name!", Bytes: -5, Status: "weird"})
	if err != nil || seq2 != 2 {
		t.Fatalf("seq2=%d err=%v", seq2, err)
	}
	list, err := st.ListEvents("s1", 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("events: %+v err=%v", list, err)
	}
	// Newest first, normalized fields, no negative bytes.
	ev := list[0]
	if ev.Source != "other" || ev.Status != "error" || ev.Bytes != 0 || strings.ContainsAny(ev.Tool, " !") {
		t.Fatalf("event not normalized: %+v", ev)
	}
	// Events table stores metadata only (no command/output/chat columns).
	cols, err := st.TableColumns()
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cols["events"], ",")
	for _, forbidden := range []string{"command", "output", "chat", "content", "token", "credential"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("events table has forbidden column %q: %s", forbidden, joined)
		}
	}
	if err := st.CloseSession("s1", "closed"); err != nil {
		t.Fatal(err)
	}
	sessions, err := st.ListSessions("ws1")
	if err != nil || len(sessions) != 1 || sessions[0].Status != "closed" || sessions[0].ClosedAt == nil {
		t.Fatalf("sessions: %+v err=%v", sessions, err)
	}
	now = now.Add(15 * 24 * time.Hour)
	n, err := st.CleanupEvents(now.Add(-14 * 24 * time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("cleanup deleted %d err=%v", n, err)
	}
}

func TestDecisionsSearchSupersedeAndIsolation(t *testing.T) {
	state := t.TempDir()
	st, err := events.Open(events.Options{Path: filepath.Join(state, "state.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d1, err := st.AddDecision("ws1", "Use Go modules and the official MCP SDK", "user", "abc123", "")
	if err != nil {
		t.Fatal(err)
	}
	d2, err := st.AddDecision("ws1", "Go modules only; do not vendor", "review", "def456", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddDecision("ws2", "Go modules secret other workspace", "user", "", ""); err != nil {
		t.Fatal(err)
	}
	hits, err := st.SearchDecisions("ws1", "modules", 5)
	if err != nil || len(hits) != 2 {
		t.Fatalf("hits=%+v err=%v", hits, err)
	}
	if hits[0].Source == "" || hits[0].Date == "" {
		t.Fatalf("missing provenance: %+v", hits)
	}
	// Supersede d1 with a new decision; d1 excluded from search.
	d3, err := st.AddDecision("ws1", "Use official MCP SDK with Go modules", "user", "fedcba", d1.ID)
	if err != nil {
		t.Fatal(err)
	}
	hits, err = st.SearchDecisions("ws1", "modules", 10)
	if err != nil || len(hits) != 2 {
		t.Fatalf("after supersede hits=%+v err=%v", hits, err)
	}
	for _, h := range hits {
		if h.ID == d1.ID {
			t.Fatalf("superseded decision returned: %+v", h)
		}
	}
	if len(hits) > 1 && hits[0].ID != d3.ID && hits[0].ID != d2.ID {
		t.Fatalf("unexpected hit order: %+v", hits)
	}
	// Workspace isolation.
	hits, err = st.SearchDecisions("ws2", "Go", 5)
	if err != nil || len(hits) != 1 {
		t.Fatalf("ws2 hits=%+v err=%v", hits, err)
	}
	// Supersede must belong to same workspace.
	if _, err := st.AddDecision("ws1", "bad", "user", "", hits[0].ID); err == nil {
		t.Fatal("expected cross-workspace supersede rejection")
	}
	// Limit.
	hits, _ = st.SearchDecisions("ws1", "modules", 1)
	if len(hits) != 1 {
		t.Fatalf("limit not applied: %+v", hits)
	}
}

func TestMigrationBackupAndReadOnlyFallback(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, "state.db")
	// Create an old/conflicting schema at version 0 so migration fails after
	// writing its backup.
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE events (id INTEGER PRIMARY KEY, note TEXT); INSERT INTO events(note) VALUES ('old-row'); PRAGMA user_version = 0;`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := events.Open(events.Options{Path: path}); err == nil {
		t.Fatal("expected migration failure on conflicting schema")
	}
	matches, _ := filepath.Glob(path + ".bak.*")
	if len(matches) != 1 {
		t.Fatalf("expected one migration backup, got %v", matches)
	}
	ro, err := events.Open(events.Options{Path: path, ReadOnly: true})
	if err != nil {
		t.Fatalf("read-only fallback failed: %v", err)
	}
	defer ro.Close()
	cols, err := ro.TableColumns()
	if err != nil || len(cols["events"]) != 2 {
		t.Fatalf("old schema not readable: %+v err=%v", cols, err)
	}
	// Old row still present in backup.
	bdb, err := sql.Open("sqlite3", matches[0])
	if err != nil {
		t.Fatal(err)
	}
	defer bdb.Close()
	var note string
	if err := bdb.QueryRow(`SELECT note FROM events WHERE id = 1`).Scan(&note); err != nil || note != "old-row" {
		t.Fatalf("backup content wrong: note=%q err=%v", note, err)
	}
}

func TestSuccessfulMigrationBacksUpExisting(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, "state.db")
	// Existing valid empty DB with user_version 0 and no tables -> backup then migrate.
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE legacy_note (v TEXT); INSERT INTO legacy_note(v) VALUES ('keep');`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := events.Open(events.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	matches, _ := filepath.Glob(path + ".bak.*")
	if len(matches) != 1 {
		t.Fatalf("expected backup before successful migration, got %v", matches)
	}
	if err := st.StartSession("s", "w", "main", "", "", 0); err != nil {
		t.Fatalf("migrated schema unusable: %v", err)
	}
}
