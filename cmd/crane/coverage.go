package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// typeCoverage compares a project before the first merged pull-request and now
type typeCoverage struct {
	Start measuredTypes `json:"start"`
	Now   measuredTypes `json:"now"`
}

// measuredTypes counts properties, returns, params and closures of all PHP files at a commit
type measuredTypes struct {
	Commit string `json:"commit"`
	Typed  int    `json:"typed"`
	Total  int    `json:"total"`
}

// liftedBranch is the branch most merged pull-requests of a project went to
type liftedBranch struct {
	Name        string
	StartCommit string // right before the first merged pull-request
}

func liftedBranches(nodes []pullRequestNode) map[string]liftedBranch {
	type branchKey struct{ repo, name string }
	counts := map[branchKey]int{}
	first := map[branchKey]pullRequestNode{}
	for _, node := range nodes {
		if node.MergedAt == nil {
			continue
		}
		key := branchKey{node.Repository.NameWithOwner, node.BaseRefName}
		counts[key]++
		if known, ok := first[key]; !ok || *node.MergedAt < *known.MergedAt {
			first[key] = node
		}
	}

	branches := map[string]liftedBranch{}
	for key, count := range counts {
		current, ok := branches[key.repo]
		currentCount := counts[branchKey{key.repo, current.Name}]
		if !ok || count > currentCount || count == currentCount && key.name < current.Name {
			branches[key.repo] = liftedBranch{Name: key.name, StartCommit: first[key].BaseRefOid}
		}
	}
	return branches
}

// fillMeasures adds type coverage, used tools and dependencies of projects in parallel; commits measured in the previous export are reused.
// A failed project keeps its previous values.
func fillMeasures(ctx context.Context, token string, projects []projectExport, branches map[string]liftedBranch, previous []projectExport) {
	known := map[string]projectExport{}
	for _, project := range previous {
		known[project.Repository] = project
	}

	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range projects {
		project := &projects[i]
		branch, ok := branches[project.Repository]
		if !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			knownProject := known[project.Repository]
			measures, err := measureProject(ctx, token, project.Repository, branch, knownProject)
			if err != nil {
				fmt.Fprintf(os.Stderr, "measures of %s skipped: %s\n", project.Repository, err)
				measures = knownProject.projectMeasures
			}
			project.projectMeasures = measures
		}()
	}
	wg.Wait()
}

func measureProject(ctx context.Context, token, repo string, branch liftedBranch, known projectExport) (projectMeasures, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	head, err := fetchHeadCommit(ctx, token, repo, branch.Name)
	if err != nil {
		return projectMeasures{}, err
	}

	var start measuredTypes
	if known.TypeCoverage != nil && known.TypeCoverage.Start.Commit == branch.StartCommit {
		start = known.TypeCoverage.Start
	} else if start, err = measureStart(ctx, repo, branch.StartCommit); err != nil {
		return projectMeasures{}, err
	}

	// PHPStan level and baseline were added later, measure again those without both
	knownPHPStan := known.Tools != nil && (known.Tools.PHPStan == nil || known.Tools.PHPStan.Level != "" || known.Tools.PHPStan.Baseline != nil)
	// the split to src and dev dependencies was added later too
	knownDependencies := known.Dependencies != nil && known.Dependencies.Dev != nil
	if known.TypeCoverage != nil && known.TypeCoverage.Now.Commit == head && knownPHPStan && knownDependencies {
		measures := known.projectMeasures
		measures.TypeCoverage = &typeCoverage{Start: start, Now: known.TypeCoverage.Now}
		return measures, nil
	}

	dir, err := checkoutCommit(ctx, repo, head)
	if err != nil {
		return projectMeasures{}, err
	}
	defer os.RemoveAll(dir)

	now, err := measureTypes(dir, head)
	if err != nil {
		return projectMeasures{}, err
	}
	tools := detectTools(dir)
	dependencies, err := measureDependencies(ctx, dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dependencies of %s skipped: %s\n", repo, err)
		dependencies = known.Dependencies
	}
	return projectMeasures{TypeCoverage: &typeCoverage{Start: start, Now: now}, Tools: &tools, Dependencies: dependencies}, nil
}

func measureStart(ctx context.Context, repo, commit string) (measuredTypes, error) {
	dir, err := checkoutCommit(ctx, repo, commit)
	if err != nil {
		return measuredTypes{}, err
	}
	defer os.RemoveAll(dir)
	return measureTypes(dir, commit)
}

func measureTypes(dir, commit string) (measuredTypes, error) {
	typed, total, err := measureDirectory(dir)
	return measuredTypes{Commit: commit, Typed: typed, Total: total}, err
}

func fetchHeadCommit(ctx context.Context, token, repo, branch string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://api.github.com/repos/%s/commits/%s", repo, branch), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github.sha")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New(res.Status)
	}
	sha, err := io.ReadAll(res.Body)
	return string(sha), err
}

// checkoutCommit reads files from git, as GitHub archives leave out "export-ignore" paths, mostly tests.
// The caller removes the returned directory.
func checkoutCommit(ctx context.Context, repo, commit string) (string, error) {
	dir, err := os.MkdirTemp("", "crane-")
	if err != nil {
		return "", err
	}

	for _, args := range [][]string{
		{"init", "-q"},
		{"fetch", "-q", "--depth", "1", "https://github.com/" + repo + ".git", commit},
		{"checkout", "-q", "FETCH_HEAD"},
	} {
		if output, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			os.RemoveAll(dir)
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, output)
		}
	}
	return dir, nil
}

// measureDirectory counts types in all PHP files, except vendor
func measureDirectory(dir string) (typed, total int, err error) {
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == "vendor" || entry.Name() == ".git") {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() || filepath.Ext(path) != ".php" {
			return nil
		}
		code, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		types, possible := countTypePositions(string(code))
		typed += types.sum()
		total += possible.sum()
		return nil
	})
	return typed, total, err
}
