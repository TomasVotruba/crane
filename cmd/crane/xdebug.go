package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/urfave/cli/v3"
	"gopkg.in/yaml.v3"
)

const setupPhpAction = "shivammathur/setup-php"

// anything that collects or reports coverage, or needs Xdebug or PCOV on purpose
var coverageSigns = []string{
	"coverage", "xdebug", "pcov", "infection", "codecov", "coveralls", "clover", "cobertura", "phpdbg", "ocular",
	"scrutinizer", "sonar", "qlty", "codeclimate", "code-climate", "--mutate",
}

// tools shown for each job, so the list tells what the coverage driver slows down
var jobTools = []string{
	"phpunit", "paratest", "pest", "codecept", "behat", "phpspec", "phpstan", "psalm", "rector", "php-cs-fixer",
	"phpcs", "ecs", "pint", "artisan test", "composer test",
}

const xdebugFilesQuery = `
	workflows: object(expression: "HEAD:.github/workflows") { ... on Tree { entries { name object { ... on Blob { text } } } } }
	composer: object(expression: "HEAD:composer.json") { ... on Blob { text } }
	makefile: object(expression: "HEAD:Makefile") { ... on Blob { text } }
	phpunit: object(expression: "HEAD:phpunit.xml") { ... on Blob { text } }
	phpunitDist: object(expression: "HEAD:phpunit.xml.dist") { ... on Blob { text } }
	phpunitDistXml: object(expression: "HEAD:phpunit.dist.xml") { ... on Blob { text } }`

type blob struct {
	Text string `json:"text"`
}

// idleDriverJob is a CI job that sets up PHP with Xdebug or PCOV, but never collects coverage
type idleDriverJob struct {
	Workflow string
	Callers  []string // workflows that call this one, as a reusable one has no runs of its own
	Job      string
	Driver   string
	Tools    []string
}

type idleDriverRepo struct {
	Repo    string
	Stars   int
	Jobs    []idleDriverJob
	Minutes float64 // of the slowest job, only with --minutes
	Slowest string  // its name
}

