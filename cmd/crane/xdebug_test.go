package main

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestIdleDriverJobs(t *testing.T) {
	workflow := `
jobs:
  tests:
    name: Tests
    steps:
      - uses: shivammathur/setup-php@v2
        with:
          php-version: '8.4'
      - run: composer test
  static:
    steps:
      - uses: shivammathur/setup-php@v2
        with:
          coverage: pcov
      - run: vendor/bin/phpstan
  disabled:
    steps:
      - uses: shivammathur/setup-php@v2
        with:
          coverage: none
      - run: vendor/bin/phpunit
  uploads:
    steps:
      - uses: shivammathur/setup-php@v2
      - run: vendor/bin/phpunit
      - uses: codecov/codecov-action@v5
  matrix:
    strategy:
      matrix:
        flags: ['--coverage-text']
    steps:
      - uses: shivammathur/setup-php@v2
      - run: vendor/bin/phpunit ${{ matrix.flags }}
  script:
    steps:
      - uses: shivammathur/setup-php@v2
      - run: composer ci
  templated:
    steps:
      - uses: shivammathur/setup-php@v2
        with:
          coverage: ${{ matrix.coverage }}
      - run: vendor/bin/phpunit
`
	projects := []composerProject{{Scripts: map[string]json.RawMessage{
		"test":  json.RawMessage(`"phpunit"`),
		"ci":    json.RawMessage(`["@lint", "@cover"]`),
		"lint":  json.RawMessage(`"phpcs"`),
		"cover": json.RawMessage(`"phpunit --coverage-clover clover.xml"`),
	}}}

	got := idleDriverJobs(workflow, projects, nil, false)

	want := []idleDriverJob{
		{Job: "Tests", Driver: "xdebug (default)", Tools: []string{"phpunit", "composer test"}},
		{Job: "static", Driver: "pcov", Tools: []string{"phpstan"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	if got := idleDriverJobs(workflow, projects, nil, true); len(got) != 1 || got[0].Job != "static" {
		t.Errorf("with a PHPUnit config that reports coverage, only the job without tests is idle, got %+v", got)
	}
}

func TestSlowestJob(t *testing.T) {
	start := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	job := func(name string, minutes int) workflowJob {
		end := start.Add(time.Duration(minutes) * time.Minute)
		return workflowJob{Name: name, StartedAt: &start, CompletedAt: &end}
	}
	runs := [][]workflowJob{
		{job("PHP 8.3 | MySQL", 90), job("PHP 8.4 | MySQL", 20), job("Lint", 200)},
		{job("PHP 8.3 | MySQL", 70)},
		{job("PHP 8.3 | MySQL", 80)},
	}

	tests := []struct {
		name    string
		job     string
		runs    [][]workflowJob
		slowest string
		minutes float64
	}{
		{"expression in the name, median of runs", "PHP ${{ matrix.php }} | ${{ matrix.db }}", runs, "PHP 8.3 | MySQL", 80},
		{"matrix values after the name", "tests", [][]workflowJob{{job("tests (8.3, sqlite)", 12)}}, "tests (8.3, sqlite)", 12},
		{"reusable workflow", "PHP Unit", [][]workflowJob{{job("PHP Unit / PHP Unit (8.3)", 15)}}, "PHP Unit / PHP Unit (8.3)", 15},
		{"long name cut by GitHub", "Acceptance tests", [][]workflowJob{{job("API / Acceptance tests (8.3, apiWebd...", 25)}}, "API / Acceptance tests (8.3, apiWebd...", 25},
		{"other job", "Pint", runs, "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			slowest, minutes := slowestJob(tt.job, tt.runs)
			if slowest != tt.slowest || minutes != tt.minutes {
				t.Errorf("got %q %v, want %q %v", slowest, minutes, tt.slowest, tt.minutes)
			}
		})
	}
}
