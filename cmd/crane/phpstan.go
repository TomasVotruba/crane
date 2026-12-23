package main

import (
	"cmp"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// phpstanBaseline counts errors ignored in baseline files, and those a Rector rule can fix
type phpstanBaseline struct {
	Errors     int           `json:"errors"`
	Fixable    int           `json:"fixable"`
	Fixability int           `json:"fixability"` // fixable out of errors, 0-100 %
	Fixes      []baselineFix `json:"fixes"`      // most errors first
}

type baselineFix struct {
	Identifier string   `json:"identifier"`
	Errors     int      `json:"errors"`
	Rules      []string `json:"rules"`
}

// rectorFix ties a PHPStan identifier to Rector rules that fix it; message is for baselines without identifiers, before PHPStan 1.11
type rectorFix struct {
	identifier string
	message    *regexp.Regexp
	rules      []string
}

var rectorFixes = []rectorFix{
	{"missingType.return", regexp.MustCompile(`has no return type specified`), []string{"AddVoidReturnTypeWhereNoReturnRector", "ReturnTypeFromStrictNativeCallRector", "ReturnTypeFromReturnNewRector", "ReturnTypeFromStrictTypedPropertyRector", "ReturnNeverTypeRector"}},
	{"missingType.property", regexp.MustCompile(`^Property .* has no type specified`), []string{"TypedPropertyFromAssignsRector", "TypedPropertyFromStrictConstructorRector"}},
	{"missingType.parameter", regexp.MustCompile(`has parameter \$\w+ with no type specified`), []string{"AddMethodCallBasedStrictParamTypeRector", "AddParamTypeFromPropertyTypeRector"}},
	{"missingType.iterableValue", regexp.MustCompile(`no value type specified in iterable type`), []string{"DocblockReturnArrayFromDirectArrayInstanceRector", "AddParamArrayDocblockBasedOnCallableNativeFuncCallRector", "AddReturnDocblockForScalarArrayFromAssignsRector"}},
	{"deadCode.unreachable", regexp.MustCompile(`^Unreachable statement`), []string{"RemoveUnreachableStatementRector"}},
	{"instanceof.alwaysTrue", regexp.MustCompile(`^Instanceof between .* will always evaluate to true`), []string{"RemoveDeadInstanceOfRector"}},
	{"if.alwaysTrue", regexp.MustCompile(`^If condition is always true`), []string{"RemoveAlwaysTrueIfConditionRector"}},
	{"method.unused", regexp.MustCompile(`^Method .* is unused`), []string{"RemoveUnusedPrivateMethodRector"}},
	{"property.unused", regexp.MustCompile(`^Property .* is unused`), []string{"RemoveUnusedPrivatePropertyRector"}},
	{"property.onlyWritten", regexp.MustCompile(`^Property .* is never read, only written`), []string{"RemoveUnusedPrivatePropertyRector"}},
	{"classConstant.unused", regexp.MustCompile(`^Constant .* is unused`), []string{"RemoveUnusedPrivateClassConstantRector"}},
	{"closure.unusedUse", regexp.MustCompile(`^Anonymous function has an unused use`), []string{"RemoveUnusedClosureVariableUseRector"}},
	{"equal.notAllowed", regexp.MustCompile(`^Loose comparison via "==" is not allowed`), []string{"UseIdenticalOverEqualWithSameTypeRector"}},
	{"notEqual.notAllowed", regexp.MustCompile(`^Loose comparison via "!=" is not allowed`), []string{"UseIdenticalOverEqualWithSameTypeRector"}},
	{"function.strict", regexp.MustCompile(`^Call to function (in_array|array_search)\(\) requires parameter #3 to be set`), []string{"StrictArraySearchRector"}},
	{"new.static", regexp.MustCompile(`^Unsafe usage of new static\(\)`), []string{"NewStaticToNewSelfRector"}},
}

var (
	phpstanConfigs      = []string{"phpstan.neon", "phpstan.neon.dist", "phpstan.dist.neon"}
	neonLevelRegex      = regexp.MustCompile(`(?m)^[ \t]+level:[ \t]*['"]?(\d+|max)\b`)
	cliLevelRegex       = regexp.MustCompile(`(?:--level[= ]\s*|\s-l\s*)['"]?(\d+|max)\b`)
	cliConfigRegex      = regexp.MustCompile(`(?:\s-c\s*|--configuration[= ]\s*)['"]?([\w./-]+\.neon(?:\.dist)?)`)
	neonEntryRegex      = regexp.MustCompile(`^\s*-\s*((message|rawMessage|identifier|count|path)\s*:.*|#.*)?$`)
	neonIdentifierRegex = regexp.MustCompile(`^\s*-?\s*identifier\s*:\s*['"]?([\w.]+)`)
	neonCountRegex      = regexp.MustCompile(`^\s*-?\s*count\s*:\s*(\d+)`)
	neonMessageRegex    = regexp.MustCompile(`^\s*-?\s*(?:raw)?[mM]essage\s*:\s*(.*)$`)
	phpIdentifierRegex  = regexp.MustCompile(`'identifier'\s*=>\s*'([\w.]+)'`)
	phpCountRegex       = regexp.MustCompile(`'count'\s*=>\s*(\d+)`)
	phpMessageRegex     = regexp.MustCompile(`'(?:raw)?[mM]essage'\s*=>\s*'((?:[^'\\]|\\.)*)'`)
)

// detectPHPStanSetup reads the level and the baseline from the config, the root one or the one CI passes with -c, and its local includes
func detectPHPStanSetup(dir, ciCode string) (level string, baseline *phpstanBaseline) {
	var phpstanLines []string
	for line := range strings.Lines(ciCode) {
		if strings.Contains(line, "phpstan") {
			phpstanLines = append(phpstanLines, line)
		}
	}
	calls := strings.Join(phpstanLines, "")
	if match := cliLevelRegex.FindStringSubmatch(calls); match != nil {
		level = match[1]
	}

	config := ""
	for _, name := range phpstanConfigs {
		if readText(filepath.Join(dir, name)) != "" {
			config = filepath.Join(dir, name)
			break
		}
	}
	if match := cliConfigRegex.FindStringSubmatch(calls); config == "" && match != nil {
		config = filepath.Join(dir, match[1])
	}
	// e.g. "phpstan.src.neon.dist", one per directory
	if config == "" {
		paths, _ := filepath.Glob(filepath.Join(dir, "phpstan*.neon*"))
		for _, path := range paths {
			if phpstanRule.Config.MatchString(filepath.Base(path)) && !strings.Contains(path, "baseline") {
				config = path
				break
			}
		}
	}
	if config == "" {
		return level, nil
	}

	var entries []baselineEntry
	hasBaseline := false
	seen := map[string]bool{}
	queue := []string{config}
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if seen[path] {
			continue
		}
		seen[path] = true
		code := readText(path)
		if strings.Contains(strings.ToLower(filepath.Base(path)), "baseline") && code != "" {
			hasBaseline = true
			entries = append(entries, parseBaseline(code, strings.HasSuffix(path, ".php"))...)
		}
		if match := neonLevelRegex.FindStringSubmatch(code); level == "" && match != nil {
			level = match[1]
		}
		for _, include := range neonIncludes(code) {
			queue = append(queue, filepath.Join(filepath.Dir(path), include))
		}
	}
	if !hasBaseline {
		return level, nil
	}
	return level, scoreBaseline(entries)
}

