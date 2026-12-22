package main

import (
	"bytes"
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
	want := map[string]bool{
		"codeigniter4/codeigniter4": true,
		"craftcms/cms":              true,
		"freshrss/freshrss":         true,
	}
	if got := skipRebaseRepos(preferences); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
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

	want := `== up-to-date: 1
== rebased: 2
  b/b  https://github.com/b/b/pull/1  1 commits behind main
  b/b  https://github.com/b/b/pull/2  3 commits behind main
== conflict - rebase by hand: 1
  c/c  https://github.com/c/c/pull/3  

Rebased 2 of 4 open pull-requests in 1 projects
`
	if out.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}
