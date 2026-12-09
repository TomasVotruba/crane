package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLocalClones(t *testing.T) {
	dir := t.TempDir()
	for _, repo := range []string{"laravel/framework", "Cacti/cacti"} {
		path := filepath.Join(dir, repo)
		if out, err := exec.Command("git", "init", "-q", "-b", "main", path).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, out)
		}
	}
	// a worktree has a .git file, it is skipped
	worktree := filepath.Join(dir, "laravel", "framework-wt-types")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: ../framework/.git/worktrees/types\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// an owner directory without clones is skipped
	if err := os.MkdirAll(filepath.Join(dir, "infection"), 0o755); err != nil {
		t.Fatal(err)
	}

	clones, err := localClones(dir)
	if err != nil {
		t.Fatal(err)
	}

	want := []clone{
		{Repo: "Cacti/cacti", Branch: "main"},
		{Repo: "laravel/framework", Branch: "main"},
	}
	if !reflect.DeepEqual(clones, want) {
		t.Errorf("got %+v, want %+v", clones, want)
	}
}
