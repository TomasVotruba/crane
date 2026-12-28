package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRebaseSigned(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Skipf("no ssh-keygen: %s", out)
	}
	config := filepath.Join(root, "gitconfig")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(config, "[user]\n\tname = Test\n\temail = test@example.com\n\tsigningkey = "+key+".pub\n[gpg]\n\tformat = ssh\n")
	t.Setenv("GIT_CONFIG_GLOBAL", config)

	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := runGit(context.Background(), dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	upstream, fork := filepath.Join(root, "upstream"), filepath.Join(root, "fork.git")
	clones := filepath.Join(root, "clones")
	clone := filepath.Join(clones, "a", "one")
	commit := func(file, content string) {
		t.Helper()
		write(filepath.Join(upstream, file), content)
		git(upstream, "add", ".")
		git(upstream, "commit", "-q", "-m", "change "+file)
	}

	git(root, "init", "-q", "-b", "main", upstream)
	commit("a.txt", "a")
	git(upstream, "checkout", "-q", "-b", "feature")
	commit("b.txt", "b")
	commit("c.txt", "c")
	git(root, "clone", "-q", "--bare", upstream, fork)
	git(upstream, "checkout", "-q", "main")
	commit("d.txt", "d")
	git(root, "clone", "-q", "--depth", "1", "file://"+upstream, clone)

	pr := rebaseCandidate{Base: "main", Head: "feature", HeadOid: git(fork, "rev-parse", "feature")}
	pr.Repository.NameWithOwner, pr.Repository.SSHURL = "a/one", "file://"+upstream
	pr.HeadRepository.SSHURL = "file://" + fork
	pr.BaseRef.Target.Oid = git(upstream, "rev-parse", "main")

	pr.Commits.TotalCount = 3
	if err := rebaseSigned(context.Background(), clones, pr); err == nil || git(fork, "rev-parse", "feature") != pr.HeadOid {
		t.Fatalf("a wrong count of commits must not be pushed, got %v", err)
	}

	pr.Commits.TotalCount = 2
	if err := rebaseSigned(context.Background(), clones, pr); err != nil {
		t.Fatal(err)
	}
	if parent := git(fork, "rev-parse", "feature~2"); parent != pr.BaseRef.Target.Oid {
		t.Errorf("not rebased on the base, got %s", parent)
	}
	for _, rev := range []string{"feature", "feature~1"} {
		if !strings.Contains(git(fork, "cat-file", "commit", rev), "BEGIN SSH SIGNATURE") {
			t.Errorf("%s is not signed", rev)
		}
	}
	if worktrees := git(clone, "worktree", "list"); strings.Contains(worktrees, "\n") {
		t.Errorf("the worktree is left behind: %s", worktrees)
	}

	commit("b.txt", "other")
	pr.HeadOid, pr.BaseRef.Target.Oid = git(fork, "rev-parse", "feature"), git(upstream, "rev-parse", "main")
	if err := rebaseSigned(context.Background(), clones, pr); !errors.Is(err, errRebaseConflict) {
		t.Errorf("got %v, want a conflict", err)
	}
	if git(fork, "rev-parse", "feature") != pr.HeadOid {
		t.Error("a conflict must not be pushed")
	}
}
