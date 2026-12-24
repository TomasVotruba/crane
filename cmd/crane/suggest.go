package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	suggestTTL      = 24 * time.Hour  // clones are scanned once a day
	suggestLimit    = 20              // suggestions on the homepage
	suggestECSEvery = 4               // every 4th suggestion is a fixer, 5 of 20
	suggestMaxFiles = 150             // a bigger change is too much for one pull-request
	scanTimeout     = 5 * time.Minute // for one tool on one clone
	scanMemory      = "8589934592"    // 8 GB of address space for one tool, it fails above
	maxAgents       = 4               // agents making a pull-request at the same time
	rustorBinary    = "/var/www/rustor/target/release/rustor"
	blinkBinary     = "/var/www/blink/bin/blink-linux-amd64"
	blinkScanConfig = `{"paths": ["."], "skip": ["*/vendor/*", "*/node_modules/*"], "sets": ["common"]}`
	kindRector      = "rector"
	kindECS         = "ecs"
)

// rustorSets are scanned together, one table of rules for all of them
var rustorSets = []string{"dead-code", "code-quality", "coding-style", "type-declaration", "privatization", "php-version-based", "phpunit-code-quality"}

// neverSuggested are rules maintainers decline most of the time: strict types change behavior, the fixers only move
// whitespace or clash with the coding standard most projects have; names as ruleKey makes them
var neverSuggested = map[string]bool{
	"declarestricttypes":                  true,
	"safedeclarestricttypes":              true,
	"oneuseperline":                       true,
	"dataproviderarrayitemsnewlined":      true,
	"convertstatictoself":                 true,
	"thiscallonstaticmethodtostaticcall":  true,
	"arraylistitemnewlinefixer":           true,
	"arrayopenerandclosernewlinefixer":    true,
	"notoperatorwithsuccessorspacefixer":  true,
	"classattributesseparationfixer":      true,
	"concatspacefixer":                    true,
	"yodastylefixer":                      true,
	"orderedimportsfixer":                 true,
	"generalphpdocannotationremovefixer":  true,
	"noemptyphpdocfixer":                  true,
	"blanklinebeforestatementfixer":       true,
	"blanklineafteropeningtagfixer":       true,
	"noextrablanklinesfixer":              true,
	"methodchainingindentationfixer":      true,
	"newwithparenthesesfixer":             true,
	"classdefinitionfixer":                true,
	"singlelineemptybodyfixer":            true,
	"standalonelineinmultilinearrayfixer": true,
}

// ruleHit is a rule and the files it would change in a clone
type ruleHit struct {
	Kind  string `json:"kind"` // rector (run by rustor) or ecs (run by blink)
	Rule  string `json:"rule"`
	Files int    `json:"files"`
}

type projectScan struct {
	Branch    string    `json:"branch"` // the clone is scanned as it is, on this branch
	ScannedAt time.Time `json:"scanned_at"`
	Hits      []ruleHit `json:"hits"`
	Error     string    `json:"error,omitempty"`
}

// agentRun is one click on a suggestion
type agentRun struct {
	Repo       string     `json:"repo"`
	Kind       string     `json:"kind"`
	Rule       string     `json:"rule"`
	Status     string     `json:"status"` // running, done, failed
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	PR         string     `json:"pr,omitempty"`
	Log        string     `json:"log"`
}

// suggestion is a pull-request to make: one rule in one project
type suggestion struct {
	Repo   string    `json:"repo"`
	Kind   string    `json:"kind"`
	Rule   string    `json:"rule"`
	Files  int       `json:"files"`
	Karma  int       `json:"karma"`
	Merged int       `json:"merged"`
	Closed int       `json:"closed"`
	Open   int       `json:"open"`
	Branch string    `json:"branch"`
	Run    *agentRun `json:"run,omitempty"` // the last click, when it still runs or failed
}

// suggestState is kept in ~/.cache/crane/suggest.json
type suggestState struct {
	ScannedAt time.Time              `json:"scanned_at"`
	Projects  map[string]projectScan `json:"projects"`
	Runs      []agentRun             `json:"runs"`
}