func xdebugCommand() *cli.Command {
	return &cli.Command{
		Name:  "xdebug",
		Usage: "list PHP repositories whose CI keeps Xdebug or PCOV on in jobs that collect no coverage",
		Flags: []cli.Flag{
			&cli.IntFlag{Name: "stars", Value: 1000, Usage: "minimum stars"},
			&cli.IntFlag{Name: "limit", Value: 50, Usage: "repositories to list, most stars first"},
			&cli.IntFlag{Name: "minutes", Usage: "only repositories where such a job takes at least this long, slowest first"},
			&cli.StringSliceFlag{Name: "repo", Usage: "check only these repositories, owner/name"},
			&cli.StringFlag{Name: "projects", Value: "projects.json", Usage: "projects marked to avoid are left out"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			token, err := githubToken()
			if err != nil {
				return err
			}

			var found []candidate
			for _, repo := range cmd.StringSlice("repo") {
				found = append(found, candidate{Repo: repo})
			}
			if len(found) == 0 {
				since := time.Now().AddDate(0, 0, -30).Format(time.DateOnly)
				if found, err = searchPhpRepositories(ctx, token, cmd.Int("stars"), since); err != nil {
					return err
				}
				avoided, err := avoidedRepos(cmd.String("projects"))
				if err != nil {
					return err
				}
				found = slices.DeleteFunc(found, func(c candidate) bool { return avoided[strings.ToLower(c.Repo)] })
				fmt.Fprintf(os.Stderr, "reading CI of %d PHP repositories with %d+ stars, pushed since %s\n", len(found), max(cmd.Int("stars"), starRanges[0][0]), since)
			}

			repos, err := findIdleDrivers(ctx, token, found)
			if err != nil {
				return err
			}
			if minutes := cmd.Int("minutes"); minutes > 0 {
				fmt.Fprintf(os.Stderr, "reading job times of %d repositories\n", len(repos))
				repos = slowIdleDrivers(ctx, token, repos, float64(minutes))
			}
			printIdleDrivers(repos, cmd.Int("limit"))
			return nil
		},
	}
}

// avoidedRepos are the excluded ones, those marked avoid in projects.json and all of Moodle, lower case
func avoidedRepos(projectsPath string) (map[string]bool, error) {
	var projects []listedProject
	if err := readJSON(projectsPath, &projects); err != nil {
		return nil, err
	}
	avoided := map[string]bool{}
	for _, repo := range excludedRepos {
		avoided[strings.ToLower(repo)] = true
	}
	for _, p := range projects {
		if p.Avoid != nil || strings.EqualFold(strings.Split(p.Repo, "/")[0], "moodle") {
			avoided[strings.ToLower(p.Repo)] = true
		}
	}
	return avoided, nil
}

// findIdleDrivers reads the CI files of batchSize repositories per query, parallel queries at once
func findIdleDrivers(ctx context.Context, token string, candidates []candidate) ([]idleDriverRepo, error) {
	var repos []idleDriverRepo
	var errs []error
	var mu sync.Mutex
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for batch := range slices.Chunk(candidates, batchSize) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			var query strings.Builder
			query.WriteString("query {")
			for i, c := range batch {
				owner, name, _ := strings.Cut(c.Repo, "/")
				fmt.Fprintf(&query, " r%d: repository(owner: %q, name: %q) { stargazerCount isArchived %s }", i, owner, name, xdebugFilesQuery)
			}
			query.WriteString(" }")

			// a renamed or deleted repository fails alone, the rest of the batch still comes
			var data json.RawMessage
			var err error
			for try := range 3 { // GitHub fails with 5xx now and then
				time.Sleep(time.Duration(try) * 5 * time.Second)
				var messages []string
				data, messages, err = graphqlPartial(ctx, token, query.String(), nil)
				if err == nil && (len(data) == 0 || string(data) == "null") {
					err = fmt.Errorf("github: %s", strings.Join(messages, "; "))
				}
				if err == nil {
					break
				}
			}
			var out map[string]*struct {
				StargazerCount int  `json:"stargazerCount"`
				IsArchived     bool `json:"isArchived"`
				Workflows      *struct {
					Entries []struct {
						Name   string `json:"name"`
						Object *blob  `json:"object"`
					} `json:"entries"`
				} `json:"workflows"`
				Composer       *blob `json:"composer"`
				Makefile       *blob `json:"makefile"`
				Phpunit        *blob `json:"phpunit"`
				PhpunitDist    *blob `json:"phpunitDist"`
				PhpunitDistXml *blob `json:"phpunitDistXml"`
			}
			if err == nil {
				err = json.Unmarshal(data, &out)
			}
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				for _, c := range batch {
					fmt.Fprintf(os.Stderr, "not read: %s: %s\n", c.Repo, err)
				}
				return
			}

			for i, c := range batch {
				r := out[fmt.Sprintf("r%d", i)]
				if r == nil || r.IsArchived || r.Workflows == nil {
					continue
				}
				var projects []composerProject
				var project composerProject
				if r.Composer != nil && json.Unmarshal([]byte(r.Composer.Text), &project) == nil {
					projects = append(projects, project)
				}
				var targets map[string]makeTarget
				if r.Makefile != nil {
					targets = parseMakefile(r.Makefile.Text)
				}
				phpunitReports := slices.ContainsFunc([]*blob{r.Phpunit, r.PhpunitDist, r.PhpunitDistXml}, func(b *blob) bool {
					return b != nil && phpunitReportsCoverage(b.Text)
				})

				found := idleDriverRepo{Repo: c.Repo, Stars: r.StargazerCount}
				for _, entry := range r.Workflows.Entries {
					if entry.Object == nil || !isWorkflowFile(entry.Name) {
						continue
					}
					for _, job := range idleDriverJobs(entry.Object.Text, projects, targets, phpunitReports) {
						job.Workflow = entry.Name
						for _, other := range r.Workflows.Entries {
							if other.Object != nil && isWorkflowFile(other.Name) && strings.Contains(other.Object.Text, "/.github/workflows/"+entry.Name) {
								job.Callers = append(job.Callers, other.Name)
							}
						}
						found.Jobs = append(found.Jobs, job)
					}
				}
				if len(found.Jobs) > 0 {
					mu.Lock()
					repos = append(repos, found)
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if len(errs) > 0 && len(repos) == 0 {
		return nil, errs[0]
	}
	sort.Slice(repos, func(a, b int) bool {
		if repos[a].Stars != repos[b].Stars {
			return repos[a].Stars > repos[b].Stars
		}
		return repos[a].Repo < repos[b].Repo
	})
	return repos, nil
}

func isWorkflowFile(name string) bool {
	return strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")
}

// phpunitReportsCoverage tells whether a PHPUnit config writes a coverage report on every run
func phpunitReportsCoverage(config string) bool {
	return strings.Contains(config, "<report>") || strings.Contains(config, `type="coverage`)
}

// idleDriverJobs lists jobs of a workflow that set up PHP without "coverage: none" and nowhere use coverage:
// not in other steps, env or matrix, not in composer scripts or Makefile targets they call,
// and not through a PHPUnit config that reports coverage when they run tests
func idleDriverJobs(workflow string, projects []composerProject, targets map[string]makeTarget, phpunitReports bool) []idleDriverJob {
	if !strings.Contains(workflow, setupPhpAction) {
		return nil
	}
	var parsed struct {
		Env  any                       `yaml:"env"`
		Jobs map[string]map[string]any `yaml:"jobs"`
	}
	if yaml.Unmarshal([]byte(workflow), &parsed) != nil {
		return nil
	}

	var jobs []idleDriverJob
	for id, job := range parsed.Jobs {
		steps, _ := job["steps"].([]any)
		var drivers []string
		var rest []any
		setupIni := ""
		for _, step := range steps {
			s, _ := step.(map[string]any)
			uses, _ := s["uses"].(string)
			if !strings.HasPrefix(uses, setupPhpAction) {
				rest = append(rest, step)
				continue
			}
			inputs, _ := s["with"].(map[string]any)
			setupIni += fmt.Sprint(inputs["ini-values"])
			if driver := coverageDriver(inputs["coverage"]); driver != "" && !slices.Contains(drivers, driver) {
				drivers = append(drivers, driver)
			}
		}
		if len(drivers) == 0 {
			continue
		}
		if mentionsCoverage(fmt.Sprint(rest, job["env"], job["strategy"], parsed.Env, setupIni)) {
			continue
		}

		var run strings.Builder
		for _, step := range rest {
			if s, ok := step.(map[string]any); ok && s["run"] != nil {
				run.WriteString(fmt.Sprint(s["run"]) + "\n")
			}
		}
		called := calledScripts(run.String(), projects, nil, targets)
		if mentionsCoverage(called) {
			continue
		}
		code := strings.ToLower(run.String() + called)
		var tools []string
		for _, tool := range jobTools {
			if strings.Contains(code, tool) {
				tools = append(tools, tool)
			}
		}
		if phpunitReports && slices.ContainsFunc(tools, func(tool string) bool {
			return slices.Contains([]string{"phpunit", "paratest", "pest", "artisan test", "composer test"}, tool)
		}) {
			continue
		}

		name, _ := job["name"].(string)
		if name == "" {
			name = id
		}
		jobs = append(jobs, idleDriverJob{Job: name, Driver: strings.Join(drivers, ", "), Tools: tools})
	}
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].Job < jobs[b].Job })
	return jobs
}

