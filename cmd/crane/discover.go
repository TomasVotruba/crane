package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/urfave/cli/v3"
)

// excluded by hand, see "Selection rules" in CLAUDE.md
var excludedRepos = []string{"MyIntervals/PHP-CSS-Parser", "firefly-iii/firefly-iii", "coollabsio/coolify", "glpi-project/glpi", "dreeveapp/dreeve", "chamilo/chamilo-lms", "Cacti/cacti", "vufind-org/vufind", "marko-php/marko", "pixelfed/pixelfed", "MISP/MISP", "nextcloud/server", "OpenMage/magento-lts", "pestphp/pest", "invoiceninja/invoiceninja", "guzzle/guzzle", "symfony/symfony", "symfony/symfony-docs", "symfony/ai", "symfony/ux", "flarum/framework", "pimcore/pimcore", "PHP-CS-Fixer/PHP-CS-Fixer", "phpstan/phpstan", "durable-workflow/sdk-php"}

// star ranges searched on their own, a search returns at most 1000 repositories
var starRanges = [][2]int{{20, 24}, {25, 29}, {30, 39}, {40, 49}, {50, 69}, {70, 99}, {100, 129}, {130, 179}, {180, 299}, {300, 499}, {500, 699}, {700, 999}, {1000, 1499}, {1500, 2499}, {2500, 4999}, {5000, 0}}

const repositorySearchQuery = `query($q: String!, $after: String) {
	search(type: REPOSITORY, query: $q, first: 100, after: $after) {
		repositoryCount
		pageInfo { hasNextPage endCursor }
		nodes { ... on Repository { nameWithOwner stargazerCount } }
	}
}`

type candidate struct {
	Repo   string
	Stars  int
	Merged int
}

