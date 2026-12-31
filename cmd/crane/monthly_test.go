package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestPackageName(t *testing.T) {
	for code, want := range map[string]string{
		`{"name": "Codeigniter4/Framework"}`: "codeigniter4/framework",
		`{"require": {}}`:                    "",
		`{"name": "no-vendor"}`:              "",
		``:                                   "",
	} {
		if got := packageName(code); got != want {
			t.Errorf("%q: got %q, want %q", code, got, want)
		}
	}
}

func TestSameOwner(t *testing.T) {
	for url, want := range map[string]bool{
		"https://github.com/filamentphp/panels":        true,
		"https://github.com/FilamentPHP/filament.git":  true,
		"https://github.com/laravel/react-starter-kit": false,
		"https://github.com/filamentphp-other/panels":  false,
	} {
		if got := sameOwner(url, "filamentphp/filament"); got != want {
			t.Errorf("%s: got %t, want %t", url, got, want)
		}
	}
}

func TestLoadMonthlyFromCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monthly.json")
	now := time.Now().UTC()
	downloads := 500
	cached := map[string]monthlyNumbers{"a/one": {MergedPRs: 40, Package: "a/one", Downloads: &downloads, Dependencies: &projectDependencies{PHP: "8.2.0", Total: 12}}, "b/two": {MergedPRs: 5}}
	if err := writeJSON(path, monthlyCache{UpdatedAt: now.Add(-time.Hour), Projects: cached}); err != nil {
		t.Fatal(err)
	}

	monthly, err := loadMonthly(context.Background(), "", path, []string{"a/one", "b/two"}, now)
	if err != nil {
		t.Fatal(err)
	}
	projects := []listedProject{{Repo: "a/one", MergedPRs30d: 30}, {Repo: "b/two"}, {Repo: "c/new", MergedPRs30d: 7}}
	addMonthly(projects, monthly)
	if projects[0].MergedPRs30d != 40 || projects[0].Downloads30d == nil || *projects[0].Downloads30d != 500 {
		t.Errorf("want fresh numbers, got %+v", projects[0])
	}
	if projects[0].Dependencies == nil || projects[0].Dependencies.Total != 12 {
		t.Errorf("want dependencies from the export, got %+v", projects[0].Dependencies)
	}
	if projects[1].Downloads30d != nil {
		t.Errorf("want no downloads outside Packagist, got %+v", projects[1])
	}
	if projects[2].MergedPRs30d != 7 {
		t.Errorf("want the count from projects.json kept, got %+v", projects[2])
	}
}
