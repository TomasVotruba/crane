package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/urfave/cli/v3"
)

const (
	exportAuthor = "TomasVotruba"
	exportSince  = "2026-12-03" // crane started lifting on this day
)

// exportSinceByRepo takes pull-requests to these projects from an earlier day
var exportSinceByRepo = map[string]string{
	"mautic/mautic": "2026-06-01",
}

func sinceFor(repo string) string {
	if since, ok := exportSinceByRepo[repo]; ok {
		return since
	}
	return exportSince
}

type repoBatch struct {
	since   string
	created string // search qualifier value, e.g. ">=2026-12-03" or "2026-07-01..2026-07-31"
	repos   []string
}

// monthRanges splits the days from since to now into months, the last one open-ended
func monthRanges(since string, now time.Time) []string {
	from, err := time.Parse(time.DateOnly, since)
	if err != nil {
		return []string{">=" + since}
	}
	var ranges []string
	for {
		next := time.Date(from.Year(), from.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		if next.After(now) {
			return append(ranges, ">="+from.Format(time.DateOnly))
		}
		ranges = append(ranges, from.Format(time.DateOnly)+".."+next.AddDate(0, 0, -1).Format(time.DateOnly))
		from = next
	}
}

// sinceBatches splits sorted repositories into batches of batchSize, each with one created-since day
func sinceBatches(repos []string) []repoBatch {
	bySince := map[string][]string{}
	for _, repo := range repos {
		bySince[sinceFor(repo)] = append(bySince[sinceFor(repo)], repo)
	}
	days := slices.Sorted(maps.Keys(bySince))
	var batches []repoBatch
	for _, since := range days {
		for chunk := range slices.Chunk(bySince[since], batchSize) {
			batches = append(batches, repoBatch{since: since, repos: chunk})
		}
	}
	return batches
}

const exportQuery = `query($q: String!, $after: String) {
	search(type: ISSUE, query: $q, first: 100, after: $after) {
		pageInfo { hasNextPage endCursor }
		nodes { ... on PullRequest {
			number url title body state createdAt mergedAt additions deletions changedFiles baseRefName baseRefOid
			repository { nameWithOwner }
		} }
	}
}`

// rules are named in the title or description, e.g. "ClassPropertyAssignToConstructorPromotionRector"
var ruleRegex = regexp.MustCompile(`\b[A-Z]\w+Rector\b`)

type pullRequestNode struct {
	Number       int     `json:"number"`
	URL          string  `json:"url"`
	Title        string  `json:"title"`
	Body         string  `json:"body"`
	State        string  `json:"state"`
	CreatedAt    string  `json:"createdAt"`
	MergedAt     *string `json:"mergedAt"`
	Additions    int     `json:"additions"`
	Deletions    int     `json:"deletions"`
	ChangedFiles int     `json:"changedFiles"`
	BaseRefName  string  `json:"baseRefName"`
	BaseRefOid   string  `json:"baseRefOid"`
	HeadRefName  string  `json:"headRefName"`
	Repository   struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	// the last time it was closed, read only by closedQuery
	ClosedEvents struct {
		Nodes []struct {
			Actor *struct {
				Login string `json:"login"`
			} `json:"actor"`
		} `json:"nodes"`
	} `json:"timelineItems"`
}

// closedByMe is false for a closed pull-request when a maintainer, a bot or a deleted account closed it
func (pr pullRequestNode) closedByMe() bool {
	events := pr.ClosedEvents.Nodes
	return len(events) > 0 && events[len(events)-1].Actor != nil && strings.EqualFold(events[len(events)-1].Actor.Login, exportAuthor)
}

type exportedPullRequest struct {
	Repository   string   `json:"repository"`
	Number       int      `json:"number"`
	URL          string   `json:"url"`
	Title        string   `json:"title"`
	State        string   `json:"state"`
	CreatedAt    string   `json:"created_at"`
	MergedAt     *string  `json:"merged_at"`
	Additions    int      `json:"additions"`
	Deletions    int      `json:"deletions"`
	ChangedFiles int      `json:"changed_files"`
	Rules        []string `json:"rules"`
	// only for merged ones
	AddedTypes *addedTypes `json:"added_types,omitempty"`
}

type export struct {
	Since        string                `json:"since"`
	ProjectStars map[string]int        `json:"project_stars"`
	PullRequests []exportedPullRequest `json:"pull_requests"`
}

// projectExport is one file per project, e.g. "projects/laravel-framework.json"
type projectExport struct {
	Repository string `json:"repository"`
	Stars      int    `json:"stars"`
	Since      string `json:"since"`
	projectMeasures
	PullRequests []exportedPullRequest `json:"pull_requests"`
}

// projectMeasures are only for projects with a merged pull-request
type projectMeasures struct {
	TypeCoverage *typeCoverage        `json:"type_coverage,omitempty"`
	Tools        *projectTools        `json:"tools,omitempty"`
	Dependencies *projectDependencies `json:"dependencies,omitempty"`
}

func exportCommand() *cli.Command {
	return &cli.Command{
		Name:  "export",
		Usage: "export pull-requests to JSON, one file per project, for getrector.com/open-source-crane",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "projects", Value: "projects.json", Usage: "listed projects"},
			&cli.StringFlag{Name: "output", Value: "data", Usage: "directory to write to"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			stars, err := projectStars(cmd.String("projects"))
			if err != nil {
				return err
			}
			token, err := githubToken()
			if err != nil {
				return err
			}
			nodes, err := searchPullRequests(ctx, token, exportQuery, "", stars)
			if err != nil {
				return err
			}
			if len(nodes) == 0 {
				return errors.New("no pull-requests found")
			}

			output := cmd.String("output")
			pullRequests := exportPullRequests(nodes)
			previous, err := previousProjects(output)
			if err != nil {
				return err
			}
			fillAddedTypes(ctx, token, pullRequests, knownAddedTypes(previous))
			projects := exportProjects(pullRequests, stars)
			fillMeasures(ctx, token, projects, liftedBranches(nodes), previous)
			for _, project := range projects {
				if err := writeJSON(filepath.Join(output, "projects", projectFilename(project.Repository)), project); err != nil {
					return err
				}
			}
			// all in one file, until getrector.com reads the project files
			if err := writeJSON(filepath.Join(output, "pull-requests.json"), export{Since: exportSince, ProjectStars: stars, PullRequests: pullRequests}); err != nil {
				return err
			}
			fmt.Printf("%d pull-requests to %d projects exported to %s\n", len(pullRequests), len(projects), output)
			return nil
		},
	}
}

