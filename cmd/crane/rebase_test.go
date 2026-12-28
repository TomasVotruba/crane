package main

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func TestSkipRebaseRepos(t *testing.T) {
	preferences := map[string]map[string]json.RawMessage{
		"craftcms/cms":      {"no_rebase": json.RawMessage(`{"reason":"CI restarts"}`)},
		"FreshRSS/FreshRSS": {"merge_only": json.RawMessage(`{"branch":"edge"}`)},
		"laravel/framework": {"no_rebase": json.RawMessage(`null`), "base_branch": json.RawMessage(`"13.x"`)},
	}
	want := map[string]string{
		"codeigniter4/codeigniter4": "commits must carry my SSH signature, GitHub rebase drops it",
		"phpmailer/phpmailer":       "commits must carry my SSH signature, GitHub rebase drops it",
		"sebastianbergmann/phpunit": "maintainer asked to stop updating pull-requests, see https://github.com/sebastianbergmann/phpunit/pull/7267#issuecomment-8022211186",
		"craftcms/cms":              "no rebase preference",
		"freshrss/freshrss":         "no rebase preference",
	}
	if got := skipRebaseRepos(preferences); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestRebasePullRequestKnownUpToDate(t *testing.T) {
	pr := rebaseCandidate{URL: "https://github.com/a/a/pull/1"}
	pr.Repository.NameWithOwner = "a/a"

	// no token and no network: an up-to-date pull-request needs no call
	got := rebasePullRequest(context.Background(), "", pr, map[string]string{}, 0)
	if got.Status != "up-to-date" {
		t.Fatalf("got %q, want up-to-date", got.Status)
	}
}

func TestPrintRebaseResults(t *testing.T) {
	results := []rebaseResult{
		{Status: "up-to-date", Repo: "a/a", URL: "https://github.com/a/a/pull/1"},
		{Status: "rebased", Repo: "b/b", URL: "https://github.com/b/b/pull/2", Note: "3 commits behind main"},
		{Status: "conflict", Repo: "c/c", URL: "https://github.com/c/c/pull/3"},
		{Status: "rebased", Repo: "b/b", URL: "https://github.com/b/b/pull/1", Note: "1 commits behind main"},
	}
	var out bytes.Buffer
	printRebaseResults(&out, results, 4)

	want := `a/a
  = https://github.com/a/a/pull/1  up-to-date
b/b
  ✓ https://github.com/b/b/pull/1  rebased, 1 commits behind main
  ✓ https://github.com/b/b/pull/2  rebased, 3 commits behind main
c/c
  ✗ https://github.com/c/c/pull/3  conflict - rebase by hand

Rebased 2 of 4 open pull-requests in 1 projects, 1 with a conflict
`
	if out.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestCompareQuery(t *testing.T) {
	pr := rebaseCandidate{Base: "4.x", Head: "types"}
	pr.Repository.NameWithOwner = "doctrine/orm"
	pr.HeadOwner.Login = "TomasVotruba"

	query, variables := compareQuery([]rebaseCandidate{pr})
	wantQuery := "query($o0: String!, $n0: String!, $b0: String!, $h0: String!) {\n" +
		"p0: repository(owner: $o0, name: $n0) { ref(qualifiedName: $b0) { compare(headRef: $h0) { behindBy } } }\n}"
	if query != wantQuery {
		t.Fatalf("got:\n%s\nwant:\n%s", query, wantQuery)
	}
	wantVariables := map[string]any{"o0": "doctrine", "n0": "orm", "b0": "4.x", "h0": "TomasVotruba:types"}
	if !reflect.DeepEqual(variables, wantVariables) {
		t.Fatalf("got %v, want %v", variables, wantVariables)
	}
}
