// Command review is the local CLI for inspecting workspace changes, restore
// previews, approved restore, recovery journals, memory and cleanup. It works
// even after Gemini has exited.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/review"
)

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, " ") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type commonFlags struct {
	fs       *flag.FlagSet
	root     string
	stateDir string
	asJSON   bool
}

func newCommon(name string) *commonFlags {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	c := &commonFlags{fs: fs}
	fs.StringVar(&c.root, "root", "", "explicit trusted repository root (required)")
	fs.StringVar(&c.stateDir, "state-dir", "", "local state directory")
	fs.BoolVar(&c.asJSON, "json", false, "emit JSON")
	return c
}

func (c *commonFlags) open() *review.Engine {
	if c.root == "" {
		fatalf("--root is required")
	}
	e, err := review.Open(review.Options{
		Root: c.root, StateDir: c.stateDir,
		Warnf: func(format string, args ...any) { fmt.Fprintf(os.Stderr, "review: "+format+"\n", args...) },
	})
	if err != nil {
		fatalf("%v", err)
	}
	return e
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "review: "+format+"\n", args...)
	os.Exit(1)
}

// esc renders terminal output safely: control characters are escaped.
func esc(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString("\\n")
		case r == '\r':
			b.WriteString("\\r")
		case r == '\t':
			b.WriteString("\\t")
		case r == 0x1b:
			b.WriteString("\\x1b")
		case r < 0x20 || r == 0x7f:
			b.WriteString("\\x" + strconv.FormatInt(int64(r), 16))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func errText(err error) string {
	if e, ok := errcode.As(err); ok {
		return e.Code + ": " + e.Message
	}
	return err.Error()
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	switch cmd {
	case "overview", "status":
		cmdOverview(args)
	case "changes":
		cmdChanges(args)
	case "diff":
		cmdDiff(args)
	case "checkpoints":
		cmdCheckpoints(args)
	case "create-checkpoint":
		cmdCreateCheckpoint(args)
	case "restore-preview":
		cmdRestorePreview(args)
	case "restore":
		cmdRestore(args)
	case "recover":
		cmdRecover(args)
	case "memory-add":
		cmdMemoryAdd(args)
	case "memory-search":
		cmdMemorySearch(args)
	case "memory-list":
		cmdMemoryList(args)
	case "sessions":
		cmdSessions(args)
	case "events":
		cmdEvents(args)
	case "cleanup":
		cmdCleanup(args)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "review: unknown command %q\n", cmd)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Print(`usage: review <command> [flags]

commands:
  overview --root DIR [--json]                 branch, HEAD, counts, rules, checkpoints
  changes  --root DIR [--baseline HEAD|session|ID] [--json]
  diff     --root DIR (--file-id ID | --path PATH) [--json]
  checkpoints --root DIR [--json]              list checkpoints, coverage, integrity
  create-checkpoint --root DIR [--json]        capture a manual snapshot
  restore-preview --root DIR --checkpoint ID --file-id ID [--file-id ID ...] [--json]
  restore  --root DIR --preview ID [--approve]  --approve is required to write files
  recover  --root DIR [--json]                 inspect incomplete restore journals
  memory-add --root DIR --text TEXT [--head HASH] [--json]
  memory-search --root DIR --query TEXT [--limit 5] [--json]
  memory-list --root DIR [--limit 50] [--json]
  sessions --root DIR [--json]
  events --root DIR [--session ID] [--limit 200] [--json]
  cleanup --root DIR [--snapshot-grace 72h] [--events-retention 336h] [--apply] [--json]

State is stored outside the repository in $XDG_STATE_HOME/gemini-workspace by default.
`)
}

func cmdOverview(args []string) {
	c := newCommon("overview")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d, err := e.Overview(ctx)
	if err != nil {
		fatalf("%s", errText(err))
	}
	if c.asJSON {
		printJSON(d)
		return
	}
	fmt.Printf("workspace: %s\n", esc(d.WorkspaceID[:16]))
	fmt.Printf("branch: %s\n", esc(d.Branch))
	fmt.Printf("head: %s\n", esc(d.Head))
	fmt.Printf("changes: %d (tracked %d, untracked %d, staged %d, unstaged %d, conflicted %d)\n",
		d.Changes, d.Tracked, d.Untracked, d.Staged, d.Unstaged, d.Conflicted)
	fmt.Printf("checkpoints: %d\n", d.Checkpoints)
	fmt.Printf("rules: %s\n", esc(strings.Join(d.Rules, ", ")))
	fmt.Printf("state: %s\n", esc(d.StateDir))
	if d.SessionID != "" {
		fmt.Printf("latest session: %s\n", esc(d.SessionID))
	}
}

func cmdChanges(args []string) {
	c := newCommon("changes")
	baseline := c.fs.String("baseline", "HEAD", "HEAD, session or checkpoint ID")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	items, err := e.Changes(ctx, *baseline)
	if err != nil {
		fatalf("%s", errText(err))
	}
	if c.asJSON {
		printJSON(map[string]any{"baseline": *baseline, "count": len(items), "items": items})
		return
	}
	if len(items) == 0 {
		fmt.Println("no changes")
		return
	}
	for _, it := range items {
		flags := ""
		if it.Staged {
			flags += " staged"
		}
		if it.Unstaged {
			flags += " unstaged"
		}
		if it.Binary {
			flags += " binary"
		}
		oldPath := ""
		if it.OldPath != "" {
			oldPath = " <- " + esc(it.OldPath)
		}
		fmt.Printf("%s  %-10s %-8s %s%s%s  (-%d +%d)\n",
			it.FileID, it.Status, it.Kind, esc(it.Path), oldPath, flags, it.Old.Size, it.New.Size)
	}
}

func cmdDiff(args []string) {
	c := newCommon("diff")
	fileID := c.fs.String("file-id", "", "opaque file_id from review changes")
	pathFlag := c.fs.String("path", "", "repository-relative path (local convenience)")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, _, err := e.Status(ctx)
	if err != nil {
		fatalf("%s", errText(err))
	}
	var path string
	if *fileID != "" {
		path, err = e.ResolveFileID(ctx, st, *fileID)
		if err != nil {
			fatalf("%v", err)
		}
	} else if *pathFlag != "" {
		if err := validateCLIPath(*pathFlag); err != nil {
			fatalf("%v", err)
		}
		path = *pathFlag
	} else {
		fatalf("--file-id or --path is required")
	}
	res, err := e.Diff(ctx, st, path)
	if err != nil {
		fatalf("%s", errText(err))
	}
	if c.asJSON {
		printJSON(res)
		return
	}
	fmt.Printf("file_id: %s\npath: %s\nstatus: %s\nkind: %s\n", res.FileID, esc(res.Path), esc(res.Status), esc(res.Kind))
	fmt.Printf("old: %d bytes sha256=%s\nnew: %d bytes sha256=%s\n", res.Old.Size, res.Old.SHA256, res.New.Size, res.New.SHA256)
	if res.Note != "" {
		fmt.Printf("note: %s\n", esc(res.Note))
	}
	if res.Diff != "" {
		fmt.Print(res.Diff)
	}
}

func validateCLIPath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\x00") {
		return fmt.Errorf("invalid path")
	}
	clean := strings.TrimPrefix(cleanPath(p), "./")
	if clean != p || clean == ".." || strings.HasPrefix(clean, "../") || clean == ".git" || strings.HasPrefix(clean, ".git/") {
		return fmt.Errorf("invalid path")
	}
	return nil
}

