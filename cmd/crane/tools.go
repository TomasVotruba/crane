package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// projectTools tells what a project runs on its code; nil for a tool it does not use
type projectTools struct {
	Rector  *usedTool `json:"rector"`
	PHPStan *usedTool `json:"phpstan"`
}

type usedTool struct {
	// installed version, or a composer constraint without a lock file; empty if unknown
	Version string `json:"version"`
	InCI    bool   `json:"in_ci"`
	// PHPStan only: level from the config or CI, empty if unknown; nil baseline without one
	Level    string           `json:"level,omitempty"`
	Baseline *phpstanBaseline `json:"baseline,omitempty"`
	// PHPStan only: direct dependencies that extend it, a-z
	Extensions []string `json:"extensions,omitempty"`
}

type toolRule struct {
	Name         string
	Package      string
	Dependency   *regexp.Regexp // composer packages that mean the tool is used
	Config       *regexp.Regexp
	VersionInUse *regexp.Regexp // version required right in a script
	InCI         *regexp.Regexp // call with a path, as a bare name is often a job or a cache key
	InScript     *regexp.Regexp // call in a composer script or Makefile
}

func newToolRule(name, packageName, dependency, config string) toolRule {
	return toolRule{
		Name:         name,
		Package:      packageName,
		Dependency:   regexp.MustCompile(dependency),
		Config:       regexp.MustCompile(config),
		VersionInUse: regexp.MustCompile(regexp.QuoteMeta(packageName) + `:[\\"']*([~^]?\d[\d.]*)`),
		// the quoted name is an input of a shared workflow, e.g. jobs: '["ecs", "rector"]'
		InCI:     regexp.MustCompile(`(?m)(bin|tools)/` + name + `(\.phar)?([\s"']|$)|^\s*jobs:.*"` + name + `"`),
		InScript: regexp.MustCompile(`(?m)(^|[\s/"'])` + name + `(\.phar)?([\s"']|$)`),
	}
}

var (
	rectorRule  = newToolRule("rector", "rector/rector", `^(rector/rector|driftingly/rector-laravel)$`, `^\.?rector(\.dist)?\.php$`)
	phpstanRule = newToolRule("phpstan", "phpstan/phpstan", `^(phpstan/phpstan|larastan/larastan|nunomaduro/larastan|mglaman/phpstan-drupal)$`, `^phpstan.*\.neon(\.dist)?$`)

	phpstanExtensionRegex = regexp.MustCompile(`phpstan|larastan`)
	// PHPStan itself and what only installs or feeds it
	phpstanOwnPackages = map[string]bool{"phpstan/phpstan": true, "phpstan/phpstan-src": true, "phpstan/extension-installer": true, "phpstan/phpdoc-parser": true}

	composerCallRegex = regexp.MustCompile(`\bcomposer((?:\s+(?:run-script|run|-\S+))*)\s+([\w:.-]+)`)
	scriptCallRegex   = regexp.MustCompile(`(?m)^@([\w:.-]+)`)
	nodeCallRegex     = regexp.MustCompile(`\b(?:yarn|npm|pnpm)((?:\s+(?:run-script|run|-\S+))*)\s+([\w:.-]+)`)
	makeCallRegex     = regexp.MustCompile(`\bmake((?:\s+-\S+)*)\s+([\w.-]+)`)
	makeTargetRegex   = regexp.MustCompile(`^([\w.-]+)\s*:([^=].*|)$`)
	makeVariableRegex = regexp.MustCompile(`^(\w+)\s*[:?]?=\s*(.*)$`)
	makeWordRegex     = regexp.MustCompile(`[\w.-]+`)
	pharRegex         = regexp.MustCompile(`<phar name="(?:[^"]*/)?(\w+)" version="([^"]*)"(?: installed="([^"]*)")?`)
)

// composerProject is a composer.json with its lock file, if committed
type composerProject struct {
	Require    map[string]string          `json:"require"`
	RequireDev map[string]string          `json:"require-dev"`
	Scripts    map[string]json.RawMessage `json:"scripts"`
	raw        string
	locked     map[string]string
	types      map[string]string // of locked packages, e.g. phpstan-extension
}

