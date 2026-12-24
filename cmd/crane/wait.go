package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	waitPoll    = time.Minute
	waitTimeout = 30 * time.Minute
	// a commit without any check this long after it was made runs no CI, e.g. a fork waiting for approval
	waitNoChecks = 5 * time.Minute
	// pull-requests read in one GraphQL query
	waitBatchSize = 50
)

// ciResult is the CI of the last commit: success, failure, error, pending, or none without any check
type ciResult struct {
	URL           string   `json:"url"`
	State         string   `json:"state"`
	CI            string   `json:"ci"`
	Commit        string   `json:"commit"`
	CommittedAt   string   `json:"committed_at,omitempty"`
	FailedChecks  []string `json:"failed_checks,omitempty"`
	IgnoredChecks []string `json:"ignored_checks,omitempty"`
}

func (r ciResult) finished(now time.Time) bool {
	switch {
	case r.State != "" && r.State != "OPEN":
		return true
	case r.CI == "success" || r.CI == "failure" || r.CI == "error":
		return true
	case r.CI == "none":
		committedAt, err := time.Parse(time.RFC3339, r.CommittedAt)
		return err == nil && now.Sub(committedAt) >= waitNoChecks
	}
	return false
}

type waitResponse struct {
	Finished     bool       `json:"finished"`
	PullRequests []ciResult `json:"pull_requests"`
}

// ciWatcher reads CI of all pull-requests agents wait for in one query per poll, however many agents wait
type ciWatcher struct {
	fetch func(ctx context.Context, urls []string, previous map[string]ciResult) (map[string]ciResult, error)

	mu      sync.Mutex
	watched map[string]int
	results map[string]ciResult
	polled  chan struct{} // closed after each poll
}

func newCIWatcher(fetch func(context.Context, []string, map[string]ciResult) (map[string]ciResult, error)) *ciWatcher {
	return &ciWatcher{fetch: fetch, watched: map[string]int{}, results: map[string]ciResult{}, polled: make(chan struct{})}
}

func (w *ciWatcher) run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.poll(ctx)
		}
	}
}

func (w *ciWatcher) poll(ctx context.Context) {
	w.mu.Lock()
	urls := make([]string, 0, len(w.watched))
	for url := range w.watched {
		urls = append(urls, url)
	}
	previous := maps.Clone(w.results)
	w.mu.Unlock()
	if len(urls) == 0 {
		return
	}
	slices.Sort(urls)

	results, err := w.fetch(ctx, urls, previous)
	if err != nil {
		fmt.Println("waiting for CI:", err)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	for url, result := range results {
		if w.watched[url] > 0 {
			w.results[url] = result
		}
	}
	close(w.polled)
	w.polled = make(chan struct{})
}

// wait returns once CI of all the pull-requests finished, after the timeout with finished false
func (w *ciWatcher) wait(ctx context.Context, urls []string, timeout time.Duration) waitResponse {
	w.mu.Lock()
	for _, url := range urls {
		w.watched[url]++
	}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, url := range urls {
			if w.watched[url]--; w.watched[url] <= 0 {
				delete(w.watched, url)
				delete(w.results, url)
			}
		}
	}()

	deadline := time.After(timeout)
	for {
		// the first answer comes from the next poll, so a push just before the wait is not missed
		w.mu.Lock()
		polled := w.polled
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return w.snapshot(urls)
		case <-deadline:
			return w.snapshot(urls)
		case <-polled:
		}
		if response := w.snapshot(urls); response.Finished {
			return response
		}
	}
}

func (w *ciWatcher) snapshot(urls []string) waitResponse {
	w.mu.Lock()
	defer w.mu.Unlock()
	response := waitResponse{Finished: true, PullRequests: []ciResult{}}
	for _, url := range urls {
		result, ok := w.results[url]
		if !ok {
			result = ciResult{URL: url, CI: "pending"}
		}
		if !result.finished(time.Now()) {
			response.Finished = false
		}
		response.PullRequests = append(response.PullRequests, result)
	}
	return response
}

