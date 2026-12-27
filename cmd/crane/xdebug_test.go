package main

import (
	"encoding/json"
	"reflect"
	"testing"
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