func cleanPath(p string) string {
	parts := strings.Split(p, "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			} else {
				out = append(out, "..")
			}
		default:
			out = append(out, part)
		}
	}
	return strings.Join(out, "/")
}

func cmdCheckpoints(args []string) {
	c := newCommon("checkpoints")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	cps, err := e.Checkpoints()
	if err != nil {
		fatalf("%s", errText(err))
	}
	if c.asJSON {
		printJSON(map[string]any{"count": len(cps), "checkpoints": cps})
		return
	}
	if len(cps) == 0 {
		fmt.Println("no checkpoints")
		return
	}
	for _, cp := range cps {
		fmt.Printf("%s  %s  coverage=%s integrity=%s files=%d stored=%d uncovered=%d branch=%s\n",
			cp.ID, esc(cp.CreatedAt.Format(time.RFC3339)), esc(cp.Coverage), esc(cp.Integrity),
			cp.Files, cp.StoredFiles, cp.Uncovered, esc(cp.Branch))
		for _, u := range cp.UncoveredPaths {
			fmt.Printf("  uncovered: %s (%s)\n", esc(u.Path), esc(u.Reason))
		}
	}
}

func cmdCreateCheckpoint(args []string) {
	c := newCommon("create-checkpoint")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	m, err := e.CreateCheckpoint(ctx)
	if err != nil {
		fatalf("%s", errText(err))
	}
	if c.asJSON {
		printJSON(map[string]any{"id": m.ID, "coverage": m.Coverage, "files": len(m.Entries), "uncovered": len(m.Uncovered), "session_id": m.SessionID})
		return
	}
	fmt.Printf("created checkpoint %s coverage=%s files=%d uncovered=%d\n", m.ID, m.Coverage, len(m.Entries), len(m.Uncovered))
	for _, u := range m.Uncovered {
		fmt.Printf("  uncovered: %s (%s)\n", esc(u.Path), esc(u.Reason))
	}
}

