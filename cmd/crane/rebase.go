package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/urfave/cli/v3"
)

const defaultAuthor = "TomasVotruba"

// repositories never rebased, with the note shown on their skipped pull-requests
var alwaysSkipRebase = map[string]string{
	"codeigniter4/CodeIgniter4": "commits must carry my SSH signature, GitHub rebase drops it",
	"sebastianbergmann/phpunit": "maintainer asked to stop updating pull-requests, see https://github.com/sebastianbergmann/phpunit/pull/7267#issuecomment-8022211186",
}

var rebaseMarks = map[string]string{"rebased": "✓", "conflict": "✗", "up-to-date": "=", "skipped": "-", "failed": "!"}

var rebaseLabels = map[string]string{"conflict": "conflict - rebase by hand"}

const progressBarWidth = 30

// pull-requests compared in one GraphQL query, it costs 1 point
const compareBatchSize = 50

// older pull-requests are left alone
const rebaseCreatedSince = "2026-10-01"

const authorPullRequestsQuery = `query($q: String!, $after: String) {
	search(query: $q, type: ISSUE, first: 100, after: $after) {
		pageInfo { hasNextPage endCursor }
		nodes { ... on PullRequest {
			id url mergeable baseRefName headRefName headRefOid
			baseRef { target { oid } }
			commits { totalCount }
			repository { nameWithOwner sshUrl }
			headRepository { sshUrl }
			headRepositoryOwner { login }
		} }
	}
}`

const updateBranchMutation = `mutation($id: ID!) {
	updatePullRequestBranch(input: {pullRequestId: $id, updateMethod: REBASE}) { pullRequest { url } }
}`

