package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/urfave/cli/v3"
)

const (
	baselineScanLimit = 100              // projects with the most stars are read
	fatBaselineLimit  = 30               // of them are listed
	baselineTTL       = 10 * time.Minute // the server reads the clones again, only changed commits cost time
)

// toolFileRegex are the only files detectTools reads: composer files, CI, Makefile, PHPStan configs and baselines
var toolFileRegex = regexp.MustCompile(`(?i)(^|/)composer\.(json|lock)$|\.neon(\.dist)?$|(^|/)Makefile$|^\.phive/phars\.xml$|^\.(github|circleci|gitlab)/.*\.ya?ml$|^\.(gitlab-ci|travis)\.yml$|baseline[^/]*\.php$`)

// baselineScan are the tools of a project on a commit of its base branch
type baselineScan struct {
	Commit string       `json:"commit"`
	Tools  projectTools `json:"tools"`
}

// fatBaseline is a project that ignores many PHPStan errors
type fatBaseline struct {
	Repo       string   `json:"repo"`
	Errors     int      `json:"errors"`     // ignored in the baseline
	Fixability int      `json:"fixability"` // those a Rector rule fixes, 0-100 %
	Level      string   `json:"level"`      // empty if unknown
	Extensions []string `json:"extensions"`
}

func baselinesCommand() *cli.Command {
	return &cli.Command{
		Name:  "baselines",
		Usage: "list projects with the most errors ignored in the PHPStan baseline, read from the local clones",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "projects", Value: "projects.json", Usage: "listed projects"},
			&cli.StringFlag{Name: "dir", Value: defaultClonesDir, Usage: "directory with <owner>/<repo> clones"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			var projects []listedProject
			if err := readJSON(cmd.String("projects"), &projects); err != nil {
				return err
			}
			cacheDir, err := os.UserCacheDir()
			if err != nil {
				return err
			}
			path := filepath.Join(cacheDir, "crane", "baselines.json")
			scans := map[string]baselineScan{}
			// a missing or broken file only means all clones are read again
			_ = readJSON(path, &scans)

			started := time.Now()
			repos := mostStars(projects)
			scans, read := scanBaselines(ctx, cmd.String("dir"), filepath.Join(cacheDir, "crane", "scan"), repos, scans)
			if err := writeJSON(path, scans); err != nil {
				return err
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
			fmt.Fprintln(w, "REPOSITORY\tIGNORED ERRORS\tRECTOR FIXABLE\tLEVEL\tEXTENSIONS\t")
			for _, fat := range fatBaselines(repos, scans) {
				fmt.Fprintf(w, "%s\t%d\t%d %%\t%s\t%d\t\n", fat.Repo, fat.Errors, fat.Fixability, cmpOr(fat.Level, "?"), len(fat.Extensions))
			}
			if err := w.Flush(); err != nil {
				return err
			}
			fmt.Printf("\n%d projects with a scanned clone, %d read now, in %s\n", len(scans), read, time.Since(started).Round(time.Millisecond))
			return nil
		},
	}
}

func cmpOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// mostStars are the baselineScanLimit projects to read, without those marked avoid
func mostStars(projects []listedProject) []string {
	sorted := slices.DeleteFunc(slices.Clone(projects), func(project listedProject) bool { return project.Avoid != nil })
	sort.SliceStable(sorted, func(a, b int) bool { return sorted[a].Stars > sorted[b].Stars })
	repos := []string{}
	for _, project := range sorted[:min(baselineScanLimit, len(sorted))] {
		repos = append(repos, project.Repo)
	}
	return repos
}

// scanBaselines reads the tools of the projects from the base branch the suggestions scan fetched to their clones,
// all at once and without the network; a project is read again only when that commit changed. Projects without a
// clone or the fetched branch are left out. It also tells how many were read now.
func scanBaselines(ctx context.Context, clonesDir, scanDir string, repos []string, known map[string]baselineScan) (map[string]baselineScan, int) {
	results := make([]*baselineScan, len(repos))
	fresh := make([]bool, len(repos))
	limit := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i, repo := range repos {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			dir := filepath.Join(clonesDir, repo)
			output, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "--quiet", scanRef).Output()
			if err != nil {
				return
			}
			commit := strings.TrimSpace(string(output))
			if old, found := known[repo]; found && old.Commit == commit {
				results[i] = &old
				return
			}
			files, err := exportTree(ctx, dir, scanDir, toolFileRegex.MatchString)
			if err != nil {
				fmt.Fprintln(os.Stderr, "reading "+repo+":", err)
				return
			}
			defer os.RemoveAll(files)
			results[i], fresh[i] = &baselineScan{Commit: commit, Tools: detectTools(files)}, true
		})
	}
	wg.Wait()

	scans := map[string]baselineScan{}
	read := 0
	for i, result := range results {
		if result != nil {
			scans[repos[i]] = *result
		}
		if fresh[i] {
			read++
		}
	}
	return scans, read
}

// fatBaselines are the fatBaselineLimit projects with the most ignored errors, the repos keep the order of equal ones
func fatBaselines(repos []string, scans map[string]baselineScan) []fatBaseline {
	fat := []fatBaseline{}
	for _, repo := range repos {
		phpstan := scans[repo].Tools.PHPStan
		if phpstan == nil || phpstan.Baseline == nil || phpstan.Baseline.Errors == 0 {
			continue
		}
		fat = append(fat, fatBaseline{Repo: repo, Errors: phpstan.Baseline.Errors, Fixability: phpstan.Baseline.Fixability, Level: phpstan.Level, Extensions: append([]string{}, phpstan.Extensions...)})
	}
	sort.SliceStable(fat, func(a, b int) bool { return fat[a].Errors > fat[b].Errors })
	return fat[:min(fatBaselineLimit, len(fat))]
}
