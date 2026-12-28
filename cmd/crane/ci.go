package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"
)

const ciSampleRuns = 10 // newest successful pull-request runs, failed ones may stop early

type workflowRun struct {
	ID        int64     `json:"id"`
	HeadSHA   string    `json:"head_sha"`
	StartedAt time.Time `json:"run_started_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type workflowJob struct {
	Name        string     `json:"name"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

// fetchCIMinutes reads the newest successful GitHub Actions runs of pull-requests and their jobs; nil without any
func fetchCIMinutes(ctx context.Context, token, repo string) (*float64, error) {
	var runs struct {
		WorkflowRuns []workflowRun `json:"workflow_runs"`
	}
	if err := githubGet(ctx, token, fmt.Sprintf("https://api.github.com/repos/%s/actions/runs?event=pull_request&status=success&per_page=%d", repo, ciSampleRuns), &runs); err != nil {
		return nil, fmt.Errorf("%s: %w", repo, err)
	}
	kept := runs.WorkflowRuns

	minutes := make([]float64, len(kept))
	errs := make([]error, len(kept))
	var wg sync.WaitGroup
	for i, run := range kept {
		wg.Go(func() {
			var out struct {
				Jobs []workflowJob `json:"jobs"`
			}
			if errs[i] = githubGet(ctx, token, fmt.Sprintf("https://api.github.com/repos/%s/actions/runs/%d/jobs?per_page=100", repo, run.ID), &out); errs[i] == nil {
				minutes[i] = runMinutes(out.Jobs)
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("%s: %w", repo, err)
		}
	}
	return ciMinutes(kept, minutes), nil
}

// runMinutes spans the jobs of one run, from the first start to the last end, so waiting for approval does not count
func runMinutes(jobs []workflowJob) float64 {
	var start, end time.Time
	for _, job := range jobs {
		if job.StartedAt == nil || job.CompletedAt == nil || job.CompletedAt.Before(*job.StartedAt) {
			continue
		}
		if start.IsZero() || job.StartedAt.Before(start) {
			start = *job.StartedAt
		}
		if job.CompletedAt.After(end) {
			end = *job.CompletedAt
		}
	}
	return end.Sub(start).Minutes()
}

// ciMinutes is the median of commits, each takes as long as its longest run, as workflows run in parallel
func ciMinutes(runs []workflowRun, minutes []float64) *float64 {
	longest := map[string]float64{}
	for i, run := range runs {
		if minutes[i] > 0 {
			longest[run.HeadSHA] = max(longest[run.HeadSHA], minutes[i])
		}
	}
	if len(longest) == 0 {
		return nil
	}
	values := slices.Sorted(maps.Values(longest))
	median := values[len(values)/2]
	if len(values)%2 == 0 {
		median = (values[len(values)/2-1] + median) / 2
	}
	median = math.Round(median*10) / 10
	return &median
}

func githubGet(ctx context.Context, token, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("github responded %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
