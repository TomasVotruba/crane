package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// lowercased repositories where maintainers ask for signed commits, rebased in the local clone, as GitHub rebase drops the signatures
var signedRebaseRepos = map[string]bool{
	"phpmailer/phpmailer": true, // https://github.com/PHPMailer/PHPMailer/pull/3450#issuecomment-8152564375
}

// commits fetched at most to reach the base commit of a pull-request in a shallow clone
const signedRebaseDepth = "500"

var errRebaseConflict = errors.New("conflict")

// one at a time, git locks the clone while it fetches
var signedRebaseLock sync.Mutex

// rebaseSigned rebases the pull-request in a temporary worktree of the clone, so its checkout and branches stay as they are,
// and pushes it only when every commit is signed
func rebaseSigned(ctx context.Context, clonesDir string, pr rebaseCandidate) error {
	signedRebaseLock.Lock()
	defer signedRebaseLock.Unlock()

	clone := filepath.Join(clonesDir, filepath.FromSlash(pr.Repository.NameWithOwner))
	if _, err := os.Stat(clone); err != nil {
		return errors.New("no local clone to rebase with signed commits")
	}
	base, head := pr.BaseRef.Target.Oid, pr.HeadOid
	for ref, url := range map[string]string{"refs/heads/" + pr.Base: pr.Repository.SSHURL, "refs/heads/" + pr.Head: pr.HeadRepository.SSHURL} {
		if _, err := runGit(ctx, clone, "fetch", "--quiet", "--no-tags", "--depth", signedRebaseDepth, url, ref); err != nil {
			return err
		}
	}

	// a wrong count means the clone is too shallow, the rebase would take commits of the base too
	count, err := runGit(ctx, clone, "rev-list", "--count", base+".."+head)
	if err != nil {
		return err
	}
	if count != fmt.Sprint(pr.Commits.TotalCount) {
		return fmt.Errorf("%s commits found instead of %d, rebase by hand", count, pr.Commits.TotalCount)
	}

	temp, err := os.MkdirTemp("", "crane-rebase-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	worktree := filepath.Join(temp, "worktree")
	if _, err := runGit(ctx, clone, "worktree", "add", "--quiet", "--detach", worktree, head); err != nil {
		return err
	}
	defer runGit(context.WithoutCancel(ctx), clone, "worktree", "remove", "--force", worktree)

	if _, err := runGit(ctx, worktree, "rebase", "--quiet", "--force-rebase", "--gpg-sign", base); err != nil {
		if unmerged, _ := runGit(ctx, worktree, "ls-files", "--unmerged"); unmerged != "" {
			return errRebaseConflict
		}
		return err
	}

	commits, err := runGit(ctx, worktree, "rev-list", base+"..HEAD")
	if err != nil {
		return err
	}
	for _, commit := range strings.Fields(commits) {
		content, err := runGit(ctx, worktree, "cat-file", "commit", commit)
		if err != nil {
			return err
		}
		headers, _, _ := strings.Cut(content, "\n\n")
		if !strings.Contains(headers, "\ngpgsig ") {
			return fmt.Errorf("commit %.9s is not signed, not pushed", commit)
		}
	}

	branch := "refs/heads/" + pr.Head
	_, err = runGit(ctx, worktree, "push", "--quiet", "--force-with-lease="+branch+":"+head, pr.HeadRepository.SSHURL, "HEAD:"+branch)
	return err
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	output, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		return "", fmt.Errorf("git %s: %s", args[0], strings.ReplaceAll(text, "\n", " "))
	}
	return text, nil
}
