package main

import (
	"reflect"
	"testing"
	"time"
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

func TestExportProjects(t *testing.T) {
	laravelNewer := exportedPullRequest{Repository: "laravel/framework", Number: 2}
	cake := exportedPullRequest{Repository: "cakephp/cakephp", Number: 7}
	laravelOlder := exportedPullRequest{Repository: "laravel/framework", Number: 1}

	got := exportProjects(
		[]exportedPullRequest{laravelNewer, cake, laravelOlder},
		map[string]int{"laravel/framework": 35000, "cakephp/cakephp": 8700, "sulu/sulu": 1300},
	)
	want := []projectExport{
		{Repository: "cakephp/cakephp", Stars: 8700, Since: exportSince, PullRequests: []exportedPullRequest{cake}},
		{Repository: "laravel/framework", Stars: 35000, Since: exportSince, PullRequests: []exportedPullRequest{laravelNewer, laravelOlder}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestProjectFilename(t *testing.T) {
	if got := projectFilename("laravel/framework"); got != "laravel-framework.json" {
		t.Errorf("got %s", got)
	}
}

func TestSinceBatches(t *testing.T) {
	got := sinceBatches([]string{"cakephp/cakephp", "laravel/framework", "mautic/mautic"})
	want := []repoBatch{
		{since: "2026-06-01", repos: []string{"mautic/mautic"}},
		{since: exportSince, repos: []string{"cakephp/cakephp", "laravel/framework"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestMonthRanges(t *testing.T) {
	got := monthRanges("2026-09-15", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
	want := []string{"2026-09-15..2026-09-30", "2026-10-01..2026-10-31", "2026-11-01..2026-11-30", ">=2026-12-01"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
