package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	suggestTTL      = 24 * time.Hour  // clones are scanned once a day
	suggestLimit    = 10              // suggestions in each of the 2 tables on the homepage
	scanVersion     = 4               // raised when a scan finds more, older scans are thrown away
	suggestMaxFiles = 150             // a bigger change is too much for one pull-request
	hungryDays      = 30              // a project that merged my pull-request in these days wants more
	suggestMinFiles = 30              // a smaller change is not worth a pull-request, or is a leftover of an older one
	scanTimeout     = 5 * time.Minute // for one tool on one clone
	cloneTimeout    = 10 * time.Minute
	scanMemory      = "8589934592" // 8 GB of address space for one tool, it fails above
	maxAgents       = 4            // agents making a pull-request at the same time
	agentLogLimit   = 300          // last lines of the progress shown in the page
	rustorBinary    = "/var/www/rustor/target/release/rustor"
)

// rustorSets are scanned together, one table of rules for all of them
var rustorSets = []string{"dead-code", "code-quality", "coding-style", "type-declaration", "privatization", "php-version-based", "phpunit-code-quality"}

// neverSuggested are rules maintainers decline most of the time: strict types change behavior, the rest only moves
// whitespace or switches between static and self; names as ruleKey makes them
var neverSuggested = map[string]bool{
	"declarestricttypes":                 true,
	"safedeclarestricttypes":             true,
	"declarestricttypestests":            true,
	"oneuseperline":                      true,
	"dataproviderarrayitemsnewlined":     true,
	"convertstatictoself":                true,
	"thiscallonstaticmethodtostaticcall": true,
}

// easyStep is a small change maintainers merge without a debate, made as one pull-request
type easyStep struct {
	Name  string
	Rules []string
}

// easySteps go first, in this order, before any other rule of the scan
var easySteps = []easyStep{
	{"dead docblocks", []string{"remove-useless-param-tag", "remove-useless-return-tag", "remove-useless-var-tag"}},
	{"useless comments", []string{"remove-useless-comments"}},
	{"void on closures", []string{"add-closure-void-return-type"}},
}

// phpstanStep follows the easy steps, in projects that do not run PHPStan in CI, or run it on level 0
const phpstanStep = "PHPStan level 1 in CI"

// ruleHit is a rule and the files it would change in a clone
type ruleHit struct {
	Rule  string `json:"rule"`
	Files int    `json:"files"`
}

type projectScan struct {
	Branch    string        `json:"branch"` // the base branch, fetched right before the scan
	Commit    string        `json:"commit"`
	ScannedAt time.Time     `json:"scanned_at"`
	Hits      []ruleHit     `json:"hits"`
	Tools     *projectTools `json:"tools,omitempty"` // on the scanned commit; nil when it was not read
	Error     string        `json:"error,omitempty"`
}

// agentRun is one click on a suggestion or on "Rebase", which has no repo, kept in the agent_runs table
type agentRun struct {
	ID         int64      `json:"id"`
	Repo       string     `json:"repo"`
	Rule       string     `json:"rule"`
	Status     string     `json:"status"` // running, done, failed
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Link       string     `json:"link,omitempty"` // opens the form of a new pull-request with the pushed branch, title and description filled in
	Title      string     `json:"title,omitempty"`
	Body       string     `json:"body,omitempty"`
	Log        string     `json:"log"`
	// opened from the pushed branch, set only in responses, see addPullRequests
	PullRequest *dashboardPullRequest `json:"pull_request,omitempty"`
}

// suggestion is a pull-request to make: one rule in one project
type suggestion struct {
	Repo      string   `json:"repo"`
	Rule      string   `json:"rule"`            // a rule, the name of an easy step or phpstanStep
	Rules     []string `json:"rules,omitempty"` // to apply with rustor, none for phpstanStep
	Files     int      `json:"files"`
	Favorite  bool     `json:"favorite"`
	FirstTime bool     `json:"first_time"` // no pull-request of mine there yet
	Stars     int      `json:"stars"`
	step      int      // index in easySteps, higher for the rest
	// of mine; projects that merged one in the last hungryDays go first
	LastMergedAt string    `json:"last_merged_at"`
	toReview     int       // open ones that are not drafts
	Karma        int       `json:"karma"`
	Merged       int       `json:"merged"`
	Closed       int       `json:"closed"` // by someone else, not by me
	Open         int       `json:"open"`
	Branch       string    `json:"branch"`
	Run          *agentRun `json:"run,omitempty"` // the last click, when it still runs or failed
}

