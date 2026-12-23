package main

import (
	"testing"
	"time"
)

func TestRunMinutes(t *testing.T) {
	at := func(minute int) *time.Time {
		moment := time.Date(2026, 12, 23, 10, minute, 0, 0, time.UTC)
		return &moment
	}
	jobs := []workflowJob{{StartedAt: at(2), CompletedAt: at(5)}, {StartedAt: at(3), CompletedAt: at(9)}, {StartedAt: nil, CompletedAt: at(50)}}
	if got := runMinutes(jobs); got != 7 {
		t.Errorf("want 7 minutes from the first start to the last end, got %v", got)
	}
	if got := runMinutes(nil); got != 0 {
		t.Errorf("want 0 without jobs, got %v", got)
	}
}

func TestCIMinutes(t *testing.T) {
	runs := []workflowRun{{HeadSHA: "a"}, {HeadSHA: "a"}, {HeadSHA: "b"}, {HeadSHA: "c"}, {HeadSHA: "d"}}
	// commit "a" takes its longest run, "d" has no jobs
	if got := ciMinutes(runs, []float64{4, 10, 6, 30, 0}); got == nil || *got != 10 {
		t.Errorf("want median 10 of 6, 10 and 30, got %v", got)
	}
	if got := ciMinutes(runs[4:], []float64{0}); got != nil {
		t.Errorf("want nil without jobs, got %v", *got)
	}
}
