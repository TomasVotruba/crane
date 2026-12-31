package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"
)

func openPullRequestFrom(t *testing.T, code string) openPullRequest {
	t.Helper()
	var pr openPullRequest
	if err := json.Unmarshal([]byte(code), &pr); err != nil {
		t.Fatal(err)
	}
	return pr
}

func TestOpenPullRequestActions(t *testing.T) {
	const commit = `"commits": {"nodes": [{"commit": {"committedDate": "2026-12-10T10:00:00Z", "statusCheckRollup": {"state": "SUCCESS"}}}]}`
	const failing = `"commits": {"nodes": [{"commit": {"committedDate": "2026-12-10T10:00:00Z", "statusCheckRollup": {"state": "FAILURE"}}}]}`
	const maintainer = `"author": {"login": "someone", "__typename": "User"}`

	for name, test := range map[string]struct {
		code     string
		noRebase bool
		want     []string
	}{
		"nothing to do":         {code: `{` + commit + `}`, want: []string{}},
		"no checks":             {code: `{"commits": {"nodes": [{"commit": {"statusCheckRollup": null}}]}}`, want: []string{}},
		"conflict and CI":       {code: `{"mergeable": "CONFLICTING", ` + failing + `}`, want: []string{"needs rebase", "CI failing"}},
		"conflict left as is":   {code: `{"mergeable": "CONFLICTING", ` + commit + `}`, noRebase: true, want: []string{}},
		"bot comment":           {code: `{` + commit + `, "comments": {"nodes": [{"createdAt": "2026-12-11T10:00:00Z", "author": {"login": "codecov", "__typename": "Bot"}}]}}`, want: []string{}},
		"deleted account":       {code: `{` + commit + `, "comments": {"nodes": [{"createdAt": "2026-12-11T10:00:00Z", "author": null}]}}`, want: []string{}},
		"new comment":           {code: `{` + commit + `, "comments": {"nodes": [{"createdAt": "2026-12-11T10:00:00Z", ` + maintainer + `}]}}`, want: []string{"new comment"}},
		"comment before commit": {code: `{` + commit + `, "comments": {"nodes": [{"createdAt": "2026-12-09T10:00:00Z", ` + maintainer + `}]}}`, want: []string{}},
		"answered comment": {code: `{` + commit + `, "comments": {"nodes": [{"createdAt": "2026-12-11T10:00:00Z", ` + maintainer + `},
			{"createdAt": "2026-12-12T10:00:00Z", "author": {"login": "TomasVotruba", "__typename": "User"}}]}}`, want: []string{}},
		"changes requested": {code: `{` + commit + `, "reviews": {"nodes": [{"state": "CHANGES_REQUESTED", "submittedAt": "2026-12-11T10:00:00Z", ` + maintainer + `}]}}`, want: []string{"changes requested"}},
		"plain approval":    {code: `{` + commit + `, "reviews": {"nodes": [{"state": "APPROVED", "submittedAt": "2026-12-11T10:00:00Z", ` + maintainer + `}]}}`, want: []string{}},
	} {
		if got := openPullRequestFrom(t, test.code).actions(test.noRebase); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: got %v, want %v", name, got, test.want)
		}
	}
}

func TestSplitFailedChecks(t *testing.T) {
	var checks []check
	if err := json.Unmarshal([]byte(`[
		{"name": "PHP 8.4", "conclusion": "SUCCESS"},
		{"name": "PHP 8.5", "conclusion": null},
		{"name": "Code Coverage", "conclusion": "FAILURE", "checkSuite": {"app": {"slug": "github-actions"}}},
		{"name": "PHP Lint", "conclusion": "FAILURE"},
		{"name": "PHP Lint", "conclusion": "FAILURE"},
		{"name": "SonarCloud Code Analysis", "conclusion": "FAILURE", "checkSuite": {"app": {"slug": "sonarqubecloud"}}},
		{"name": "dependency-security / npm audit (all)", "conclusion": "FAILURE"},
		{"name": "composer-audit", "conclusion": "FAILURE"},
		{"context": "coverage/coveralls", "state": "FAILURE"},
		{"context": "ci/build", "state": "ERROR"}
	]`), &checks); err != nil {
		t.Fatal(err)
	}

	failed, ignored := splitFailedChecks(checks)
	if want := []string{"PHP Lint", "ci/build"}; !reflect.DeepEqual(failed, want) {
		t.Errorf("failed: got %v, want %v", failed, want)
	}
	if want := []string{"Code Coverage", "SonarCloud Code Analysis", "composer-audit", "coverage/coveralls", "dependency-security / npm audit (all)"}; !reflect.DeepEqual(ignored, want) {
		t.Errorf("ignored: got %v, want %v", ignored, want)
	}

	pr := openPullRequestFrom(t, `{"commits": {"nodes": [{"commit": {"statusCheckRollup": {"state": "FAILURE"}}}]}}`)
	pr.ignoredChecks = ignored
	if got := pr.actions(false); len(got) != 0 {
		t.Errorf("only ignored checks: got %v", got)
	}
	pr.failedChecks = failed
	if got := pr.actions(false); !reflect.DeepEqual(got, []string{"CI failing"}) {
		t.Errorf("failed checks: got %v", got)
	}
}