// suggestState is kept in ~/.cache/crane/suggest.json
type suggestState struct {
	Version   int                    `json:"version"`
	ScannedAt time.Time              `json:"scanned_at"`
	Projects  map[string]projectScan `json:"projects"`
}

type suggester struct {
	path      string // of the state file
	clonesDir string
	store     *store // keeps the agent runs
	// replaced in tests
	scanClone  func(ctx context.Context, dir, repo, base, scanDir string) projectScan
	cloneRepo  func(ctx context.Context, repo, dir string) error
	startAgent func(run agentRun, prompt string, finished func(output string, err error)) error
	openLink   func(link string)
	notify     func(title, text string)

	mu       sync.Mutex
	state    suggestState
	scanning bool

	configsMu     sync.Mutex
	configs       map[string][]oldConfig // by repo, see addOldConfigs
	configsReadAt time.Time
}

func newSuggester(cacheDir, clonesDir string, store *store) *suggester {
	s := &suggester{path: filepath.Join(cacheDir, "suggest.json"), clonesDir: clonesDir, store: store, scanClone: scanClone, cloneRepo: cloneRepo, startAgent: startAgent, openLink: openInChrome, notify: notifyDesktop}
	// a missing or broken file only means the clones are scanned again
	_ = readJSON(s.path, &s.state)
	if s.state.Projects == nil || s.state.Version != scanVersion {
		s.state = suggestState{Version: scanVersion, Projects: map[string]projectScan{}}
	}
	return s
}

// save needs the lock
func (s *suggester) save() {
	data, err := json.MarshalIndent(s.state, "", "    ")
	if err == nil {
		err = os.WriteFile(s.path, data, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "saving suggestions:", err)
	}
}

// scanOld scans the clones of the projects in the background, when the last scan is older than suggestTTL
func (s *suggester) scanOld(projects []dashboardProject) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scanning || time.Since(s.state.ScannedAt) <= suggestTTL || len(projects) == 0 {
		return
	}
	s.scanning = true
	bases := make([]string, len(projects))
	repos := make([]string, len(projects))
	paused := make([]bool, len(projects))
	for i, project := range projects {
		repos[i], bases[i], paused[i] = project.Repo, baseBranch(project.Preferences), project.Paused
	}
	go func() {
		// one clone after another, as rustor uses all cores
		for i, repo := range repos {
			dir := filepath.Join(s.clonesDir, repo)
			if info, err := os.Stat(filepath.Join(dir, ".git")); err != nil || !info.IsDir() {
				// worktrees have a file there; a paused project gets no suggestion, so no clone either
				if !errors.Is(err, os.ErrNotExist) || paused[i] {
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), cloneTimeout)
				err := s.cloneRepo(ctx, repo, dir)
				cancel()
				if err != nil {
					fmt.Fprintln(os.Stderr, "cloning "+repo+":", err)
					continue
				}
			}
			// scanned by the server that ran before this one
			s.mu.Lock()
			fresh := time.Since(s.state.Projects[repo].ScannedAt) <= suggestTTL
			s.mu.Unlock()
			if fresh {
				continue
			}
			scan := s.scanClone(context.Background(), dir, repo, bases[i], filepath.Join(filepath.Dir(s.path), "scan"))
			s.mu.Lock()
			s.state.Projects[repo] = scan
			s.save()
			s.mu.Unlock()
		}
		s.mu.Lock()
		s.state.ScannedAt = time.Now().UTC()
		s.scanning = false
		s.save()
		s.mu.Unlock()
	}()
}

