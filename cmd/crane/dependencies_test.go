package main

import (
	"reflect"
	"testing"
	"time"
)

func TestLowestPHP(t *testing.T) {
	for composerJSON, want := range map[string]string{
		`{"require": {"php": "^8.2"}}`:                                                "8.2.0",
		`{"require": {"php": "^8.4 || ^8.3"}}`:                                        "8.3.0",
		`{"require": {"php": "8.4.*"}}`:                                               "8.4.0",
		`{"require": {"php": ">=8.2.36 <8.3 || >=8.3.37 <8.4"}}`:                      "8.2.36",
		`{"require": {"php": ">=8.3"}, "config": {"platform": {"php": "8.5"}}}`:       "8.3.0",
		`{"require": {"ext-json": "*"}, "config": {"platform": {"php": "8.4.1"}}}`:    "8.4.1",
		`{"require": [], "config": {"platform": {"php": "8.3", "ext-redis": false}}}`: "8.3.0",
		`{"require": {"ext-json": "*"}}`:                                              "",
		``:                                                                            "",
	} {
		if got := lowestPHP(composerJSON); got != want {
			t.Errorf("%s: got %q, want %q", composerJSON, got, want)
		}
	}
}

func TestDevPackages(t *testing.T) {
	for composerJSON, want := range map[string]map[string]bool{
		`{"require": {"a/src": "^1"}, "require-dev": {"A/Dev": "^1"}}`:   {"a/dev": true},
		`{"require": {"a/both": "^1"}, "require-dev": {"a/both": "^1"}}`: {},
		`{"require": [], "require-dev": []}`:                             {},
		`{"require": {"a/src": "^1"}}`:                                   {},
	} {
		if got := devPackages(composerJSON); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v, want %v", composerJSON, got, want)
		}
	}
}

func TestSummarizeDependencies(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	got := summarizeDependencies("8.2.0", []shownPackage{
		{Name: "a/major", Version: "v9.6.39", Latest: "v11.5.58", ReleaseDate: "2026-12-07T00:00:00+00:00"},
		{Name: "a/minor", Version: "2.9.5", Latest: "2.10.0", ReleaseDate: "2026-12-16T00:00:00+00:00"},
		{Name: "a/zero", Version: "0.2.1", Latest: "0.3.0", ReleaseDate: "2026-11-17T00:00:00+00:00"},
		{Name: "a/newest", Version: "1.5", Latest: "1.5", ReleaseDate: "2014-01-05T00:00:00+00:00"},
		{Name: "a/needs-higher-php", Version: "8.0.1", Latest: "7.4.9", ReleaseDate: "2026-12-07T00:00:00+00:00"},
		{Name: "a/local", Version: "dev-main", Latest: "", ReleaseDate: "2026-12-07T00:00:00+00:00"},
	}, map[string]bool{"a/minor": true, "a/newest": true}, now)
	want := &projectDependencies{PHP: "8.2.0", Total: 5, MedianAgeDays: 10, Bumps: []dependencyBump{
		{Name: "a/major", From: "9.6.39", To: "11.5.58", Major: true},
		{Name: "a/minor", From: "2.9.5", To: "2.10.0", Dev: true},
		{Name: "a/zero", From: "0.2.1", To: "0.3.0", Major: true},
	}, Src: &dependencyGroup{Total: 3, MedianAgeDays: 10}, Dev: &dependencyGroup{Total: 2, MedianAgeDays: 4729}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := summarizeDependencies("8.2.0", nil, nil, now); got != nil {
		t.Errorf("got %+v, want nil", got)
	}
}