type rebaseCandidate struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	Mergeable string `json:"mergeable"`
	Base      string `json:"baseRefName"`
	Head      string `json:"headRefName"`
	HeadOid   string `json:"headRefOid"`
	BaseRef   struct {
		Target struct {
			Oid string `json:"oid"`
		} `json:"target"`
	} `json:"baseRef"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
		SSHURL        string `json:"sshUrl"`
	} `json:"repository"`
	HeadRepository struct {
		SSHURL string `json:"sshUrl"`
	} `json:"headRepository"`
	Commits struct {
		TotalCount int `json:"totalCount"`
	} `json:"commits"`
	HeadOwner struct {
		Login string `json:"login"`
	} `json:"headRepositoryOwner"`
}

// upToDate maps pull-request ids to "head base" commit pairs found up-to-date, so unchanged ones need no compare call
type upToDate map[string]string

func (pr rebaseCandidate) commits() string {
	return pr.HeadOid + " " + pr.BaseRef.Target.Oid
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
			&cli.StringFlag{Name: "dir", Value: defaultClonesDir, Usage: "directory with <owner>/<repo> clones, for projects that need signed commits"},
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

			cacheDir, err := os.UserCacheDir()
			if err != nil {
				return err
			}
			cachePath := filepath.Join(cacheDir, "crane", "rebase.json")
			var cached upToDate
			if err := readJSON(cachePath, &cached); err != nil {
				cached = upToDate{} // missing or broken, compare again
			}

			token, err := githubToken()
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Searching open pull-requests by %s...\n", author)
			candidates, err := searchAuthorPullRequests(ctx, token, author)
			if err != nil {
				return err
			}
			if len(candidates) == 0 {
				fmt.Printf("No open pull-requests by %s\n", author)
				return nil
			}
			fmt.Fprintf(os.Stderr, "Checking %d pull-requests...\n", len(candidates))

			var toCompare []rebaseCandidate
			for _, pr := range candidates {
				_, skipped := skip[strings.ToLower(pr.Repository.NameWithOwner)]
				if !skipped && pr.Mergeable != "CONFLICTING" && cached[pr.ID] != pr.commits() {
					toCompare = append(toCompare, pr)
				}
			}
			behind := behindCounts(ctx, token, toCompare)
			for _, pr := range candidates {
				if cached[pr.ID] == pr.commits() {
					behind[pr.ID] = 0
				}
			}

			results := make([]rebaseResult, len(candidates))
			sem := make(chan struct{}, runtime.NumCPU())
			var wg sync.WaitGroup
			var mu sync.Mutex
			done := 0
			printProgress(os.Stderr, 0, len(candidates), "")
			for i, pr := range candidates {
				wg.Add(1)
				go func() {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					count, known := behind[pr.ID]
					if !known {
						count = -1
					}
					results[i] = rebasePullRequest(ctx, token, cmd.String("dir"), pr, skip, count)

					mu.Lock()
					done++
					printProgress(os.Stderr, done, len(candidates), rebaseMarks[results[i].Status]+" "+pr.URL)
					mu.Unlock()
				}()
			}
			wg.Wait()
			fmt.Fprint(os.Stderr, "\r\033[K")

			// only open pull-requests are kept, so closed ones drop out
			fresh := upToDate{}
			for i, pr := range candidates {
				if results[i].Status == "up-to-date" && pr.HeadOid != "" && pr.BaseRef.Target.Oid != "" {
					fresh[pr.ID] = pr.commits()
				}
			}
			if err := writeJSON(cachePath, fresh); err != nil {
				return err
			}

			printRebaseResults(os.Stdout, results, len(candidates))
			return nil
		},
	}
}

// skipRebaseRepos maps lowercased repositories never rebased or with no_rebase or merge_only preference to the skip note
func skipRebaseRepos(preferences map[string]map[string]json.RawMessage) map[string]string {
	skip := map[string]string{}
	for repo, note := range alwaysSkipRebase {
		skip[strings.ToLower(repo)] = note
	}
	for repo, prefs := range preferences {
		for _, key := range []string{"no_rebase", "merge_only"} {
			value := strings.TrimSpace(string(prefs[key]))
			if value != "" && value != "null" && value != "false" {
				skip[strings.ToLower(repo)] = "no rebase preference"
			}
		}
	}
	return skip
}

func searchAuthorPullRequests(ctx context.Context, token, author string) ([]rebaseCandidate, error) {
	var all []rebaseCandidate
	variables := map[string]any{"q": "is:pr is:open archived:false created:>=" + rebaseCreatedSince + " author:" + author}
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

// rebasePullRequest rebases one behind its base by the given commits, -1 when unknown
func rebasePullRequest(ctx context.Context, token, clonesDir string, pr rebaseCandidate, skip map[string]string, behindCount int) rebaseResult {
	result := rebaseResult{Repo: pr.Repository.NameWithOwner, URL: pr.URL}
	if note, ok := skip[strings.ToLower(result.Repo)]; ok {
		result.Status, result.Note = "skipped", note
		return result
	}
	if pr.Mergeable == "CONFLICTING" {
		result.Status = "conflict"
		return result
	}
	if behindCount == 0 {
		result.Status = "up-to-date"
		return result
	}
	behind := "?"
	if behindCount > 0 {
		behind = fmt.Sprint(behindCount)
	}

	signed := signedRebaseRepos[strings.ToLower(result.Repo)]
	var err error
	if signed {
		err = rebaseSigned(ctx, clonesDir, pr)
	} else {
		var out json.RawMessage
		err = graphql(ctx, token, updateBranchMutation, map[string]any{"id": pr.ID}, &out)
	}
	if errors.Is(err, errRebaseConflict) {
		result.Status = "conflict"
		return result
	}
	if err != nil {
		message := strings.TrimPrefix(err.Error(), "github: ")
		if len(message) > 120 {
			message = message[:120]
		}
		result.Status, result.Note = "failed", message
		return result
	}
	result.Status, result.Note = "rebased", fmt.Sprintf("%s commits behind %s", behind, pr.Base)
	if signed {
		result.Note += ", signed in the local clone"
	}
	return result
}

// behindCounts maps pull-request ids to commits of base missing in head, in batched GraphQL queries;
// those GitHub cannot compare, e.g. with a deleted branch, are left out
func behindCounts(ctx context.Context, token string, prs []rebaseCandidate) map[string]int {
	counts := map[string]int{}
	var mu sync.Mutex
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for start := 0; start < len(prs); start += compareBatchSize {
		batch := prs[start:min(start+compareBatchSize, len(prs))]
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			query, variables := compareQuery(batch)
			data, _, err := graphqlPartial(ctx, token, query, variables)
			if err != nil {
				return
			}
			var out map[string]*struct {
				Ref *struct {
					Compare *struct {
						BehindBy int `json:"behindBy"`
					} `json:"compare"`
				} `json:"ref"`
			}
			if json.Unmarshal(data, &out) != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for i, pr := range batch {
				if node := out[fmt.Sprintf("p%d", i)]; node != nil && node.Ref != nil && node.Ref.Compare != nil {
					counts[pr.ID] = node.Ref.Compare.BehindBy
				}
			}
		})
	}
	wg.Wait()
	return counts
}

// compareQuery compares the head of each pull-request with its base, one aliased field each
func compareQuery(prs []rebaseCandidate) (string, map[string]any) {
	var params, fields []string
	variables := map[string]any{}
	for i, pr := range prs {
		owner, name, _ := strings.Cut(pr.Repository.NameWithOwner, "/")
		variables[fmt.Sprintf("o%d", i)] = owner
		variables[fmt.Sprintf("n%d", i)] = name
		variables[fmt.Sprintf("b%d", i)] = pr.Base
		variables[fmt.Sprintf("h%d", i)] = pr.HeadOwner.Login + ":" + pr.Head
		params = append(params, fmt.Sprintf("$o%[1]d: String!, $n%[1]d: String!, $b%[1]d: String!, $h%[1]d: String!", i))
		fields = append(fields, fmt.Sprintf("p%[1]d: repository(owner: $o%[1]d, name: $n%[1]d) { ref(qualifiedName: $b%[1]d) { compare(headRef: $h%[1]d) { behindBy } } }", i))
	}
	return "query(" + strings.Join(params, ", ") + ") {\n" + strings.Join(fields, "\n") + "\n}", variables
}

// printProgress redraws one line with a bar, the count and the last finished pull-request
func printProgress(w io.Writer, done, total int, last string) {
	filled := progressBarWidth * done / total
	bar := strings.Repeat("█", filled) + strings.Repeat("░", progressBarWidth-filled)
	fmt.Fprintf(w, "\r\033[K[%s] %d/%d  %s", bar, done, total, last)
}

// printRebaseResults lists pull-requests one by one, grouped by project, with a mark of their status
func printRebaseResults(w io.Writer, results []rebaseResult, total int) {
	sort.Slice(results, func(a, b int) bool {
		if results[a].Repo != results[b].Repo {
			return results[a].Repo < results[b].Repo
		}
		return results[a].URL < results[b].URL
	})

	rebasedProjects := map[string]bool{}
	rebased, conflicts := 0, 0
	width := 0
	for _, r := range results {
		width = max(width, len(r.URL))
	}
	for i, r := range results {
		if i == 0 || results[i-1].Repo != r.Repo {
			fmt.Fprintln(w, r.Repo)
		}
		label := r.Status
		if l, ok := rebaseLabels[r.Status]; ok {
			label = l
		}
		if r.Note != "" {
			label += ", " + r.Note
		}
		fmt.Fprintf(w, "  %s %-*s  %s\n", rebaseMarks[r.Status], width, r.URL, label)

		switch r.Status {
		case "rebased":
			rebased++
			rebasedProjects[r.Repo] = true
		case "conflict":
			conflicts++
		}
	}

	fmt.Fprintf(w, "\nRebased %d of %d open pull-requests in %d projects, %d with a conflict\n", rebased, total, len(rebasedProjects), conflicts)
}