// scanClone reads what rustor would change on the latest base branch of the project. The branch is fetched to its own
// ref and its files go to a directory outside the clone, so agents working in the clone see no change.
func scanClone(ctx context.Context, dir, repo, base, scanDir string) projectScan {
	scan := projectScan{ScannedAt: time.Now().UTC(), Hits: []ruleHit{}}
	files, err := exportBase(ctx, dir, "https://github.com/"+repo+".git", base, scanDir, &scan)
	if err == nil {
		defer os.RemoveAll(files)
		args := []string{"run", "--dry-run", "--table"}
		for _, set := range rustorSets {
			args = append(args, "--set", set)
		}
		// not all of them are in the sets
		for _, step := range easySteps {
			for _, rule := range step.Rules {
				args = append(args, "--rule", rule)
			}
		}
		tools := detectTools(files)
		scan.Tools = &tools
		var output []byte
		output, err = scanTool(ctx, files, rustorBinary, append(args, ".")...)
		scan.Hits = append(scan.Hits, parseRustorTable(output)...)
	}
	if err != nil {
		scan.Error = err.Error()
	}
	return scan
}

const scanRef = "refs/crane/base"

// exportBase fetches the base branch from the url, the default one of the repository when none is given, and writes its files to
// a new directory in scanDir; git archive would leave out the export-ignored tests
func exportBase(ctx context.Context, dir, url, base, scanDir string, scan *projectScan) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	git := func(env []string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), env...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
		}
		return strings.TrimSpace(string(output)), nil
	}

	if base == "" {
		head, err := git(nil, "ls-remote", "--symref", url, "HEAD")
		if err != nil {
			return "", err
		}
		if base = defaultBranch(head); base == "" {
			return "", errors.New("no default branch of " + url)
		}
	}
	scan.Branch = base
	// no --depth, it would cut the history the branches in the clone stand on
	if _, err := git(nil, "fetch", "--no-tags", url, "+refs/heads/"+base+":"+scanRef); err != nil {
		return "", err
	}
	commit, err := git(nil, "rev-parse", scanRef)
	if err != nil {
		return "", err
	}
	scan.Commit = commit

	return exportTree(ctx, dir, scanDir, nil)
}

// exportTree writes the files of scanRef to a new directory in scanDir, all of them or those to keep
func exportTree(ctx context.Context, dir, scanDir string, keep func(path string) bool) (string, error) {
	if err := os.MkdirAll(scanDir, 0o755); err != nil {
		return "", err
	}
	files, err := os.MkdirTemp(scanDir, "base-")
	if err != nil {
		return "", err
	}
	// an index of its own, the one of the clone belongs to whoever works there
	index := files + ".index"
	defer os.Remove(index)
	git := func(input string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index)
		cmd.Stdin = strings.NewReader(input)
		output, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
		}
		return string(output), nil
	}
	if _, err = git("", "read-tree", scanRef); err == nil {
		if keep == nil {
			_, err = git("", "checkout-index", "--all", "--prefix="+files+"/")
		} else {
			var paths string
			if paths, err = git("", "ls-files", "-z"); err == nil {
				var kept strings.Builder
				for path := range strings.SplitSeq(paths, "\x00") {
					if path != "" && keep(path) {
						kept.WriteString(path + "\x00")
					}
				}
				_, err = git(kept.String(), "checkout-index", "-z", "--stdin", "--prefix="+files+"/")
			}
		}
	}
	if err != nil {
		os.RemoveAll(files)
		return "", err
	}
	return files, nil
}

// defaultBranch reads "ref: refs/heads/main\tHEAD" of git ls-remote --symref
func defaultBranch(output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		if name, found := strings.CutPrefix(strings.TrimSuffix(line, "\tHEAD"), "ref: refs/heads/"); found {
			return name
		}
	}
	return ""
}

// baseBranch is the branch the maintainers want pull-requests on, empty for the default one
func baseBranch(preferences map[string]json.RawMessage) string {
	var base struct {
		Branch string `json:"branch"`
	}
	_ = json.Unmarshal(preferences["base_branch"], &base)
	return base.Branch
}

