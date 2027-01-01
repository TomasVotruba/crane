package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDetectTools(t *testing.T) {
	for name, test := range map[string]struct {
		files map[string]string
		want  projectTools
	}{
		"nothing": {
			files: map[string]string{"composer.json": `{"require": {"php": ">=8.2"}}`},
		},
		"locked versions, only PHPStan in CI": {
			files: map[string]string{
				"composer.json":            `{"require-dev": {"rector/rector": "^2.0", "larastan/larastan": "^3.0"}}`,
				"composer.lock":            `{"packages-dev": [{"name": "rector/rector", "version": "2.9.4"}, {"name": "phpstan/phpstan", "version": "2.4.0"}]}`,
				".github/workflows/ci.yml": "jobs:\n  phpstan:\n    key: cache-rector\n    # run: vendor/bin/rector\n    run: vendor/bin/phpstan analyse\n",
			},
			want: projectTools{Rector: &usedTool{Version: "2.9.4"}, PHPStan: &usedTool{Version: "2.4.0", InCI: true, Extensions: []string{"larastan/larastan"}}},
		},
		"PHPStan extensions by type and by name": {
			files: map[string]string{
				"composer.json": `{"require": {"phpstan/phpdoc-parser": "^2.0"}, "require-dev": {"phpstan/phpstan": "^2.1", "phpstan/extension-installer": "^1.4",
					"phpstan/phpstan-strict-rules": "^2.0", "tomasvotruba/type-coverage": "^2.0", "shipmonk/phpstan-rules": "^4.0", "phpunit/phpunit": "^12.0"}}`,
				"composer.lock": `{"packages-dev": [{"name": "phpstan/phpstan", "version": "2.1.0"}, {"name": "tomasvotruba/type-coverage", "version": "2.0.0", "type": "phpstan-extension"},
					{"name": "phpstan/phpstan-strict-rules", "version": "2.0.0", "type": "phpstan-extension"}, {"name": "phpunit/phpunit", "version": "12.0.0", "type": "library"},
					{"name": "phpstan/phpstan-phpunit", "version": "2.0.0", "type": "phpstan-extension"}]}`,
			},
			// not the one locked only as a dependency of another package
			want: projectTools{PHPStan: &usedTool{Version: "2.1.0", Extensions: []string{"phpstan/phpstan-strict-rules", "shipmonk/phpstan-rules", "tomasvotruba/type-coverage"}}},
		},
		"PHPStan installed only by Rector": {
			files: map[string]string{
				"composer.json": `{"require-dev": {"rector/rector": "^2.0"}}`,
				"composer.lock": `{"packages-dev": [{"name": "rector/rector", "version": "2.9.4"}, {"name": "phpstan/phpstan", "version": "2.4.0"}]}`,
			},
			want: projectTools{Rector: &usedTool{Version: "2.9.4"}},
		},
		"nested composer scripts": {
			files: map[string]string{
				"composer.json": `{
					"require-dev": {"rector/rector": "2.6.3", "phpstan/phpstan": "^2.1"},
					"scripts": {"lint": ["@lint-rector", "@cs"], "lint-rector": "@php vendor/bin/rector --dry-run", "phpstan": "phpstan analyse"}
				}`,
				".github/workflows/ci.yaml": "run: composer run lint\n",
			},
			want: projectTools{Rector: &usedTool{Version: "2.6.3", InCI: true}, PHPStan: &usedTool{Version: "^2.1"}},
		},
		"package.json script that calls a composer one": {
			files: map[string]string{
				"composer.json":          `{"require-dev": {"phpstan/phpstan": "^2.1"}, "scripts": {"phpstan": "phpstan analyse -c src/tools/phpstan.neon"}}`,
				"package.json":           `{"scripts": {"phpstan": "composer run-script phpstan", "rector": "vendor/bin/rector"}}`,
				"src/tools/phpstan.neon": "parameters:\n    level: 7\n",
				".circleci/config.yml":   "run: docker exec app yarn phpstan\n",
			},
			want: projectTools{PHPStan: &usedTool{Version: "^2.1", InCI: true, Level: "7"}},
		},
		"Makefile with variables": {
			files: map[string]string{
				"composer.json":            `{"require-dev": {"rector/rector": "^2.2"}}`,
				"Makefile":                 "RECTOR=./vendor/bin/rector\n\n.PHONY: check\ncheck: ## Runs checks\ncheck: rector-check\n\nrector-check: vendor\n\t$(RECTOR) process --dry-run\n",
				".github/workflows/ci.yml": "run: make check --keep-going\n",
			},
			want: projectTools{Rector: &usedTool{Version: "^2.2", InCI: true}},
		},
		"phar and a version in script": {
			files: map[string]string{
				"composer.json":    `{"scripts": {"rector-setup": "composer require --dev rector/rector:\"~2.9.3\""}}`,
				".phive/phars.xml": `<phive><phar name="phpstan" version="^2.4" installed="2.4.0" location="./tools/phpstan"/></phive>`,
			},
			want: projectTools{Rector: &usedTool{Version: "~2.9.3"}, PHPStan: &usedTool{Version: "2.4.0"}},
		},
		"separate composer.json and a shared workflow": {
			files: map[string]string{
				"composer.json":                   `{}`,
				"vendor-bin/rector/composer.json": `{"require": {"rector/rector": "2.9.3"}}`,
				".github/workflows/ci.yml":        "uses: acme/.github/.github/workflows/ci.yml@v3\nwith:\n  jobs: '[\"ecs\", \"rector\"]'\n",
			},
			want: projectTools{Rector: &usedTool{Version: "2.9.3", InCI: true}},
		},
		"config only": {
			files: map[string]string{"rector.php": "<?php", "phpstan.neon.dist": ""},
			want:  projectTools{Rector: &usedTool{}, PHPStan: &usedTool{}},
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
			if got := detectTools(dir); !reflect.DeepEqual(got, test.want) {
				t.Errorf("got rector %+v, phpstan %+v, want rector %+v, phpstan %+v", got.Rector, got.PHPStan, test.want.Rector, test.want.PHPStan)
			}
		})
	}
}
