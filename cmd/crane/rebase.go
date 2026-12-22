package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/urfave/cli/v3"
)

const defaultAuthor = "TomasVotruba"

// codeigniter4 commits must carry my SSH signature, GitHub rebase drops it
var alwaysSkipRebase = []string{"codeigniter4/CodeIgniter4"}

// the list ends with what was rebased and what needs rebasing by hand
var rebaseStatuses = []string{"up-to-date", "skipped", "failed", "rebased", "conflict"}

var rebaseHeadings = map[string]string{"conflict": "conflict - rebase by hand"}

const authorPullRequestsQuery = `query($q: String!, $after: String) {
	search(query: $q, type: ISSUE, first: 100, after: $after) {
		pageInfo { hasNextPage endCursor }
		nodes { ... on PullRequest {
			id url mergeable baseRefName headRefName
			repository { nameWithOwner }
			headRepositoryOwner { login }
		} }
	}
}`

const updateBranchMutation = `mutation($id: ID!) {
	updatePullRequestBranch(input: {pullRequestId: $id, updateMethod: REBASE}) { pullRequest { url } }
}`

type rebaseCandidate struct {
	ID         string `json:"id"`
	URL        string `json:"url"`
	Mergeable  string `json:"mergeable"`
	Base       string `json:"baseRefName"`
	Head       string `json:"headRefName"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	HeadOwner struct {
		Login string `json:"login"`
	} `json:"headRepositoryOwner"`
}

type rebaseResult struct {
	Status string
	Repo   string
	URL    string
	Note   string
}

func rebasePrsCommand() *cli.Command {
	return &cli.Command{
		Name:      "rebase-prs",
		Usage:     "rebase open pull-requests of an author on their target branch on GitHub, skip conflicts and no-rebase projects",
		ArgsUsage: "[author]",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "preferences", Value: "preferences.json", Usage: "preferences from maintainers"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			author := cmd.Args().First()
			if author == "" {
				author = defaultAuthor
			}

			var preferences map[string]map[string]json.RawMessage
			if err := readJSON(cmd.String("preferences"), &preferences); err != nil {
				return err
			}
			skip := skipRebaseRepos(preferences)

			token, err := githubToken()
			if err != nil {
				return err
			}
			candidates, err := searchAuthorPullRequests(ctx, token, author)
			if err != nil {
				return err
			}
			if len(candidates) == 0 {
				fmt.Printf("No open pull-requests by %s\n", author)
				return nil
			}

			results := make([]rebaseResult, len(candidates))
			sem := make(chan struct{}, runtime.NumCPU())
			var wg sync.WaitGroup
			for i, pr := range candidates {
				wg.Add(1)
				go func() {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					results[i] = rebasePullRequest(ctx, token, pr, skip)
				}()
			}
			wg.Wait()

			printRebaseResults(os.Stdout, results, len(candidates))
			return nil
		},
	}
}

// skipRebaseRepos lists repositories with no_rebase or merge_only preference, lowercased
func skipRebaseRepos(preferences map[string]map[string]json.RawMessage) map[string]bool {
	skip := map[string]bool{}
	for _, repo := range alwaysSkipRebase {
		skip[strings.ToLower(repo)] = true
	}
	for repo, prefs := range preferences {
		for _, key := range []string{"no_rebase", "merge_only"} {
			value := strings.TrimSpace(string(prefs[key]))
			if value != "" && value != "null" && value != "false" {
				skip[strings.ToLower(repo)] = true
			}
		}
	}
	return skip
}

func searchAuthorPullRequests(ctx context.Context, token, author string) ([]rebaseCandidate, error) {
	var all []rebaseCandidate
	variables := map[string]any{"q": "is:pr is:open archived:false author:" + author}
	for {
		var out struct {
			Search struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []rebaseCandidate `json:"nodes"`
			} `json:"search"`
		}
		if err := graphql(ctx, token, authorPullRequestsQuery, variables, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Search.Nodes...)
		if !out.Search.PageInfo.HasNextPage {
			return all, nil
		}
		variables["after"] = out.Search.PageInfo.EndCursor
	}
}

func rebasePullRequest(ctx context.Context, token string, pr rebaseCandidate, skip map[string]bool) rebaseResult {
	result := rebaseResult{Repo: pr.Repository.NameWithOwner, URL: pr.URL}
	if skip[strings.ToLower(result.Repo)] {
		result.Status, result.Note = "skipped", "no rebase preference"
		return result
	}
	if pr.Mergeable == "CONFLICTING" {
		result.Status = "conflict"
		return result
	}

	behind := "?"
	if count, err := behindBy(ctx, token, result.Repo, pr.Base, pr.HeadOwner.Login+":"+pr.Head); err == nil {
		if count == 0 {
			result.Status = "up-to-date"
			return result
		}
		behind = fmt.Sprint(count)
	}

	var out json.RawMessage
	if err := graphql(ctx, token, updateBranchMutation, map[string]any{"id": pr.ID}, &out); err != nil {
		message := strings.TrimPrefix(err.Error(), "github: ")
		if len(message) > 120 {
			message = message[:120]
		}
		result.Status, result.Note = "failed", message
		return result
	}
	result.Status, result.Note = "rebased", fmt.Sprintf("%s commits behind %s", behind, pr.Base)
	return result
}

// behindBy counts commits of base missing in head
func behindBy(ctx context.Context, token, repo, base, head string) (int, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/compare/%s...%s", repo, base, head)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("github responded %s: %s", resp.Status, data)
	}
	var out struct {
		BehindBy int `json:"behind_by"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.BehindBy, nil
}

func printRebaseResults(w io.Writer, results []rebaseResult, total int) {
	sort.Slice(results, func(a, b int) bool {
		if results[a].Repo != results[b].Repo {
			return results[a].Repo < results[b].Repo
		}
		return results[a].URL < results[b].URL
	})

	rebasedProjects := map[string]bool{}
	rebased := 0
	for _, status := range rebaseStatuses {
		var rows []rebaseResult
		for _, r := range results {
			if r.Status == status {
				rows = append(rows, r)
			}
		}
		if len(rows) == 0 {
			continue
		}
		heading := status
		if h, ok := rebaseHeadings[status]; ok {
			heading = h
		}
		fmt.Fprintf(w, "== %s: %d\n", heading, len(rows))
		if status == "rebased" {
			rebased = len(rows)
			for _, r := range rows {
				rebasedProjects[r.Repo] = true
			}
		}
		if status == "up-to-date" {
			continue
		}
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, r := range rows {
			fmt.Fprintf(tw, "  %s\t%s\t%s\n", r.Repo, r.URL, r.Note)
		}
		tw.Flush()
	}

	fmt.Fprintf(w, "\nRebased %d of %d open pull-requests in %d projects\n", rebased, total, len(rebasedProjects))
}