// cloneRepo makes the clone of a project that has none yet, the same way as by hand
func cloneRepo(ctx context.Context, repo, dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	output, err := exec.CommandContext(ctx, "git", "clone", "--quiet", "--depth", "5", "https://github.com/"+repo+".git", dir).CombinedOutput()
	if err != nil {
		// no half clone, the next scan tries again
		os.RemoveAll(dir)
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// scanTool returns the standard output; an error code only says there is something to change
func scanTool(ctx context.Context, dir, binary string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	// a tool that takes all the memory gets the server killed with it
	cmd := exec.CommandContext(ctx, "prlimit", append([]string{"--as=" + scanMemory, binary}, args...)...)
	cmd.Dir = dir
	output, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && ctx.Err() == nil {
		return output, nil
	}
	if err != nil {
		return output, fmt.Errorf("%s: %w", filepath.Base(binary), err)
	}
	return output, nil
}

var rustorTableRow = regexp.MustCompile(`^\|\s*([a-z0-9-]+)\s*\|\s*(\d+)\s*\|$`)

// parseRustorTable reads rows like "| remove-unused-variable-assign |     2 |"
func parseRustorTable(output []byte) []ruleHit {
	var hits []ruleHit
	for line := range strings.SplitSeq(string(output), "\n") {
		if match := rustorTableRow.FindStringSubmatch(strings.TrimSpace(line)); match != nil {
			files, _ := strconv.Atoi(match[2])
			hits = append(hits, ruleHit{match[1], files})
		}
	}
	return hits
}

// ruleKey makes "remove-unused-variable-assign" and "RemoveUnusedVariableAssignRector" the same
func ruleKey(rule string) string {
	key := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(rule))
	return strings.TrimSuffix(key, "rector")
}

// skippedRules are the skip_rules of the project that apply to all its files
func skippedRules(preferences map[string]json.RawMessage) map[string]bool {
	var rules []struct {
		Rule  string   `json:"rule"`
		Files []string `json:"files"`
	}
	_ = json.Unmarshal(preferences["skip_rules"], &rules)
	skipped := map[string]bool{}
	for _, rule := range rules {
		if len(rule.Files) == 0 {
			skipped[ruleKey(rule.Rule)] = true
		}
	}
	return skipped
}

// bestHit is the rule with the most files from suggestMinFiles up to suggestMaxFiles, or the smallest one above
func bestHit(hits []ruleHit, skip func(ruleHit) bool) *ruleHit {
	var best *ruleHit
	better := func(hit, than ruleHit) bool {
		if (hit.Files <= suggestMaxFiles) != (than.Files <= suggestMaxFiles) {
			return hit.Files <= suggestMaxFiles
		}
		if hit.Files <= suggestMaxFiles {
			return hit.Files > than.Files
		}
		return hit.Files < than.Files
	}
	for _, hit := range hits {
		if hit.Files < suggestMinFiles || skip(hit) {
			continue
		}
		if best == nil || better(hit, *best) {
			best = &hit
		}
	}
	return best
}

// stepHits are the rules of the step found by the scan, and the most files one of them changes
func stepHits(step easyStep, hits []ruleHit, skip func(ruleHit) bool) (rules []string, files int) {
	for _, hit := range hits {
		if hit.Files == 0 || !slices.Contains(step.Rules, hit.Rule) || skip(hit) {
			continue
		}
		rules = append(rules, hit.Rule)
		files = max(files, hit.Files)
	}
	return rules, files
}

// needsPHPStan is false when the tools were not read, and when PHPStan would be a dependency the project does not want
func needsPHPStan(project dashboardProject, scan projectScan) bool {
	if scan.Tools == nil {
		return false
	}
	phpstan := scan.Tools.PHPStan
	if phpstan == nil {
		_, declined := project.Preferences["no_new_dependencies"]
		return !declined
	}
	return !phpstan.InCI || phpstan.Level == "0"
}

// pickSuggestions takes one pull-request per project: the first of easySteps the scan has suggestMinFiles for, then phpstanStep,
// then the rule bestHit picks. Projects without any pull-request of mine go first, the easiest step and the most stars
// first; then the rest: those that merged my pull-request in the last hungryDays, then the highest karma, then the
// highest share of merged pull-requests, then the fewest open ones that are not drafts, then the last merge;
// suggestLimit of each. Favorites go before both, all of them. Paused and full projects are left out, and those with karma 0-5 that already have 2 open.
// The runs are the oldest first.
func pickSuggestions(projects []dashboardProject, scans map[string]projectScan, runs []agentRun) []suggestion {
	lastRun := map[string]agentRun{}
	made := map[string]bool{}
	for _, run := range runs {
		lastRun[run.Repo] = run
		if run.Status == "done" {
			made[run.Repo+" "+ruleKey(run.Rule)] = true
		}
	}
	easyRule := map[string]bool{}
	for _, step := range easySteps {
		for _, rule := range step.Rules {
			easyRule[rule] = true
		}
	}

	var favorites, firstTime, contributed []suggestion
	for _, project := range projects {
		scan, scanned := scans[project.Repo]
		if !scanned || project.Paused || project.isFull() || (project.Karma <= 5 && project.Open >= 2) {
			continue
		}
		item := suggestion{Repo: project.Repo, Favorite: project.Favorite, Stars: project.Stars, Karma: project.Karma, Merged: project.Merged, Closed: project.ClosedByOthers, Open: project.Open, Branch: scan.Branch}
		item.FirstTime = project.Merged+project.Closed+project.Open == 0
		item.LastMergedAt, item.toReview = project.LastMergedAt, project.Open
		for _, pr := range project.PullRequests {
			if pr.State == "open" && pr.Draft {
				item.toReview--
			}
		}
		item.step = len(easySteps) + 1

		skipped := skippedRules(project.Preferences)
		skip := func(hit ruleHit) bool {
			key := ruleKey(hit.Rule)
			return neverSuggested[key] || skipped[key]
		}
		taken := func(name string) bool { return made[project.Repo+" "+ruleKey(name)] }
		// the running agent keeps its row, whatever the scan says now
		run, found := lastRun[project.Repo]
		running := found && run.Status == "running"

		for i, step := range easySteps {
			if running && step.Name != run.Rule {
				continue
			}
			rules, files := stepHits(step, scan.Hits, skip)
			if running || (files >= suggestMinFiles && !taken(step.Name)) {
				item.Rule, item.Rules, item.Files, item.step = step.Name, rules, files, i
				break
			}
		}
		if item.Rule == "" && (running && run.Rule == phpstanStep || !running && needsPHPStan(project, scan) && !taken(phpstanStep)) {
			item.Rule, item.step = phpstanStep, len(easySteps)
		}
		if item.Rule == "" {
			hit := bestHit(scan.Hits, func(hit ruleHit) bool {
				if running {
					return hit.Rule != run.Rule
				}
				return skip(hit) || easyRule[hit.Rule] || taken(hit.Rule)
			})
			if hit != nil {
				item.Rule, item.Rules, item.Files = hit.Rule, []string{hit.Rule}, hit.Files
			} else if running {
				item.Rule, item.Rules = run.Rule, []string{run.Rule}
			}
		}
		if item.Rule == "" {
			continue
		}
		if found && run.Rule == item.Rule && (running || run.Status == "failed") {
			item.Run = &run
		}
		if item.Favorite {
			favorites = append(favorites, item)
		} else if item.FirstTime {
			firstTime = append(firstTime, item)
		} else {
			contributed = append(contributed, item)
		}
	}

	sort.SliceStable(firstTime, func(a, b int) bool {
		first, second := firstTime[a], firstTime[b]
		if first.step != second.step {
			return first.step < second.step
		}
		return first.Stars > second.Stars
	})
	ratio := func(item suggestion) float64 {
		if item.Merged+item.Closed == 0 {
			return 0
		}
		return float64(item.Merged) / float64(item.Merged+item.Closed)
	}
	hungrySince := time.Now().UTC().AddDate(0, 0, -hungryDays).Format(time.RFC3339)
	sort.SliceStable(contributed, func(a, b int) bool {
		first, second := contributed[a], contributed[b]
		if (first.LastMergedAt >= hungrySince) != (second.LastMergedAt >= hungrySince) {
			return first.LastMergedAt >= hungrySince
		}
		if first.Karma != second.Karma {
			return first.Karma > second.Karma
		}
		if ratio(first) != ratio(second) {
			return ratio(first) > ratio(second)
		}
		if first.toReview != second.toReview {
			return first.toReview < second.toReview
		}
		return first.LastMergedAt > second.LastMergedAt
	})
	suggestions := append([]suggestion{}, favorites...)
	suggestions = append(suggestions, firstTime[:min(suggestLimit, len(firstTime))]...)
	return append(suggestions, contributed[:min(suggestLimit, len(contributed))]...)
}

// addTools fills from the last scan whether Rector is used, and PHPStan to projects that are not in the export
func (s *suggester) addTools(projects []dashboardProject) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range projects {
		tools := s.state.Projects[projects[i].Repo].Tools
		if tools == nil {
			continue
		}
		usesRector := tools.Rector != nil
		projects[i].UsesRector = &usesRector
		if projects[i].PHPStan == nil {
			projects[i].PHPStan = tools.PHPStan
		}
	}
}

