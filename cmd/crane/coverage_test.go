package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCountTypePositions(t *testing.T) {
	code := `class Foo {
    private $a;
    private int $b;
    public function __construct(private Foo $c, $d) {}
    public function run(int $e, $f = [1, 2],): void {
        static $cache = [];
        $this->run($e);
        return fn ($g): int => $g;
    }
    public function untyped() {}
}`
	types, possible := countTypePositions(code)
	if want := (addedTypes{Property: 2, Return: 1, Param: 1, Closure: 1}); types != want {
		t.Errorf("types: got %+v, want %+v", types, want)
	}
	if want := (addedTypes{Property: 3, Return: 2, Param: 3, Closure: 2}); possible != want {
		t.Errorf("possible: got %+v, want %+v", possible, want)
	}
}

func TestCountTypePositionsBetweenDocblocks(t *testing.T) {
	code := `/**
 * Foo
 */
class Foo {
    private int $a;
    /** @var int */
    private $b;
}`
	types, possible := countTypePositions(code)
	if types.Property != 1 || possible.Property != 2 {
		t.Errorf("got %d/%d, want 1/2", types.Property, possible.Property)
	}
}

func TestMeasureDirectory(t *testing.T) {
	dir := t.TempDir()
	for name, code := range map[string]string{
		"src/a.php":        "function a(int $b) {}",
		"tests/b.php":      "function b($c) {}",
		"vendor/a/c.php":   "function c(int $d): int {}",
		"docs/example.txt": "function d(int $e): int {}",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	typed, total, err := measureDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if typed != 1 || total != 4 {
		t.Errorf("got %d/%d, want 1/4", typed, total)
	}
}

func TestLiftedBranches(t *testing.T) {
	node := func(branch, commit, mergedAt string) pullRequestNode {
		node := pullRequestNode{BaseRefName: branch, BaseRefOid: commit}
		node.Repository.NameWithOwner = "a/a"
		if mergedAt != "" {
			node.MergedAt = &mergedAt
		}
		return node
	}
	got := liftedBranches([]pullRequestNode{
		node("5.x", "later", "2026-12-08T10:00:00Z"),
		node("5.x", "first", "2026-12-06T10:00:00Z"),
		node("6.x", "other-branch", "2026-12-05T10:00:00Z"),
		node("5.x", "open", ""),
	})
	if want := (liftedBranch{Name: "5.x", StartCommit: "first"}); got["a/a"] != want {
		t.Errorf("got %+v, want %+v", got["a/a"], want)
	}
}
