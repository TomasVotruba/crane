package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urfave/cli/v3"
)

const (
	dashboardTTL     = 5 * time.Minute
	dashboardTimeout = 2 * time.Minute
	openWindowDays   = 21 // open pull-requests created before exportSince are included this many days back
)

// review details are needed only for open pull-requests, the rest comes from the export query
const openDetailsQuery = `query($q: String!, $after: String) {
	search(type: ISSUE, query: $q, first: 50, after: $after) {
		pageInfo { hasNextPage endCursor }
		nodes { ... on PullRequest {
			number url title state createdAt isDraft mergeable
			repository { nameWithOwner }
			comments(last: 20) { nodes { createdAt author { login __typename } } }
			reviews(last: 20) { nodes { state body submittedAt author { login __typename } } }
			commits(last: 1) { nodes { commit { committedDate statusCheckRollup { state } } } }
		} }
	}
}`

// checks are read only for pull-requests with a failing one; big projects have more than 100 of them
const checksQuery = `query($url: URI!, $after: String) {
	resource(url: $url) { ... on PullRequest {
		commits(last: 1) { nodes { commit { statusCheckRollup { contexts(first: 100, after: $after) {
			pageInfo { hasNextPage endCursor }
			nodes {
				... on CheckRun { name conclusion checkSuite { app { slug } } }
				... on StatusContext { context state }
			}
		} } } } }
	} }
}`

// reportApps post reports on the code, they do not test it
var reportApps = []string{"codecov", "sonarqubecloud"}

// reportChecks fail without a mistake in the pull-request. Do not match any "coverage" here,
// e.g. the "Code Coverage" job of phpunit runs the tests and fails with them.
var reportChecks = regexp.MustCompile(`(?i)^(codecov|coverage)/|\b(composer|npm) audit\b` +
	`|^Mutation Testing Code Review Annotations|^Annotations Status$` + // infection, untested changed lines
	`|^Detect API Changes$` + // humhub, the review bot cannot comment on pull-requests from forks
	`|^Release readiness$`) // OpnForm, only sums up the other jobs

//go:embed serve.html
var dashboardPage []byte

type actor struct {
	Login string `json:"login"`
	Type  string `json:"__typename"`
}

// isMaintainer is true for people other than me
func (a actor) isMaintainer() bool {
	return a.Type == "User" && a.Login != exportAuthor && a.Login != "CLAassistant"
}