// suggestions starts a scan when the last one is old, and answers from the last one at once, with all agent runs
func (s *suggester) suggestions(projects []dashboardProject) (items []suggestion, runs []agentRun, scanning bool, err error) {
	s.scanOld(projects)
	s.mu.Lock()
	defer s.mu.Unlock()
	if runs, err = s.store.agentRuns(); err != nil {
		return nil, nil, false, err
	}
	return pickSuggestions(projects, s.state.Projects, runs), runs, s.scanning, nil
}

// start runs an agent for a suggestion that is on the homepage now, so no other text gets to its prompt
func (s *suggester) start(projects []dashboardProject, repo, rule string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	runs, err := s.store.agentRuns()
	if err != nil {
		return 0, err
	}
	var picked *suggestion
	for _, item := range pickSuggestions(projects, s.state.Projects, runs) {
		if item.Repo == repo && item.Rule == rule {
			picked = &item
		}
	}
	if picked == nil {
		return 0, errors.New("not a current suggestion, reload the page")
	}
	running := 0
	for _, run := range runs {
		if run.Status != "running" {
			continue
		}
		if run.Repo == repo {
			return 0, errors.New("an agent already works on " + repo)
		}
		running++
	}
	if running >= maxAgents {
		return 0, fmt.Errorf("%d agents already run, wait for one to finish", maxAgents)
	}

	now := time.Now().UTC()
	name := strings.ReplaceAll(repo, "/", "-") + "-" + strings.ReplaceAll(rule, " ", "-") + "-" + now.Format("20060102-150405") + ".log"
	run := agentRun{Repo: repo, Rule: rule, Status: "running", StartedAt: now, Log: filepath.Join(filepath.Dir(s.path), "agents", name)}
	if run.ID, err = s.store.addAgentRun(run); err != nil {
		return 0, err
	}
	finish := func(output string, err error) { s.finishSuggestion(run, output, err) }
	if err := s.startAgent(run, agentPrompt(*picked, filepath.Join(s.clonesDir, repo)), finish); err != nil {
		finish("", err)
		return 0, err
	}
	return run.ID, nil
}

