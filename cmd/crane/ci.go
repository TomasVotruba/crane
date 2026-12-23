package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"
)

const ciSampleCommits = 30 // newest pull-request commits the median is taken from

type workflowRun struct {
	HeadSHA      string    `json:"head_sha"`
	Conclusion   string    `json:"conclusion"`
	RunAttempt   int       `json:"run_attempt"`
	RunStartedAt time.Time `json:"run_started_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// fetchCIMinutes reads the newest GitHub Actions runs of pull-requests; nil with fewer than 3 commits
func fetchCIMinutes(ctx context.Context, token, repo string) (*float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://api.github.com/repos/%s/actions/runs?event=pull_request&status=completed&per_page=100", repo), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: github responded %s", repo, resp.Status)
	}
	var out struct {
		WorkflowRuns []workflowRun `json:"workflow_runs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("%s: %w", repo, err)
	}
	return ciMinutes(out.WorkflowRuns), nil
}

// ciMinutes is the median wall time of a commit, from its first workflow start to its last workflow end;
// re-runs and cancelled or skipped runs are left out
func ciMinutes(runs []workflowRun) *float64 {
	type window struct{ start, end time.Time }
	windows := map[string]*window{}
	var order []string
	for _, run := range runs {
		if run.RunAttempt > 1 || slices.Contains([]string{"cancelled", "skipped", "action_required", "stale"}, run.Conclusion) || run.RunStartedAt.IsZero() {
			continue
		}
		w, found := windows[run.HeadSHA]
		if !found {
			if len(order) == ciSampleCommits {
				continue
			}
			order = append(order, run.HeadSHA)
			windows[run.HeadSHA] = &window{run.RunStartedAt, run.UpdatedAt}
			continue
		}
		if run.RunStartedAt.Before(w.start) {
			w.start = run.RunStartedAt
		}
		if run.UpdatedAt.After(w.end) {
			w.end = run.UpdatedAt
		}
	}
	if len(order) < 3 {
		return nil
	}
	minutes := make([]float64, 0, len(order))
	for _, sha := range order {
		minutes = append(minutes, windows[sha].end.Sub(windows[sha].start).Minutes())
	}
	slices.SortFunc(minutes, cmp.Compare)
	median := minutes[len(minutes)/2]
	if len(minutes)%2 == 0 {
		median = (minutes[len(minutes)/2-1] + median) / 2
	}
	median = math.Round(median*10) / 10
	return &median
}
