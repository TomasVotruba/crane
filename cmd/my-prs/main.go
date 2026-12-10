// Command my-prs lists my pull-requests to projects in projects.json, created since 2026-12-03,
// plus those still open created in the last 3 weeks.
// Usage: go run ./cmd/my-prs [-issue N] [extra search qualifiers, e.g. is:open]
// With -issue, the list grouped by repository replaces the body of that crane issue, read fresh without the cache.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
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
	"time"
)

const (
	batchSize   = 10
	parallel    = 4
	searchLimit = 1000
	since       = "2026-12-03"
	cacheTTL    = 10 * time.Minute
	openWindow  = 21 // days back from today for still open pull-requests created before since
	issueRepo   = "TomasVotruba/crane"
)

// GraphQL search, as REST search allows only 30 requests per minute
const searchQuery = `query($q: String!, $after: String) {
	search(type: ISSUE, query: $q, first: 100, after: $after) {
		issueCount
		pageInfo { hasNextPage endCursor }
		nodes { ... on PullRequest { createdAt state mergeable url title repository { nameWithOwner } } }
	}
}`

type pullRequest struct {
	CreatedAt  string `json:"createdAt"`
	State      string `json:"state"`
	Mergeable  string `json:"mergeable"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
}

// needsRebase is true for an open pull-request that conflicts with its base branch
func (pr pullRequest) needsRebase() bool {
	return pr.State == "OPEN" && pr.Mergeable == "CONFLICTING"
}

type searchResult struct {
	IssueCount int `json:"issueCount"`
	PageInfo   struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
	Nodes []pullRequest `json:"nodes"`
}

type client struct {
	token string
	extra string
	fresh bool // skip reading the cache, so just opened pull-requests show up
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	repos, err := readRepos("projects.json")
	if err != nil {
		return err
	}

	token, err := githubToken()
	if err != nil {
		return err
	}
	issue := flag.Int("issue", 0, "crane issue number to replace with the list grouped by repository")
	flag.Parse()
	c := client{token: token, extra: strings.Join(flag.Args(), " "), fresh: *issue > 0}

	var batches [][]string
	for i := 0; i < len(repos); i += batchSize {
		batches = append(batches, repos[i:min(i+batchSize, len(repos))])
	}

	results := make([][]pullRequest, len(batches))
	errs := make([]error, len(batches))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	today := time.Now().UTC().Truncate(24 * time.Hour)
	from, err := time.Parse(time.DateOnly, since)
	if err != nil {
		return err
	}
	for i, batch := range batches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i], errs[i] = c.searchRange(batch, from, today)
			openFrom := today.AddDate(0, 0, -openWindow)
			if errs[i] != nil || !openFrom.Before(from) {
				return
			}
			open := client{token: c.token, extra: c.extra + " is:open", fresh: c.fresh}
			older, err := open.searchRange(batch, openFrom, from.AddDate(0, 0, -1))
			results[i], errs[i] = append(results[i], older...), err
		}()
	}
	wg.Wait()

	seen := map[string]bool{}
	var all []pullRequest
	for i := range batches {
		if errs[i] != nil {
			return errs[i]
		}
		for _, pr := range results[i] {
			if !seen[pr.URL] {
				seen[pr.URL] = true
				all = append(all, pr)
			}
		}
	}
	sort.Slice(all, func(a, b int) bool {
		if all[a].CreatedAt != all[b].CreatedAt {
			return all[a].CreatedAt > all[b].CreatedAt
		}
		return all[a].URL < all[b].URL
	})

	if *issue > 0 {
		return c.updateIssue(*issue, issueBody(all))
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, pr := range all {
		state := pr.State
		if pr.needsRebase() {
			state = "\033[31mREBASE\033[0m"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", pr.CreatedAt[:10], state, pr.Repository.NameWithOwner, pr.URL, pr.Title)
	}
	return w.Flush()
}

func readRepos(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var projects []struct {
		Repo string `json:"repo"`
	}
	if err := json.Unmarshal(data, &projects); err != nil {
		return nil, err
	}
	repos := make([]string, len(projects))
	for i, p := range projects {
		repos[i] = p.Repo
	}
	return repos, nil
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

// searchRange splits the date range in halves while it has more results than search returns
func (c client) searchRange(repos []string, from, to time.Time) ([]pullRequest, error) {
	q := c.query(repos, from, to)
	first, err := c.search(q, "")
	if err != nil {
		return nil, err
	}
	if first.IssueCount > searchLimit && to.After(from) {
		mid := from.Add(to.Sub(from) / 2).Truncate(24 * time.Hour)
		older, err := c.searchRange(repos, from, mid)
		if err != nil {
			return nil, err
		}
		newer, err := c.searchRange(repos, mid.AddDate(0, 0, 1), to)
		if err != nil {
			return nil, err
		}
		return append(older, newer...), nil
	}

	prs := first.Nodes
	for page := first; page.PageInfo.HasNextPage; {
		if page, err = c.search(q, page.PageInfo.EndCursor); err != nil {
			return nil, err
		}
		prs = append(prs, page.Nodes...)
	}
	return prs, nil
}

func (c client) query(repos []string, from, to time.Time) string {
	parts := []string{"is:pr", "author:@me", c.extra}
	for _, repo := range repos {
		parts = append(parts, "repo:"+repo)
	}
	parts = append(parts, fmt.Sprintf("created:%s..%s", from.Format(time.DateOnly), to.Format(time.DateOnly)))
	return strings.Join(parts, " ")
}

func (c client) search(q, after string) (searchResult, error) {
	variables := map[string]any{"q": q}
	if after != "" {
		variables["after"] = after
	}
	body, err := json.Marshal(map[string]any{"query": searchQuery, "variables": variables})
	if err != nil {
		return searchResult{}, err
	}
	data, err := c.fetch(body)
	if err != nil {
		return searchResult{}, err
	}

	var out struct {
		Data struct {
			Search searchResult `json:"search"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return searchResult{}, err
	}
	if len(out.Errors) > 0 {
		return searchResult{}, fmt.Errorf("github: %s", out.Errors[0].Message)
	}
	return out.Data.Search, nil
}