func (s *suggester) finishSuggestion(run agentRun, output string, err error) {
	// without a pushed branch there is nothing made, the rule stays suggested
	run.Status = "done"
	run.Title, run.Body, run.Link = agentResult(output, run.Repo)
	if err != nil || run.Link == "" {
		run.Status = "failed"
	}
	if err := s.store.finishAgentRun(run, time.Now().UTC()); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	if run.Status == "done" {
		s.openLink(run.Link)
		s.notify("Pull-request to "+run.Repo+" is ready", cmp.Or(run.Title, run.Rule))
	} else {
		s.notify("Agent on "+run.Repo+" failed", run.Rule)
	}
}

// adoptRuns finishes the runs a stopped server left behind, each once its agent ends, as agents outlive the server
func (s *suggester) adoptRuns() error {
	runs, err := s.store.agentRuns()
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.Status != "running" {
			continue
		}
		go func() {
			err := waitForAgent(run.Log)
			output := strings.Join(agentLogLines(run.Log), "\n")
			if run.Repo == "" {
				s.finishRebase(run, output, err)
			} else {
				s.finishSuggestion(run, output, err)
			}
		}()
	}
	return nil
}

// waitForAgent waits until the agent releases the lock on its log, then tells if it ended well
func waitForAgent(path string) error {
	log, err := os.Open(path)
	if err != nil {
		return err
	}
	defer log.Close()
	for {
		if err = syscall.Flock(int(log.Fd()), syscall.LOCK_EX); err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(data)) {
		var event struct {
			Type    string `json:"type"`
			IsError bool   `json:"is_error"`
		}
		if json.Unmarshal([]byte(line), &event) == nil && event.Type == "result" && !event.IsError {
			return nil
		}
	}
	return errors.New("the agent stopped without a result")
}

