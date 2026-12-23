package main

import (
	"testing"
	"time"
)

func TestCIMinutes(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 23, 10, minute, 0, 0, time.UTC) }
	runs := []workflowRun{
		// 2 workflows of one commit, 10 minutes together
		{HeadSHA: "a", RunAttempt: 1, Conclusion: "success", RunStartedAt: at(0), UpdatedAt: at(4)},
		{HeadSHA: "a", RunAttempt: 1, Conclusion: "failure", RunStartedAt: at(1), UpdatedAt: at(10)},
		{HeadSHA: "b", RunAttempt: 1, Conclusion: "success", RunStartedAt: at(0), UpdatedAt: at(6)},
		{HeadSHA: "b", RunAttempt: 2, Conclusion: "success", RunStartedAt: at(0), UpdatedAt: at(50)},
		{HeadSHA: "c", RunAttempt: 1, Conclusion: "cancelled", RunStartedAt: at(0), UpdatedAt: at(1)},
		{HeadSHA: "c", RunAttempt: 1, Conclusion: "success", RunStartedAt: at(0), UpdatedAt: at(30)},
	}
	if got := ciMinutes(runs); got == nil || *got != 10 {
		t.Errorf("want median 10 minutes, got %v", got)
	}
	if got := ciMinutes(runs[:3]); got != nil {
		t.Errorf("want nil for 2 commits, got %v", *got)
	}
}
