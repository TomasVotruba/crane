package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// projectDependencies tells how old direct dependencies are, and which can be bumped without raising PHP
type projectDependencies struct {
	PHP           string           `json:"php"` // lowest version the project supports
	Total         int              `json:"total"`
	MedianAgeDays int              `json:"median_age_days"`
	Bumps         []dependencyBump `json:"bumps"`
	// the same split to "require" and "require-dev", nil in exports made before the split
	Src *dependencyGroup `json:"src,omitempty"`
	Dev *dependencyGroup `json:"dev,omitempty"`
}

// dependencyGroup has a median age 0 when it is empty
type dependencyGroup struct {
	Total         int `json:"total"`
	MedianAgeDays int `json:"median_age_days"`
}

// dependencyBump leads to the newest stable version that still runs on the project's lowest PHP
type dependencyBump struct {
	Name  string `json:"name"`
	From  string `json:"from"`
	To    string `json:"to"`
	Major bool   `json:"major"`
	Dev   bool   `json:"dev"` // from "require-dev"
}

// shownPackage is a row of "composer show --latest --format=json"
type shownPackage struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	ReleaseDate string `json:"release-date"`
	Latest      string `json:"latest"`
}

var (
	phpBoundRegex      = regexp.MustCompile(`(<=?|!=)?\s*v?(\d+(?:\.\d+){0,2})`)
	stableVersionRegex = regexp.MustCompile(`^v?(\d+(?:\.\d+)*)$`)
)

// measureDependencies changes composer files in the directory, so it must run last; nil without composer.json or a known PHP version
func measureDependencies(ctx context.Context, dir string) (*projectDependencies, error) {
	dir = composerDirectory(dir)
	if dir == "" {
		return nil, nil
	}
	composerJSON := readText(filepath.Join(dir, "composer.json"))
	php := lowestPHP(composerJSON)
	if php == "" {
		return nil, nil
	}

	if _, err := runComposer(ctx, dir, "config", "platform.php", php); err != nil {
		return nil, err
	}
	// libraries do not commit the lock file, so resolve the newest versions they allow
	if _, err := os.Stat(filepath.Join(dir, "composer.lock")); err != nil {
		if _, err := runComposer(ctx, dir, "config", "lock", "true"); err != nil {
			return nil, err
		}
		if _, err := runComposer(ctx, dir, "update", "--no-install", "--no-audit", "--no-security-blocking", "--ignore-platform-req=ext-*", "--ignore-platform-req=lib-*"); err != nil {
			return nil, err
		}
	}
	if _, err := runComposer(ctx, dir, "config", "minimum-stability", "stable"); err != nil {
		return nil, err
	}
	output, err := runComposer(ctx, dir, "show", "--locked", "--direct", "--latest", "--format=json", "--ignore-platform-req=ext-*", "--ignore-platform-req=lib-*")
	if err != nil {
		return nil, err
	}
	var shown struct {
		Locked []shownPackage `json:"locked"`
	}
	if err := json.Unmarshal(output, &shown); err != nil {
		return nil, err
	}
	return summarizeDependencies(php, shown.Locked, devPackages(composerJSON), time.Now()), nil
}

// composerDirectory prefers the root, then the first directory with composer.json, e.g. "api"
func composerDirectory(dir string) string {
	for _, pattern := range []string{"composer.json", "*/composer.json"} {
		if paths, _ := filepath.Glob(filepath.Join(dir, pattern)); len(paths) > 0 {
			return filepath.Dir(paths[0])
		}
	}
	return ""
}