func agentPrompt(item suggestion, clone string) string {
	task := "Make PHPStan run in the CI of the project on level 1, the same way as its other checks run there, and fix what it reports. " +
		"Follow the memory notes about PHPStan pull-requests. When PHPStan already runs in CI on level 1 or higher, stop. " +
		"The base branch is `" + item.Branch + "`; the clone is " + clone + "."
	if len(item.Rules) > 0 {
		task = "Apply only the Rector rule `" + item.Rules[0] + "` with rustor"
		if len(item.Rules) > 1 {
			task = "Apply only the Rector rules `" + strings.Join(item.Rules, "`, `") + "` with rustor, one commit per rule"
		}
		task += " (`rustor run --rule " + strings.Join(item.Rules, " --rule ") + "`).\n\n" +
			"The last scan found up to " + strconv.Itoa(item.Files) + " files to change on the base branch `" + item.Branch + "`, up to a day ago; the clone is " + clone + "."
	}
	return "Prepare one pull-request to " + item.Repo + ", the same way as by hand, but do not open it - I open it myself. " +
		task + "\n\n" +
		"Follow \"Pull-requests to listed projects\" in CLAUDE.md and the memory notes of this project: read its preferences and karma on http://127.0.0.1:8090/?repo=" + item.Repo +
		", and my open and merged pull-requests there - stop when one already covers this, or when `open_over_6h` is 5 or more and `favorite` is false. Work in the clone on a new branch from the latest base branch, review every hunk, run the checks its CI runs and push the branch to my fork.\n\n" +
		"Never run `gh pr create` and do not open a browser. Nobody answers questions here. When something blocks the work, stop and say why. " +
		"End with exactly these lines, the markers as they are, without any formatting around them:\n\n" +
		"PR-TITLE: <title of the pull-request>\nPR-BODY:\n<its description in Markdown, on as many lines as needed>\n" +
		"PR-LINK: https://github.com/" + item.Repo + "/compare/<base>...<fork owner>:<branch>?expand=1\n\n" +
		"The link opens the form of a new pull-request with the pushed branch."
}

// startAgent runs Claude Code without a terminal in the working directory of the server; its output goes to the log
// as one JSON event per line, so the page shows the progress while it runs. The agent holds a lock on the log until it
// ends, so the next server knows it still runs, see adoptRuns.
func startAgent(run agentRun, prompt string, finished func(output string, err error)) error {
	if err := os.MkdirAll(filepath.Dir(run.Log), 0o755); err != nil {
		return err
	}
	log, err := os.Create(run.Log)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(log.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		log.Close()
		return err
	}
	cmd := exec.Command("claude", "-p", prompt, "--output-format", "stream-json", "--verbose")
	cmd.Stdout = log
	cmd.Stderr = log
	// Ctrl+C on the server does not stop the agent
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		log.Close()
		return err
	}
	go func() {
		err := cmd.Wait()
		log.Close()
		finished(strings.Join(agentLogLines(run.Log), "\n"), err)
	}()
	return nil
}

