package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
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
		"conflict and CI":       {code: `{"mergeable": "CONFLICTING", ` + failing + `}`, want: []string{"conflict", "CI failing"}},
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
		{"context": "coverage/coveralls", "state": "FAILURE"},
		{"context": "ci/build", "state": "ERROR"}
	]`), &checks); err != nil {
		t.Fatal(err)
	}

	failed, ignored := splitFailedChecks(checks)
	if want := []string{"Code Coverage", "PHP Lint", "ci/build"}; !reflect.DeepEqual(failed, want) {
		t.Errorf("failed: got %v, want %v", failed, want)
	}
	if want := []string{"SonarCloud Code Analysis", "coverage/coveralls", "dependency-security / npm audit (all)"}; !reflect.DeepEqual(ignored, want) {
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
			[]listedProject{{Repo: "a/one"}, {Repo: "b/two"}},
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
	if len(one.PullRequests) != 3 || one.PullRequests[0].URL != "open" || !one.PullRequests[0].Draft {
		t.Errorf("want the open draft once and first, got %+v", one.PullRequests)
	}
	if one.NoNewPRs || !projects[1].NoNewPRs {
		t.Error("only b/two is paused")
	}
	if build(time.Date(2027, 7, 1, 0, 0, 0, 0, time.UTC))[1].NoNewPRs {
		t.Error("the pause ends in its until month")
	}
}

func TestDashboardHandler(t *testing.T) {
	loads := 0
	var loadErr error
	handler := dashboardHandler(func(context.Context) (dashboard, error) {
		loads++
		return dashboard{UpdatedAt: time.Now()}, loadErr
	})
	get := func(path string) int {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		return recorder.Code
	}

	if code := get("/"); code != http.StatusOK || loads != 0 {
		t.Errorf("page: got %d with %d loads", code, loads)
	}
	get("/data.json")
	if get("/data.json"); loads != 1 {
		t.Errorf("want data kept in memory, got %d loads", loads)
	}
	loadErr = errors.New("rate limited")
	if code := get("/data.json?fresh=1"); code != http.StatusBadGateway || loads != 2 {
		t.Errorf("fresh: got %d with %d loads", code, loads)
	}
}