// projectFilename turns "laravel/framework" into "laravel-framework.json"
func projectFilename(repo string) string {
	return strings.ReplaceAll(repo, "/", "-") + ".json"
}

// exportProjects groups the pull-requests by project, sorted by name; projects without any are left out
func exportProjects(pullRequests []exportedPullRequest, stars map[string]int) []projectExport {
	byRepo := map[string][]exportedPullRequest{}
	for _, pr := range pullRequests {
		byRepo[pr.Repository] = append(byRepo[pr.Repository], pr)
	}
	projects := make([]projectExport, 0, len(byRepo))
	for repo, prs := range byRepo {
		projects = append(projects, projectExport{Repository: repo, Stars: stars[repo], Since: sinceFor(repo), PullRequests: prs})
	}
	sort.Slice(projects, func(a, b int) bool { return projects[a].Repository < projects[b].Repository })
	return projects
}

func writeJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()

	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "    ")
	return encoder.Encode(value)
}

func projectStars(path string) (map[string]int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var projects []struct {
		Repo  string `json:"repo"`
		Stars int    `json:"stars"`
	}
	if err := json.Unmarshal(data, &projects); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	stars := map[string]int{}
	for _, p := range projects {
		stars[p.Repo] = p.Stars
	}
	return stars, nil
}

// searchPullRequests finds all pull-requests to the repositories, in parallel batches; qualifiers narrow the search
func searchPullRequests(ctx context.Context, token, query, qualifiers string, stars map[string]int) ([]pullRequestNode, error) {
	repos := make([]string, 0, len(stars))
	for repo := range stars {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	// search returns at most 1000 results, so earlier days are searched month by month
	var batches []repoBatch
	for _, batch := range sinceBatches(repos) {
		if batch.since == exportSince {
			batch.created = ">=" + batch.since
			batches = append(batches, batch)
			continue
		}
		for _, created := range monthRanges(batch.since, time.Now().UTC()) {
			batches = append(batches, repoBatch{since: batch.since, created: created, repos: batch.repos})
		}
	}

	results := make([][]pullRequestNode, len(batches))
	errs := make([]error, len(batches))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, batch := range batches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i], errs[i] = searchPullRequestBatch(ctx, token, query, batch.created+qualifiers, batch.repos)
		}()
	}
	wg.Wait()

	return slices.Concat(results...), errors.Join(errs...)
}

func searchPullRequestBatch(ctx context.Context, token, query, created string, repos []string) ([]pullRequestNode, error) {
	variables := map[string]any{
		"q": fmt.Sprintf("is:pr author:%s created:%s repo:%s", exportAuthor, created, strings.Join(repos, " repo:")),
	}
	var nodes []pullRequestNode
	for {
		var out struct {
			Search struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []pullRequestNode `json:"nodes"`
			} `json:"search"`
		}
		if err := graphql(ctx, token, query, variables, &out); err != nil {
			return nil, err
		}
		nodes = append(nodes, out.Search.Nodes...)
		if !out.Search.PageInfo.HasNextPage {
			return nodes, nil
		}
		variables["after"] = out.Search.PageInfo.EndCursor
	}
}

// exportPullRequests converts the pull-requests, newest first
func exportPullRequests(nodes []pullRequestNode) []exportedPullRequest {
	out := make([]exportedPullRequest, 0, len(nodes))
	for _, node := range nodes {
		rules := []string{}
		for _, rule := range ruleRegex.FindAllString(node.Title+" "+node.Body, -1) {
			if !slices.Contains(rules, rule) {
				rules = append(rules, rule)
			}
		}
		out = append(out, exportedPullRequest{
			Repository:   node.Repository.NameWithOwner,
			Number:       node.Number,
			URL:          node.URL,
			Title:        node.Title,
			State:        strings.ToLower(node.State),
			CreatedAt:    node.CreatedAt,
			MergedAt:     node.MergedAt,
			Additions:    node.Additions,
			Deletions:    node.Deletions,
			ChangedFiles: node.ChangedFiles,
			Rules:        rules,
		})
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].CreatedAt != out[b].CreatedAt {
			return out[a].CreatedAt > out[b].CreatedAt
		}
		return out[a].URL < out[b].URL
	})
	return out
}
