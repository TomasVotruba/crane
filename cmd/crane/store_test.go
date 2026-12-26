package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T) *store {
	t.Helper()
	db, err := openStore(filepath.Join(t.TempDir(), "crane.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestStoreDashboard(t *testing.T) {
	db := testStore(t)
	if got, err := db.loadDashboard(); err != nil || !got.UpdatedAt.IsZero() {
		t.Fatalf("want an empty dashboard, got %+v, %v", got, err)
	}

	merged := "2026-12-20T10:00:00Z"
	stars := 7
	want := dashboard{UpdatedAt: time.Date(2026, 12, 21, 8, 0, 0, 5, time.UTC), Since: "2026-12-03", Projects: []dashboardProject{
		{listedProject: listedProject{Repo: "b/two", Stars: 10, UsageScore: &stars}, Merged: 1, LastMergedAt: merged, PullRequests: []dashboardPullRequest{
			{Number: 2, URL: "https://github.com/b/two/pull/2", Title: "Second", Branch: "second", State: "merged", CreatedAt: "2026-12-19", MergedAt: &merged, Actions: []string{}},
			{Number: 1, URL: "https://github.com/b/two/pull/1", Title: "First", State: "open", Draft: true, CI: "failure", Conflict: true,
				Actions: []string{"needs rebase", "CI failing"}, FailedChecks: []string{"tests"}, IgnoredChecks: []string{"coverage"}},
		}},
		{listedProject: listedProject{Repo: "a/one"}, CanTakeNext: true, PullRequests: []dashboardPullRequest{}},
	}}
	if err := db.saveDashboard(want); err != nil {
		t.Fatal(err)
	}
	got, err := db.loadDashboard()
	if err != nil {
		t.Fatal(err)
	}
	// the page reads JSON, where nil and empty values are the same
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("want the same dashboard back\ngot  %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestStoreChecked(t *testing.T) {
	db := testStore(t)
	url := "https://github.com/a/one/pull/1"
	save := func(actions ...string) {
		t.Helper()
		if err := db.saveDashboard(dashboard{UpdatedAt: time.Now(), Projects: []dashboardProject{
			{listedProject: listedProject{Repo: "a/one"}, PullRequests: []dashboardPullRequest{{URL: url, Actions: actions}}},
		}}); err != nil {
			t.Fatal(err)
		}
	}

	save("new comment", "CI failing")
	if err := db.check(url, []string{"new comment", "CI failing"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.checked(); !reflect.DeepEqual(got, []string{url + " CI failing,new comment"}) {
		t.Errorf("want the sorted actions, got %v", got)
	}

	// the same actions keep it checked, other ones forget it
	save("CI failing", "new comment")
	if got, _ := db.checked(); len(got) != 1 {
		t.Errorf("want it still checked, got %v", got)
	}
	save("new comment")
	if got, _ := db.checked(); len(got) != 0 {
		t.Errorf("want it forgotten, got %v", got)
	}
}

func TestCheckedHandler(t *testing.T) {
	db := testStore(t)
	handler := dashboardHandler(newDashboardCache(db, nil), newSuggester(t.TempDir(), t.TempDir(), db))
	post := func(contentType, body string) int {
		request := httptest.NewRequest(http.MethodPost, "/checked", strings.NewReader(body))
		request.Header.Set("Content-Type", contentType)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}

	if code := post("text/plain", `{"url":"x","actions":["new comment"]}`); code != http.StatusUnsupportedMediaType {
		t.Errorf("form posts from other sites: got %d", code)
	}
	if code := post("application/json", `{"url":"x"}`); code != http.StatusBadRequest {
		t.Errorf("without actions: got %d", code)
	}
	if code := post("application/json", `{"url":"x","actions":["new comment"]}`); code != http.StatusNoContent {
		t.Errorf("valid: got %d", code)
	}
	if got, _ := db.checked(); !reflect.DeepEqual(got, []string{"x new comment"}) {
		t.Errorf("want it stored, got %v", got)
	}
}

func TestStoreAgentRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crane.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if runs, err := db.agentRuns(); err != nil || len(runs) != 0 {
		t.Fatalf("want no runs, got %v, %v", runs, err)
	}

	started := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	first := agentRun{Repo: "a/one", Rule: "simplify-empty-check", Status: "running", StartedAt: started, Log: "/logs/first.log"}
	second := agentRun{Repo: "b/two", Rule: "remove-useless-return-tag", Status: "running", StartedAt: started.Add(time.Minute), Log: "/logs/second.log"}
	for _, run := range []*agentRun{&first, &second} {
		if run.ID, err = db.addAgentRun(*run); err != nil {
			t.Fatal(err)
		}
	}

	finished := started.Add(10 * time.Minute)
	first.Status, first.Link, first.Title, first.Body = "done", "https://github.com/a/one/compare/main...me:branch", "[php] Simplify", "Two\nlines"
	first.FinishedAt = &finished
	if err := db.finishAgentRun(first, finished); err != nil {
		t.Fatal(err)
	}
	if got, err := db.agentRuns(); err != nil || !reflect.DeepEqual(got, []agentRun{first, second}) {
		t.Errorf("got %+v, %v,\nwant %+v", got, err, []agentRun{first, second})
	}

	// the next server finds the table with all its columns, and closes the run nobody finishes anymore
	db.Close()
	if db, err = openStore(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restarted := started.Add(time.Hour)
	if err := db.failRunningRuns(restarted); err != nil {
		t.Fatal(err)
	}
	second.Status, second.FinishedAt = "failed", &restarted
	if got, err := db.agentRuns(); err != nil || !reflect.DeepEqual(got, []agentRun{first, second}) {
		t.Errorf("got %+v, %v,\nwant %+v", got, err, []agentRun{first, second})
	}
}

func TestFavorites(t *testing.T) {
	db := testStore(t)
	if err := db.saveDashboard(dashboard{UpdatedAt: time.Now(), Projects: []dashboardProject{
		{listedProject: listedProject{Repo: "a/one"}, CanTakeNext: true, Merged: 5},
		{listedProject: listedProject{Repo: "b/two"}, CanTakeNext: true},
	}}); err != nil {
		t.Fatal(err)
	}
	cache := newDashboardCache(db, nil)
	handler := dashboardHandler(cache, newSuggester(t.TempDir(), t.TempDir(), db))
	post := func(contentType, body string) int {
		request := httptest.NewRequest(http.MethodPost, "/favorite", strings.NewReader(body))
		request.Header.Set("Content-Type", contentType)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}
	next := func() []agentNext {
		t.Helper()
		loaded, err := cache.latest(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		return newAgentSummary(loaded).NextPR
	}

	for _, test := range []struct {
		contentType, body string
		want              int
	}{
		{"text/plain", `{"repo":"b/two","favorite":true}`, http.StatusUnsupportedMediaType},
		{"application/json", `{"repo":"b/two"}`, http.StatusBadRequest},
		{"application/json", `{"repo":"not/listed","favorite":true}`, http.StatusNotFound},
		{"application/json", `{"repo":"b/two","favorite":true}`, http.StatusNoContent},
		{"application/json", `{"repo":"b/two","favorite":true}`, http.StatusNoContent},
	} {
		if got := post(test.contentType, test.body); got != test.want {
			t.Errorf("%s: got %d, want %d", test.body, got, test.want)
		}
	}
	if got := next(); got[0].Repo != "b/two" || !got[0].Favorite || got[1].Favorite {
		t.Errorf("want the favorite first, got %+v", got)
	}

	if got := post("application/json", `{"repo":"b/two","favorite":false}`); got != http.StatusNoContent {
		t.Errorf("removing: got %d", got)
	}
	if got := next(); got[0].Repo != "a/one" || got[1].Favorite {
		t.Errorf("want no favorite, got %+v", got)
	}
}
