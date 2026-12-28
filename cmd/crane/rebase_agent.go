package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// startRebase runs one agent that resolves conflicts of the pull-requests; only those that need a rebase now are
// taken, so no other text gets to its prompt. The run has no repository, as it works on more of them.
func (s *suggester) startRebase(projects []dashboardProject, urls []string) (int64, error) {
	picked := []string{}
	for _, project := range projects {
		if _, skipped := alwaysSkipRebase[project.Repo]; skipped && project.Repo != "codeigniter4/CodeIgniter4" && project.Repo != "PHPMailer/PHPMailer" {
			continue // the maintainer does not want updates; codeigniter4 and PHPMailer are skipped only on GitHub, they are fine by hand
		}
		for _, pr := range project.PullRequests {
			if slices.Contains(pr.Actions, "needs rebase") && slices.Contains(urls, pr.URL) {
				picked = append(picked, pr.URL)
			}
		}
	}
	if len(picked) == 0 {
		return 0, errors.New("no pull-request to rebase, reload the page")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	runs, err := s.store.agentRuns()
	if err != nil {
		return 0, err
	}
	running := 0
	for _, run := range runs {
		if run.Status != "running" {
			continue
		}
		if run.Repo == "" {
			return 0, errors.New("an agent already rebases pull-requests")
		}
		running++
	}
	if running >= maxAgents {
		return 0, fmt.Errorf("%d agents already run, wait for one to finish", maxAgents)
	}

	now := time.Now().UTC()
	run := agentRun{Rule: fmt.Sprintf("rebase all (%d)", len(picked)), Status: "running", StartedAt: now,
		Log: filepath.Join(filepath.Dir(s.path), "agents", "rebase-all-"+now.Format("20060102-150405")+".log")}
	if run.ID, err = s.store.addAgentRun(run); err != nil {
		return 0, err
	}
	finish := func(output string, err error) {
		run.Status = "done"
		run.Title = rebaseSummary(output)
		if err != nil || run.Title == "" {
			run.Status = "failed"
		}
		if err := s.store.finishAgentRun(run, time.Now().UTC()); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		if run.Status == "done" {
			s.notify("Rebase of conflicts finished", run.Title)
		} else {
			s.notify("Rebase of conflicts failed", run.Rule)
		}
	}
	if err := s.startAgent(run, rebasePrompt(picked, s.clonesDir), finish); err != nil {
		finish("", err)
		return 0, err
	}
	return run.ID, nil
}

func rebasePrompt(urls []string, clonesDir string) string {
	return "Resolve the conflicts of these pull-requests of mine and rebase each on the latest version of its target branch:\n\n" +
		strings.Join(urls, "\n") + "\n\n" +
		"Follow \"Pull-requests to listed projects\" in CLAUDE.md, preferences.json and the memory notes of this project; " +
		"where a project has `merge_only`, merge the base branch instead and never force-push, where it has `no_rebase`, leave the pull-request alone; " +
		"where it has `no_rebase_files`, list the conflicting files first with `git merge-tree --write-tree --name-only` and leave the pull-request alone when all of them are in `files`. " +
		"The clones are in " + clonesDir + "/<owner>/<repo>. Other agents may work there, so use a worktree of your own for each pull-request and remove it afterwards, unless the notes say otherwise for the project. " +
		"Keep the changes of the pull-request and of the base branch, review the result against the old diff, and push with `--force-with-lease` only to the branch of the pull-request.\n\n" +
		"Do not open, close, merge or comment on any pull-request and do not open a browser. Nobody answers questions here. " +
		"When a pull-request is blocked, leave it as it was, say why and go on with the next one. " +
		"End with exactly this line, without any formatting around it:\n\n" +
		"REBASE-SUMMARY: <how many of " + fmt.Sprint(len(urls)) + " are rebased, and the links of those that are not, with the reason>"
}

// rebaseSummary is the last REBASE-SUMMARY line the agent wrote
func rebaseSummary(output string) string {
	const marker = "REBASE-SUMMARY:"
	at := strings.LastIndex(output, marker)
	if at < 0 {
		return ""
	}
	line, _, _ := strings.Cut(output[at+len(marker):], "\n")
	return strings.Trim(strings.TrimSpace(line), "`*")
}