// neonIncludes lists local included files, without those in vendor or with a parameter like %rootDir%
func neonIncludes(code string) []string {
	var includes []string
	inside := false
	for line := range strings.Lines(code) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			inside = trimmed == "includes:"
			continue
		}
		if !inside || !strings.HasPrefix(trimmed, "-") {
			continue
		}
		include := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "-")), `'"`)
		if include != "" && !strings.Contains(include, "%") && !strings.Contains(include, "vendor/") {
			includes = append(includes, include)
		}
	}
	return includes
}

type baselineEntry struct {
	identifier string
	message    string
	count      int
}

// parseBaseline reads ignored errors from a generated baseline, neon or php
func parseBaseline(code string, isPHP bool) []baselineEntry {
	var entries []baselineEntry
	if isPHP {
		for _, chunk := range strings.Split(code, "$ignoreErrors[]")[1:] {
			entry := baselineEntry{count: 1}
			if match := phpIdentifierRegex.FindStringSubmatch(chunk); match != nil {
				entry.identifier = match[1]
			}
			if match := phpCountRegex.FindStringSubmatch(chunk); match != nil {
				entry.count, _ = strconv.Atoi(match[1])
			}
			if match := phpMessageRegex.FindStringSubmatch(chunk); match != nil {
				entry.message = match[1]
			}
			entries = append(entries, entry)
		}
		return entries
	}

	inside := false
	for line := range strings.Lines(code) {
		line = strings.TrimRight(line, "\r\n")
		trimmed := strings.TrimSpace(line)
		if trimmed == "ignoreErrors:" {
			inside = true
			continue
		}
		if !inside || trimmed == "" {
			continue
		}
		if neonEntryRegex.MatchString(line) {
			entries = append(entries, baselineEntry{count: 1})
		}
		if len(entries) == 0 {
			continue
		}
		entry := &entries[len(entries)-1]
		if match := neonIdentifierRegex.FindStringSubmatch(line); match != nil {
			entry.identifier = match[1]
		}
		if match := neonCountRegex.FindStringSubmatch(line); match != nil {
			entry.count, _ = strconv.Atoi(match[1])
		}
		if match := neonMessageRegex.FindStringSubmatch(line); match != nil {
			entry.message = match[1]
		}
	}
	return entries
}

// scoreBaseline sums ignored errors by the identifier their Rector rules fix
func scoreBaseline(entries []baselineEntry) *phpstanBaseline {
	baseline := &phpstanBaseline{Fixes: []baselineFix{}}
	byIdentifier := map[string]int{}
	for _, entry := range entries {
		baseline.Errors += entry.count
		if fix := findRectorFix(entry); fix != nil {
			baseline.Fixable += entry.count
			byIdentifier[fix.identifier] += entry.count
		}
	}
	for _, fix := range rectorFixes {
		if errors := byIdentifier[fix.identifier]; errors > 0 {
			baseline.Fixes = append(baseline.Fixes, baselineFix{Identifier: fix.identifier, Errors: errors, Rules: fix.rules})
		}
	}
	slices.SortStableFunc(baseline.Fixes, func(a, b baselineFix) int { return cmp.Compare(b.Errors, a.Errors) })
	if baseline.Errors > 0 {
		baseline.Fixability = baseline.Fixable * 100 / baseline.Errors
	}
	return baseline
}

func findRectorFix(entry baselineEntry) *rectorFix {
	// regex escapes and delimiters of the message, e.g. '#^Method Foo\:\:bar\(\) has no return type specified\.$#'
	message := strings.Trim(strings.TrimSpace(entry.message), `'"`)
	message = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(message, "#"), "^"), "#")
	message = strings.ReplaceAll(strings.TrimSuffix(message, "$"), `\`, "")
	for i, fix := range rectorFixes {
		if entry.identifier != "" && entry.identifier == fix.identifier || entry.identifier == "" && fix.message.MatchString(message) {
			return &rectorFixes[i]
		}
	}
	return nil
}