// coverageDriver is the driver a setup-php step leaves on, Xdebug by default; empty for none or one set by an expression
func coverageDriver(input any) string {
	if input == nil {
		return "xdebug (default)"
	}
	driver := strings.ToLower(strings.TrimSpace(fmt.Sprint(input)))
	if driver == "none" || strings.Contains(driver, "${{") {
		return ""
	}
	if driver == "" {
		return "xdebug (default)"
	}
	return driver
}

func mentionsCoverage(code string) bool {
	code = strings.ToLower(code)
	return slices.ContainsFunc(coverageSigns, func(sign string) bool { return strings.Contains(code, sign) })
}

func printIdleDrivers(repos []idleDriverRepo, limit int) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "REPOSITORY\tSTARS\tMINUTES\tSLOWEST JOB\tJOBS\tWORKFLOWS\tRUNS")
	for _, r := range repos[:min(limit, len(repos))] {
		var workflows, tools []string
		for _, job := range r.Jobs {
			if !slices.Contains(workflows, job.Workflow) {
				workflows = append(workflows, job.Workflow)
			}
			for _, tool := range job.Tools {
				if !slices.Contains(tools, tool) {
					tools = append(tools, tool)
				}
			}
		}
		minutes := "-"
		if r.Minutes > 0 {
			minutes = fmt.Sprintf("%.0f", r.Minutes)
		}
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%d\t%s\t%s\n", r.Repo, r.Stars, minutes, cmp.Or(r.Slowest, "-"), len(r.Jobs), strings.Join(workflows, ", "), strings.Join(tools, ", "))
	}
	_ = w.Flush()
	fmt.Printf("\n%d repositories could set \"coverage: none\" in setup-php, %d listed\n", len(repos), min(limit, len(repos)))
}