// fetchCI reads the last commit and its CI in batched GraphQL queries, names of failing checks only once per commit
func fetchCI(ctx context.Context, token string, urls []string, previous map[string]ciResult) (map[string]ciResult, error) {
	results := map[string]ciResult{}
	for start := 0; start < len(urls); start += waitBatchSize {
		batch := urls[start:min(start+waitBatchSize, len(urls))]
		query, variables := ciQuery(batch)
		data, messages, err := graphqlPartial(ctx, token, query, variables)
		if err != nil {
			return results, err
		}
		var out map[string]*struct {
			State   string `json:"state"`
			Commits struct {
				Nodes []struct {
					Commit struct {
						Oid               string `json:"oid"`
						CommittedDate     string `json:"committedDate"`
						StatusCheckRollup *struct {
							State string `json:"state"`
						} `json:"statusCheckRollup"`
					} `json:"commit"`
				} `json:"nodes"`
			} `json:"commits"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			return results, err
		}
		for i, url := range batch {
			node := out[fmt.Sprintf("p%d", i)]
			if node == nil || len(node.Commits.Nodes) == 0 {
				continue
			}
			commit := node.Commits.Nodes[0].Commit
			result := ciResult{URL: url, State: node.State, Commit: commit.Oid, CommittedAt: commit.CommittedDate, CI: "none"}
			if commit.StatusCheckRollup != nil {
				result.CI = strings.ToLower(commit.StatusCheckRollup.State)
				if result.CI == "expected" {
					result.CI = "pending"
				}
			}
			results[url] = result
		}
		if len(messages) > 0 && len(results) == 0 {
			return results, fmt.Errorf("github: %s", messages[0])
		}
	}

	for url, result := range results {
		if result.CI != "failure" && result.CI != "error" {
			continue
		}
		if old, ok := previous[url]; ok && old.Commit == result.Commit && old.CI == result.CI {
			result.FailedChecks, result.IgnoredChecks = old.FailedChecks, old.IgnoredChecks
		} else if checks, err := fetchChecks(ctx, token, url); err == nil {
			result.FailedChecks, result.IgnoredChecks = splitFailedChecks(checks)
			if len(result.FailedChecks) == 0 && len(result.IgnoredChecks) > 0 {
				result.CI = ciWithoutReports(checks)
			}
		}
		results[url] = result
	}
	return results, nil
}

// ciQuery reads each pull-request by its URL, one aliased field each
func ciQuery(urls []string) (string, map[string]any) {
	var params, fields []string
	variables := map[string]any{}
	for i, url := range urls {
		variables[fmt.Sprintf("u%d", i)] = url
		params = append(params, fmt.Sprintf("$u%d: URI!", i))
		fields = append(fields, fmt.Sprintf("p%[1]d: resource(url: $u%[1]d) { ... on PullRequest { state commits(last: 1) { nodes { commit { oid committedDate statusCheckRollup { state } } } } } }", i))
	}
	return "query(" + strings.Join(params, ", ") + ") {\n" + strings.Join(fields, "\n") + "\n}", variables
}

// waitHandler answers GET /wait?pr=<url>&pr=<url> once CI of all of them finished
func waitHandler(watcher *ciWatcher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		urls := r.URL.Query()["pr"]
		if len(urls) == 0 {
			http.Error(w, "send ?pr=<pull-request url>, more times for more", http.StatusBadRequest)
			return
		}
		for i, url := range urls {
			urls[i] = strings.TrimSuffix(url, "/")
			if !strings.HasPrefix(urls[i], "https://github.com/") || !strings.Contains(urls[i], "/pull/") {
				http.Error(w, url+" is not a pull-request url", http.StatusBadRequest)
				return
			}
		}
		slices.Sort(urls)
		sendJSON(w, watcher.wait(r.Context(), slices.Compact(urls), waitTimeout))
	}
}

// ciWithoutReports is the CI when only ignored reports failed: pending while another check runs
func ciWithoutReports(checks []check) string {
	for _, c := range checks {
		if (c.Name != "" && c.Conclusion == "") || c.State == "PENDING" || c.State == "EXPECTED" {
			return "pending"
		}
	}
	return "success"
}