type openPullRequest struct {
	pullRequestNode
	IsDraft   bool   `json:"isDraft"`
	Mergeable string `json:"mergeable"`
	// names of failing checks, filled only when ci() is failing
	failedChecks  []string
	ignoredChecks []string
	Comments      struct {
		Nodes []struct {
			CreatedAt string `json:"createdAt"`
			Author    actor  `json:"author"`
		} `json:"nodes"`
	} `json:"comments"`
	Reviews struct {
		Nodes []struct {
			State       string `json:"state"`
			Body        string `json:"body"`
			SubmittedAt string `json:"submittedAt"`
			Author      actor  `json:"author"`
		} `json:"nodes"`
	} `json:"reviews"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				CommittedDate     string `json:"committedDate"`
				StatusCheckRollup *struct {
					State string `json:"state"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

// ci is the state of the last commit, empty without any checks
func (pr openPullRequest) ci() string {
	if len(pr.Commits.Nodes) == 0 || pr.Commits.Nodes[0].Commit.StatusCheckRollup == nil {
		return ""
	}
	return strings.ToLower(pr.Commits.Nodes[0].Commit.StatusCheckRollup.State)
}

func (pr openPullRequest) ciFailing() bool {
	return pr.ci() == "failure" || pr.ci() == "error"
}

// feedback is "changes requested" or "new comment" when a maintainer wrote after my last commit, comment or review
func (pr openPullRequest) feedback() string {
	answeredAt := ""
	if len(pr.Commits.Nodes) > 0 {
		answeredAt = pr.Commits.Nodes[0].Commit.CommittedDate
	}
	// dates are all in UTC in the same format, so they compare as strings
	for _, comment := range pr.Comments.Nodes {
		if comment.Author.Login == exportAuthor {
			answeredAt = max(answeredAt, comment.CreatedAt)
		}
	}
	for _, review := range pr.Reviews.Nodes {
		if review.Author.Login == exportAuthor {
			answeredAt = max(answeredAt, review.SubmittedAt)
		}
	}

	feedback := ""
	for _, comment := range pr.Comments.Nodes {
		if comment.Author.isMaintainer() && comment.CreatedAt > answeredAt {
			feedback = "new comment"
		}
	}
	for _, review := range pr.Reviews.Nodes {
		if !review.Author.isMaintainer() || review.SubmittedAt <= answeredAt {
			continue
		}
		if review.State == "CHANGES_REQUESTED" {
			return "changes requested"
		}
		if review.State == "COMMENTED" || review.Body != "" {
			feedback = "new comment"
		}
	}
	return feedback
}

// actions lists what I should do next on the pull-request
func (pr openPullRequest) actions(noRebase bool) []string {
	actions := []string{}
	if feedback := pr.feedback(); feedback != "" {
		actions = append(actions, feedback)
	}
	if pr.Mergeable == "CONFLICTING" && !noRebase {
		actions = append(actions, "conflict")
	}
	if pr.ciFailing() && (len(pr.failedChecks) > 0 || len(pr.ignoredChecks) == 0) {
		actions = append(actions, "CI failing")
	}
	return actions
}

type dashboardPullRequest struct {
	Number    int      `json:"number"`
	URL       string   `json:"url"`
	Title     string   `json:"title"`
	State     string   `json:"state"`
	CreatedAt string   `json:"created_at"`
	MergedAt  *string  `json:"merged_at"`
	Draft     bool     `json:"draft"`
	CI        string   `json:"ci"`
	Conflict  bool     `json:"conflict"`
	Actions   []string `json:"actions"`
	// failing checks, those that only report on the code are ignored
	FailedChecks  []string `json:"failed_checks,omitempty"`
	IgnoredChecks []string `json:"ignored_checks,omitempty"`
}

type dashboardProject struct {
	listedProject
	Preferences  map[string]json.RawMessage `json:"preferences"`
	NoNewPRs     bool                       `json:"no_new_prs"`
	Merged       int                        `json:"merged"`
	Open         int                        `json:"open"`
	Closed       int                        `json:"closed"`
	LastMergedAt string                     `json:"last_merged_at"`
	PullRequests []dashboardPullRequest     `json:"pull_requests"`
}

type dashboard struct {
	UpdatedAt time.Time          `json:"updated_at"`
	Since     string             `json:"since"`
	Projects  []dashboardProject `json:"projects"`
}

// listedProject is the part of projects.json shown in the dashboard
type listedProject struct {
	Repo         string          `json:"repo"`
	Stars        int             `json:"stars"`
	MergedPRs30d int             `json:"merged_prs_30d"`
	MinPHP       *string         `json:"min_php"`
	Rector       json.RawMessage `json:"rector"`
	UsageScore   *int            `json:"usage_score"`
}

func serveCommand() *cli.Command {
	return &cli.Command{
		Name:  "serve",
		Usage: "show projects and my pull-requests in the browser, on this computer only",
		Flags: []cli.Flag{
			&cli.IntFlag{Name: "port", Value: 8090, Usage: "port on 127.0.0.1"},
			&cli.StringFlag{Name: "projects", Value: "projects.json", Usage: "listed projects"},
			&cli.StringFlag{Name: "preferences", Value: "preferences.json", Usage: "preferences from maintainers"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			token, err := githubToken()
			if err != nil {
				return err
			}
			load := func(ctx context.Context) (dashboard, error) {
				return loadDashboard(ctx, token, cmd.String("projects"), cmd.String("preferences"))
			}
			listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cmd.Int("port"))))
			if err != nil {
				return err
			}
			fmt.Printf("Open http://%s\n", listener.Addr())
			return http.Serve(listener, dashboardHandler(load))
		},
	}
}