func detectTools(dir string) projectTools {
	projects := composerProjects(dir)
	ciCode := readCI(dir)
	var node struct {
		Scripts map[string]string `json:"scripts"`
	}
	_ = json.Unmarshal([]byte(readText(filepath.Join(dir, "package.json"))), &node)
	scripts := calledScripts(ciCode, projects, node.Scripts, parseMakefile(readText(filepath.Join(dir, "Makefile"))))

	detect := func(rule toolRule) *usedTool {
		version, used := toolVersion(dir, rule, projects)
		inCI := rule.InCI.MatchString(ciCode) || rule.InScript.MatchString(scripts)
		if !used && !inCI {
			return nil
		}
		return &usedTool{Version: version, InCI: inCI}
	}
	tools := projectTools{Rector: detect(rectorRule), PHPStan: detect(phpstanRule)}
	if tools.PHPStan != nil {
		tools.PHPStan.Level, tools.PHPStan.Baseline = detectPHPStanSetup(dir, ciCode+scripts)
		tools.PHPStan.Extensions = phpstanExtensions(projects)
	}
	return tools
}

// phpstanExtensions are direct dependencies of the type "phpstan-extension" in the lock file, or with phpstan in the
// name, as not every extension has the type and not every project commits the lock file
func phpstanExtensions(projects []composerProject) []string {
	var extensions []string
	for _, project := range projects {
		for _, required := range []map[string]string{project.Require, project.RequireDev} {
			for name := range required {
				byName := phpstanExtensionRegex.MatchString(name) && !phpstanOwnPackages[name]
				if (byName || project.types[name] == "phpstan-extension") && !slices.Contains(extensions, name) {
					extensions = append(extensions, name)
				}
			}
		}
	}
	slices.Sort(extensions)
	return extensions
}

// toolVersion skips tools that are only locked as a dependency of another tool, e.g. PHPStan by Rector
func toolVersion(dir string, rule toolRule, projects []composerProject) (version string, used bool) {
	for _, project := range projects {
		for _, required := range []map[string]string{project.Require, project.RequireDev} {
			for name := range required {
				used = used || rule.Dependency.MatchString(name)
			}
		}
		if !used {
			continue
		}
		for _, version := range []string{project.locked[rule.Package], project.RequireDev[rule.Package], project.Require[rule.Package]} {
			if version != "" {
				return strings.TrimPrefix(version, "v"), true
			}
		}
		return "", true
	}

	for _, phar := range pharRegex.FindAllStringSubmatch(readText(filepath.Join(dir, ".phive", "phars.xml")), -1) {
		if phar[1] == rule.Name {
			if phar[3] != "" {
				return phar[3], true
			}
			return phar[2], true
		}
	}
	for _, project := range projects {
		if match := rule.VersionInUse.FindStringSubmatch(project.raw); match != nil {
			return match[1], true
		}
	}
	entries, _ := os.ReadDir(dir)
	return "", slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return rule.Config.MatchString(entry.Name()) })
}

// composerProjects reads the root composer.json first, then those kept aside, e.g. in "api" or "vendor-bin/rector"
func composerProjects(dir string) []composerProject {
	var projects []composerProject
	for _, pattern := range []string{"composer.json", "*/composer.json", "vendor-bin/*/composer.json", "tools/*/composer.json"} {
		paths, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, path := range paths {
			project := composerProject{raw: readText(path), locked: map[string]string{}, types: map[string]string{}}
			if json.Unmarshal([]byte(project.raw), &project) != nil {
				continue
			}
			type lockedPackage struct{ Name, Version, Type string }
			var lock struct {
				Packages    []lockedPackage `json:"packages"`
				PackagesDev []lockedPackage `json:"packages-dev"`
			}
			if json.Unmarshal([]byte(readText(strings.TrimSuffix(path, ".json")+".lock")), &lock) == nil {
				for _, locked := range slices.Concat(lock.Packages, lock.PackagesDev) {
					project.locked[locked.Name] = locked.Version
					project.types[locked.Name] = locked.Type
				}
			}
			projects = append(projects, project)
		}
	}
	return projects
}

