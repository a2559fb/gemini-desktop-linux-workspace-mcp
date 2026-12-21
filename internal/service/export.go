package service

import (
	"context"
	"sort"

	"github.com/example/gemini-workspace/internal/gitview"
	"github.com/example/gemini-workspace/internal/snapshots"
	"github.com/example/gemini-workspace/internal/workspace"
)

// ChangesFromGitStatus converts Git status entries to change items.
func ChangesFromGitStatus(status *gitview.Status) []ChangeItem {
	items := make([]ChangeItem, 0, len(status.Entries))
	for _, e := range status.Entries {
		items = append(items, changeFromGit(e))
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Path != items[j].Path {
			return items[i].Path < items[j].Path
		}
		return items[i].OldPath < items[j].OldPath
	})
	return items
}

// ChangesFromSnapshot compares a snapshot manifest with the current worktree.
func ChangesFromSnapshot(ctx context.Context, ws *workspace.Workspace, manifest *snapshots.Manifest, status *gitview.Status) ([]ChangeItem, error) {
	s := &Service{ws: ws}
	bm := &baselineData{key: manifest.ID, mode: "snapshot", coverage: manifest.Coverage, entries: manifest.Entries, limits: manifest.Limits}
	return s.collectSnapshotChanges(ctx, bm, status)
}