// dashboardHandler serves the page and its data, kept in memory for dashboardTTL; ?fresh=1 skips it
func dashboardHandler(load func(context.Context) (dashboard, error)) http.Handler {
	var mu sync.Mutex
	var current dashboard

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(dashboardPage)
	})
	mux.HandleFunc("GET /data.json", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Query().Has("fresh") || time.Since(current.UpdatedAt) > dashboardTTL {
			ctx, cancel := context.WithTimeout(r.Context(), dashboardTimeout)
			defer cancel()
			loaded, err := load(ctx)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			current = loaded
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(current)
	})
	return mux
}

func loadDashboard(ctx context.Context, token, projectsPath, preferencesPath string) (dashboard, error) {
	var projects []listedProject
	if err := readJSON(projectsPath, &projects); err != nil {
		return dashboard{}, err
	}
	var preferences map[string]map[string]json.RawMessage
	if err := readJSON(preferencesPath, &preferences); err != nil {
		return dashboard{}, err
	}
	stars := map[string]int{}
	for _, p := range projects {
		stars[p.Repo] = p.Stars
	}

	var all []pullRequestNode
	var open []openPullRequest
	var allErr, openErr error
	now := time.Now().UTC()
	var wg sync.WaitGroup
	wg.Go(func() { all, allErr = searchPullRequests(ctx, token, stars) })
	wg.Go(func() { open, openErr = searchOpenPullRequests(ctx, token, projects, now) })
	wg.Wait()
	if err := errors.Join(allErr, openErr); err != nil {
		return dashboard{}, err
	}

	built, err := buildProjects(projects, preferences, all, open, now)
	return dashboard{UpdatedAt: now, Since: exportSince, Projects: built}, err
}