// readCI joins all CI files, without comments
func readCI(dir string) string {
	var code strings.Builder
	for _, path := range []string{".github/workflows", ".github/actions", ".circleci", ".gitlab", ".gitlab-ci.yml", ".travis.yml"} {
		_ = filepath.WalkDir(filepath.Join(dir, path), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() || !strings.HasSuffix(path, ".yml") && !strings.HasSuffix(path, ".yaml") {
				return nil
			}
			for line := range strings.Lines(readText(path)) {
				if !strings.HasPrefix(strings.TrimSpace(line), "#") {
					code.WriteString(line)
				}
			}
			code.WriteString("\n")
			return nil
		})
	}
	return code.String()
}

type makeTarget struct {
	needs  []string
	recipe string
}

func parseMakefile(code string) map[string]makeTarget {
	variables := map[string]string{}
	targets := map[string]makeTarget{}
	current := ""
	for line := range strings.Lines(code) {
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "\t") {
			target := targets[current]
			target.recipe += strings.TrimSpace(line) + "\n"
			targets[current] = target
		} else if match := makeVariableRegex.FindStringSubmatch(line); match != nil {
			variables[match[1]] = match[2]
		} else if match := makeTargetRegex.FindStringSubmatch(line); match != nil {
			current = match[1]
			target := targets[current]
			needs, _, _ := strings.Cut(match[2], "#")
			target.needs = append(target.needs, makeWordRegex.FindAllString(needs, -1)...)
			targets[current] = target
		}
	}
	for name, target := range targets {
		for variable, value := range variables {
			target.recipe = strings.ReplaceAll(target.recipe, "$("+variable+")", value)
		}
		targets[name] = target
	}
	return targets
}

// calledScripts joins composer scripts, package.json scripts and Makefile targets called from the code, and those they call
func calledScripts(code string, projects []composerProject, nodeScripts map[string]string, targets map[string]makeTarget) string {
	var called strings.Builder
	seen := map[string]bool{}

	var follow func(code string)
	followScript := func(name string) {
		if seen["composer "+name] {
			return
		}
		seen["composer "+name] = true
		for _, project := range projects {
			if script := scriptCode(project.Scripts[name]); script != "" {
				called.WriteString(script + "\n")
				follow(script)
			}
		}
	}
	followNodeScript := func(name string) {
		script := nodeScripts[name]
		if script == "" || seen["node "+name] {
			return
		}
		seen["node "+name] = true
		called.WriteString(script + "\n")
		follow(script)
	}
	var followTarget func(name string)
	followTarget = func(name string) {
		target, ok := targets[name]
		if !ok || seen["make "+name] {
			return
		}
		seen["make "+name] = true
		called.WriteString(target.recipe + "\n")
		follow(target.recipe)
		for _, need := range target.needs {
			followTarget(need)
		}
	}
	follow = func(code string) {
		for _, match := range composerCallRegex.FindAllStringSubmatch(code, -1) {
			followScript(match[2])
		}
		for _, match := range scriptCallRegex.FindAllStringSubmatch(code, -1) {
			followScript(match[1])
		}
		for _, match := range nodeCallRegex.FindAllStringSubmatch(code, -1) {
			followNodeScript(match[2])
		}
		for _, match := range makeCallRegex.FindAllStringSubmatch(code, -1) {
			followTarget(match[2])
		}
	}
	follow(code)
	return called.String()
}

// scriptCode joins commands of a composer script, one per line
func scriptCode(script json.RawMessage) string {
	var command string
	if json.Unmarshal(script, &command) == nil {
		return command
	}
	var commands []string
	_ = json.Unmarshal(script, &commands)
	return strings.Join(commands, "\n")
}

// readText returns an empty string for a missing file
func readText(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}