func discoverCommand() *cli.Command {
	return &cli.Command{
		Name:  "discover",
		Usage: "list active PHP repositories not yet in projects.json",
		Flags: []cli.Flag{
			&cli.IntFlag{Name: "stars", Value: 500, Usage: "minimum stars"},
			&cli.IntFlag{Name: "merged", Value: 30, Usage: "minimum merged pull-requests in the last 30 days"},
			&cli.StringFlag{Name: "projects", Value: "projects.json", Usage: "projects already listed"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			listed, err := listedRepos(cmd.String("projects"))
			if err != nil {
				return err
			}
			token, err := githubToken()
			if err != nil {
				return err
			}

			since := time.Now().AddDate(0, 0, -30).Format("2006-01-02")
			found, err := searchPhpRepositories(ctx, token, cmd.Int("stars"), since)
			if err != nil {
				return err
			}

			unlisted := newCandidates(found, listed, 0)
			fmt.Fprintf(os.Stderr, "%d repositories found, %d not listed, counting merged pull-requests since %s\n", len(found), len(unlisted), since)

			if err := countMergedPullRequests(ctx, token, unlisted, since); err != nil {
				return err
			}
			candidates := newCandidates(unlisted, listed, cmd.Int("merged"))

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "REPOSITORY\tSTARS\tMERGED PRS 30D")
			for _, c := range candidates {
				fmt.Fprintf(w, "%s\t%d\t%d\n", c.Repo, c.Stars, c.Merged)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			fmt.Printf("\n%d new candidates\n", len(candidates))
			return nil
		},
	}
}

// newCandidates drops listed and excluded repositories and those under minMerged, most stars first
func newCandidates(found []candidate, listed map[string]bool, minMerged int) []candidate {
	skip := map[string]bool{}
	for repo := range listed {
		skip[strings.ToLower(repo)] = true
	}
	for _, repo := range excludedRepos {
		skip[strings.ToLower(repo)] = true
	}

	var out []candidate
	for _, c := range found {
		if skip[strings.ToLower(c.Repo)] || c.Merged < minMerged {
			continue
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Stars > out[b].Stars })
	return out
}

func listedRepos(path string) (map[string]bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var projects []struct {
		Repo string `json:"repo"`
	}
	if err := json.Unmarshal(data, &projects); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	listed := map[string]bool{}
	for _, p := range projects {
		listed[p.Repo] = true
	}
	return listed, nil
}

// starQuery is the repository search for one star range; high 0 means no upper bound
func starQuery(low, high int, pushedSince string) string {
	stars := fmt.Sprintf("stars:>=%d", low)
	if high > 0 {
		stars = fmt.Sprintf("stars:%d..%d", low, high)
	}
	return fmt.Sprintf("language:PHP %s pushed:>=%s fork:false archived:false", stars, pushedSince)
}

// searchPhpRepositories finds PHP repositories with minStars, pushed since the date; star ranges are searched at once
func searchPhpRepositories(ctx context.Context, token string, minStars int, since string) ([]candidate, error) {
	found := make([][]candidate, len(starRanges))
	errs := make([]error, len(starRanges))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, r := range starRanges {
		low, high := max(r[0], minStars), r[1]
		if high > 0 && high < minStars {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			found[i], errs[i] = searchStarRange(ctx, token, low, high, since)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return slices.Concat(found...), nil
}

func searchStarRange(ctx context.Context, token string, low, high int, since string) ([]candidate, error) {
	var found []candidate
	after := ""
	for {
		var out struct {
			Search struct {
				RepositoryCount int `json:"repositoryCount"`
				PageInfo        struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []struct {
					NameWithOwner  string `json:"nameWithOwner"`
					StargazerCount int    `json:"stargazerCount"`
				} `json:"nodes"`
			} `json:"search"`
		}
		variables := map[string]any{"q": starQuery(low, high, since)}
		if after != "" {
			variables["after"] = after
		}
		if err := graphql(ctx, token, repositorySearchQuery, variables, &out); err != nil {
			return nil, err
		}
		if out.Search.RepositoryCount > 1000 {
			return nil, fmt.Errorf("%d repositories with stars %d..%d, over the search limit of 1000, split the range", out.Search.RepositoryCount, low, high)
		}
		for _, n := range out.Search.Nodes {
			found = append(found, candidate{Repo: n.NameWithOwner, Stars: n.StargazerCount})
		}
		if !out.Search.PageInfo.HasNextPage {
			return found, nil
		}
		after = out.Search.PageInfo.EndCursor
	}
}

// countMergedPullRequests fills Merged, one aliased search per repository, batchSize per query
func countMergedPullRequests(ctx context.Context, token string, candidates []candidate, since string) error {
	var errs []error
	var mu sync.Mutex
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for start := 0; start < len(candidates); start += batchSize {
		batch := candidates[start:min(start+batchSize, len(candidates))]
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			var query strings.Builder
			query.WriteString("query {")
			for i, c := range batch {
				q := fmt.Sprintf("repo:%s is:pr is:merged merged:>=%s", c.Repo, since)
				fmt.Fprintf(&query, " r%d: search(type: ISSUE, query: %q, first: 0) { issueCount }", i, q)
			}
			query.WriteString(" }")

			var out map[string]struct {
				IssueCount int `json:"issueCount"`
			}
			if err := graphql(ctx, token, query.String(), nil, &out); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}
			for i := range batch {
				batch[i].Merged = out[fmt.Sprintf("r%d", i)].IssueCount
			}
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// graphql posts a query and decodes its data into out
func graphql(ctx context.Context, token, query string, variables map[string]any, out any) error {
	data, messages, err := graphqlPartial(ctx, token, query, variables)
	if err != nil {
		return err
	}
	if len(messages) > 0 {
		return fmt.Errorf("github: %s", messages[0])
	}
	return json.Unmarshal(data, out)
}

// graphqlPartial returns the data together with error messages, as aliased fields fail one by one
func graphqlPartial(ctx context.Context, token, query string, variables map[string]any) (json.RawMessage, []string, error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.github.com/graphql", bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("github responded %s: %s", resp.Status, data)
	}

	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, nil, err
	}
	messages := make([]string, len(envelope.Errors))
	for i, e := range envelope.Errors {
		messages[i] = e.Message
	}
	return envelope.Data, messages, nil
}