const (
	jobSampleRuns = 3 // newest successful runs of a workflow
	jobReaders    = 8 // repositories read at once
)

// slowIdleDrivers keeps repositories where a job with an idle driver takes at least the given minutes, slowest first
func slowIdleDrivers(ctx context.Context, token string, repos []idleDriverRepo, minutes float64) []idleDriverRepo {
	errs := make([]error, len(repos))
	sem := make(chan struct{}, jobReaders)
	var wg sync.WaitGroup
	for i := range repos {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = measureIdleDrivers(ctx, token, &repos[i], minutes)
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			fmt.Fprintf(os.Stderr, "not measured: %s: %s\n", repos[i].Repo, err)
		}
	}
	repos = slices.DeleteFunc(repos, func(r idleDriverRepo) bool { return r.Minutes < minutes })
	slices.SortStableFunc(repos, func(a, b idleDriverRepo) int { return cmp.Compare(b.Minutes, a.Minutes) })
	return repos
}

// measureIdleDrivers fills in the slowest job; jobs of runs shorter than the given minutes are not read, to save API calls
func measureIdleDrivers(ctx context.Context, token string, repo *idleDriverRepo, minutes float64) error {
	jobsByWorkflow := map[string][]string{}
	for _, job := range repo.Jobs {
		for _, workflow := range append([]string{job.Workflow}, job.Callers...) {
			jobsByWorkflow[workflow] = append(jobsByWorkflow[workflow], job.Job)
		}
	}
	for workflow, names := range jobsByWorkflow {
		var runs struct {
			WorkflowRuns []workflowRun `json:"workflow_runs"`
		}
		api := "https://api.github.com/repos/" + repo.Repo + "/actions/"
		if err := githubGet(ctx, token, fmt.Sprintf("%sworkflows/%s/runs?status=success&per_page=%d", api, url.PathEscape(workflow), jobSampleRuns), &runs); err != nil {
			return fmt.Errorf("%s: %w", workflow, err)
		}
		var sampled [][]workflowJob
		for _, run := range runs.WorkflowRuns {
			if run.UpdatedAt.Sub(run.StartedAt).Minutes() < minutes {
				continue
			}
			var out struct {
				Jobs []workflowJob `json:"jobs"`
			}
			if err := githubGet(ctx, token, fmt.Sprintf("%sruns/%d/jobs?per_page=100", api, run.ID), &out); err != nil {
				return fmt.Errorf("%s: %w", workflow, err)
			}
			sampled = append(sampled, out.Jobs)
		}
		for _, name := range names {
			if slowest, took := slowestJob(name, sampled); took > repo.Minutes {
				repo.Slowest, repo.Minutes = slowest, took
			}
		}
	}
	return nil
}

var workflowExpression = regexp.MustCompile(`\$\{\{.*?\}\}`)

// slowestJob finds the slowest job of the given workflow name in each run, and returns the median one of the runs
func slowestJob(name string, runs [][]workflowJob) (string, float64) {
	parts := workflowExpression.Split(name, -1)
	for i, part := range parts {
		parts[i] = regexp.QuoteMeta(part)
	}
	// a reusable workflow adds "caller / " before the name, a matrix adds " (values)" after it, cut at 100 characters
	pattern, err := regexp.Compile(`^(.* / )?` + strings.Join(parts, ".*") + `( \(.*)?$`)
	if err != nil {
		return "", 0
	}

	type timedJob struct {
		name    string
		minutes float64
	}
	var slowest []timedJob
	for _, jobs := range runs {
		var longest timedJob
		for _, job := range jobs {
			if took := runMinutes([]workflowJob{job}); pattern.MatchString(job.Name) && took > longest.minutes {
				longest = timedJob{job.Name, took}
			}
		}
		if longest.minutes > 0 {
			slowest = append(slowest, longest)
		}
	}
	if len(slowest) == 0 {
		return "", 0
	}
	slices.SortFunc(slowest, func(a, b timedJob) int { return cmp.Compare(a.minutes, b.minutes) })
	median := slowest[(len(slowest)-1)/2]
	return median.name, median.minutes
}
