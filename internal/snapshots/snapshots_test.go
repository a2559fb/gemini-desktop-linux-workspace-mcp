package snapshots_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/example/gemini-workspace/internal/errcode"
	"github.com/example/gemini-workspace/internal/snapshots"
	"github.com/example/gemini-workspace/internal/testutil"
	"github.com/example/gemini-workspace/internal/workspace"
)

type fixture struct {
	root  string
	state string
	ws    *workspace.Workspace
	store *snapshots.Store
	now   time.Time
	clock func() time.Time
}

func newFixture(t *testing.T, setup func(root string)) *fixture {
	t.Helper()
	root := testutil.Repo(t)
	if setup != nil {
		setup(root)
	}
	state := filepath.Join(t.TempDir(), "state")
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	f := &fixture{root: root, state: state, ws: ws, now: time.Unix(2000, 0)}
	f.clock = func() time.Time { return f.now }
	store, err := snapshots.NewStore(ws, snapshots.Options{StateDir: state, SessionID: "sess1", Now: f.clock})
	if err != nil {
		t.Fatal(err)
	}
	f.store = store
	return f
}

func (f *fixture) snapshot(t *testing.T) *snapshots.Manifest {
	t.Helper()
	m, err := f.store.CreateSnapshot(context.Background(), snapshots.SnapshotMeta{Branch: "main", Head: "abc", IndexFingerprint: "idx"})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (f *fixture) preview(t *testing.T, checkpoint string, paths ...string) *snapshots.Preview {
	t.Helper()
	var targets []snapshots.Target
	for _, p := range paths {
		targets = append(targets, snapshots.Target{FileID: workspace.FileIDForPath(p), Path: p})
	}
	p, err := f.store.CreatePreview(checkpoint, targets, snapshots.PreviewContext{Head: "h", IndexFingerprint: "i", StatusFingerprint: "s"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBaselineRestoreQuarantineAndStalePreview(t *testing.T) {
	f := newFixture(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o640)
		testutil.WriteFile(t, root, "b.txt", []byte("beta\n"), 0o644)
		testutil.WriteFile(t, root, "dir/c.txt", []byte("gamma 中文\n"), 0o644)
	})
	m := f.snapshot(t)
	if m.Coverage != "complete" || len(m.Entries) != 3 || len(m.Uncovered) != 0 {
		t.Fatalf("bad manifest: %+v", m)
	}
	cp, err := f.store.ListCheckpoints("sess1")
	if err != nil || len(cp) != 1 || cp[0].Integrity != "ok" {
		t.Fatalf("checkpoints: %+v err=%v", cp, err)
	}
	// Mutate: edit a.txt, delete b.txt, add new.txt, leave c.txt alone.
	testutil.WriteFile(t, f.root, "a.txt", []byte("changed\n"), 0o644)
	if err := os.Remove(filepath.Join(f.root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, f.root, "new.txt", []byte("added later\n"), 0o600)
	p := f.preview(t, m.ID, "a.txt", "b.txt", "new.txt", "dir/c.txt")
	if !p.Allowed || len(p.Conflicts) != 0 || len(p.Items) != 4 {
		t.Fatalf("unexpected preview: %+v", p)
	}
	actions := map[string]string{}
	for _, it := range p.Items {
		actions[it.Path] = it.Action
	}
	if actions["a.txt"] != "restore" || actions["b.txt"] != "restore" || actions["new.txt"] != "quarantine" || actions["dir/c.txt"] != "restore" {
		t.Fatalf("actions wrong: %+v", actions)
	}
	// Edit after preview: old preview must be rejected without writes.
	testutil.WriteFile(t, f.root, "a.txt", []byte("changed again\n"), 0o644)
	_, err = f.store.ExecutePreview(p.ID, snapshots.ExecuteOptions{})
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Conflict {
		t.Fatalf("expected CONFLICT for stale preview, got %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(f.root, "a.txt")); string(got) != "changed again\n" {
		t.Fatalf("stale preview modified file: %q", got)
	}
	// Fresh preview executes restore/quarantine atomically per file.
	p2 := f.preview(t, m.ID, "a.txt", "b.txt", "new.txt")
	res, err := f.store.ExecutePreview(p2.ID, snapshots.ExecuteOptions{})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Status != "complete" || len(res.Items) != 3 {
		t.Fatalf("bad result: %+v", res)
	}
	if got, _ := os.ReadFile(filepath.Join(f.root, "a.txt")); string(got) != "alpha\n" {
		t.Fatalf("a.txt not restored: %q", got)
	}
	if st, err := os.Stat(filepath.Join(f.root, "a.txt")); err != nil || st.Mode().Perm()&0o777 != 0o640 {
		t.Fatalf("a.txt mode not restored: %v err=%v", st, err)
	}
	if got, _ := os.ReadFile(filepath.Join(f.root, "b.txt")); string(got) != "beta\n" {
		t.Fatalf("b.txt not restored: %q", got)
	}
	if _, err := os.Stat(filepath.Join(f.root, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new.txt should be quarantined: %v", err)
	}
	// Quarantine copy exists under store and contains the added content.
	found := false
	_ = filepath.Walk(filepath.Join(f.state, "store", "quarantine"), func(path string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			data, _ := os.ReadFile(path)
			if string(data) == "added later\n" {
				found = true
			}
		}
		return nil
	})
	if !found {
		t.Fatal("quarantined content not preserved")
	}
	if _, err := f.store.ExecutePreview(p2.ID, snapshots.ExecuteOptions{}); err == nil {
		t.Fatal("expected already-executed preview rejection")
	}
	// Journal inspection shows complete journal.
	reports, err := f.store.InspectJournals()
	if err != nil || len(reports) == 0 {
		t.Fatalf("journals: %+v err=%v", reports, err)
	}
	sawComplete := false
	for _, r := range reports {
		if r.Complete {
			sawComplete = true
		}
	}
	if !sawComplete {
		t.Fatalf("no complete journal: %+v", reports)
	}
}

func TestContextMismatchAndExpiredPreview(t *testing.T) {
	f := newFixture(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	})
	m := f.snapshot(t)
	p := f.preview(t, m.ID, "a.txt")
	testutil.WriteFile(t, f.root, "a.txt", []byte("changed\n"), 0o644)
	p = f.preview(t, m.ID, "a.txt")
	// Index/status changed since preview -> conflict before any write.
	_, err := f.store.ExecutePreview(p.ID, snapshots.ExecuteOptions{VerifyContext: func() (snapshots.PreviewContext, error) {
		return snapshots.PreviewContext{Head: "different", IndexFingerprint: "i", StatusFingerprint: "s"}, nil
	}})
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Conflict {
		t.Fatalf("expected CONFLICT on context mismatch, got %v", err)
	}
	// Expired preview rejected.
	f.now = f.now.Add(snapshots.PreviewTTL + time.Second)
	_, err = f.store.ExecutePreview(p.ID, snapshots.ExecuteOptions{})
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Conflict {
		t.Fatalf("expected CONFLICT on expired preview, got %v", err)
	}
}

func TestIncompleteSnapshotBlocksRestore(t *testing.T) {
	f := newFixture(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
		if err := os.Symlink("a.txt", filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		testutil.WriteFile(t, root, ".env", []byte("SECRET=1\n"), 0o600)
	})
	m := f.snapshot(t)
	if m.Coverage != "incomplete" {
		t.Fatalf("expected incomplete coverage: %+v", m)
	}
	reasons := map[string]string{}
	for _, u := range m.Uncovered {
		reasons[u.Path] = u.Reason
	}
	if reasons["link"] != "symlink" || reasons[".env"] != "sensitive" {
		t.Fatalf("uncovered reasons wrong: %+v", reasons)
	}
	targets := []snapshots.Target{{FileID: workspace.FileIDForPath("a.txt"), Path: "a.txt"}}
	_, err := f.store.CreatePreview(m.ID, targets, snapshots.PreviewContext{})
	if e, ok := errcode.As(err); !ok || e.Code != errcode.IncompleteSnapshot {
		t.Fatalf("expected INCOMPLETE_SNAPSHOT, got %v", err)
	}
	// Oversized file also makes snapshot incomplete.
	root2 := testutil.Repo(t)
	testutil.WriteFile(t, root2, "big.txt", []byte(strings.Repeat("x", 200)), 0o644)
	state2 := filepath.Join(t.TempDir(), "state")
	ws2, err := workspace.Open(root2)
	if err != nil {
		t.Fatal(err)
	}
	defer ws2.Close()
	st2, err := snapshots.NewStore(ws2, snapshots.Options{StateDir: state2, SessionID: "s", MaxFileBytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := st2.CreateSnapshot(context.Background(), snapshots.SnapshotMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if m2.Coverage != "incomplete" || m2.Uncovered[0].Reason != "too_large" {
		t.Fatalf("large file not flagged: %+v", m2.Uncovered)
	}
}

func TestConflictOnUnsupportedTarget(t *testing.T) {
	f := newFixture(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	})
	m := f.snapshot(t)
	// Replace file with a directory after snapshot.
	if err := os.Remove(filepath.Join(f.root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(f.root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := f.preview(t, m.ID, "a.txt")
	if p.Allowed || len(p.Conflicts) == 0 || p.Conflicts[0].Reason != "unsupported_target_type" {
		t.Fatalf("expected unsupported target conflict: %+v", p)
	}
	_, err := f.store.ExecutePreview(p.ID, snapshots.ExecuteOptions{})
	if e, ok := errcode.As(err); !ok || e.Code != errcode.Conflict {
		t.Fatalf("expected CONFLICT, got %v", err)
	}
}

func TestPartialRestoreJournalAndRetry(t *testing.T) {
	f := newFixture(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
		testutil.WriteFile(t, root, "b.txt", []byte("beta\n"), 0o644)
	})
	m := f.snapshot(t)
	testutil.WriteFile(t, f.root, "a.txt", []byte("changed a\n"), 0o644)
	testutil.WriteFile(t, f.root, "b.txt", []byte("changed b\n"), 0o644)
	p := f.preview(t, m.ID, "a.txt", "b.txt")
	// Break b.txt target between preview and execution: replace with directory.
	if err := os.Remove(filepath.Join(f.root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(f.root, "b.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := f.store.ExecutePreview(p.ID, snapshots.ExecuteOptions{})
	if err == nil || res == nil || res.Status != "failed" {
		t.Fatalf("expected partial failure, res=%+v err=%v", res, err)
	}
	if got, _ := os.ReadFile(filepath.Join(f.root, "a.txt")); string(got) != "alpha\n" {
		t.Fatalf("first item was not restored before failure: %q", got)
	}
	reports, err := f.store.InspectJournals()
	if err != nil || len(reports) != 1 || reports[0].Complete || !reports[0].Failed {
		t.Fatalf("expected failed journal: %+v err=%v", reports, err)
	}
	states := map[string]string{}
	for _, it := range reports[0].Items {
		states[it.Path] = it.State
	}
	if states["a.txt"] != "target" || states["b.txt"] != "unreadable" {
		t.Fatalf("journal states wrong: %+v", states)
	}
	// Protected checkpoint includes the checkpoint referenced by failed journal/preview.
	if prot := f.store.ProtectedCheckpoints(); !prot[m.ID] {
		t.Fatalf("checkpoint not protected: %+v", prot)
	}
	// Resolve the conflict locally by restoring the previewed content, then
	// retry the same preview idempotently.
	if err := os.Remove(filepath.Join(f.root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFile(t, f.root, "b.txt", []byte("changed b\n"), 0o644)
	res2, err := f.store.ExecutePreview(p.ID, snapshots.ExecuteOptions{})
	if err != nil || res2.Status != "complete" {
		t.Fatalf("retry failed: res=%+v err=%v", res2, err)
	}
	if got, _ := os.ReadFile(filepath.Join(f.root, "b.txt")); string(got) != "beta\n" {
		t.Fatalf("b.txt not restored on retry: %q", got)
	}
}

func TestSnapshotWriteFailureLeavesNoManifest(t *testing.T) {
	root := testutil.Repo(t)
	testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	state := filepath.Join(t.TempDir(), "state")
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	store, err := snapshots.NewStore(ws, snapshots.Options{StateDir: state, SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	// Make the blob shard directory path a regular file to simulate ENOSPC-like
	// write failure without relying on privileged mounts.
	sum := sha256.Sum256([]byte("alpha\n"))
	shaPrefix := hex.EncodeToString(sum[:])[:2]
	if err := os.MkdirAll(filepath.Join(store.StoreDir(), "blobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.StoreDir(), "blobs", shaPrefix), []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateSnapshot(context.Background(), snapshots.SnapshotMeta{Branch: "main"})
	if err == nil {
		// If the prefix guess was wrong, locate the real blob must fail by
		// blocking all possible prefixes is not practical; recompute precisely.
		data, _ := os.ReadFile(filepath.Join(root, "a.txt"))
		// sha256("alpha\n") = 2150c6... check actual via ReadBlob not needed.
		_ = data
		t.Fatal("expected snapshot failure due to blocked blob path")
	}
	cps, err := store.ListCheckpoints("")
	if err != nil {
		t.Fatal(err)
	}
	if len(cps) != 0 {
		t.Fatalf("failed snapshot left a manifest: %+v", cps)
	}
}

func TestTamperDetectionAndStoreIsolation(t *testing.T) {
	f := newFixture(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	})
	m := f.snapshot(t)
	// Manifest tamper.
	mp := filepath.Join(f.state, "store", "manifests", m.ID+".json")
	data, _ := os.ReadFile(mp)
	if err := os.WriteFile(mp, []byte(strings.Replace(string(data), "a.txt", "b.txt", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.LoadManifest(m.ID); !errors.Is(err, snapshots.ErrIntegrity) {
		t.Fatalf("expected ErrIntegrity, got %v", err)
	}
	if cp, _ := f.store.ListCheckpoints(""); len(cp) != 1 || cp[0].Integrity != "corrupt" {
		t.Fatalf("corrupt manifest not reported: %+v", cp)
	}
	// Snapshot inside workspace rejected.
	root2 := testutil.Repo(t)
	testutil.WriteFile(t, root2, "x.txt", []byte("x"), 0o644)
	ws2, err := workspace.Open(root2)
	if err != nil {
		t.Fatal(err)
	}
	defer ws2.Close()
	if _, err := snapshots.NewStore(ws2, snapshots.Options{StateDir: filepath.Join(root2, "state")}); err == nil {
		t.Fatal("expected store inside workspace rejection")
	}
}

func TestCleanupRetentionProtectsPreviewedCheckpoint(t *testing.T) {
	f := newFixture(t, func(root string) {
		testutil.WriteFile(t, root, "a.txt", []byte("alpha\n"), 0o644)
	})
	m1 := f.snapshot(t)
	p := f.preview(t, m1.ID, "a.txt")
	_ = p
	// Second snapshot without preview, older later.
	f.now = f.now.Add(time.Minute)
	m2 := f.snapshot(t)
	prot := f.store.ProtectedCheckpoints()
	rep, err := f.store.CleanupSnapshots(f.now.Add(100*time.Hour), 72*time.Hour, prot, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.RemovedManifests) != 1 || rep.RemovedManifests[0] != m2.ID {
		t.Fatalf("cleanup wrong: %+v", rep)
	}
	if _, err := f.store.LoadManifest(m1.ID); err != nil {
		t.Fatalf("protected checkpoint removed: %v", err)
	}
	if _, err := f.store.LoadManifest(m2.ID); err == nil {
		t.Fatal("unprotected old checkpoint kept")
	}
	// Blob for m1 still readable after GC.
	for _, e := range m1.Entries {
		if e.Stored {
			if _, err := f.store.ReadBlob(e.SHA256); err != nil {
				t.Fatalf("protected blob GC'd: %v", err)
			}
		}
	}
}
