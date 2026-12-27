package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestDownloadCandidates(t *testing.T) {
	downloads := func(count int) *int { return &count }
	popular := []downloadedPackage{
		{Repo: "a/one", Package: "a/part", Downloads30d: 50},
		{Repo: "A/One", Package: "a/one", Downloads30d: 90},
		{Repo: "symfony/console", Package: "symfony/console", Downloads30d: 100},
		{Repo: "phpstan/phpstan", Package: "phpstan/phpstan", Downloads30d: 100},
		{}, // not on GitHub
	}
	projects := []listedProject{
		{Repo: "b/listed", Package: "b/listed", Downloads30d: downloads(70)},
		{Repo: "c/avoided", Package: "c/avoided", Downloads30d: downloads(80), Avoid: json.RawMessage(`{}`)},
		{Repo: "d/not-on-packagist"},
	}

	got := downloadCandidates(popular, projects)
	if len(got) != 2 || got[0].Package != "a/one" || got[0].Listed || got[1].Repo != "b/listed" || !got[1].Listed {
		t.Errorf("want a/one once and b/listed, got %+v", got)
	}
}

func TestMostDownloaded(t *testing.T) {
	packages := []downloadedPackage{{Repo: "a/mine", MergedPRs30d: 50, mine: 1}, {Repo: "b/slow", MergedPRs30d: 19}}
	for range downloadsLimit + 1 {
		packages = append(packages, downloadedPackage{Repo: "c/active", MergedPRs30d: 20})
	}
	got := mostDownloaded(packages)
	if len(got) != downloadsLimit || got[0].Repo != "c/active" {
		t.Errorf("want %d active packages without my pull-requests, got %+v", downloadsLimit, got)
	}
}

func TestGithubRepoRegex(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/dompdf/dompdf.git": "dompdf/dompdf",
		"https://github.com/aws/aws.php/":      "aws/aws.php",
		"git@github.com:a/b.git":               "a/b",
		"https://gitlab.com/a/b":               "",
	} {
		got := ""
		if match := githubRepoRegex.FindStringSubmatch(url); match != nil {
			got = match[1]
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", url, got, want)
		}
	}
}

func TestLoadDownloadsFromCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "downloads.json")
	now := time.Now().UTC()
	if err := writeJSON(path, downloadsCache{UpdatedAt: now.Add(-time.Hour), Packages: []downloadedPackage{{Repo: "a/one"}}}); err != nil {
		t.Fatal(err)
	}
	got, err := loadDownloads(context.Background(), "", path, nil, now)
	if err != nil || len(got) != 1 || got[0].Repo != "a/one" {
		t.Errorf("want the cached package, got %+v, %v", got, err)
	}
}