// fetch posts the GraphQL request, with responses cached on disk for cacheTTL
func (c client) fetch(body []byte) ([]byte, error) {
	sum := sha256.Sum256(body)
	cacheFile := filepath.Join(os.TempDir(), "crane-my-prs", hex.EncodeToString(sum[:])+".json")
	if info, err := os.Stat(cacheFile); err == nil && !c.fresh && time.Since(info.ModTime()) < cacheTTL {
		if data, err := os.ReadFile(cacheFile); err == nil {
			return data, nil
		}
	}

	req, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github responded %s: %s", resp.Status, data)
	}
	if bytes.Contains(data, []byte(`"errors"`)) {
		return data, nil
	}

	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o700); err == nil {
		_ = os.WriteFile(cacheFile, data, 0o600)
	}
	return data, nil
}

// issueBody groups the pull-requests by repository, all merged marked and on top, open first, then newest first, merged ones checked, closed ones left out
func issueBody(all []pullRequest) string {
	var prs []pullRequest
	for _, pr := range all {
		if pr.State != "CLOSED" {
			prs = append(prs, pr)
		}
	}
	byRepo := map[string][]pullRequest{}
	var repos []string
	for _, pr := range prs {
		name := pr.Repository.NameWithOwner
		if _, ok := byRepo[name]; !ok {
			repos = append(repos, name)
		}
		byRepo[name] = append(byRepo[name], pr)
	}
	merged, open := map[string]int{}, map[string]int{}
	for _, pr := range prs {
		switch pr.State {
		case "MERGED":
			merged[pr.Repository.NameWithOwner]++
		case "OPEN":
			open[pr.Repository.NameWithOwner]++
		}
	}
	// all merged first, then most merged, then fewest still open
	sort.Slice(repos, func(a, b int) bool {
		ra, rb := repos[a], repos[b]
		if (open[ra] == 0) != (open[rb] == 0) {
			return open[ra] == 0
		}
		if merged[ra] != merged[rb] {
			return merged[ra] > merged[rb]
		}
		if open[ra] != open[rb] {
			return open[ra] < open[rb]
		}
		return strings.ToLower(ra) < strings.ToLower(rb)
	})

	// open first within each repository, newest first otherwise
	for _, repo := range repos {
		sort.SliceStable(byRepo[repo], func(a, b int) bool {
			return byRepo[repo][a].State == "OPEN" && byRepo[repo][b].State != "OPEN"
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Merged and open pull-requests to listed projects since %s, plus open ones from the last 3 weeks, grouped by repository; ⚠️ all merged, needs more pull-requests, on top, then most merged first, then fewest open; open ones on top in each repository. Updated with `go run ./cmd/my-prs -issue N`.\n", since)
	for _, repo := range repos {
		heading := repo
		if open[repo] == 0 {
			heading += " ⚠️ needs more PRs"
		}
		fmt.Fprintf(&b, "\n## %s\n\n", heading)
		for _, pr := range byRepo[repo] {
			check := " "
			if pr.State == "MERGED" {
				check = "x"
			}
			warning := ""
			if pr.needsRebase() {
				warning = " 🔴 **needs rebase**"
			}
			fmt.Fprintf(&b, "- [%s] %s %s%s\n", check, pr.CreatedAt[:10], pr.URL, warning)
		}
	}
	return b.String()
}

func (c client) updateIssue(number int, body string) error {
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", issueRepo, number)
	req, err := http.NewRequest(http.MethodPatch, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("updating issue #%d: github responded %s: %s", number, resp.Status, data)
	}
	fmt.Printf("Updated https://github.com/%s/issues/%d\n", issueRepo, number)
	return nil
}