// agentLogLines are the words of the agent and one short line per tool it called; what the tools answered is left out
func agentLogLines(path string) []string {
	data, _ := os.ReadFile(path)
	lines := []string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var event struct {
			Type    string `json:"type"`
			IsError bool   `json:"is_error"`
			Result  string `json:"result"`
			Message struct {
				Content []struct {
					Type  string         `json:"type"`
					Text  string         `json:"text"`
					Name  string         `json:"name"`
					Input map[string]any `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			// not an event, e.g. an error of the command itself
			if strings.TrimSpace(line) != "" {
				lines = append(lines, line)
			}
			continue
		}
		if event.Type == "result" && event.IsError {
			lines = append(lines, "Failed: "+event.Result)
		}
		if event.Type != "assistant" {
			continue
		}
		for _, block := range event.Message.Content {
			switch block.Type {
			case "text":
				lines = append(lines, strings.TrimSpace(block.Text))
			case "tool_use":
				detail := ""
				for _, key := range []string{"description", "command", "file_path", "pattern", "url"} {
					if value, ok := block.Input[key].(string); ok && value != "" {
						detail = ": " + strings.SplitN(value, "\n", 2)[0]
						break
					}
				}
				lines = append(lines, "▸ "+block.Name+detail)
			}
		}
	}
	return lines
}

const maxLinkBody = 6000 // a longer description does not fit into the link, it stays in the page to copy

// agentResult reads the last PR-TITLE, PR-BODY and PR-LINK the agent wrote; the title and the description go to
// the link too, so the form on GitHub opens filled in
func agentResult(output, repo string) (title, body, link string) {
	link = lastCompareLink(output, repo)
	if at := strings.LastIndex(output, "PR-TITLE:"); at >= 0 {
		rest := output[at+len("PR-TITLE:"):]
		title, rest, _ = strings.Cut(rest, "\n")
		title = strings.Trim(strings.TrimSpace(title), "`*")
		if _, after, found := strings.Cut(rest, "PR-BODY:"); found {
			body, _, _ = strings.Cut(after, "PR-LINK:")
			body = strings.TrimSpace(body)
		}
	}
	if link == "" {
		return title, body, ""
	}
	if !strings.Contains(link, "?") {
		link += "?expand=1"
	}
	if title != "" {
		link += "&title=" + url.QueryEscape(title)
	}
	if body != "" && len(body) <= maxLinkBody {
		link += "&body=" + url.QueryEscape(body)
	}
	return title, body, link
}

// lastCompareLink is the last link to the form of a new pull-request of the repository in the output of the agent
func lastCompareLink(output, repo string) string {
	links := regexp.MustCompile(`(?i)https://github\.com/`+regexp.QuoteMeta(repo)+`/compare/[^\s<>"'`+"`"+`)\]]+`).FindAllString(output, -1)
	if len(links) == 0 || strings.Contains(links[len(links)-1], "<") {
		return ""
	}
	return strings.TrimRight(links[len(links)-1], ".,")
}

// addPullRequests finds the pull-request opened from the branch of each run; older ones from a branch of the same name do not count
func addPullRequests(runs []agentRun, projects []dashboardProject) {
	for i, run := range runs {
		branch := linkBranch(run.Link)
		if branch == "" {
			continue
		}
		for _, project := range projects {
			if project.Repo != run.Repo {
				continue
			}
			// newest first
			for _, pr := range project.PullRequests {
				if pr.Branch == branch && pr.CreatedAt >= run.StartedAt.UTC().Format(time.RFC3339) {
					runs[i].PullRequest = &pr
					break
				}
			}
		}
	}
}

// linkBranch is the pushed branch in a link to the form of a new pull-request, "/compare/<base>...<owner>:<branch>"
func linkBranch(link string) string {
	parsed, err := url.Parse(link)
	if err != nil {
		return ""
	}
	_, head, _ := strings.Cut(parsed.Path, "...")
	return head[strings.LastIndex(head, ":")+1:]
}

// openInChrome shows the form of the new pull-request, the rest is up to me
func openInChrome(link string) {
	if err := exec.Command("google-chrome", link).Start(); err != nil {
		fmt.Fprintln(os.Stderr, "opening", link+":", err)
	}
}

// notifyDesktop tells me an agent finished, so the page does not have to stay open
func notifyDesktop(title, text string) {
	if err := exec.Command("notify-send", "--app-name", "crane", title, text).Start(); err != nil {
		fmt.Fprintln(os.Stderr, "notify-send:", err)
	}
}
