package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestOldConfigSyntax(t *testing.T) {
	closure := func(name string) string {
		return "<?php\n\nreturn static function (" + name + " $config): void {\n};\n"
	}
	fluent := "<?php\n\nreturn RectorConfig::configure()\n    ->withPaths([__DIR__ . '/src']);\n"
	for _, test := range []struct{ path, code, tool, syntax string }{
		{"rector.php", closure("RectorConfig"), "Rector", "RectorConfig"},
		{"rector.php", closure(`\Rector\Config\RectorConfig`), "Rector", "RectorConfig"},
		{"rector.php", "<?php\nreturn function (\n    RectorConfig $config\n) {};", "Rector", "RectorConfig"},
		{"rector.php", "<?php\nreturn static fn (RectorConfig $config) => $config->paths([]);", "Rector", "RectorConfig"},
		{"rector-tests.php", closure("RectorConfig"), "Rector", "RectorConfig"},
		{".ci-tools/ecs.php", closure("ECSConfig"), "ECS", "ECSConfig"},
		{"ecs.php.dist", closure("ContainerConfigurator"), "ECS", "ContainerConfigurator"},
		{"easy-coding-standard.yml", "services:\n  PhpCsFixer\\Fixer\\Operator\\ConcatSpaceFixer: ~\n", "ECS", "YAML"},
		{"rector.php", fluent, "", ""},
		// leftovers under or above the fluent config
		{"rector.php", fluent + closure("RectorConfig"), "", ""},
		{"rector.php", fluent + "//return static function (RectorConfig $config): void {\n", "", ""},
		{"deploy/ecs.yml", "service: api\ncluster: production\n", "", ""},
		{"src/EcsClient.php", closure("ECSConfig"), "", ""},
		{"config/config.php", closure("RectorConfig"), "", ""},
	} {
		if tool, syntax := oldConfigSyntax(test.path, test.code); tool != test.tool || syntax != test.syntax {
			t.Errorf("%s: got %q %q, want %q %q in\n%s", test.path, tool, syntax, test.tool, test.syntax, test.code)
		}
	}
}

func TestAddOldConfigs(t *testing.T) {
	clones := t.TempDir()
	clone := filepath.Join(clones, "a/old")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", clone, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	old := "<?php\n\nreturn static function (ECSConfig $config): void {};\n"
	for path, code := range map[string]string{
		"ecs.php":            old,
		"vendor/a/b/ecs.php": old,
		"rector.php":         "<?php\n\nreturn RectorConfig::configure();\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(clone, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(clone, path), []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet")
	git("add", ".")
	git("commit", "--quiet", "-m", "first")
	git("update-ref", scanRef, "HEAD")

	s := &suggester{clonesDir: clones}
	projects := []dashboardProject{{listedProject: listedProject{Repo: "a/old"}}, {listedProject: listedProject{Repo: "b/no-clone"}}}
	s.addOldConfigs(projects)
	want := []oldConfig{{Tool: "ECS", Path: "ecs.php", Syntax: "ECSConfig", URL: "https://github.com/a/old/blob/" + git("rev-parse", "HEAD") + "/ecs.php"}}
	if !reflect.DeepEqual(projects[0].OldConfigs, want) {
		t.Errorf("got %+v, want %+v", projects[0].OldConfigs, want)
	}
	if projects[1].OldConfigs != nil {
		t.Errorf("a project without a clone is not read, got %+v", projects[1].OldConfigs)
	}
}
