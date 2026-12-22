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
	want := dashboard{UpdatedAt: time.Date(2026, 12, 21, 8, 0, 0, 5, time.UTC), FullAt: time.Date(2026, 12, 21, 7, 30, 0, 0, time.UTC), Since: "2026-12-03", Projects: []dashboardProject{
		{listedProject: listedProject{Repo: "b/two", Stars: 10, UsageScore: &stars}, Merged: 1, LastMergedAt: merged, PullRequests: []dashboardPullRequest{
			{Number: 2, URL: "https://github.com/b/two/pull/2", Title: "Second", State: "merged", CreatedAt: "2026-12-19", MergedAt: &merged, Actions: []string{}},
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
	handler := dashboardHandler(newDashboardCache(db, nil))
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
