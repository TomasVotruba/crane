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
	"path/filepath"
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
	refreshRetry     = time.Minute // pause after a failed refresh
	openWindowDays   = 21          // open pull-requests created before exportSince are included this many days back
)

// dashboardQuery has only what the dashboard shows, without the body and sizes of the export it loads faster
const dashboardQuery = `query($q: String!, $after: String) {
	search(type: ISSUE, query: $q, first: 100, after: $after) {
		pageInfo { hasNextPage endCursor }
		nodes { ... on PullRequest {
			number url title state createdAt mergedAt headRefName
			repository { nameWithOwner }
		} }
	}
}`

// closedQuery reads who closed the pull-requests; apart from dashboardQuery, as it is slow for all of them
const closedQuery = `query($q: String!, $after: String) {
	search(type: ISSUE, query: $q, first: 100, after: $after) {
		pageInfo { hasNextPage endCursor }
		nodes { ... on PullRequest {
			url
			timelineItems(itemTypes: [CLOSED_EVENT], last: 1) { nodes { ... on ClosedEvent { actor { login } } } }
		} }
	}
}`

// review details are needed only for open pull-requests, the rest comes from the export query
const openDetailsQuery = `query($q: String!, $after: String) {
	search(type: ISSUE, query: $q, first: 50, after: $after) {
		pageInfo { hasNextPage endCursor }
		nodes { ... on PullRequest {
			number url title state createdAt isDraft mergeable headRefName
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

// reportChecks are not a reason to change the pull-request. Any coverage is ignored,
// even a job that runs the tests for it, as other jobs run the same tests.
var reportChecks = regexp.MustCompile(`(?i)coverage|^codecov/|\b(composer|npm)[ -]audit\b` +
	`|^Mutation Testing Code Review Annotations|^Annotations Status$` + // infection, untested changed lines
	`|^Detect API Changes$` + // humhub, the review bot cannot comment on pull-requests from forks
	`|^Release readiness$`) // OpnForm, only sums up the other jobs

//go:embed serve.html
var dashboardPage []byte

// leakedClasses are counts of unused classes per project, measured by hand with class-leak on the base branch, without tests
//
//go:embed leaked-classes.json
var leakedClasses json.RawMessage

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
		actions = append(actions, "needs rebase")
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
	Branch    string   `json:"branch"`
	State     string   `json:"state"`
	CreatedAt string   `json:"created_at"`
	MergedAt  *string  `json:"merged_at"`
	Draft     bool     `json:"draft"`
	CI        string   `json:"ci"`
	Conflict  bool     `json:"conflict"`
	Actions   []string `json:"actions"`
	// GitHub has not checked for conflicts yet, so conflict false says nothing
	ConflictUnknown bool `json:"conflict_unknown,omitempty"`
	// failing checks, those that only report on the code are ignored
	FailedChecks  []string `json:"failed_checks,omitempty"`
	IgnoredChecks []string `json:"ignored_checks,omitempty"`
}

type dashboardProject struct {
	listedProject
	Preferences    map[string]json.RawMessage `json:"preferences"`
	CanTakeNext    bool                       `json:"can_take_next"` // no open pull-request and not paused by no_new_prs or avoid
	Paused         bool                       `json:"paused"`        // by no_new_prs or avoid
	Favorite       bool                       `json:"favorite"`      // starred on the page, set only in responses
	Merged         int                        `json:"merged"`
	Open           int                        `json:"open"`
	OpenOver6h     int                        `json:"open_over_6h"` // out of open, those created more than 6 hours ago, see isFull
	Closed         int                        `json:"closed"`
	ClosedByOthers int                        `json:"closed_by_others"` // out of closed, those not closed by me
	Karma          int                        `json:"karma"`            // 0-20, see projectKarma
	LastMergedAt   string                     `json:"last_merged_at"`
	PullRequests   []dashboardPullRequest     `json:"pull_requests"`
	OldConfigs     []oldConfig                `json:"old_configs"` // set only in /data.json, null when the clone was not read yet, see addOldConfigs
	UsesRector     *bool                      `json:"uses_rector"` // set only in /data.json, null when the project was not scanned yet, see addTools
}

type dashboard struct {
	UpdatedAt time.Time          `json:"updated_at"`
	Since     string             `json:"since"`
	Projects  []dashboardProject `json:"projects"`
	// set only in responses, when the data is shown before a refresh ends
	Refreshing   bool     `json:"refreshing,omitempty"`
	RefreshError string   `json:"refresh_error,omitempty"`
	Checked      []string `json:"checked,omitempty"` // "Needs action" items hidden on the homepage, the url and actionKey
	// pull-requests to make next, see pickSuggestions
	Suggestions   []suggestion    `json:"suggestions,omitempty"`
	Scanning      bool            `json:"scanning,omitempty"`       // clones are scanned for suggestions now
	AgentRuns     []agentRun      `json:"agent_runs,omitempty"`     // every click on a suggestion, the oldest first
	LeakedClasses json.RawMessage `json:"leaked_classes,omitempty"` // set only in responses
}

// listedProject is the part of projects.json shown in the dashboard
type listedProject struct {
	Repo         string               `json:"repo"`
	Stars        int                  `json:"stars"`
	MergedPRs30d int                  `json:"merged_prs_30d"`
	Package      string               `json:"package"`       // on Packagist, not in projects.json
	Downloads30d *int                 `json:"downloads_30d"` // from Packagist, not in projects.json
	PHPStan      *usedTool            `json:"phpstan"`       // from the export or the daily scan, not in projects.json
	Dependencies *projectDependencies `json:"dependencies"`  // from the export, not in projects.json
	CIMinutes    *float64             `json:"ci_minutes"`    // from GitHub Actions, not in projects.json
	MinPHP       *string              `json:"min_php"`
	Rector       json.RawMessage      `json:"rector"`
	UsageScore   *int                 `json:"usage_score"`
	Avoid        json.RawMessage      `json:"avoid,omitempty"` // reason and source, no new pull-requests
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
			dropDeadConnections(http.DefaultTransport.(*http.Transport), 15*time.Second)
			token, err := githubToken()
			if err != nil {
				return err
			}
			cacheDir, err := os.UserCacheDir()
			if err != nil {
				return err
			}
			var cleaning sync.Mutex
			load := func(ctx context.Context) (dashboard, error) {
				loaded, err := loadDashboard(ctx, token, cmd.String("projects"), cmd.String("preferences"), filepath.Join(cacheDir, "crane"))
				// in the background, so the page does not wait; skipped when the previous one still runs
				if err == nil && cleaning.TryLock() {
					go func() {
						defer cleaning.Unlock()
						ctx, cancel := context.WithTimeout(context.Background(), worktreesTimeout)
						defer cancel()
						for _, path := range removeMergedWorktrees(ctx, defaultClonesDir, loaded.Projects) {
							fmt.Printf("Removed worktree %s, its pull-request is merged\n", path)
						}
					}()
				}
				return loaded, err
			}
			db, err := openStore(filepath.Join(cacheDir, "crane", "crane.db"))
			if err != nil {
				return err
			}
			defer db.Close()
			cache := newDashboardCache(db, load)
			listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cmd.Int("port"))))
			if err != nil {
				return err
			}
			fmt.Printf("Open http://%s\n", listener.Addr())
			watcher := newCIWatcher(func(ctx context.Context, urls []string, previous map[string]ciResult) (map[string]ciResult, error) {
				return fetchCI(ctx, token, urls, previous)
			})
			go watcher.run(ctx, waitPoll)
			suggester := newSuggester(filepath.Join(cacheDir, "crane"), defaultClonesDir, db)
			if err := suggester.adoptRuns(); err != nil {
				return err
			}
			mux := dashboardHandler(cache, suggester)
			mux.HandleFunc("GET /wait", waitHandler(watcher))
			return http.Serve(listener, mux)
		},
	}
}

// dashboardCache keeps the last data in memory and in SQLite, so the page shows it at once, also after a restart
type dashboardCache struct {
	load  func(context.Context) (dashboard, error)
	store *store

	mu        sync.Mutex
	current   dashboard
	triedAt   time.Time
	lastErr   error
	refreshed chan struct{} // closed when the running refresh ends, nil when none runs
}

func newDashboardCache(store *store, load func(context.Context) (dashboard, error)) *dashboardCache {
	c := &dashboardCache{load: load, store: store}
	// broken data only means there is nothing to show at once
	current, err := store.loadDashboard()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	c.current = current
	return c
}

// uniqueErrors keeps each message once, as every batch of repositories fails with the same one
func uniqueErrors(err error) error {
	if err == nil {
		return nil
	}
	var lines []string
	for line := range strings.SplitSeq(err.Error(), "\n") {
		if !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	return errors.New(strings.Join(lines, "\n"))
}

// dropDeadConnections closes a connection to GitHub that does not answer a ping, e.g. after the laptop slept;
// otherwise all requests share it and time out until the system gives up on it
func dropDeadConnections(transport *http.Transport, timeout time.Duration) {
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: timeout, PingTimeout: timeout}
}

// refresh starts reading GitHub, or joins the refresh that already runs
func (c *dashboardCache) refresh() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refreshed != nil {
		return c.refreshed
	}
	done := make(chan struct{})
	c.refreshed = done
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), dashboardTimeout)
		defer cancel()
		loaded, err := c.load(ctx)
		if err == nil {
			if saveErr := c.store.saveDashboard(loaded); saveErr != nil {
				fmt.Fprintln(os.Stderr, saveErr)
			}
		}

		c.mu.Lock()
		defer c.mu.Unlock()
		if err == nil {
			c.current = loaded
		}
		c.lastErr = uniqueErrors(err)
		c.triedAt = time.Now()
		c.refreshed = nil
	}()
	return done
}

// latest waits for GitHub when the data is older than dashboardTTL, or always with fresh
func (c *dashboardCache) latest(ctx context.Context, fresh bool) (dashboard, error) {
	c.mu.Lock()
	current := c.current
	c.mu.Unlock()
	if !fresh && time.Since(current.UpdatedAt) <= dashboardTTL {
		return c.withFavorites(current)
	}
	select {
	case <-c.refresh():
	case <-ctx.Done():
		return dashboard{}, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastErr != nil {
		return c.current, c.lastErr
	}
	return c.withFavorites(c.current)
}

// withFavorites marks the starred projects in a copy, as the cached ones are shared
func (c *dashboardCache) withFavorites(d dashboard) (dashboard, error) {
	favorites, err := c.store.favorites()
	if err != nil {
		return dashboard{}, err
	}
	d.Projects = slices.Clone(d.Projects)
	for i := range d.Projects {
		d.Projects[i].Favorite = favorites[d.Projects[i].Repo]
	}
	return d, nil
}

// instant returns the last data at once and refreshes old ones in the background
func (c *dashboardCache) instant(ctx context.Context) (dashboard, error) {
	c.mu.Lock()
	empty := c.current.UpdatedAt.IsZero()
	old := time.Since(c.current.UpdatedAt) > dashboardTTL && time.Since(c.triedAt) > refreshRetry
	c.mu.Unlock()
	if empty {
		return c.latest(ctx, false)
	}
	if old {
		c.refresh()
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.current
	current.Refreshing = c.refreshed != nil
	if c.lastErr != nil {
		current.RefreshError = c.lastErr.Error()
	}
	return c.withFavorites(current)
}

// dashboardHandler serves the page to browsers and JSON to agents on the same address
func dashboardHandler(cache *dashboardCache, suggester *suggester) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Accept")
		// browsers always ask for HTML, curl and agents do not
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(dashboardPage)
			return
		}
		loaded, err := cache.latest(r.Context(), r.URL.Query().Has("fresh"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		repo := r.URL.Query().Get("repo")
		if repo == "" {
			sendJSON(w, newAgentSummary(loaded))
			return
		}
		for _, project := range loaded.Projects {
			if strings.EqualFold(project.Repo, repo) {
				sendJSON(w, project)
				return
			}
		}
		http.Error(w, repo+" is not in projects.json", http.StatusNotFound)
	})
	mux.HandleFunc("GET /data.json", func(w http.ResponseWriter, r *http.Request) {
		var loaded dashboard
		var err error
		if r.URL.Query().Has("fresh") {
			loaded, err = cache.latest(r.Context(), true)
		} else {
			loaded, err = cache.instant(r.Context())
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if loaded.Checked, err = cache.store.checked(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if loaded.Suggestions, loaded.AgentRuns, loaded.Scanning, err = suggester.suggestions(loaded.Projects); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		addPullRequests(loaded.AgentRuns, loaded.Projects)
		suggester.addTools(loaded.Projects)
		suggester.addOldConfigs(loaded.Projects)
		loaded.LeakedClasses = leakedClasses
		sendJSON(w, loaded)
	})
	// starts an agent that prepares the pull-request; JSON only, the same as below
	mux.HandleFunc("POST /suggest", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "send application/json", http.StatusUnsupportedMediaType)
			return
		}
		var item struct {
			Repo string `json:"repo"`
			Rule string `json:"rule"`
		}
		if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
			http.Error(w, "send repo and rule", http.StatusBadRequest)
			return
		}
		loaded, err := cache.instant(r.Context())
		var id int64
		if err == nil {
			id, err = suggester.start(loaded.Projects, item.Repo, item.Rule)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		sendJSON(w, map[string]int64{"id": id})
	})
	// starts one agent that resolves the conflicts of the pull-requests; JSON only, the same as above
	mux.HandleFunc("POST /rebase", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "send application/json", http.StatusUnsupportedMediaType)
			return
		}
		var item struct {
			URLs   []string `json:"urls"`
			Script bool     `json:"script"` // run "crane rebase-prs" first
		}
		if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
			http.Error(w, "send urls", http.StatusBadRequest)
			return
		}
		loaded, err := cache.instant(r.Context())
		var id int64
		if err == nil {
			id, err = suggester.startRebase(loaded.Projects, item.URLs, item.Script)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		sendJSON(w, map[string]int64{"id": id})
	})
	// what the agent of one run said and did so far
	mux.HandleFunc("GET /agent-log", func(w http.ResponseWriter, r *http.Request) {
		runs, err := cache.store.agentRuns()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, run := range runs {
			if strconv.FormatInt(run.ID, 10) == r.URL.Query().Get("id") {
				lines := agentLogLines(run.Log)
				sendJSON(w, map[string]any{"status": run.Status, "lines": lines[max(0, len(lines)-agentLogLimit):]})
				return
			}
		}
		http.Error(w, "no such run", http.StatusNotFound)
	})
	// JSON only, so other sites cannot post here without a preflight the server does not answer
	mux.HandleFunc("POST /checked", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "send application/json", http.StatusUnsupportedMediaType)
			return
		}
		var item struct {
			URL     string   `json:"url"`
			Actions []string `json:"actions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&item); err != nil || item.URL == "" || len(item.Actions) == 0 {
			http.Error(w, "send url and actions", http.StatusBadRequest)
			return
		}
		if err := cache.store.check(item.URL, item.Actions); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// adds or removes the star of a listed project; JSON only, the same as above
	mux.HandleFunc("POST /favorite", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "send application/json", http.StatusUnsupportedMediaType)
			return
		}
		var item struct {
			Repo     string `json:"repo"`
			Favorite *bool  `json:"favorite"`
		}
		if err := json.NewDecoder(r.Body).Decode(&item); err != nil || item.Repo == "" || item.Favorite == nil {
			http.Error(w, "send repo and favorite", http.StatusBadRequest)
			return
		}
		loaded, err := cache.instant(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if !slices.ContainsFunc(loaded.Projects, func(project dashboardProject) bool { return project.Repo == item.Repo }) {
			http.Error(w, item.Repo+" is not in projects.json", http.StatusNotFound)
			return
		}
		if err := cache.store.setFavorite(item.Repo, *item.Favorite); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func sendJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

// agentSummary is the short version for agents, as the whole data would fill their context
type agentSummary struct {
	UpdatedAt   time.Time         `json:"updated_at"`
	Help        map[string]string `json:"help"`
	NeedsAction []agentProject    `json:"needs_action"`
	NextPR      []agentNext       `json:"next_pr"`
}

type agentProject struct {
	Repo         string                     `json:"repo"`
	Preferences  map[string]json.RawMessage `json:"preferences,omitempty"`
	PullRequests []dashboardPullRequest     `json:"pull_requests"`
}

type agentNext struct {
	Repo        string                     `json:"repo"`
	Favorite    bool                       `json:"favorite"`
	Merged      int                        `json:"merged"`
	Closed      int                        `json:"closed"`
	Karma       int                        `json:"karma"`
	UsageScore  *int                       `json:"usage_score"`
	Downloads   *int                       `json:"downloads_30d"`
	Preferences map[string]json.RawMessage `json:"preferences,omitempty"`
}

// newAgentSummary has the same content as "Needs action" on the homepage, unchecked items included, and the "Next PR" tab
func newAgentSummary(d dashboard) agentSummary {
	summary := agentSummary{
		UpdatedAt: d.UpdatedAt,
		Help: map[string]string{
			"/?repo=owner/name": "one project with all its pull-requests and preferences",
			"/data.json":        "all projects with all pull-requests, large; sent at once, so it can be old, see updated_at",
			"?fresh=1":          "read GitHub again, otherwise the data is up to 5 minutes old",
			"actions":           "needs rebase, CI failing, changes requested, new comment",
			"ignored_checks":    "failing checks that only report on the code, nothing to fix",
			"preferences":       "wishes of the maintainers, always follow them",
			"favorite":          "starred by me, contribute there more often",
			"open_over_6h":      "my open pull-requests older than 6 hours; at 5 or more never open a new one there, unless the project is favorite",
			"closed":            "in next_pr only those closed by someone else, not by me",
			"karma":             "0-20, more and faster merged pull-requests is higher; at 0-5 open 1-2 small pull-requests first, never 5 or more",
		},
		NeedsAction: []agentProject{},
		NextPR:      []agentNext{},
	}
	for _, project := range d.Projects {
		var actionable []dashboardPullRequest
		for _, pr := range project.PullRequests {
			if len(pr.Actions) > 0 {
				actionable = append(actionable, pr)
			}
		}
		if len(actionable) > 0 {
			summary.NeedsAction = append(summary.NeedsAction, agentProject{project.Repo, project.Preferences, actionable})
		}
		if project.CanTakeNext {
			summary.NextPR = append(summary.NextPR, agentNext{project.Repo, project.Favorite, project.Merged, project.ClosedByOthers, project.Karma, project.UsageScore, project.Downloads30d, project.Preferences})
		}
	}
	// favorites first, then projects with the most merged pull-requests, the rest stays in the order of projects.json
	sort.SliceStable(summary.NextPR, func(a, b int) bool {
		first, second := summary.NextPR[a], summary.NextPR[b]
		if first.Favorite != second.Favorite {
			return first.Favorite
		}
		return first.Merged > second.Merged
	})
	return summary
}

func loadDashboard(ctx context.Context, token, projectsPath, preferencesPath, cacheDir string) (dashboard, error) {
	var projects []listedProject
	if err := readJSON(projectsPath, &projects); err != nil {
		return dashboard{}, err
	}
	var preferences map[string]map[string]json.RawMessage
	if err := readJSON(preferencesPath, &preferences); err != nil {
		return dashboard{}, err
	}
	stars := map[string]int{}
	repos := make([]string, len(projects))
	for i, p := range projects {
		stars[p.Repo] = p.Stars
		repos[i] = p.Repo
	}

	var all, closed []pullRequestNode
	var open []openPullRequest
	var allErr, closedErr, openErr error
	now := time.Now().UTC()
	var wg sync.WaitGroup
	wg.Go(func() { all, allErr = searchPullRequests(ctx, token, dashboardQuery, "", stars) })
	wg.Go(func() {
		closed, closedErr = searchPullRequests(ctx, token, closedQuery, " is:closed is:unmerged", stars)
	})
	wg.Go(func() { open, openErr = searchOpenPullRequests(ctx, token, projects, now) })
	var monthly map[string]monthlyNumbers
	var monthlyErr error
	wg.Go(func() {
		monthly, monthlyErr = loadMonthly(ctx, token, filepath.Join(cacheDir, "monthly.json"), repos, now)
	})
	wg.Wait()
	logMonthlyError(monthlyErr)
	addMonthly(projects, monthly)
	if err := errors.Join(allErr, closedErr, openErr); err != nil {
		return dashboard{}, err
	}

	closedEvents := map[string]pullRequestNode{}
	for _, pr := range closed {
		closedEvents[pr.URL] = pr
	}
	for i := range all {
		all[i].ClosedEvents = closedEvents[all[i].URL].ClosedEvents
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
	window := now.AddDate(0, 0, -openWindowDays).Format(time.DateOnly)
	repos := make([]string, len(projects))
	for i, p := range projects {
		repos[i] = p.Repo
	}
	sort.Strings(repos)
	batches := sinceBatches(repos)
	results := make([][]openPullRequest, len(batches))
	errs := make([]error, len(batches))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, batch := range batches {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			q := fmt.Sprintf("is:pr is:open author:%s created:>=%s repo:%s", exportAuthor, min(batch.since, window), strings.Join(batch.repos, " repo:"))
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
	closedByOthers := map[string]int{}
	seen := map[string]bool{}
	for _, pr := range open {
		repo := strings.ToLower(pr.Repository.NameWithOwner)
		_, noRebase := preferences[pr.Repository.NameWithOwner]["no_rebase"]
		seen[pr.URL] = true
		byRepo[repo] = append(byRepo[repo], dashboardPullRequest{
			Number: pr.Number, URL: pr.URL, Title: pr.Title, Branch: pr.HeadRefName, State: "open", CreatedAt: pr.CreatedAt,
			Draft: pr.IsDraft, CI: pr.ci(), Conflict: pr.Mergeable == "CONFLICTING", Actions: pr.actions(noRebase),
			ConflictUnknown: pr.Mergeable == "UNKNOWN",
			FailedChecks:    pr.failedChecks, IgnoredChecks: pr.ignoredChecks,
		})
	}
	for _, pr := range all {
		if seen[pr.URL] {
			continue
		}
		repo := strings.ToLower(pr.Repository.NameWithOwner)
		if pr.State == "CLOSED" && !pr.closedByMe() {
			closedByOthers[repo]++
		}
		byRepo[repo] = append(byRepo[repo], dashboardPullRequest{
			Number: pr.Number, URL: pr.URL, Title: pr.Title, Branch: pr.HeadRefName, State: strings.ToLower(pr.State),
			CreatedAt: pr.CreatedAt, MergedAt: pr.MergedAt, Actions: []string{},
		})
	}

	built := make([]dashboardProject, 0, len(projects))
	for _, listed := range projects {
		project := dashboardProject{listedProject: listed, Preferences: preferences[listed.Repo], PullRequests: byRepo[strings.ToLower(listed.Repo)],
			ClosedByOthers: closedByOthers[strings.ToLower(listed.Repo)]}
		if project.PullRequests == nil {
			project.PullRequests = []dashboardPullRequest{}
		}
		paused := listed.Avoid != nil
		if raw, found := project.Preferences["no_new_prs"]; found {
			var pause struct {
				Until string `json:"until"`
			}
			if err := json.Unmarshal(raw, &pause); err != nil {
				return nil, fmt.Errorf("no_new_prs of %s: %w", listed.Repo, err)
			}
			paused = paused || now.Format("2006-01") < pause.Until
		}
		var mergeDays []float64
		for _, pr := range project.PullRequests {
			switch pr.State {
			case "open":
				project.Open++
				if created, err := time.Parse(time.RFC3339, pr.CreatedAt); err == nil && now.Sub(created) > 6*time.Hour {
					project.OpenOver6h++
				}
			case "merged":
				project.Merged++
				if pr.MergedAt != nil {
					project.LastMergedAt = max(project.LastMergedAt, *pr.MergedAt)
					created, createdErr := time.Parse(time.RFC3339, pr.CreatedAt)
					merged, mergedErr := time.Parse(time.RFC3339, *pr.MergedAt)
					if createdErr == nil && mergedErr == nil {
						mergeDays = append(mergeDays, merged.Sub(created).Hours()/24)
					}
				}
			default:
				project.Closed++
			}
		}
		project.Karma = projectKarma(project.Merged, mergeDays)
		project.Paused = paused
		project.CanTakeNext = project.Open == 0 && !paused
		sort.SliceStable(project.PullRequests, func(a, b int) bool {
			return project.PullRequests[a].CreatedAt > project.PullRequests[b].CreatedAt
		})
		built = append(built, project)
	}
	return built, nil
}

// isFull is true when 5 or more of my pull-requests wait there for over 6 hours, so no new one goes there; favorites are never full
func (p dashboardProject) isFull() bool {
	return !p.Favorite && p.OpenOver6h >= 5
}

// projectKarma is 0-20: 1 per 2 merged pull-requests, up to 15; with 10+ merged, a median merge within 1 day adds 5,
// within 3 days 3, within 7 days 1; over 14 days takes 3
func projectKarma(merged int, mergeDays []float64) int {
	if merged == 0 {
		return 0
	}
	karma := min(15, (merged+1)/2)
	slices.Sort(mergeDays)
	if len(mergeDays) == 0 {
		return karma
	}
	median := mergeDays[len(mergeDays)/2]
	if len(mergeDays)%2 == 0 {
		median = (mergeDays[len(mergeDays)/2-1] + median) / 2
	}
	switch {
	case median > 14:
		karma -= 3
	case merged < 10:
	case median <= 1:
		karma += 5
	case median <= 3:
		karma += 3
	case median <= 7:
		karma++
	}
	return min(20, max(0, karma))
}
