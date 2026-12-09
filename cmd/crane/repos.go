package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/urfave/cli/v3"
)

const (
	defaultClonesDir = "/var/www/crane-repositories"
	batchSize        = 10 // repo qualifiers per search, to stay under the search query limits
	parallel         = 4
)

const openPullRequestsQuery = `query($q: String!, $after: String) {
	search(type: ISSUE, query: $q, first: 100, after: $after) {
		pageInfo { hasNextPage endCursor }
		nodes { ... on PullRequest { repository { nameWithOwner } } }
	}
}`

type clone struct {
	Repo   string // owner/repo
	Branch string
}

func reposCommand() *cli.Command {
	return &cli.Command{
		Name:  "repos",
		Usage: "list local clones and how many of my pull-requests to each are still open",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "dir", Value: defaultClonesDir, Usage: "directory with <owner>/<repo> clones"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			clones, err := localClones(cmd.String("dir"))
			if err != nil {
				return err
			}

			token, err := githubToken()
			if err != nil {
				return err
			}
			names := make([]string, len(clones))
			for i, c := range clones {
				names[i] = c.Repo
			}
			open, err := openPullRequests(ctx, token, names)
			if err != nil {
				return err
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "REPOSITORY\tBRANCH\tOPEN PRS\tSTATUS")
			waiting := 0
			for _, c := range clones {
				status := "-"
				if open[c.Repo] > 0 {
					status = "\033[33mwaiting\033[0m"
					waiting++
				}
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\n", c.Repo, c.Branch, open[c.Repo], status)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			fmt.Printf("\n%d repositories, %d waiting on open pull-requests\n", len(clones), waiting)
			return nil
		},
	}
}

// localClones finds <owner>/<repo> clones in dir; worktrees and directories without git are skipped
func localClones(dir string) ([]clone, error) {
	gitDirs, err := filepath.Glob(filepath.Join(dir, "*", "*", ".git"))
	if err != nil {
		return nil, err
	}

	var clones []clone
	for _, gitDir := range gitDirs {
		// a worktree has a .git file, a clone has a .git directory
		if info, err := os.Stat(gitDir); err != nil || !info.IsDir() {
			continue
		}
		path := filepath.Dir(gitDir)
		branch, err := exec.Command("git", "-C", path, "branch", "--show-current").Output()
		if err != nil {
			return nil, fmt.Errorf("reading branch of %s: %w", path, err)
		}
		name := strings.TrimSpace(string(branch))
		if name == "" {
			name = "(detached)"
		}
		clones = append(clones, clone{
			Repo:   filepath.Base(filepath.Dir(path)) + "/" + filepath.Base(path),
			Branch: name,
		})
	}

	sort.Slice(clones, func(a, b int) bool {
		return strings.ToLower(clones[a].Repo) < strings.ToLower(clones[b].Repo)
	})
	return clones, nil
}

// openPullRequests counts my open pull-requests per repository
func openPullRequests(ctx context.Context, token string, repos []string) (map[string]int, error) {
	var batches [][]string
	for i := 0; i < len(repos); i += batchSize {
		batches = append(batches, repos[i:min(i+batchSize, len(repos))])
	}

	results := make([][]string, len(batches))
	errs := make([]error, len(batches))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, batch := range batches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			q := "is:pr is:open author:@me repo:" + strings.Join(batch, " repo:")
			results[i], errs[i] = searchRepositories(ctx, token, q)
		}()
	}
	wg.Wait()

	counts := map[string]int{}
	canonical := map[string]string{}
	for _, repo := range repos {
		canonical[strings.ToLower(repo)] = repo
	}
	for i := range batches {
		if errs[i] != nil {
			return nil, errs[i]
		}
		for _, name := range results[i] {
			counts[canonical[strings.ToLower(name)]]++
		}
	}
	return counts, nil
}

// searchRepositories returns the repository of each pull-request found, across all pages
func searchRepositories(ctx context.Context, token, q string) ([]string, error) {
	var names []string
	after := ""
	for {
		variables := map[string]any{"q": q}
		if after != "" {
			variables["after"] = after
		}
		body, err := json.Marshal(map[string]any{"query": openPullRequestsQuery, "variables": variables})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.github.com/graphql", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("github responded %s: %s", resp.Status, data)
		}

		var out struct {
			Data struct {
				Search struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []struct {
						Repository struct {
							NameWithOwner string `json:"nameWithOwner"`
						} `json:"repository"`
					} `json:"nodes"`
				} `json:"search"`
			} `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, err
		}
		if len(out.Errors) > 0 {
			return nil, fmt.Errorf("github: %s", out.Errors[0].Message)
		}

		for _, node := range out.Data.Search.Nodes {
			names = append(names, node.Repository.NameWithOwner)
		}
		if !out.Data.Search.PageInfo.HasNextPage {
			return names, nil
		}
		after = out.Data.Search.PageInfo.EndCursor
	}
}

func githubToken() (string, error) {
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		return token, nil
	}
	out, err := exec.Command("gh", "auth", "token").Output()
	if err != nil {
		return "", fmt.Errorf("set GITHUB_TOKEN or log in with gh: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