func TestBuildProjectsConflict(t *testing.T) {
	for mergeable, want := range map[string][2]bool{"CONFLICTING": {true, false}, "MERGEABLE": {false, false}, "UNKNOWN": {false, true}} {
		pr := openPullRequestFrom(t, `{"mergeable": "`+mergeable+`"}`)
		pr.Repository.NameWithOwner = "a/one"
		projects, err := buildProjects([]listedProject{{Repo: "a/one"}}, nil, nil, []openPullRequest{pr}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		got := projects[0].PullRequests[0]
		if got.Conflict != want[0] || got.ConflictUnknown != want[1] {
			t.Errorf("%s: got conflict %v, unknown %v", mergeable, got.Conflict, got.ConflictUnknown)
		}
	}
}

func TestBuildProjectsClosedByOthers(t *testing.T) {
	var closed []pullRequestNode
	for i, events := range []string{
		`[{"actor": {"login": "TomasVotruba"}}]`,
		`[{"actor": {"login": "maintainer"}}]`,
		`[{"actor": null}]`, // deleted account
	} {
		var pr pullRequestNode
		if err := json.Unmarshal([]byte(`{"state": "CLOSED", "repository": {"nameWithOwner": "A/one"}, "timelineItems": {"nodes": `+events+`}}`), &pr); err != nil {
			t.Fatal(err)
		}
		pr.URL = strconv.Itoa(i)
		closed = append(closed, pr)
	}
	projects, err := buildProjects([]listedProject{{Repo: "a/one"}}, nil, closed, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if projects[0].Closed != 3 || projects[0].ClosedByOthers != 2 {
		t.Errorf("want 3 closed, 2 by others, got %d and %d", projects[0].Closed, projects[0].ClosedByOthers)
	}
}

func TestBuildProjects(t *testing.T) {
	mergedAt := "2026-12-06T10:00:00Z"
	node := func(url, state, createdAt string, mergedAt *string) pullRequestNode {
		pr := pullRequestNode{URL: url, State: state, CreatedAt: createdAt, MergedAt: mergedAt}
		pr.Repository.NameWithOwner = "A/one"
		return pr
	}
	openNode := node("open", "OPEN", "2026-12-07T10:00:00Z", nil)
	preferences := map[string]map[string]json.RawMessage{"b/two": {"no_new_prs": json.RawMessage(`{"until": "2027-07"}`)}}

	build := func(now time.Time) []dashboardProject {
		projects, err := buildProjects(
			[]listedProject{{Repo: "a/one"}, {Repo: "b/two"}, {Repo: "c/three", Avoid: json.RawMessage(`{"reason": "x"}`)}},
			preferences,
			[]pullRequestNode{openNode, node("merged", "MERGED", "2026-12-05T10:00:00Z", &mergedAt), node("closed", "CLOSED", "2026-12-04T10:00:00Z", nil)},
			[]openPullRequest{{pullRequestNode: openNode, IsDraft: true}},
			now,
		)
		if err != nil {
			t.Fatal(err)
		}
		return projects
	}

	projects := build(time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	one := projects[0]
	if one.Merged != 1 || one.Open != 1 || one.Closed != 1 || one.LastMergedAt != mergedAt {
		t.Errorf("unexpected counts: %+v", one)
	}
	if one.Karma != 1 || projects[1].Karma != 0 {
		t.Errorf("want karma 1 for 1 merged and 1 without any, got %d and %d", one.Karma, projects[1].Karma)
	}
	if len(one.PullRequests) != 3 || one.PullRequests[0].URL != "open" || !one.PullRequests[0].Draft {
		t.Errorf("want the open draft once and first, got %+v", one.PullRequests)
	}
	if one.CanTakeNext || projects[1].CanTakeNext {
		t.Error("a/one has an open pull-request and b/two is paused")
	}
	if one.OpenOver6h != 1 || build(time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC))[0].OpenOver6h != 0 {
		t.Error("the open pull-request counts only once it is older than 6 hours")
	}
	if projects[2].CanTakeNext {
		t.Error("c/three is marked to avoid")
	}
	if !build(time.Date(2027, 7, 1, 0, 0, 0, 0, time.UTC))[1].CanTakeNext {
		t.Error("the pause ends in its until month")
	}
}

func TestProjectKarma(t *testing.T) {
	days := func(day float64, count int) []float64 { return slices.Repeat([]float64{day}, count) }
	for _, test := range []struct {
		merged int
		days   []float64
		want   int
	}{
		{0, nil, 0},
		{5, days(1, 5), 3},
		{5, days(20, 5), 0},
		{15, days(5, 15), 9},
		{15, days(1, 15), 13},
		{40, days(2, 40), 18},
		{40, days(0.5, 40), 20},
		{40, days(30, 40), 12},
	} {
		if got := projectKarma(test.merged, test.days); got != test.want {
			t.Errorf("projectKarma(%d, %v) = %d, want %d", test.merged, test.days[:min(1, len(test.days))], got, test.want)
		}
	}
}

func getPage(handler http.Handler) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestAgentJSON(t *testing.T) {
	handler := dashboardHandler(newDashboardCache(testStore(t), func(context.Context) (dashboard, error) {
		return dashboard{UpdatedAt: time.Now(), Projects: []dashboardProject{
			{listedProject: listedProject{Repo: "a/one"}, PullRequests: []dashboardPullRequest{
				{Number: 1, Actions: []string{"needs rebase"}},
				{Number: 2, Actions: []string{}},
			}},
			{listedProject: listedProject{Repo: "b/two"}, CanTakeNext: true},
			{listedProject: listedProject{Repo: "c/three"}, CanTakeNext: true, Merged: 3},
		}}, nil
	}), newSuggester(t.TempDir(), t.TempDir(), testStore(t)))
	get := func(path string, out any) int {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Accept", "*/*")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code == http.StatusOK {
			if err := json.Unmarshal(recorder.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return recorder.Code
	}

	var summary agentSummary
	get("/", &summary)
	if len(summary.NeedsAction) != 1 || len(summary.NeedsAction[0].PullRequests) != 1 || summary.NeedsAction[0].PullRequests[0].Number != 1 {
		t.Errorf("want only the pull-request to rebase, got %+v", summary.NeedsAction)
	}
	if len(summary.NextPR) != 2 || summary.NextPR[0].Repo != "c/three" {
		t.Errorf("want the most merged project first, got %+v", summary.NextPR)
	}

	var project dashboardProject
	if get("/?repo=A/one", &project); len(project.PullRequests) != 2 {
		t.Errorf("want all pull-requests of one project, got %+v", project)
	}
	if code := get("/?repo=x/unknown", nil); code != http.StatusNotFound {
		t.Errorf("unknown project: got %d", code)
	}
	if got := getPage(handler).Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("browser: got %s", got)
	}
}

func TestDashboardCache(t *testing.T) {
	db := testStore(t)
	old := time.Now().Add(-time.Hour).UTC()
	if err := db.saveDashboard(dashboard{UpdatedAt: old, Since: "old"}); err != nil {
		t.Fatal(err)
	}
	release := make(chan error)
	loads := 0
	cache := newDashboardCache(db, func(context.Context) (dashboard, error) {
		loads++
		err := <-release
		return dashboard{UpdatedAt: time.Now().UTC(), Since: "new"}, err
	})
	ctx := context.Background()

	// old data from the disk at once, with one refresh for both requests
	for range 2 {
		if got, err := cache.instant(ctx); err != nil || got.Since != "old" || !got.Refreshing {
			t.Fatalf("want old data while refreshing, got %+v, %v", got, err)
		}
	}
	done := cache.refresh()
	release <- nil
	<-done
	if got, _ := cache.instant(ctx); got.Since != "new" || got.Refreshing || loads != 1 {
		t.Errorf("want new data after 1 load, got %+v after %d", got, loads)
	}
	if got, _ := cache.latest(ctx, false); got.Since != "new" || loads != 1 {
		t.Errorf("want recent data without a load, got %+v after %d", got, loads)
	}
	if got := newDashboardCache(db, nil).current; got.Since != "new" {
		t.Errorf("want new data in the store, got %+v", got)
	}

	// a failed refresh is reported and keeps the last data
	go func() { release <- errors.New("rate limited") }()
	if _, err := cache.latest(ctx, true); err == nil {
		t.Error("want the error of a forced refresh")
	}
	if got, err := cache.instant(ctx); err != nil || got.Since != "new" || got.RefreshError != "rate limited" {
		t.Errorf("want the last data with the error, got %+v, %v", got, err)
	}
}

func TestDashboardHandler(t *testing.T) {
	handler := dashboardHandler(newDashboardCache(testStore(t), func(context.Context) (dashboard, error) {
		return dashboard{}, errors.New("rate limited")
	}), newSuggester(t.TempDir(), t.TempDir(), testStore(t)))
	for path, want := range map[string]int{"/": http.StatusBadGateway, "/data.json": http.StatusBadGateway, "/unknown": http.StatusNotFound} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != want {
			t.Errorf("%s: got %d, want %d", path, recorder.Code, want)
		}
	}
	if code := getPage(handler).Code; code != http.StatusOK {
		t.Errorf("page works without data, got %d", code)
	}
}

func TestLeakedClasses(t *testing.T) {
	var leaked struct {
		Projects map[string]struct {
			Total      int `json:"total"`
			NoParent   int `json:"no_parent"`
			WithParent int `json:"with_parent"`
			Traits     int `json:"traits"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(leakedClasses, &leaked); err != nil {
		t.Fatal(err)
	}
	if len(leaked.Projects) == 0 {
		t.Error("no projects")
	}
	for repo, counts := range leaked.Projects {
		if counts.Total != counts.NoParent+counts.WithParent+counts.Traits {
			t.Errorf("%s: total does not match its parts: %+v", repo, counts)
		}
	}
}
