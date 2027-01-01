package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const worktreesTimeout = 10 * time.Minute

type worktree struct {
	Path   string
	Branch string
}

// removeMergedWorktrees removes worktrees of the clones whose pull-request is merged, and returns their paths.
// The branch stays in the clone, so no commit is lost.
func removeMergedWorktrees(ctx context.Context, clonesDir string, projects []dashboardProject) []string {
	removed := make([][]string, len(projects))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, project := range projects {
		merged := mergedBranches(project.PullRequests)
		clone := filepath.Join(clonesDir, filepath.FromSlash(project.Repo))
		if _, err := os.Stat(filepath.Join(clone, ".git")); err != nil || len(merged) == 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			output, err := runGit(ctx, clone, "worktree", "list", "--porcelain")
			if err != nil {
				fmt.Fprintf(os.Stderr, "worktrees of %s: %v\n", project.Repo, err)
				return
			}
			for _, tree := range linkedWorktrees(output) {
				mergedAt, ok := merged[tree.Branch]
				if !ok || !isFinished(ctx, tree.Path, mergedAt) {
					continue
				}
				// without --force, git itself refuses to remove uncommitted files
				if _, err := runGit(ctx, clone, "worktree", "remove", tree.Path); err != nil {
					fmt.Fprintf(os.Stderr, "%s: %v\n", tree.Path, err)
					continue
				}
				removed[i] = append(removed[i], tree.Path)
			}
		}()
	}
	wg.Wait()

	var paths []string
	for _, group := range removed {
		paths = append(paths, group...)
	}
	return paths
}

// mergedBranches are branches with the time of their last merge, without those with an open pull-request
func mergedBranches(pullRequests []dashboardPullRequest) map[string]time.Time {
	merged := map[string]time.Time{}
	for _, pr := range pullRequests {
		if pr.State != "merged" || pr.MergedAt == nil || pr.Branch == "" {
			continue
		}
		mergedAt, err := time.Parse(time.RFC3339, *pr.MergedAt)
		if err == nil && mergedAt.After(merged[pr.Branch]) {
			merged[pr.Branch] = mergedAt
		}
	}
	for _, pr := range pullRequests {
		if pr.State == "open" {
			delete(merged, pr.Branch)
		}
	}
	return merged
}

// linkedWorktrees reads "git worktree list --porcelain", without the clone itself, locked and detached ones
func linkedWorktrees(output string) []worktree {
	var trees []worktree
	for i, block := range strings.Split(output, "\n\n") {
		var tree worktree
		locked := false
		for _, line := range strings.Split(block, "\n") {
			key, value, _ := strings.Cut(line, " ")
			switch key {
			case "worktree":
				tree.Path = value
			case "branch":
				tree.Branch = strings.TrimPrefix(value, "refs/heads/")
			case "locked":
				locked = true
			}
		}
		// the clone is always the first
		if i > 0 && !locked && tree.Branch != "" {
			trees = append(trees, tree)
		}
	}
	return trees
}

// isFinished is false with uncommitted files, or when the branch has a commit newer than the merge, so it is used again
func isFinished(ctx context.Context, path string, mergedAt time.Time) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	if status, err := runGit(ctx, path, "status", "--porcelain"); err != nil || status != "" {
		return false
	}
	output, err := runGit(ctx, path, "log", "-1", "--format=%cI")
	if err != nil {
		return false
	}
	committedAt, err := time.Parse(time.RFC3339, output)
	return err == nil && !committedAt.After(mergedAt)
}
