package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestCIWatcherWaitsForAllToFinish(t *testing.T) {
	var polls atomic.Int32
	watcher := newCIWatcher(func(_ context.Context, urls []string, _ map[string]ciResult) (map[string]ciResult, error) {
		n := polls.Add(1)
		results := map[string]ciResult{}
		for _, url := range urls {
			ci := "pending"
			if n >= 2 || url == "https://github.com/a/a/pull/1" {
				ci = "success"
			}
			results[url] = ciResult{URL: url, State: "OPEN", CI: ci}
		}
		return results, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watcher.run(ctx, 10*time.Millisecond)

	got := watcher.wait(ctx, []string{"https://github.com/a/a/pull/1", "https://github.com/b/b/pull/2"}, time.Second)
	if !got.Finished || got.PullRequests[1].CI != "success" {
		t.Fatalf("got %+v", got)
	}
	if polls.Load() < 2 {
		t.Fatalf("finished after %d polls, want 2", polls.Load())
	}
	if len(watcher.watched) != 0 || len(watcher.results) != 0 {
		t.Fatalf("watched %v, results %v, want none left", watcher.watched, watcher.results)
	}
}

func TestCIWatcherTimeout(t *testing.T) {
	watcher := newCIWatcher(func(_ context.Context, urls []string, _ map[string]ciResult) (map[string]ciResult, error) {
		return map[string]ciResult{urls[0]: {URL: urls[0], State: "OPEN", CI: "pending"}}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watcher.run(ctx, 10*time.Millisecond)

	got := watcher.wait(ctx, []string{"https://github.com/a/a/pull/1"}, 50*time.Millisecond)
	if got.Finished || got.PullRequests[0].CI != "pending" {
		t.Fatalf("got %+v", got)
	}
}

func TestCIResultFinished(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		result ciResult
		want   bool
	}{
		{ciResult{State: "OPEN", CI: "failure"}, true},
		{ciResult{State: "OPEN", CI: "pending"}, false},
		{ciResult{State: "MERGED", CI: "pending"}, true},
		{ciResult{State: "OPEN", CI: "none", CommittedAt: "2026-12-24T11:59:00Z"}, false},
		{ciResult{State: "OPEN", CI: "none", CommittedAt: "2026-12-24T11:50:00Z"}, true},
	} {
		if got := c.result.finished(now); got != c.want {
			t.Errorf("%+v: got %v, want %v", c.result, got, c.want)
		}
	}
}

func TestCIWithoutReports(t *testing.T) {
	running := []check{{Name: "SonarCloud Code Analysis", Conclusion: "FAILURE"}, {Name: "Pest Tests"}}
	if got := ciWithoutReports(running); got != "pending" {
		t.Fatalf("got %s, want pending", got)
	}
	done := []check{{Name: "SonarCloud Code Analysis", Conclusion: "FAILURE"}, {Name: "Pest Tests", Conclusion: "SUCCESS"}}
	if got := ciWithoutReports(done); got != "success" {
		t.Fatalf("got %s, want success", got)
	}
}