func readJSON(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// searchOpenPullRequests finds my open pull-requests with their reviews and CI, in parallel batches
func searchOpenPullRequests(ctx context.Context, token string, projects []listedProject, now time.Time) ([]openPullRequest, error) {
	from := min(exportSince, now.AddDate(0, 0, -openWindowDays).Format(time.DateOnly))
	batches := slices.Collect(slices.Chunk(projects, batchSize))
	results := make([][]openPullRequest, len(batches))
	errs := make([]error, len(batches))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, batch := range batches {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			q := fmt.Sprintf("is:pr is:open author:%s created:>=%s", exportAuthor, from)
			for _, p := range batch {
				q += " repo:" + p.Repo
			}
			results[i], errs[i] = searchOpenBatch(ctx, token, q)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	open := slices.Concat(results...)
	return open, fillFailedChecks(ctx, token, open)
}

// fillFailedChecks reads names of failing checks, in parallel
func fillFailedChecks(ctx context.Context, token string, open []openPullRequest) error {
	errs := make([]error, len(open))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range open {
		if !open[i].ciFailing() {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			checks, err := fetchChecks(ctx, token, open[i].URL)
			open[i].failedChecks, open[i].ignoredChecks = splitFailedChecks(checks)
			errs[i] = err
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// check is a CheckRun with name and conclusion, or an older StatusContext with context and state
type check struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	CheckSuite struct {
		App struct {
			Slug string `json:"slug"`
		} `json:"app"`
	} `json:"checkSuite"`
	Context string `json:"context"`
	State   string `json:"state"`
}

func fetchChecks(ctx context.Context, token, url string) ([]check, error) {
	variables := map[string]any{"url": url}
	var checks []check
	for {
		var out struct {
			Resource struct {
				Commits struct {
					Nodes []struct {
						Commit struct {
							StatusCheckRollup struct {
								Contexts struct {
									PageInfo struct {
										HasNextPage bool   `json:"hasNextPage"`
										EndCursor   string `json:"endCursor"`
									} `json:"pageInfo"`
									Nodes []check `json:"nodes"`
								} `json:"contexts"`
							} `json:"statusCheckRollup"`
						} `json:"commit"`
					} `json:"nodes"`
				} `json:"commits"`
			} `json:"resource"`
		}
		if err := graphql(ctx, token, checksQuery, variables, &out); err != nil {
			return nil, err
		}
		if len(out.Resource.Commits.Nodes) == 0 {
			return checks, nil
		}
		contexts := out.Resource.Commits.Nodes[0].Commit.StatusCheckRollup.Contexts
		checks = append(checks, contexts.Nodes...)
		if !contexts.PageInfo.HasNextPage {
			return checks, nil
		}
		variables["after"] = contexts.PageInfo.EndCursor
	}
}

// splitFailedChecks returns sorted names of failing checks, apart from those that only report on the code
func splitFailedChecks(checks []check) (failed, ignored []string) {
	for _, c := range checks {
		switch c.Conclusion + c.State {
		case "FAILURE", "ERROR", "TIMED_OUT", "CANCELLED", "STARTUP_FAILURE", "ACTION_REQUIRED":
		default:
			continue
		}
		name := c.Name + c.Context
		if slices.Contains(reportApps, c.CheckSuite.App.Slug) || reportChecks.MatchString(name) {
			ignored = append(ignored, name)
		} else {
			failed = append(failed, name)
		}
	}
	slices.Sort(failed)
	slices.Sort(ignored)
	return slices.Compact(failed), slices.Compact(ignored)
}

func searchOpenBatch(ctx context.Context, token, q string) ([]openPullRequest, error) {
	variables := map[string]any{"q": q}
	var nodes []openPullRequest
	for {
		var out struct {
			Search struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []openPullRequest `json:"nodes"`
			} `json:"search"`
		}
		if err := graphql(ctx, token, openDetailsQuery, variables, &out); err != nil {
			return nil, err
		}
		nodes = append(nodes, out.Search.Nodes...)
		if !out.Search.PageInfo.HasNextPage {
			return nodes, nil
		}
		variables["after"] = out.Search.PageInfo.EndCursor
	}
}

// buildProjects joins listed projects with their preferences and pull-requests, newest first
func buildProjects(projects []listedProject, preferences map[string]map[string]json.RawMessage, all []pullRequestNode, open []openPullRequest, now time.Time) ([]dashboardProject, error) {
	// GitHub may return a different letter case than projects.json
	byRepo := map[string][]dashboardPullRequest{}
	seen := map[string]bool{}
	for _, pr := range open {
		repo := strings.ToLower(pr.Repository.NameWithOwner)
		_, noRebase := preferences[pr.Repository.NameWithOwner]["no_rebase"]
		seen[pr.URL] = true
		byRepo[repo] = append(byRepo[repo], dashboardPullRequest{
			Number: pr.Number, URL: pr.URL, Title: pr.Title, State: "open", CreatedAt: pr.CreatedAt,
			Draft: pr.IsDraft, CI: pr.ci(), Conflict: pr.Mergeable == "CONFLICTING", Actions: pr.actions(noRebase),
			FailedChecks: pr.failedChecks, IgnoredChecks: pr.ignoredChecks,
		})
	}
	for _, pr := range all {
		if seen[pr.URL] {
			continue
		}
		repo := strings.ToLower(pr.Repository.NameWithOwner)
		byRepo[repo] = append(byRepo[repo], dashboardPullRequest{
			Number: pr.Number, URL: pr.URL, Title: pr.Title, State: strings.ToLower(pr.State),
			CreatedAt: pr.CreatedAt, MergedAt: pr.MergedAt, Actions: []string{},
		})
	}

	built := make([]dashboardProject, 0, len(projects))
	for _, listed := range projects {
		project := dashboardProject{listedProject: listed, Preferences: preferences[listed.Repo], PullRequests: byRepo[strings.ToLower(listed.Repo)]}
		if project.PullRequests == nil {
			project.PullRequests = []dashboardPullRequest{}
		}
		if raw, found := project.Preferences["no_new_prs"]; found {
			var pause struct {
				Until string `json:"until"`
			}
			if err := json.Unmarshal(raw, &pause); err != nil {
				return nil, fmt.Errorf("no_new_prs of %s: %w", listed.Repo, err)
			}
			project.NoNewPRs = now.Format("2006-01") < pause.Until
		}
		for _, pr := range project.PullRequests {
			switch pr.State {
			case "open":
				project.Open++
			case "merged":
				project.Merged++
				if pr.MergedAt != nil {
					project.LastMergedAt = max(project.LastMergedAt, *pr.MergedAt)
				}
			default:
				project.Closed++
			}
		}
		sort.SliceStable(project.PullRequests, func(a, b int) bool {
			return project.PullRequests[a].CreatedAt > project.PullRequests[b].CreatedAt
		})
		built = append(built, project)
	}
	return built, nil
}