func cmdRestorePreview(args []string) {
	c := newCommon("restore-preview")
	checkpointID := c.fs.String("checkpoint", "", "checkpoint ID")
	var fileIDs stringList
	c.fs.Var(&fileIDs, "file-id", "file_id to restore or quarantine (repeatable)")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p, err := e.RestorePreview(ctx, review.PreviewRequest{CheckpointID: *checkpointID, FileIDs: []string(fileIDs)})
	if err != nil {
		fatalf("%s", errText(err))
	}
	if c.asJSON {
		printJSON(p)
		return
	}
	fmt.Printf("preview_id: %s\ncheckpoint_id: %s\nallowed: %v\nexpires_at: %s\n",
		p.ID, p.CheckpointID, p.Allowed, p.ExpiresAt.Format(time.RFC3339))
	for _, it := range p.Items {
		fmt.Printf("  item: %-10s %s (%s) expected_current=%s target=%s\n", it.Action, esc(it.Path), it.FileID, short(it.ExpectedCurrentSHA), short(it.TargetSHA))
	}
	for _, cf := range p.Conflicts {
		fmt.Printf("  conflict: %s (%s) %s\n", esc(cf.Path), cf.Reason, esc(cf.Message))
	}
	if p.Allowed {
		fmt.Printf("To execute locally: review restore --root %s --preview %s --approve\n", esc(c.root), p.ID)
	} else {
		fmt.Println("Preview has conflicts and cannot be executed.")
	}
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func cmdRestore(args []string) {
	c := newCommon("restore")
	previewID := c.fs.String("preview", "", "preview ID from restore-preview")
	approve := c.fs.Bool("approve", false, "explicitly approve restoring files")
	_ = c.fs.Parse(args)
	if *previewID == "" {
		fatalf("--preview is required")
	}
	e := c.open()
	defer e.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if !*approve {
		p, err := e.Snapshots().LoadPreview(*previewID)
		if err != nil {
			fatalf("%s", errText(err))
		}
		fmt.Printf("preview %s: allowed=%v items=%d conflicts=%d\n", p.ID, p.Allowed, len(p.Items), len(p.Conflicts))
		for _, it := range p.Items {
			fmt.Printf("  item: %-10s %s\n", it.Action, esc(it.Path))
		}
		fmt.Println("Not executed: re-run with --approve to write files.")
		os.Exit(2)
	}
	res, err := e.ExecuteRestore(ctx, *previewID)
	if res != nil {
		if c.asJSON {
			printJSON(res)
		} else {
			fmt.Printf("restore %s status=%s journal=%s\n", res.RestoreID, res.Status, esc(res.JournalPath))
			for _, it := range res.Items {
				fmt.Printf("  %-11s %-10s %s %s\n", it.Status, it.Action, esc(it.Path), esc(it.Reason))
			}
		}
	}
	if err != nil {
		fatalf("%s", errText(err))
	}
}

func cmdRecover(args []string) {
	c := newCommon("recover")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	reports, err := e.Journals()
	if err != nil {
		fatalf("%v", err)
	}
	if c.asJSON {
		printJSON(map[string]any{"count": len(reports), "journals": reports})
		return
	}
	if len(reports) == 0 {
		fmt.Println("no restore journals")
		return
	}
	for _, r := range reports {
		fmt.Printf("journal %s preview=%s complete=%v failed=%v last=%s\n",
			r.RestoreID, r.PreviewID, r.Complete, r.Failed, esc(r.LastState))
		for _, it := range r.Items {
			fmt.Printf("  %-10s %-8s %s\n", it.Action, it.State, esc(it.Path))
		}
		if !r.Complete && r.PreviewID != "" {
			fmt.Printf("  Inspect state above, then retry locally: review restore --root %s --preview %s --approve\n", esc(c.root), r.PreviewID)
		}
	}
}

func cmdMemoryAdd(args []string) {
	c := newCommon("memory-add")
	text := c.fs.String("text", "", "decision text")
	head := c.fs.String("head", "", "related commit (optional)")
	_ = c.fs.Parse(args)
	if strings.TrimSpace(*text) == "" {
		fatalf("--text is required")
	}
	e := c.open()
	defer e.Close()
	d, err := e.MemoryAdd(*text, *head)
	if err != nil {
		fatalf("%v", err)
	}
	if c.asJSON {
		printJSON(d)
		return
	}
	fmt.Printf("saved decision %s (%s)\n", d.ID, d.Source)
}

func cmdMemorySearch(args []string) {
	c := newCommon("memory-search")
	query := c.fs.String("query", "", "search query")
	limit := c.fs.Int("limit", 5, "maximum hits")
	_ = c.fs.Parse(args)
	if strings.TrimSpace(*query) == "" {
		fatalf("--query is required")
	}
	e := c.open()
	defer e.Close()
	hits, err := e.MemorySearch(*query, *limit)
	if err != nil {
		fatalf("%v", err)
	}
	if c.asJSON {
		printJSON(map[string]any{"query": *query, "count": len(hits), "hits": hits})
		return
	}
	for _, h := range hits {
		fmt.Printf("%s  %s  %s  %s\n  %s\n", h.ID, h.Source, h.Date, esc(h.Head), esc(h.Text))
	}
	if len(hits) == 0 {
		fmt.Println("no matching decisions")
	}
}

func cmdMemoryList(args []string) {
	c := newCommon("memory-list")
	limit := c.fs.Int("limit", 50, "maximum decisions")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	list, err := e.MemoryList(*limit)
	if err != nil {
		fatalf("%v", err)
	}
	if c.asJSON {
		printJSON(map[string]any{"count": len(list), "decisions": list})
		return
	}
	for _, d := range list {
		fmt.Printf("%s  %s  %s  head=%s\n  %s\n", d.ID, d.Source, time.Unix(d.ReviewedAt, 0).Format(time.RFC3339), esc(d.Head), esc(d.Text))
	}
	if len(list) == 0 {
		fmt.Println("no saved decisions")
	}
}

func cmdSessions(args []string) {
	c := newCommon("sessions")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	list, err := e.Sessions()
	if err != nil {
		fatalf("%v", err)
	}
	if c.asJSON {
		printJSON(map[string]any{"count": len(list), "sessions": list})
		return
	}
	for _, s := range list {
		closed := "-"
		if s.ClosedAt != nil {
			closed = time.Unix(*s.ClosedAt, 0).Format(time.RFC3339)
		}
		fmt.Printf("%s  status=%s  branch=%s  head=%s  started=%s  closed=%s  pid=%d\n",
			s.ID, s.Status, esc(s.Branch), short(s.Head), time.Unix(s.StartedAt, 0).Format(time.RFC3339), closed, s.PID)
	}
	if len(list) == 0 {
		fmt.Println("no sessions")
	}
}

func cmdEvents(args []string) {
	c := newCommon("events")
	sessionID := c.fs.String("session", "", "session ID (default: latest)")
	limit := c.fs.Int("limit", 200, "maximum events")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	sid := *sessionID
	if sid == "" {
		sid = e.LatestSessionID()
	}
	if sid == "" {
		fatalf("no session available; pass --session")
	}
	list, err := e.EventsFor(sid, *limit)
	if err != nil {
		fatalf("%v", err)
	}
	if c.asJSON {
		printJSON(map[string]any{"session_id": sid, "count": len(list), "events": list})
		return
	}
	for _, ev := range list {
		fmt.Printf("#%d t=%s source=%s tool=%s status=%s code=%s duration_ms=%d bytes=%d\n",
			ev.Seq, time.Unix(ev.CreatedAt, 0).Format(time.RFC3339), ev.Source, ev.Tool, ev.Status, ev.ErrorCode, ev.DurationMS, ev.Bytes)
	}
	if len(list) == 0 {
		fmt.Println("no events")
	}
}

func cmdCleanup(args []string) {
	c := newCommon("cleanup")
	snapGrace := c.fs.Duration("snapshot-grace", 72*time.Hour, "snapshot retention after creation")
	eventRet := c.fs.Duration("events-retention", 14*24*time.Hour, "event retention")
	apply := c.fs.Bool("apply", false, "apply deletions (default dry-run)")
	_ = c.fs.Parse(args)
	e := c.open()
	defer e.Close()
	res, err := e.Cleanup(time.Now(), *snapGrace, *eventRet, *apply)
	if err != nil {
		fatalf("%v", err)
	}
	if c.asJSON {
		printJSON(res)
		return
	}
	mode := "dry-run"
	if *apply {
		mode = "applied"
	}
	fmt.Printf("cleanup (%s): manifests=%d blobs=%d events=%d\n", mode,
		len(res.Snapshots.RemovedManifests), res.Snapshots.RemovedBlobs, res.EventsDeleted)
	if !*apply {
		fmt.Printf("would remove: %d manifests, %d events; pass --apply to delete\n", len(res.Snapshots.RemovedManifests), res.EventsBefore)
	}
	for _, w := range res.Snapshots.Warnings {
		fmt.Printf("warning: %s\n", esc(w))
	}
}
