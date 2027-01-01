package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestScanBaselines(t *testing.T) {
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	baseline := func(count int) string {
		return fmt.Sprintf("parameters:\n\tignoreErrors:\n\t\t-\n\t\t\tmessage: '#^Method A\\:\\:run\\(\\) has no return type specified\\.$#'\n\t\t\tidentifier: missingType.return\n\t\t\tcount: %d\n\t\t\tpath: src/A.php\n", count)
	}

	clones := t.TempDir()
	clone := filepath.Join(clones, "a/fat")
	write(filepath.Join(clone, "composer.json"), `{"require-dev": {"phpstan/phpstan": "^2.1", "phpstan/phpstan-strict-rules": "^2.0"}}`)
	write(filepath.Join(clone, "phpstan.neon"), "includes:\n\t- build/phpstan-baseline.neon\nparameters:\n\tlevel: 6\n")
	write(filepath.Join(clone, "build/phpstan-baseline.neon"), baseline(7))
	write(filepath.Join(clone, "src/A.php"), "<?php")
	git(clone, "init", "--quiet")
	git(clone, "add", ".")
	git(clone, "commit", "--quiet", "-m", "first")
	git(clone, "update-ref", scanRef, "HEAD")
	// the checkout moves on to a pull-request branch, the fetched base branch stays
	write(filepath.Join(clone, "build/phpstan-baseline.neon"), baseline(900))
	if err := os.MkdirAll(filepath.Join(clones, "b/no-ref"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(filepath.Join(clones, "b/no-ref"), "init", "--quiet")

	scanDir := t.TempDir()
	repos := []string{"a/fat", "b/no-ref", "c/no-clone"}
	scans, read := scanBaselines(context.Background(), clones, scanDir, repos, nil)
	phpstan := scans["a/fat"].Tools.PHPStan
	if read != 1 || len(scans) != 1 || phpstan == nil || phpstan.Level != "6" || phpstan.Baseline == nil || phpstan.Baseline.Errors != 7 || !reflect.DeepEqual(phpstan.Extensions, []string{"phpstan/phpstan-strict-rules"}) {
		t.Fatalf("got %+v, read %d", scans, read)
	}
	if left, _ := os.ReadDir(scanDir); len(left) != 0 {
		t.Errorf("%d files left in the scan directory", len(left))
	}
	if status := git(clone, "status", "--porcelain"); status != "M build/phpstan-baseline.neon" {
		t.Errorf("the clone changed: %q", status)
	}

	// the same commit is not read again
	if _, read := scanBaselines(context.Background(), clones, scanDir, repos, scans); read != 0 {
		t.Errorf("read %d again", read)
	}
	git(clone, "commit", "--quiet", "-am", "more errors")
	git(clone, "update-ref", scanRef, "HEAD")
	scans, read = scanBaselines(context.Background(), clones, scanDir, repos, scans)
	if read != 1 || scans["a/fat"].Tools.PHPStan.Baseline.Errors != 900 {
		t.Errorf("got %+v, read %d", scans, read)
	}

	// only the files the detection reads are written
	files, err := exportTree(context.Background(), clone, scanDir, toolFileRegex.MatchString)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(files, "src/A.php")); err == nil {
		t.Error("the source code was written too")
	}
	if _, err := os.Stat(filepath.Join(files, "build/phpstan-baseline.neon")); err != nil {
		t.Error(err)
	}
}

func TestToolFileRegex(t *testing.T) {
	for path, want := range map[string]bool{
		"composer.json": true, "api/composer.lock": true, "vendor-bin/phpstan/composer.json": true, "phpstan.neon.dist": true, "build/phpstan-baseline.neon": true,
		"phpstan-baseline.php": true, "tests/PHPStan/Baseline.php": true, "Makefile": true, "package.json": true, ".phive/phars.xml": true, ".github/workflows/ci.yaml": true,
		".github/actions/setup/action.yml": true, ".gitlab-ci.yml": true, ".travis.yml": true, ".circleci/config.yml": true,
		"src/A.php": false, "docs/Makefile.md": false, "js/package.json": false, "src/composer.json.twig": false, "config/services.yml": false, "README.md": false,
	} {
		if got := toolFileRegex.MatchString(path); got != want {
			t.Errorf("%s: got %v, want %v", path, got, want)
		}
	}
}

func TestFatBaselines(t *testing.T) {
	scans := map[string]baselineScan{}
	var repos []string
	for i := range 35 {
		repo := fmt.Sprintf("a/project-%d", i)
		repos = append(repos, repo)
		scans[repo] = baselineScan{Tools: projectTools{PHPStan: &usedTool{Level: "5", Baseline: &phpstanBaseline{Errors: i * 100, Fixability: 40}, Extensions: []string{"phpstan/phpstan-strict-rules"}}}}
	}
	scans["a/project-3"] = baselineScan{Tools: projectTools{PHPStan: &usedTool{Level: "8"}}}
	scans["b/not-read"] = baselineScan{Tools: projectTools{PHPStan: &usedTool{Baseline: &phpstanBaseline{Errors: 99999}}}}

	got := fatBaselines(repos, scans)
	// the most errors first; not without a baseline, with an empty one, or a project that is not among the read ones
	if len(got) != 30 || got[0].Repo != "a/project-34" || got[0].Errors != 3400 || got[0].Level != "5" || got[0].Fixability != 40 || len(got[0].Extensions) != 1 || got[29].Repo != "a/project-5" {
		t.Errorf("got %+v", got)
	}
}

func TestMostStars(t *testing.T) {
	var projects []listedProject
	for i := range 120 {
		projects = append(projects, listedProject{Repo: fmt.Sprintf("a/project-%d", i), Stars: i})
	}
	projects = append(projects, listedProject{Repo: "a/avoided", Stars: 999, Avoid: json.RawMessage(`{"reason": "x"}`)})
	if got := mostStars(projects); len(got) != 100 || got[0] != "a/project-119" || got[99] != "a/project-20" {
		t.Errorf("got %d, %v", len(got), got[:2])
	}
}
