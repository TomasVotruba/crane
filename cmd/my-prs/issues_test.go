package main

import (
	"strings"
	"testing"
)

func testPullRequest(repo, state, url string) pullRequest {
	pr := pullRequest{CreatedAt: "2026-12-10T10:00:00Z", State: state, URL: url}
	pr.Repository.NameWithOwner = repo
	return pr
}

func TestProjectIssues(t *testing.T) {
	conflicting := testPullRequest("b/two", "OPEN", "url-open")
	conflicting.Mergeable = "CONFLICTING"

	issues := projectIssues([]pullRequest{
		testPullRequest("b/two", "MERGED", "url-merged"),
		conflicting,
		testPullRequest("b/two", "CLOSED", "url-closed"),
		testPullRequest("a/one", "MERGED", "url-one"),
		testPullRequest("c/three", "CLOSED", "url-three"),
	})

	if len(issues) != 2 || issues[0].Title != "a/one - 1/1" || issues[1].Title != "b/two - 1/2" {
		t.Fatalf("unexpected issues: %+v", issues)
	}
	if !strings.Contains(issues[0].Body, "needs more PRs") || strings.Contains(issues[1].Body, "needs more PRs") {
		t.Error("only a project with all merged needs more PRs")
	}
	want := "- [ ] 2026-12-10 url-open 🔴 **needs rebase**\n- [x] 2026-12-10 url-merged\n"
	if !strings.HasSuffix(issues[1].Body, want) {
		t.Errorf("unexpected body: %s", issues[1].Body)
	}
}

func TestIssueRepo(t *testing.T) {
	for title, want := range map[string]string{
		"craftcms/cms - 30/33": "craftcms/cms",
		"Pull-requests log":    "",
		"Fix a/b - now":        "",
	} {
		if got := (issue{Title: title}).repo(); got != want {
			t.Errorf("%q: got %q, want %q", title, got, want)
		}
	}
}
