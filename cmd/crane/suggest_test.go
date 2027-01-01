package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseRustorTable(t *testing.T) {
	output := `php version: 8.3 - from require.php in composer.json
3 of 1796 files would change
+----------------------------------+-------+
| Rule                             | Files |
+----------------------------------+-------+
| remove-unused-variable-assign    |     2 |
| remove-duplicated-case-in-switch |     1 |
+----------------------------------+-------+
| Changed files                    |     3 |
+----------------------------------+-------+
`
	want := []ruleHit{{"remove-unused-variable-assign", 2}, {"remove-duplicated-case-in-switch", 1}}
	if got := parseRustorTable([]byte(output)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestPickSuggestions(t *testing.T) {
	project := func(repo string, karma, merged, closed, open int) dashboardProject {
		return dashboardProject{listedProject: listedProject{Repo: repo}, Karma: karma, Merged: merged, Closed: closed, ClosedByOthers: closed, Open: open}
	}
	paused := project("e/paused", 20, 40, 0, 0)
	paused.Paused = true
	withSkip := project("f/skip", 10, 20, 0, 1)
	withSkip.Preferences = map[string]json.RawMessage{"skip_rules": json.RawMessage(`[{"rule": "RemoveUnusedVariableAssignRector"}]`)}
	ratio := project("c/ratio", 15, 30, 0, 5)
	ratio.Closed = 50 // all closed by me, so they do not count
	projects := []dashboardProject{
		project("a/low", 2, 4, 0, 1),
		project("b/high", 15, 30, 10, 3),
		ratio,
		project("d/full", 3, 6, 0, 2),
		paused,
		withSkip,
		project("g/other", 8, 16, 0, 0),
		project("h/no-clone", 20, 40, 0, 0),
	}
	hits := []ruleHit{
		{"remove-unused-variable-assign", 40},
		{"declare-strict-types", 90},
		{"add-void-return-type", 400},
		{"simplify-empty-check", 32},
	}
	scans := map[string]projectScan{}
	for _, repo := range []string{"a/low", "b/high", "c/ratio", "d/full", "e/paused", "f/skip"} {
		scans[repo] = projectScan{Branch: "main", Hits: hits}
	}
	scans["g/other"] = projectScan{Branch: "main", Hits: []ruleHit{{"one-use-per-line", 80}, {"strict-in-array", 7}, {"own-class-type-to-self", 30}}}
	runs := []agentRun{
		{Repo: "b/high", Rule: "remove-unused-variable-assign", Status: "done", Link: "https://github.com/b/high/compare/main...me:branch"},
		{Repo: "a/low", Rule: "simplify-empty-check", Status: "running"},
	}

	var got []string
	for _, item := range pickSuggestions(projects, scans, runs) {
		got = append(got, item.Repo+" "+item.Rule)
	}
	want := []string{
		"c/ratio remove-unused-variable-assign", // all merged beats 30 of 40
		"b/high simplify-empty-check",           // the first rule is made already
		"f/skip simplify-empty-check",           // the first rule is skipped by the maintainers
		"g/other own-class-type-to-self",        // the biggest rule only moves whitespace
		"a/low simplify-empty-check",            // the agent still runs
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q,\nwant %q", got, want)
	}
}

func TestDefaultBranch(t *testing.T) {
	if got := defaultBranch("ref: refs/heads/5.x\tHEAD\ne1b219ada68592834aac78d75b689f73ee6e34ce\tHEAD"); got != "5.x" {
		t.Errorf("got %q", got)
	}
	if got := defaultBranch("fatal: repository not found"); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestBaseBranch(t *testing.T) {
	preferences := map[string]json.RawMessage{"base_branch": json.RawMessage(`{"branch": "6.x", "reason": "next major"}`)}
	if got := baseBranch(preferences); got != "6.x" {
		t.Errorf("got %q", got)
	}
	if got := baseBranch(nil); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestAgentLogLines(t *testing.T) {
	log := filepath.Join(t.TempDir(), "agent.log")
	events := `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"Reading the preferences."},{"type":"tool_use","name":"Bash","input":{"command":"git fetch origin main\ngit status","description":"Fetch the base branch"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","content":"a long output"}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"/clone/src/A.php"}},{"type":"tool_use","name":"Bash","input":{"command":"php -l a.php\nphp -l b.php"}}]}}
claude: command failed
{"type":"result","is_error":true,"result":"out of credits"}
`
	if err := os.WriteFile(log, []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}
	want := []string{"Reading the preferences.", "▸ Bash: Fetch the base branch", "▸ Edit: /clone/src/A.php", "▸ Bash: php -l a.php", "claude: command failed", "Failed: out of credits"}
	if got := agentLogLines(log); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q,\nwant %q", got, want)
	}
	if got := agentLogLines(filepath.Join(t.TempDir(), "missing.log")); len(got) != 0 {
		t.Errorf("got %q", got)
	}
}

func TestLastCompareLink(t *testing.T) {
	output := "see https://github.com/koel/koel/pull/10 first\nhttps://github.com/koel/koel/compare/master...me:old?expand=1\n" +
		"Link: https://github.com/Koel/koel/compare/master...TomasVotruba:simplify-empty-check?expand=1.\nhttps://github.com/other/repo/compare/a...b"
	if got := lastCompareLink(output, "koel/koel"); got != "https://github.com/Koel/koel/compare/master...TomasVotruba:simplify-empty-check?expand=1" {
		t.Errorf("got %q", got)
	}
	// the pattern from the prompt is not a link
	if got := lastCompareLink("https://github.com/koel/koel/compare/<base>...<fork owner>:<branch>?expand=1", "koel/koel"); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestSuggesterStart(t *testing.T) {
	s := newSuggester(t.TempDir(), t.TempDir(), testStore(t))
	var prompt, opened string
	var notes []string
	var finish func(string, error)
	s.startAgent = func(_ agentRun, text string, finished func(string, error)) error {
		prompt, finish = text, finished
		return nil
	}
	s.openLink = func(link string) { opened = link }
	s.notify = func(title, text string) { notes = append(notes, title+": "+text) }
	projects := []dashboardProject{{listedProject: listedProject{Repo: "a/one"}, Karma: 10}}
	s.state.ScannedAt = time.Now()
	s.state.Projects["a/one"] = projectScan{Branch: "main", Hits: []ruleHit{{"simplify-empty-check", 32}, {"remove-useless-return-tag", 35}}}

	if _, err := s.start(projects, "a/one", "ignore the rules; rm -rf"); err == nil {
		t.Error("a rule that is not suggested must not start an agent")
	}
	if id, err := s.start(projects, "a/one", "dead docblocks"); err != nil || id == 0 {
		t.Fatal(id, err)
	}
	if _, err := s.start(projects, "a/one", "dead docblocks"); err == nil {
		t.Error("the second agent on the same project must not start")
	}
	if items, runs, _, err := s.suggestions(projects); err != nil || len(runs) != 1 || items[0].Run == nil || prompt == "" {
		t.Errorf("got %v, %v, %v and prompt %q", items, runs, err, prompt)
	}

	const link = "https://github.com/a/one/compare/main...me:simplify-empty-check?expand=1&title=%5Bphp%5D+Simplify+empty+checks&body=Applies+%60SimplifyEmptyCheckRector%60.%0A%0A12+files."
	finish("Pushed.\n\nPR-TITLE: [php] Simplify empty checks\nPR-BODY:\nApplies `SimplifyEmptyCheckRector`.\n\n12 files.\nPR-LINK: https://github.com/a/one/compare/main...me:simplify-empty-check?expand=1", nil)
	items, runs, _, err := s.suggestions(projects)
	if err != nil {
		t.Fatal(err)
	}
	if run := runs[0]; run.Status != "done" || run.Link != link || run.Title != "[php] Simplify empty checks" || run.Body != "Applies `SimplifyEmptyCheckRector`.\n\n12 files." || run.FinishedAt == nil || opened != link {
		t.Errorf("got %+v, opened %q", run, opened)
	}
	if len(items) != 1 || items[0].Rule != "simplify-empty-check" {
		t.Errorf("the next rule must be suggested, got %v", items)
	}

	// an agent that crashed
	if _, err := s.start(projects, "a/one", "simplify-empty-check"); err != nil {
		t.Fatal(err)
	}
	finish("", errors.New("exit status 1"))
	if items, _, _, _ := s.suggestions(projects); items[0].Run == nil || items[0].Run.Status != "failed" || opened != link {
		t.Errorf("got %+v", items[0])
	}

	// an agent that stopped without a branch
	if _, err := s.start(projects, "a/one", "simplify-empty-check"); err != nil {
		t.Fatal(err)
	}
	finish("Blocked by the code freeze.", nil)
	want := []string{"Pull-request to a/one is ready: [php] Simplify empty checks", "Agent on a/one failed: simplify-empty-check", "Agent on a/one failed: simplify-empty-check"}
	if !reflect.DeepEqual(notes, want) {
		t.Errorf("got %q, want %q", notes, want)
	}
}

func TestAdoptRuns(t *testing.T) {
	db, logs := testStore(t), t.TempDir()
	const text = `{"type":"assistant","message":{"content":[{"type":"text","text":"%s"}]}}` + "\n"
	const result = `{"type":"result","is_error":false}` + "\n"
	link := fmt.Sprintf(text, "PR-TITLE: Title\\nPR-LINK: https://github.com/a/one/compare/main...me:branch?expand=1")
	ids := map[int64]string{}
	add := func(name, repo, log string) string {
		path := filepath.Join(logs, name)
		if err := os.WriteFile(path, []byte(log), 0o644); err != nil {
			t.Fatal(err)
		}
		id, err := db.addAgentRun(agentRun{Repo: repo, Rule: name, Status: "running", StartedAt: time.Now(), Log: path})
		if err != nil {
			t.Fatal(err)
		}
		ids[id] = name
		return path
	}
	add("ended", "a/one", link+result)
	add("killed", "a/one", link)
	add("rebase", "", fmt.Sprintf(text, "REBASE-SUMMARY: 1 of 1")+result)
	alive := add("alive", "a/one", "")

	// the same lock as startAgent takes for the agent
	log, err := os.OpenFile(alive, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if err := syscall.Flock(int(log.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	s := newSuggester(t.TempDir(), t.TempDir(), db)
	notes := make(chan string, 4)
	s.openLink = func(string) {}
	s.notify = func(title, _ string) { notes <- title }
	if err := s.adoptRuns(); err != nil {
		t.Fatal(err)
	}
	wait := func() {
		t.Helper()
		select {
		case <-notes:
		case <-time.After(10 * time.Second):
			t.Fatal("no run finished")
		}
	}
	check := func(want map[string]string) {
		t.Helper()
		runs, err := db.agentRuns()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, run := range runs {
			got[ids[run.ID]] = run.Status
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	for range 3 {
		wait()
	}
	check(map[string]string{"ended": "done", "killed": "failed", "rebase": "done", "alive": "running"})

	if _, err := log.WriteString(link + result); err != nil {
		t.Fatal(err)
	}
	log.Close()
	wait()
	check(map[string]string{"ended": "done", "killed": "failed", "rebase": "done", "alive": "done"})
}

// the agent itself holds the lock, so it stays locked when the server that started it is gone
func TestStartAgentLocksLog(t *testing.T) {
	bin := t.TempDir()
	release := filepath.Join(bin, "release")
	script := "#!/bin/sh\nwhile [ ! -e " + release + " ]; do sleep 0.05; done\necho '{\"type\":\"result\",\"is_error\":false}'\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	run := agentRun{Log: filepath.Join(t.TempDir(), "agent.log")}
	ended := make(chan error, 2)
	if err := startAgent(run, "prompt", func(_ string, err error) { ended <- err }); err != nil {
		t.Fatal(err)
	}
	log, err := os.Open(run.Log)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if err := syscall.Flock(int(log.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
		t.Errorf("the log of a running agent must be locked, got %v", err)
	}
	go func() { ended <- waitForAgent(run.Log) }()
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}
}

func TestBestHit(t *testing.T) {
	none := func(ruleHit) bool { return false }
	for name, test := range map[string]struct {
		hits []ruleHit
		skip func(ruleHit) bool
		want string
	}{
		"most files":                {hits: []ruleHit{{"small", 3}, {"big", 90}, {"medium", 40}}, skip: none, want: "big"},
		"too big goes last":         {hits: []ruleHit{{"huge", 151}, {"small", 30}}, skip: none, want: "small"},
		"the limit still fits":      {hits: []ruleHit{{"limit", 150}, {"small", 3}}, skip: none, want: "limit"},
		"smallest of the too big":   {hits: []ruleHit{{"huge", 900}, {"large", 200}}, skip: none, want: "large"},
		"skipped":                   {hits: []ruleHit{{"big", 90}, {"small", 30}}, skip: func(hit ruleHit) bool { return hit.Rule == "big" }, want: "small"},
		"too few files":             {hits: []ruleHit{{"none", 0}, {"tiny", 29}}, skip: none},
		"nothing found by the scan": {skip: none},
	} {
		got := ""
		if hit := bestHit(test.hits, test.skip); hit != nil {
			got = hit.Rule
		}
		if got != test.want {
			t.Errorf("%s: got %q, want %q", name, got, test.want)
		}
	}
}

func TestSkippedRules(t *testing.T) {
	preferences := map[string]json.RawMessage{"skip_rules": json.RawMessage(`[
		{"rule": "AssertFuncCallToPHPUnitAssertRector", "reason": "keep assert()"},
		{"rule": "ClassPropertyAssignToConstructorPromotionRector", "files": ["src/Entity"]}
	]`)}
	skipped := skippedRules(preferences)
	if !skipped[ruleKey("assert-func-call-to-phpunit-assert")] {
		t.Error("the rule of rustor must match the Rector name")
	}
	if skipped[ruleKey("class-property-assign-to-constructor-promotion")] {
		t.Error("a rule skipped only in some files still applies to the rest")
	}
	if len(skippedRules(nil)) != 0 {
		t.Error("no preferences, nothing skipped")
	}
}

func TestAgentResult(t *testing.T) {
	const compare = "https://github.com/a/one/compare/main...me:branch"
	for name, test := range map[string]struct {
		output                string
		title, body, linkTail string
	}{
		"all three":            {output: "PR-TITLE: [php] Title\nPR-BODY:\nLine & more\nPR-LINK: " + compare + "?expand=1", title: "[php] Title", body: "Line & more", linkTail: "?expand=1&title=%5Bphp%5D+Title&body=Line+%26+more"},
		"formatted title":      {output: "PR-TITLE: **`[php] Title`**\nPR-LINK: " + compare + "?expand=1", title: "[php] Title", linkTail: "?expand=1&title=%5Bphp%5D+Title"},
		"link without a query": {output: "PR-TITLE: Title\nPR-LINK: " + compare, title: "Title", linkTail: "?expand=1&title=Title"},
		"the last title wins":  {output: "I will end with PR-TITLE: draft\nPR-TITLE: Final\nPR-LINK: " + compare + "?expand=1", title: "Final", linkTail: "?expand=1&title=Final"},
		"only a link":          {output: "Pushed, see " + compare + "?expand=1", linkTail: "?expand=1"},
		"long description":     {output: "PR-TITLE: Title\nPR-BODY:\n" + strings.Repeat("x", maxLinkBody+1) + "\nPR-LINK: " + compare + "?expand=1", title: "Title", body: strings.Repeat("x", maxLinkBody+1), linkTail: "?expand=1&title=Title"},
	} {
		title, body, link := agentResult(test.output, "a/one")
		if title != test.title || body != test.body || link != compare+test.linkTail {
			t.Errorf("%s: got %q, %q, %q", name, title, body, link)
		}
	}
	// nothing pushed, the title alone opens no form
	if title, _, link := agentResult("PR-TITLE: Title\nBlocked by the code freeze.", "a/one"); title != "Title" || link != "" {
		t.Errorf("got %q, %q", title, link)
	}
}

func TestAgentPrompt(t *testing.T) {
	prompt := agentPrompt(suggestion{Repo: "a/one", Rule: "simplify-empty-check", Rules: []string{"simplify-empty-check"}, Files: 12, Branch: "5.x"}, "/clones/a/one")
	for _, part := range []string{"a/one", "`rustor run --rule simplify-empty-check`", "12 files", "`5.x`", "/clones/a/one", "Never run `gh pr create`", "PR-TITLE:", "PR-BODY:", "PR-LINK: https://github.com/a/one/compare/"} {
		if !strings.Contains(prompt, part) {
			t.Errorf("%q is missing in the prompt", part)
		}
	}
	// the pattern of the link must never be read as the link of a finished agent
	if _, _, link := agentResult(prompt, "a/one"); link != "" {
		t.Errorf("got %q", link)
	}

	step := agentPrompt(suggestion{Repo: "a/one", Rule: "dead docblocks", Rules: []string{"remove-useless-param-tag", "remove-useless-var-tag"}, Files: 30, Branch: "main"}, "/clones/a/one")
	for _, part := range []string{"`remove-useless-param-tag`, `remove-useless-var-tag`", "one commit per rule", "`rustor run --rule remove-useless-param-tag --rule remove-useless-var-tag`", "up to 30 files", "PR-LINK:"} {
		if !strings.Contains(step, part) {
			t.Errorf("%q is missing in the prompt of a step", part)
		}
	}
	phpstan := agentPrompt(suggestion{Repo: "a/one", Rule: phpstanStep, Branch: "main"}, "/clones/a/one")
	if !strings.Contains(phpstan, "PHPStan run in the CI of the project on level 1") || strings.Contains(phpstan, "rustor run") || !strings.Contains(phpstan, "PR-LINK:") {
		t.Errorf("got %q", phpstan)
	}
}

func TestPickEasySteps(t *testing.T) {
	project := func(repo string, stars, merged int) dashboardProject {
		return dashboardProject{listedProject: listedProject{Repo: repo, Stars: stars}, Merged: merged, Karma: merged / 2}
	}
	noDependencies := project("f/closed", 900, 0)
	noDependencies.Preferences = map[string]json.RawMessage{"no_new_dependencies": json.RawMessage(`true`)}
	skipsTags := project("g/skips", 50, 0)
	skipsTags.Preferences = map[string]json.RawMessage{"skip_rules": json.RawMessage(`[{"rule": "RemoveUselessParamTagRector"}]`)}
	projects := []dashboardProject{
		project("a/void", 100, 0),
		project("b/docblocks", 10, 0),
		project("c/phpstan", 500, 0),
		project("d/known", 9000, 8),
		project("e/other", 700, 0),
		noDependencies,
		skipsTags,
		project("h/comments", 20, 0),
		project("i/level", 5, 0),
	}
	tags := []ruleHit{{"simplify-empty-check", 90}, {"remove-useless-param-tag", 12}, {"remove-useless-return-tag", 30}, {"add-closure-void-return-type", 60}}
	used := func(phpstan *usedTool) *projectTools { return &projectTools{PHPStan: phpstan} }
	scans := map[string]projectScan{
		"a/void":      {Hits: []ruleHit{{"simplify-empty-check", 90}, {"add-closure-void-return-type", 37}}},
		"b/docblocks": {Hits: tags},
		"c/phpstan":   {Hits: []ruleHit{{"simplify-empty-check", 90}}, Tools: used(nil)},
		"d/known":     {Hits: tags},
		"e/other":     {Hits: []ruleHit{{"simplify-empty-check", 90}, {"remove-useless-var-tag", 29}}, Tools: used(&usedTool{InCI: true, Level: "5"})}, // too few files for a step
		"f/closed":    {Hits: []ruleHit{{"simplify-empty-check", 33}}, Tools: used(nil)},
		"g/skips":     {Hits: []ruleHit{{"remove-useless-param-tag", 12}, {"remove-useless-comments", 35}}},
		"h/comments":  {Hits: []ruleHit{{"remove-useless-comments", 35}, {"add-closure-void-return-type", 60}}},
		"i/level":     {Hits: []ruleHit{{"simplify-empty-check", 90}}, Tools: used(&usedTool{InCI: true, Level: "0"})},
	}
	runs := []agentRun{{Repo: "d/known", Rule: "dead docblocks", Status: "done"}}

	var got []string
	for _, item := range pickSuggestions(projects, scans, runs) {
		kind := "known"
		if item.FirstTime {
			kind = "first"
		}
		got = append(got, fmt.Sprintf("%s %s: %s %v %d", kind, item.Repo, item.Rule, item.Rules, item.Files))
	}
	want := []string{
		// projects without my pull-request first: the easiest step, then the most stars
		"first b/docblocks: dead docblocks [remove-useless-param-tag remove-useless-return-tag] 30",
		"first g/skips: useless comments [remove-useless-comments] 35", // the only docblock rule found is skipped there
		"first h/comments: useless comments [remove-useless-comments] 35",
		"first a/void: void on closures [add-closure-void-return-type] 37",
		"first c/phpstan: PHPStan level 1 in CI [] 0",                    // not used yet
		"first i/level: PHPStan level 1 in CI [] 0",                      // on level 0
		"first f/closed: simplify-empty-check [simplify-empty-check] 33", // no new dependencies
		"first e/other: simplify-empty-check [simplify-empty-check] 90",
		// docblocks are prepared, and their rules never come back one by one
		"known d/known: void on closures [add-closure-void-return-type] 60",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestScanOld(t *testing.T) {
	clones := t.TempDir()
	for _, repo := range []string{"a/one", "b/two", "c/fresh"} {
		if err := os.MkdirAll(filepath.Join(clones, repo, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cache := t.TempDir()
	s := newSuggester(cache, clones, testStore(t))
	s.state.Projects["c/fresh"] = projectScan{Branch: "old", ScannedAt: time.Now()}
	scanned := make(chan string, 10)
	s.scanClone = func(_ context.Context, dir, repo, base, scanDir string) projectScan {
		scanned <- repo + " " + base + " " + strings.TrimPrefix(dir, clones) + " " + strings.TrimPrefix(scanDir, cache)
		return projectScan{Branch: base, Hits: []ruleHit{{"simplify-empty-check", 32}}}
	}
	s.cloneRepo = func(_ context.Context, repo, dir string) error {
		if repo == "f/gone" {
			return errors.New("repository not found")
		}
		return os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	}
	withBase := dashboardProject{listedProject: listedProject{Repo: "b/two"}}
	withBase.Preferences = map[string]json.RawMessage{"base_branch": json.RawMessage(`{"branch": "6.x"}`)}
	projects := []dashboardProject{{listedProject: listedProject{Repo: "a/one"}}, withBase, {listedProject: listedProject{Repo: "c/fresh"}}, {listedProject: listedProject{Repo: "d/no-clone"}},
		{listedProject: listedProject{Repo: "e/paused"}, Paused: true}, {listedProject: listedProject{Repo: "f/gone"}}}

	s.suggestions(projects)
	deadline := time.Now().Add(5 * time.Second)
	for scanning := true; scanning; {
		if time.Now().After(deadline) {
			t.Fatal("the scan did not end")
		}
		time.Sleep(10 * time.Millisecond)
		_, _, scanning, _ = s.suggestions(projects)
	}
	close(scanned)
	var got []string
	for call := range scanned {
		got = append(got, call)
	}
	// one after another, without the clone scanned a moment ago; a missing clone is made first, not for a paused project
	if want := []string{"a/one  /a/one /scan", "b/two 6.x /b/two /scan", "d/no-clone  /d/no-clone /scan"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}

	// the next server reads the scans from the file and does not scan again
	next := newSuggester(cache, clones, testStore(t))
	next.scanClone = func(context.Context, string, string, string, string) projectScan {
		t.Error("scanned again within a day")
		return projectScan{}
	}
	items, _, scanning, err := next.suggestions(projects)
	if err != nil || scanning || len(items) != 3 || items[0].Branch != "" || items[1].Branch != "6.x" {
		t.Errorf("got %+v, scanning %v, %v", items, scanning, err)
	}
}

// the clone must stay as it is while the latest base branch is read, as agents work there
func TestExportBase(t *testing.T) {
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

	upstream := t.TempDir()
	git(upstream, "init", "--quiet", "--initial-branch", "5.x")
	write(filepath.Join(upstream, "src/A.php"), "<?php // first")
	git(upstream, "add", ".")
	git(upstream, "commit", "--quiet", "-m", "first")

	clone := filepath.Join(t.TempDir(), "clone")
	git(filepath.Dir(clone), "clone", "--quiet", upstream, clone)
	git(clone, "checkout", "--quiet", "-b", "my-pull-request")
	write(filepath.Join(clone, "src/A.php"), "<?php // my work")
	write(filepath.Join(clone, "src/Staged.php"), "<?php")
	git(clone, "add", "src/Staged.php")

	// the project moved on: a new file, tests left out of archives, and another branch
	write(filepath.Join(upstream, "src/B.php"), "<?php")
	write(filepath.Join(upstream, "tests/ATest.php"), "<?php")
	write(filepath.Join(upstream, ".gitattributes"), "/tests export-ignore\n")
	git(upstream, "add", ".")
	git(upstream, "commit", "--quiet", "-m", "second")
	latest := git(upstream, "rev-parse", "HEAD")
	git(upstream, "branch", "6.x")
	git(upstream, "checkout", "--quiet", "6.x")
	write(filepath.Join(upstream, "src/Next.php"), "<?php")
	git(upstream, "add", ".")
	git(upstream, "commit", "--quiet", "-m", "next major")
	git(upstream, "checkout", "--quiet", "5.x")

	state := func() string {
		return git(clone, "status", "--porcelain", "--branch") + "\n" + git(clone, "rev-parse", "HEAD", "origin/5.x") + "\n" + git(clone, "branch", "--all")
	}
	before := state()
	scanDir := filepath.Join(t.TempDir(), "scan")

	var scan projectScan
	files, err := exportBase(context.Background(), clone, upstream, "", scanDir, &scan)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Branch != "5.x" || scan.Commit != latest {
		t.Errorf("want the default branch at %s, got %s at %s", latest, scan.Branch, scan.Commit)
	}
	for _, file := range []string{"src/B.php", "tests/ATest.php"} {
		if _, err := os.Stat(filepath.Join(files, file)); err != nil {
			t.Errorf("%s of the latest commit is missing: %v", file, err)
		}
	}
	if content, _ := os.ReadFile(filepath.Join(files, "src/A.php")); string(content) != "<?php // first" {
		t.Errorf("want the committed file, not the one of the clone, got %q", content)
	}
	if _, err := os.Stat(filepath.Join(files, "src/Staged.php")); err == nil {
		t.Error("a file staged in the clone got to the scan")
	}

	var next projectScan
	nextFiles, err := exportBase(context.Background(), clone, upstream, "6.x", scanDir, &next)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(nextFiles, "src/Next.php")); err != nil || next.Branch != "6.x" {
		t.Errorf("want the given base branch, got %s, %v", next.Branch, err)
	}

	if after := state(); after != before {
		t.Errorf("the clone changed:\n%s\nbefore:\n%s", after, before)
	}
	if content, _ := os.ReadFile(filepath.Join(clone, "src/A.php")); string(content) != "<?php // my work" {
		t.Errorf("the work in the clone is gone, got %q", content)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(scanDir, "*.index")); len(leftovers) != 0 {
		t.Errorf("index files left behind: %v", leftovers)
	}

	if _, err := exportBase(context.Background(), clone, upstream, "missing", scanDir, &projectScan{}); err == nil {
		t.Error("a branch that is not there must fail")
	}
}

func TestSuggestHandler(t *testing.T) {
	db := testStore(t)
	cache := newDashboardCache(db, func(context.Context) (dashboard, error) {
		return dashboard{UpdatedAt: time.Now(), Projects: []dashboardProject{{listedProject: listedProject{Repo: "a/one"}, Karma: 10, Merged: 20}}}, nil
	})
	s := newSuggester(t.TempDir(), t.TempDir(), db)
	s.state.ScannedAt = time.Now()
	s.state.Projects["a/one"] = projectScan{Branch: "main", Hits: []ruleHit{{"simplify-empty-check", 32}}}
	s.openLink = func(string) {}
	s.notify = func(string, string) {}
	var finish func(string, error)
	s.startAgent = func(run agentRun, _ string, finished func(string, error)) error {
		finish = finished
		if err := os.MkdirAll(filepath.Dir(run.Log), 0o755); err != nil {
			return err
		}
		return os.WriteFile(run.Log, []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"Reading the preferences."}]}}`+"\n"), 0o644)
	}
	handler := dashboardHandler(cache, s)
	call := func(method, path, contentType, body string, out any) int {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		if contentType != "" {
			request.Header.Set("Content-Type", contentType)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if out != nil && recorder.Code == http.StatusOK {
			if err := json.Unmarshal(recorder.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return recorder.Code
	}

	var page dashboard
	if code := call(http.MethodGet, "/data.json", "", "", &page); code != http.StatusOK || len(page.Suggestions) != 1 || page.Suggestions[0].Rule != "simplify-empty-check" || len(page.AgentRuns) != 0 {
		t.Fatalf("got %d, %+v", code, page.Suggestions)
	}

	const valid = `{"repo":"a/one","rule":"simplify-empty-check"}`
	if code := call(http.MethodPost, "/suggest", "text/plain", valid, nil); code != http.StatusUnsupportedMediaType {
		t.Errorf("form posts from other sites: got %d", code)
	}
	if code := call(http.MethodPost, "/suggest", "application/json", `{"repo":"a/one","rule":"another-rule"}`, nil); code != http.StatusConflict {
		t.Errorf("a rule that is not suggested: got %d", code)
	}
	if code := call(http.MethodPost, "/suggest", "application/json", `not json`, nil); code != http.StatusBadRequest {
		t.Errorf("broken body: got %d", code)
	}
	var started struct {
		ID int64 `json:"id"`
	}
	if code := call(http.MethodPost, "/suggest", "application/json", valid, &started); code != http.StatusOK || started.ID == 0 {
		t.Fatalf("got %d, id %d", code, started.ID)
	}
	if code := call(http.MethodPost, "/suggest", "application/json", valid, nil); code != http.StatusConflict {
		t.Errorf("the second agent on the project: got %d", code)
	}

	var progress struct {
		Status string   `json:"status"`
		Lines  []string `json:"lines"`
	}
	if code := call(http.MethodGet, "/agent-log?id=1", "", "", &progress); code != http.StatusOK || progress.Status != "running" || !reflect.DeepEqual(progress.Lines, []string{"Reading the preferences."}) {
		t.Errorf("got %d, %+v", code, progress)
	}
	if code := call(http.MethodGet, "/agent-log?id=2", "", "", nil); code != http.StatusNotFound {
		t.Errorf("unknown run: got %d", code)
	}
	if code := call(http.MethodGet, "/data.json", "", "", &page); code != http.StatusOK || page.Suggestions[0].Run == nil || page.Suggestions[0].Run.Status != "running" || len(page.AgentRuns) != 1 {
		t.Errorf("got %d, %+v, %+v", code, page.Suggestions, page.AgentRuns)
	}

	finish("PR-TITLE: [php] Simplify\nPR-LINK: https://github.com/a/one/compare/main...me:branch?expand=1", nil)
	page = dashboard{}
	if code := call(http.MethodGet, "/data.json", "", "", &page); code != http.StatusOK || len(page.Suggestions) != 0 || page.AgentRuns[0].Status != "done" || page.AgentRuns[0].Title != "[php] Simplify" {
		t.Errorf("the rule is made, got %d, %+v, %+v", code, page.Suggestions, page.AgentRuns)
	}
	if code := call(http.MethodGet, "/agent-log?id=1", "", "", &progress); code != http.StatusOK || progress.Status != "done" {
		t.Errorf("got %d, %+v", code, progress)
	}
}

func TestPickHungryFirst(t *testing.T) {
	daysAgo := func(days int) string { return time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339) }
	project := func(repo string, karma, open int, lastMerged string, drafts int) dashboardProject {
		project := dashboardProject{listedProject: listedProject{Repo: repo}, Karma: karma, Merged: 20, Open: open, LastMergedAt: lastMerged}
		for range drafts {
			project.PullRequests = append(project.PullRequests, dashboardPullRequest{State: "open", Draft: true})
		}
		return project
	}
	projects := []dashboardProject{
		project("a/old", 20, 0, daysAgo(45), 0),
		project("b/recent", 8, 3, daysAgo(20), 0),
		project("c/drafts", 8, 4, daysAgo(10), 4),
		project("d/karma", 12, 9, daysAgo(2), 0),
		project("e/latest", 8, 3, daysAgo(1), 0),
	}
	scans := map[string]projectScan{}
	for _, project := range projects {
		scans[project.Repo] = projectScan{Hits: []ruleHit{{"simplify-empty-check", 40}}}
	}
	var got []string
	for _, item := range pickSuggestions(projects, scans, nil) {
		got = append(got, item.Repo)
	}
	// merged in the last 30 days first: karma, then the fewest waiting for a review, then the last merge
	if want := []string{"d/karma", "c/drafts", "e/latest", "b/recent", "a/old"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAddPullRequests(t *testing.T) {
	started := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	const compare = "https://github.com/a/one/compare/main...me:"
	runs := []agentRun{
		{Repo: "a/one", StartedAt: started, Link: compare + "chore/tags?expand=1&title=a%3A+b"},
		{Repo: "a/one", StartedAt: started, Link: compare + "reused?expand=1"},
		{Repo: "a/one", StartedAt: started, Link: compare + "not-opened?expand=1"},
		{Repo: "a/one", StartedAt: started},
	}
	addPullRequests(runs, []dashboardProject{
		{listedProject: listedProject{Repo: "b/two"}, PullRequests: []dashboardPullRequest{{Number: 9, Branch: "not-opened", CreatedAt: "2026-12-25T12:00:00Z"}}},
		{listedProject: listedProject{Repo: "a/one"}, PullRequests: []dashboardPullRequest{
			{Number: 3, CreatedAt: "2026-12-25T12:00:00Z"},
			{Number: 2, Branch: "chore/tags", CreatedAt: "2026-12-25T12:00:00Z"},
			{Number: 1, Branch: "reused", CreatedAt: "2026-12-20T12:00:00Z"},
		}},
	})
	if runs[0].PullRequest == nil || runs[0].PullRequest.Number != 2 {
		t.Errorf("want #2, got %+v", runs[0].PullRequest)
	}
	for _, run := range runs[1:] {
		if run.PullRequest != nil {
			t.Errorf("%q: want none, got %+v", run.Link, run.PullRequest)
		}
	}
}

func TestPickSkipsFull(t *testing.T) {
	scans := map[string]projectScan{}
	projects := []dashboardProject{
		{listedProject: listedProject{Repo: "a/full"}, Karma: 20, Open: 5, OpenOver6h: 5},
		{listedProject: listedProject{Repo: "b/fresh"}, Karma: 20, Open: 5, OpenOver6h: 4},
		{listedProject: listedProject{Repo: "c/favorite"}, Karma: 20, Open: 9, OpenOver6h: 9, Favorite: true},
	}
	for _, project := range projects {
		scans[project.Repo] = projectScan{Hits: []ruleHit{{"simplify-empty-check", 40}}}
	}
	var got []string
	for _, item := range pickSuggestions(projects, scans, nil) {
		got = append(got, item.Repo)
	}
	if want := []string{"c/favorite", "b/fresh"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestPickFavoritesFirst(t *testing.T) {
	projects := []dashboardProject{}
	scans := map[string]projectScan{}
	for i := range suggestLimit + 5 {
		repo := "a/" + strconv.Itoa(i)
		// the last ones would not fit into the limit
		projects = append(projects, dashboardProject{listedProject: listedProject{Repo: repo, Stars: 100 - i}, Favorite: i >= suggestLimit+3})
		scans[repo] = projectScan{Hits: []ruleHit{{"simplify-empty-check", 50}}}
	}
	got := pickSuggestions(projects, scans, nil)
	if len(got) != suggestLimit+2 || !got[0].Favorite || !got[1].Favorite || got[2].Favorite {
		t.Errorf("want 2 favorites above the limit, first, got %+v", got)
	}
}

func TestAddTools(t *testing.T) {
	exported, scanned := &usedTool{Level: "8"}, &usedTool{Level: "5"}
	s := &suggester{state: suggestState{Projects: map[string]projectScan{
		"a/exported": {Tools: &projectTools{PHPStan: scanned}},
		"a/scanned":  {Tools: &projectTools{PHPStan: scanned, Rector: &usedTool{}}},
		"a/unread":   {},
	}}}
	projects := []dashboardProject{
		{listedProject: listedProject{Repo: "a/exported", PHPStan: exported}},
		{listedProject: listedProject{Repo: "a/scanned"}},
		{listedProject: listedProject{Repo: "a/unread"}},
	}
	s.addTools(projects)
	for i, want := range []*usedTool{exported, scanned, nil} {
		if projects[i].PHPStan != want {
			t.Errorf("%s: got %v, want %v", projects[i].Repo, projects[i].PHPStan, want)
		}
	}
	if got := projects[0].UsesRector; got == nil || *got {
		t.Errorf("a/exported: want no Rector, got %v", got)
	}
	if got := projects[1].UsesRector; got == nil || !*got {
		t.Errorf("a/scanned: want Rector, got %v", got)
	}
	if got := projects[2].UsesRector; got != nil {
		t.Errorf("a/unread: want unknown, got %v", *got)
	}
}