// runComposer never runs code of the project, as plugins and scripts are off
func runComposer(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "composer", append(args, "--no-plugins", "--no-scripts", "--no-interaction")...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("composer %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

// lowestPHP reads the "php" requirement, or the platform version without one
func lowestPHP(composerJSON string) string {
	var composer struct {
		Require json.RawMessage `json:"require"`
		Config  struct {
			Platform json.RawMessage `json:"platform"`
		} `json:"config"`
	}
	if json.Unmarshal([]byte(composerJSON), &composer) != nil {
		return ""
	}
	for _, section := range []json.RawMessage{composer.Require, composer.Config.Platform} {
		// an empty section can be a list, "[]"
		var packages map[string]any
		_ = json.Unmarshal(section, &packages)
		constraint, _ := packages["php"].(string)

		lowest := ""
		for _, bound := range phpBoundRegex.FindAllStringSubmatch(constraint, -1) {
			if bound[1] == "" && (lowest == "" || compareVersions(bound[2], lowest) < 0) {
				lowest = bound[2]
			}
		}
		if lowest != "" {
			for strings.Count(lowest, ".") < 2 {
				lowest += ".0"
			}
			return lowest
		}
	}
	return ""
}

// devPackages are lowercase names only in "require-dev"
func devPackages(composerJSON string) map[string]bool {
	var composer struct {
		Require    json.RawMessage `json:"require"`
		RequireDev json.RawMessage `json:"require-dev"`
	}
	_ = json.Unmarshal([]byte(composerJSON), &composer)
	// an empty section can be a list, "[]"
	var require, requireDev map[string]any
	_ = json.Unmarshal(composer.Require, &require)
	_ = json.Unmarshal(composer.RequireDev, &requireDev)

	dev := map[string]bool{}
	for name := range requireDev {
		dev[strings.ToLower(name)] = true
	}
	for name := range require {
		delete(dev, strings.ToLower(name))
	}
	return dev
}

// summarizeDependencies leaves out packages without a public release, e.g. local ones
func summarizeDependencies(php string, packages []shownPackage, dev map[string]bool, now time.Time) *projectDependencies {
	dependencies := &projectDependencies{PHP: php, Bumps: []dependencyBump{}}
	var srcAges, devAges []int
	for _, shown := range packages {
		released, err := time.Parse(time.RFC3339, shown.ReleaseDate)
		if err != nil || !strings.ContainsAny(shown.Latest, "0123456789") {
			continue
		}
		age := max(0, int(now.Sub(released).Hours()/24))
		isDev := dev[strings.ToLower(shown.Name)]
		if isDev {
			devAges = append(devAges, age)
		} else {
			srcAges = append(srcAges, age)
		}

		from := stableVersionRegex.FindStringSubmatch(shown.Version)
		to := stableVersionRegex.FindStringSubmatch(shown.Latest)
		// the locked version can be newer, when it already needs higher PHP
		if from == nil || to == nil || compareVersions(to[1], from[1]) <= 0 {
			continue
		}
		dependencies.Bumps = append(dependencies.Bumps, dependencyBump{Name: shown.Name, From: from[1], To: to[1], Major: isMajorBump(from[1], to[1]), Dev: isDev})
	}
	all := newDependencyGroup(slices.Concat(srcAges, devAges))
	if all.Total == 0 {
		return nil
	}
	dependencies.Total, dependencies.MedianAgeDays = all.Total, all.MedianAgeDays
	dependencies.Src, dependencies.Dev = newDependencyGroup(srcAges), newDependencyGroup(devAges)
	return dependencies
}

func newDependencyGroup(ages []int) *dependencyGroup {
	if len(ages) == 0 {
		return &dependencyGroup{}
	}
	slices.Sort(ages)
	return &dependencyGroup{Total: len(ages), MedianAgeDays: ages[len(ages)/2]}
}

// isMajorBump counts "0.2" to "0.3" as major too, same as the composer caret
func isMajorBump(from, to string) bool {
	fromParts, toParts := strings.Split(from, "."), strings.Split(to, ".")
	if fromParts[0] != toParts[0] {
		return true
	}
	return fromParts[0] == "0" && len(fromParts) > 1 && len(toParts) > 1 && fromParts[1] != toParts[1]
}

func compareVersions(first, second string) int {
	firstParts, secondParts := strings.Split(first, "."), strings.Split(second, ".")
	for i := range max(len(firstParts), len(secondParts)) {
		var a, b int
		if i < len(firstParts) {
			a, _ = strconv.Atoi(firstParts[i])
		}
		if i < len(secondParts) {
			b, _ = strconv.Atoi(secondParts[i])
		}
		if a != b {
			return a - b
		}
	}
	return 0
}
