package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestRemoveMergedWorktrees(t *testing.T) {
	dir := t.TempDir()
	clone := filepath.Join(dir, "laravel", "framework")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(path string, args ...string) {
		t.Helper()
		args = append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)
		if _, err := runGit(t.Context(), path, args...); err != nil {
			t.Fatal(err)
		}
	}
	git(clone, "init", "--quiet", "--initial-branch", "main")
	t.Setenv("GIT_COMMITTER_DATE", "2026-12-01T10:00:00Z")
	git(clone, "commit", "--quiet", "--allow-empty", "--message", "first")

	path := func(branch string) string { return clone + "-wt-" + branch }
	for _, branch := range []string{"merged", "dirty", "open", "reopened", "closed", "reused", "locked"} {
		git(clone, "worktree", "add", "--quiet", "-b", branch, path(branch))
	}
	git(clone, "worktree", "lock", path("locked"))
	if err := os.WriteFile(filepath.Join(path("dirty"), "new.php"), []byte("<?php"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_COMMITTER_DATE", "2026-12-03T10:00:00Z")
	git(path("reused"), "commit", "--quiet", "--allow-empty", "--message", "after the merge")

	mergedAt := "2026-12-02T10:00:00Z"
	merged := func(branch string) dashboardPullRequest {
		return dashboardPullRequest{Branch: branch, State: "merged", MergedAt: &mergedAt}
	}
	projects := []dashboardProject{
		{listedProject: listedProject{Repo: "laravel/framework"}, PullRequests: []dashboardPullRequest{
			merged("main"), merged("merged"), merged("dirty"), merged("reopened"), merged("reused"), merged("locked"),
			{Branch: "open", State: "open"}, {Branch: "reopened", State: "open"}, {Branch: "closed", State: "closed"},
		}},
		{listedProject: listedProject{Repo: "no/clone"}, PullRequests: []dashboardPullRequest{merged("merged")}},
	}

	got := removeMergedWorktrees(t.Context(), dir, projects)
	if want := []string{path("merged")}; !reflect.DeepEqual(got, want) {
		t.Errorf("removed %v, want %v", got, want)
	}
	if _, err := os.Stat(path("merged")); !os.IsNotExist(err) {
		t.Errorf("the merged worktree is still there: %v", err)
	}
	for _, kept := range []string{clone, path("dirty"), path("open"), path("reopened"), path("closed"), path("reused"), path("locked")} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s should be kept: %v", kept, err)
		}
	}
	// the branch stays, only its worktree is gone
	git(clone, "rev-parse", "--verify", "refs/heads/merged")
}

func TestMergedBranchesLastMerge(t *testing.T) {
	first, last := "2026-12-02T10:00:00Z", "2026-12-05T10:00:00Z"
	got := mergedBranches([]dashboardPullRequest{
		{Branch: "types", State: "merged", MergedAt: &last},
		{Branch: "types", State: "merged", MergedAt: &first},
	})
	want := map[string]time.Time{"types": time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
