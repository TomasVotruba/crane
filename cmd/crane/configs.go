package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// oldConfigsTTL is how long the configs read from the clones are kept in memory, the base branches are fetched once a day
const oldConfigsTTL = time.Hour

// oldConfig is a Rector or ECS config that does not use the fluent RectorConfig::configure() or ECSConfig::configure()
type oldConfig struct {
	Tool   string `json:"tool"` // Rector or ECS
	Path   string `json:"path"`
	Syntax string `json:"syntax"` // type of the closure parameter, e.g. ECSConfig, or YAML
	URL    string `json:"url"`
}

var (
	// case-sensitive, so classes like EcsClient.php are left out
	phpConfigRegex  = regexp.MustCompile(`(?:^|/)\.?(rector|ecs)(?:[.-][\w.-]+)?\.php(?:\.dist)?$`)
	yamlConfigRegex = regexp.MustCompile(`(?:^|/)(rector|ecs|easy-coding-standard)\.ya?ml(?:\.dist)?$`)
	// vendor is committed in some projects, CI files are named after the tool too
	notConfigRegex = regexp.MustCompile(`(?:^|/)(?:vendor|node_modules|\.github|\.gitlab|\.circleci)/`)

	fluentConfigRegex  = regexp.MustCompile(`(?m)^return\s+[\w\\]*(?:RectorConfig|ECSConfig)::configure\(`)
	closureConfigRegex = regexp.MustCompile(`(?m)^return\s+(?:static\s+)?(?:function|fn)\s*\(\s*[\w\\]*?(RectorConfig|ECSConfig|ContainerConfigurator)\s+\$`)
	// ecs.yml can be a deployment to AWS ECS
	yamlCheckerRegex = regexp.MustCompile(`(?i)easy-coding-standard|\w(?:Fixer|Sniff|Rector)\b`)
)

// oldConfigSyntax tells the tool and the old syntax of a config, empty for other files and fluent configs
func oldConfigSyntax(path, code string) (tool, syntax string) {
	if match := phpConfigRegex.FindStringSubmatch(path); match != nil {
		if closure := closureConfigRegex.FindStringSubmatch(code); closure != nil && !fluentConfigRegex.MatchString(code) {
			syntax = closure[1]
		}
		tool = match[1]
	} else if match := yamlConfigRegex.FindStringSubmatch(path); match != nil {
		if yamlCheckerRegex.MatchString(code) {
			syntax = "YAML"
		}
		tool = match[1]
	}
	if syntax == "" {
		return "", ""
	}
	if tool == "rector" {
		return "Rector", syntax
	}
	return "ECS", syntax
}

// readOldConfigs reads the base branch the suggestions scan fetched to the clone, without the network; nil when there is none
func readOldConfigs(ctx context.Context, dir, repo string) []oldConfig {
	git := func(args ...string) (string, error) {
		output, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
		return string(output), err
	}
	commit, err := git("rev-parse", "--verify", "--quiet", scanRef)
	if err != nil {
		return nil
	}
	commit = strings.TrimSpace(commit)
	paths, err := git("ls-tree", "-r", "-z", "--name-only", commit)
	if err != nil {
		return nil
	}
	configs := []oldConfig{}
	for path := range strings.SplitSeq(paths, "\x00") {
		if notConfigRegex.MatchString(path) || !phpConfigRegex.MatchString(path) && !yamlConfigRegex.MatchString(path) {
			continue
		}
		code, err := git("show", commit+":"+path)
		if err != nil {
			return nil
		}
		if tool, syntax := oldConfigSyntax(path, code); tool != "" {
			configs = append(configs, oldConfig{Tool: tool, Path: path, Syntax: syntax, URL: "https://github.com/" + repo + "/blob/" + commit + "/" + path})
		}
	}
	return configs
}

// addOldConfigs fills OldConfigs of the projects, read from all clones at once and kept for oldConfigsTTL
func (s *suggester) addOldConfigs(projects []dashboardProject) {
	s.configsMu.Lock()
	defer s.configsMu.Unlock()
	if s.configs == nil || time.Since(s.configsReadAt) > oldConfigsTTL {
		results := make([][]oldConfig, len(projects))
		limit := make(chan struct{}, runtime.NumCPU())
		var wg sync.WaitGroup
		for i, project := range projects {
			wg.Go(func() {
				limit <- struct{}{}
				defer func() { <-limit }()
				// not the context of the request, a closed page would leave the kept configs half read
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				results[i] = readOldConfigs(ctx, filepath.Join(s.clonesDir, project.Repo), project.Repo)
			})
		}
		wg.Wait()
		s.configs, s.configsReadAt = map[string][]oldConfig{}, time.Now()
		for i, project := range projects {
			s.configs[project.Repo] = results[i]
		}
	}
	for i := range projects {
		projects[i].OldConfigs = s.configs[projects[i].Repo]
	}
}
