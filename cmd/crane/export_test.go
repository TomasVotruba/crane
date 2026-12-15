package main

import (
	"reflect"
	"testing"
)

func TestExportPullRequests(t *testing.T) {
	mergedAt := "2026-12-05T10:00:00Z"
	older := pullRequestNode{Number: 1, URL: "https://github.com/a/a/pull/1", State: "OPEN", CreatedAt: "2026-12-04T10:00:00Z"}
	newer := pullRequestNode{
		Number:    2,
		URL:       "https://github.com/a/a/pull/2",
		Title:     "Apply RemoveUselessParamTagRector",
		Body:      "RemoveUselessParamTagRector and RemoveUselessVarTagRector, not Rector itself",
		State:     "MERGED",
		CreatedAt: "2026-12-05T09:00:00Z",
		MergedAt:  &mergedAt,
	}

	got := exportPullRequests([]pullRequestNode{older, newer})
	if got[0].Number != 2 || got[1].Number != 1 {
		t.Errorf("want newest first, got %+v", got)
	}
	if got[0].State != "merged" || got[0].MergedAt == nil {
		t.Errorf("want merged, got %+v", got[0])
	}
	if want := []string{"RemoveUselessParamTagRector", "RemoveUselessVarTagRector"}; !reflect.DeepEqual(got[0].Rules, want) {
		t.Errorf("got %v, want %v", got[0].Rules, want)
	}
	// exported as [], not null
	if got[1].Rules == nil {
		t.Error("want empty rules, got nil")
	}
}
