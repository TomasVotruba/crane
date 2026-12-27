package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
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
	"scrutinizer", "sonar", "qlty", "codeclimate", "code-climate",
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
	Job      string
	Driver   string
	Tools    []string
}

type idleDriverRepo struct {
	Repo  string
	Stars int
	Jobs  []idleDriverJob
}

func xdebugCommand() *cli.Command {
	return &cli.Command{
		Name:  "xdebug",
		Usage: "list PHP repositories whose CI keeps Xdebug or PCOV on in jobs that collect no coverage",
		Flags: []cli.Flag{
			&cli.IntFlag{Name: "stars", Value: 1000, Usage: "minimum stars"},
			&cli.IntFlag{Name: "limit", Value: 50, Usage: "repositories to list, most stars first"},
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
				fmt.Fprintf(os.Stderr, "reading CI of %d PHP repositories with %d+ stars, pushed since %s\n", len(found), cmd.Int("stars"), since)
			}

			repos, err := findIdleDrivers(ctx, token, found)
			if err != nil {
				return err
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
			data, messages, err := graphqlPartial(ctx, token, query.String(), nil)
			if err == nil && len(data) == 0 || string(data) == "null" {
				err = fmt.Errorf("github: %s", strings.Join(messages, "; "))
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
					if entry.Object == nil || !strings.HasSuffix(entry.Name, ".yml") && !strings.HasSuffix(entry.Name, ".yaml") {
						continue
					}
					for _, job := range idleDriverJobs(entry.Object.Text, projects, targets, phpunitReports) {
						job.Workflow = entry.Name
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
	if len(errs) > 0 {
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
		called := calledScripts(run.String(), projects, targets)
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
	fmt.Fprintln(w, "REPOSITORY\tSTARS\tJOBS\tWORKFLOWS\tRUNS")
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
		fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\n", r.Repo, r.Stars, len(r.Jobs), strings.Join(workflows, ", "), strings.Join(tools, ", "))
	}
	_ = w.Flush()
	fmt.Printf("\n%d repositories could set \"coverage: none\" in setup-php, %d listed\n", len(repos), min(limit, len(repos)))
}
