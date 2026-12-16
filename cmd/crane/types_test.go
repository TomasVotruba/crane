package main

import "testing"

func TestCountTypes(t *testing.T) {
	tests := map[string]struct {
		code string
		want addedTypes
	}{
		"untyped": {
			"private $a;\nprivate static $b;\npublic function run($a, &$b, ...$c) {}\n$x = fn($a) => $a;",
			addedTypes{},
		},
		"properties": {
			"private ?Foo $a = null;\nprotected static int|string $b;\npublic readonly \\A\\B $c;",
			addedTypes{Property: 3},
		},
		"method": {
			"public function run(array $a, ?Foo $b = null, $c = [1, 2], int ...$d): ?static\n{",
			addedTypes{Return: 1, Param: 3},
		},
		"multi-line signature": {
			"function run(\n    string $a,\n    $b,\n): void {",
			addedTypes{Return: 1, Param: 1},
		},
		"promoted properties": {
			"public function __construct(private Foo $a, private $b, #[Bar('x')] protected readonly int $c, int $d) {}",
			addedTypes{Property: 2, Param: 1},
		},
		"closures": {
			"$a = function (int $x) use ($y): int {};\n$b = static fn (Foo $x): bool => true;",
			addedTypes{Closure: 4},
		},
		"calls, comments and strings": {
			"$fn($a);\n$this->fn($b);\n * @param Foo $x\n// function a(int $b): int\n'function a(int $b): int';\nuse function strlen;",
			addedTypes{},
		},
	}
	for name, test := range tests {
		if got := countTypes(test.code); got != test.want {
			t.Errorf("%s: got %+v, want %+v", name, got, test.want)
		}
	}
}

func TestCountPatchTypes(t *testing.T) {
	patch := `@@ -1,4 +1,4 @@
 class Foo {
-    private $a;
+    private int $a;
     private string $kept;
@@ -10,3 +10,3 @@
-    public function run(int $a)
+    public function run(int $a): void
@@ -20,2 +20,2 @@
-    public function old(int $a): int
+    public function old($a): int
\ No newline at end of file`
	want := addedTypes{Property: 1, Return: 1, Param: -1}
	if got := countPatchTypes(patch); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}