type suggester struct {
	path      string // of the state file
	clonesDir string
	// replaced in tests
	scanClone  func(ctx context.Context, dir string) projectScan
	startAgent func(run agentRun, prompt string, finished func(pr string, err error)) error

	mu       sync.Mutex
	state    suggestState
	scanning bool
}

func newSuggester(cacheDir, clonesDir string) *suggester {
	s := &suggester{path: filepath.Join(cacheDir, "suggest.json"), clonesDir: clonesDir, scanClone: scanClone, startAgent: startAgent}
	// a missing or broken file only means the clones are scanned again
	_ = readJSON(s.path, &s.state)
	if s.state.Projects == nil {
		s.state.Projects = map[string]projectScan{}
	}
	// agents do not outlive the server
	now := time.Now().UTC()
	for i := range s.state.Runs {
		if s.state.Runs[i].Status == "running" {
			s.state.Runs[i].Status = "failed"
			s.state.Runs[i].FinishedAt = &now
		}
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
	repos := make([]string, len(projects))
	for i, project := range projects {
		repos[i] = project.Repo
	}
	go func() {
		// one clone after another, as both tools use all cores
		for _, repo := range repos {
			dir := filepath.Join(s.clonesDir, repo)
			if info, err := os.Stat(filepath.Join(dir, ".git")); err != nil || !info.IsDir() {
				continue
			}
			scan := s.scanClone(context.Background(), dir)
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

// scanClone reads what rustor and blink would change, the files stay as they are
func scanClone(ctx context.Context, dir string) projectScan {
	scan := projectScan{ScannedAt: time.Now().UTC(), Hits: []ruleHit{}}
	if branch, err := exec.Command("git", "-C", dir, "branch", "--show-current").Output(); err == nil {
		scan.Branch = strings.TrimSpace(string(branch))
	}

	args := []string{"run", "--dry-run", "--table"}
	for _, set := range rustorSets {
		args = append(args, "--set", set)
	}
	rustorOutput, rustorErr := scanTool(ctx, dir, rustorBinary, append(args, ".")...)
	scan.Hits = append(scan.Hits, parseRustorTable(rustorOutput)...)

	config := filepath.Join(os.TempDir(), "crane-blink-scan.json")
	blinkErr := os.WriteFile(config, []byte(blinkScanConfig), 0o644)
	if blinkErr == nil {
		var blinkOutput []byte
		blinkOutput, blinkErr = scanTool(ctx, dir, blinkBinary, "--config", config, "--output-format", "json", "--no-diffs")
		if blinkErr == nil {
			var hits []ruleHit
			hits, blinkErr = parseBlinkReport(blinkOutput)
			scan.Hits = append(scan.Hits, hits...)
		}
	}
	if err := errors.Join(rustorErr, blinkErr); err != nil {
		scan.Error = err.Error()
	}
	return scan
}

// scanTool returns the standard output; both tools exit with an error code when they find something to change
func scanTool(ctx context.Context, dir, binary string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	// blink took 57 GB on openemr, and the kernel killed the server with it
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
			hits = append(hits, ruleHit{kindRector, match[1], files})
		}
	}
	return hits
}

// parseBlinkReport counts the files per fixer in the JSON report, most files first
func parseBlinkReport(output []byte) ([]ruleHit, error) {
	var report struct {
		Files map[string]struct {
			Diffs []struct {
				AppliedCheckers []string `json:"applied_checkers"`
			} `json:"diffs"`
		} `json:"files"`
	}
	if err := json.Unmarshal(output, &report); err != nil {
		return nil, fmt.Errorf("blink report: %w", err)
	}
	files := map[string]int{}
	for _, file := range report.Files {
		inFile := map[string]bool{}
		for _, diff := range file.Diffs {
			for _, checker := range diff.AppliedCheckers {
				inFile[checker[strings.LastIndex(checker, `\`)+1:]] = true
			}
		}
		for checker := range inFile {
			files[checker]++
		}
	}
	hits := make([]ruleHit, 0, len(files))
	for checker, count := range files {
		hits = append(hits, ruleHit{kindECS, checker, count})
	}
	sort.Slice(hits, func(a, b int) bool {
		if hits[a].Files != hits[b].Files {
			return hits[a].Files > hits[b].Files
		}
		return hits[a].Rule < hits[b].Rule
	})
	return hits, nil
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

// bestHit is the rule of the kind with the most files up to suggestMaxFiles, or the smallest one above
func bestHit(hits []ruleHit, kind string, skip func(ruleHit) bool) *ruleHit {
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
		if hit.Kind != kind || hit.Files == 0 || skip(hit) {
			continue
		}
		if best == nil || better(hit, *best) {
			best = &hit
		}
	}
	return best
}

// pickSuggestions takes one rule per project: the highest karma first, then the highest share of merged pull-requests,
// then the fewest open ones. Every suggestECSEvery-th row is a fixer, the rest are Rector rules; a project without
// a hit of the wanted kind gets the other one, and the next project catches up. Paused projects are left out, and
// those with karma 0-5 that already have 2 open.
func pickSuggestions(projects []dashboardProject, scans map[string]projectScan, runs []agentRun) []suggestion {
	lastRun := map[string]agentRun{}
	made := map[string]bool{}
	for _, run := range runs {
		lastRun[run.Repo] = run
		if run.Status == "done" {
			made[run.Repo+" "+run.Kind+" "+ruleKey(run.Rule)] = true
		}
	}

	type candidate struct {
		suggestion
		rector, ecs *ruleHit
	}
	var candidates []candidate
	for _, project := range projects {
		scan, scanned := scans[project.Repo]
		if !scanned || project.Paused || (project.Karma <= 5 && project.Open >= 2) {
			continue
		}
		item := candidate{suggestion: suggestion{Repo: project.Repo, Karma: project.Karma, Merged: project.Merged, Closed: project.Closed, Open: project.Open, Branch: scan.Branch}}
		if run, found := lastRun[project.Repo]; found && run.Status == "running" {
			// keep the row of the running agent, whatever the scan says now
			item.Kind, item.Rule, item.Run = run.Kind, run.Rule, &run
			for _, hit := range scan.Hits {
				if hit.Kind == run.Kind && hit.Rule == run.Rule {
					item.Files = hit.Files
				}
			}
			candidates = append(candidates, item)
			continue
		}
		skipped := skippedRules(project.Preferences)
		skip := func(hit ruleHit) bool {
			key := ruleKey(hit.Rule)
			return neverSuggested[key] || skipped[key] || made[project.Repo+" "+hit.Kind+" "+key]
		}
		item.rector, item.ecs = bestHit(scan.Hits, kindRector, skip), bestHit(scan.Hits, kindECS, skip)
		if item.rector != nil || item.ecs != nil {
			candidates = append(candidates, item)
		}
	}

	ratio := func(item candidate) float64 {
		if item.Merged+item.Closed == 0 {
			return 0
		}
		return float64(item.Merged) / float64(item.Merged+item.Closed)
	}
	sort.SliceStable(candidates, func(a, b int) bool {
		first, second := candidates[a], candidates[b]
		if first.Karma != second.Karma {
			return first.Karma > second.Karma
		}
		if ratio(first) != ratio(second) {
			return ratio(first) > ratio(second)
		}
		return first.Open < second.Open
	})

	suggestions := []suggestion{}
	fixers := 0
	for _, item := range candidates[:min(suggestLimit, len(candidates))] {
		if item.Run == nil {
			hit := item.rector
			if item.ecs != nil && (hit == nil || (len(suggestions)+1)/suggestECSEvery > fixers) {
				hit = item.ecs
			}
			item.Kind, item.Rule, item.Files = hit.Kind, hit.Rule, hit.Files
			if run, found := lastRun[item.Repo]; found && run.Status == "failed" && run.Kind == hit.Kind && run.Rule == hit.Rule {
				item.Run = &run
			}
		}
		if item.Kind == kindECS {
			fixers++
		}
		suggestions = append(suggestions, item.suggestion)
	}
	return suggestions
}

// suggestions starts a scan when the last one is old, and answers from the last one at once
func (s *suggester) suggestions(projects []dashboardProject) (items []suggestion, scanning bool) {
	s.scanOld(projects)
	s.mu.Lock()
	defer s.mu.Unlock()
	return pickSuggestions(projects, s.state.Projects, s.state.Runs), s.scanning
}

// start runs an agent for a suggestion that is on the homepage now, so no other text gets to its prompt
func (s *suggester) start(projects []dashboardProject, repo, kind, rule string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var picked *suggestion
	for _, item := range pickSuggestions(projects, s.state.Projects, s.state.Runs) {
		if item.Repo == repo && item.Kind == kind && item.Rule == rule {
			picked = &item
		}
	}
	if picked == nil {
		return errors.New("not a current suggestion, reload the page")
	}
	running := 0
	for _, run := range s.state.Runs {
		if run.Status != "running" {
			continue
		}
		if run.Repo == repo {
			return errors.New("an agent already works on " + repo)
		}
		running++
	}
	if running >= maxAgents {
		return fmt.Errorf("%d agents already run, wait for one to finish", maxAgents)
	}

	now := time.Now().UTC()
	name := strings.ReplaceAll(repo, "/", "-") + "-" + rule + "-" + now.Format("20060102-150405") + ".log"
	run := agentRun{Repo: repo, Kind: kind, Rule: rule, Status: "running", StartedAt: now, Log: filepath.Join(filepath.Dir(s.path), "agents", name)}
	index := len(s.state.Runs)
	err := s.startAgent(run, agentPrompt(*picked, filepath.Join(s.clonesDir, repo)), func(pr string, err error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		finished := time.Now().UTC()
		s.state.Runs[index].FinishedAt = &finished
		s.state.Runs[index].PR = pr
		s.state.Runs[index].Status = "done"
		// without a pull-request there is nothing made, the rule stays suggested
		if err != nil || pr == "" {
			s.state.Runs[index].Status = "failed"
		}
		s.save()
	})
	if err != nil {
		return err
	}
	s.state.Runs = append(s.state.Runs, run)
	s.save()
	return nil
}

func agentPrompt(item suggestion, clone string) string {
	tool := "Apply only the Rector rule `" + item.Rule + "` with rustor (`rustor run --rule " + item.Rule + "`)."
	if item.Kind == kindECS {
		tool = "Apply only the coding standard fixer `" + item.Rule + "` with ECS and `--blink`. Read the coding standard of the project first, and stop when the fixer clashes with it."
	}
	return "Open one draft pull-request to " + item.Repo + ", the same way as by hand. " + tool + "\n\n" +
		"The last scan of the clone " + clone + " found " + strconv.Itoa(item.Files) + " files to change, on the branch `" + item.Branch + "`, which can be old.\n\n" +
		"Follow \"Pull-requests to listed projects\" in CLAUDE.md and the memory notes of this project: read its preferences and karma on http://127.0.0.1:8090/?repo=" + item.Repo +
		", and my open and merged pull-requests there - stop when one already covers this rule. Work in the clone on a new branch from the latest base branch, review every hunk, run the checks its CI runs, push and open the pull-request. Then wait for its CI with /wait and fix what fails.\n\n" +
		"Nobody answers questions here. When something blocks the pull-request, stop and say why. End with the pull-request URL on the last line."
}

// startAgent runs Claude Code without a terminal in the working directory of the server, its output goes to the log
func startAgent(run agentRun, prompt string, finished func(pr string, err error)) error {
	if err := os.MkdirAll(filepath.Dir(run.Log), 0o755); err != nil {
		return err
	}
	log, err := os.Create(run.Log)
	if err != nil {
		return err
	}
	cmd := exec.Command("claude", "-p", prompt)
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		log.Close()
		return err
	}
	go func() {
		err := cmd.Wait()
		log.Close()
		output, _ := os.ReadFile(run.Log)
		finished(lastPullRequest(string(output), run.Repo), err)
	}()
	return nil
}

// lastPullRequest is the last pull-request URL of the repository in the output of the agent
func lastPullRequest(output, repo string) string {
	urls := regexp.MustCompile(`(?i)https://github\.com/`+regexp.QuoteMeta(repo)+`/pull/\d+`).FindAllString(output, -1)
	if len(urls) == 0 {
		return ""
	}
	return urls[len(urls)-1]
}
