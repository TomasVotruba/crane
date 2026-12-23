package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDetectPHPStanSetup(t *testing.T) {
	for name, test := range map[string]struct {
		files        map[string]string
		ciCode       string
		wantLevel    string
		wantBaseline *phpstanBaseline
	}{
		"no config": {},
		"level without baseline": {
			files:     map[string]string{"phpstan.neon.dist": "includes:\n    - vendor/larastan/larastan/extension.neon\n\nparameters:\n    level: 6\n    paths:\n        - src\n"},
			wantLevel: "6",
		},
		"neon baseline with identifiers": {
			files: map[string]string{
				"phpstan.neon": "includes:\n\t- phpstan-baseline.neon\n\t- '%rootDir%/conf/bleedingEdge.neon'\nparameters:\n\tlevel: max\n",
				"phpstan-baseline.neon": "parameters:\n\tignoreErrors:\n" +
					"\t\t-\n\t\t\tmessage: '#^Method A\\:\\:run\\(\\) has no return type specified\\.$#'\n\t\t\tidentifier: missingType.return\n\t\t\tcount: 3\n\t\t\tpath: src/A.php\n" +
					"\t\t-\n\t\t\tmessage: '#^Parameter \\#1 \\$x of function foo expects int, string given\\.$#'\n\t\t\tidentifier: argument.type\n\t\t\tcount: 1\n\t\t\tpath: src/A.php\n",
			},
			wantLevel: "max",
			wantBaseline: &phpstanBaseline{Errors: 4, Fixable: 3, Fixability: 75, Fixes: []baselineFix{
				{Identifier: "missingType.return", Errors: 3, Rules: rectorFixes[0].rules},
			}},
		},
		"php baseline without identifiers, config and level from CI": {
			files: map[string]string{
				"build/phpstan.neon": "includes:\n    - phpstan-baseline.php\n",
				"build/phpstan-baseline.php": "<?php\n$ignoreErrors = [];\n" +
					"$ignoreErrors[] = [\n\t'message' => '#^Unreachable statement \\\\- code above always terminates\\\\.$#',\n\t'count' => 2,\n\t'path' => __DIR__ . '/src/A.php',\n];\n" +
					"$ignoreErrors[] = [\n\t'message' => '#^Variable \\\\$x might not be defined\\\\.$#',\n\t'count' => 2,\n\t'path' => __DIR__ . '/src/A.php',\n];\n" +
					"return ['parameters' => ['ignoreErrors' => $ignoreErrors]];\n",
			},
			ciCode:    "run: vendor/bin/phpstan analyse -c build/phpstan.neon --level=5 --memory-limit=1G\n",
			wantLevel: "5",
			wantBaseline: &phpstanBaseline{Errors: 4, Fixable: 2, Fixability: 50, Fixes: []baselineFix{
				{Identifier: "deadCode.unreachable", Errors: 2, Rules: []string{"RemoveUnreachableStatementRector"}},
			}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, content := range test.files {
				path := filepath.Join(dir, file)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			level, baseline := detectPHPStanSetup(dir, test.ciCode)
			if level != test.wantLevel || !reflect.DeepEqual(baseline, test.wantBaseline) {
				t.Errorf("got level %q, baseline %+v, want level %q, baseline %+v", level, baseline, test.wantLevel, test.wantBaseline)
			}
		})
	}
}
