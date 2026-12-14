package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	base := []string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}
	out, err := exec.CommandContext(t.Context(), "git", append(base, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo commits a small module and returns its directory and base commit.
// b imports a; c's tests read ../fixtures; d is a leaf.
func newRepo(t *testing.T) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module m\n\ngo 1.22\n")
	writeFile(t, dir, "a/a.go", "package a\n")
	writeFile(t, dir, "b/b.go", "package b\n\nimport _ \"m/a\"\n")
	writeFile(t, dir, "c/c_test.go", "package c\n\nimport \"path/filepath\"\n\nvar fixtures = filepath.Join(\"..\", \"fixtures\")\n")
	writeFile(t, dir, "fixtures/x.json", "{}\n")
	writeFile(t, dir, "d/d.go", "package d\n")
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	return dir, gitIn(t, dir, "rev-parse", "HEAD")
}

func runIn(t *testing.T, dir string, args ...string) (string, string, error) {
	t.Helper()
	t.Chdir(dir)
	var stdout, stderr bytes.Buffer
	err := run(args, &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

func commitAll(t *testing.T, dir, msg string) {
	t.Helper()
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", msg)
}

func TestRunSelectsAffected(t *testing.T) {
	dir, base := newRepo(t)
	writeFile(t, dir, "a/a.go", "package a\n\nconst X = 1\n")
	writeFile(t, dir, "fixtures/x.json", "{\"changed\": true}\n")
	commitAll(t, dir, "change")

	got, logs, err := runIn(t, dir, "-base", base)
	if err != nil {
		t.Fatal(err)
	}
	if want := "m/a\nm/b\nm/c\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if want := "3 packages affected by 2 changed files"; !strings.Contains(logs, want) {
		t.Fatalf("stderr %q lacks %q", logs, want)
	}
}

func TestRunConstrainedFile(t *testing.T) {
	dir, base := newRepo(t)
	writeFile(t, dir, "d/d_linux.go", "//go:build linux\n\npackage d\n")
	commitAll(t, dir, "add tagged file")

	got, logs, err := runIn(t, dir, "-base", base)
	if err != nil {
		t.Fatal(err)
	}
	if got != "all\n" {
		t.Fatalf("got %q, want all", got)
	}
	if want := "testing all packages: d/d_linux.go has build constraints"; !strings.Contains(logs, want) {
		t.Fatalf("stderr %q lacks %q", logs, want)
	}
}

func TestRunDeletedFile(t *testing.T) {
	dir, _ := newRepo(t)
	writeFile(t, dir, "a/extra.go", "//go:build linux\n\npackage a\n")
	commitAll(t, dir, "add tagged file")
	base := gitIn(t, dir, "rev-parse", "HEAD")
	gitIn(t, dir, "rm", "-q", "a/extra.go")
	commitAll(t, dir, "remove it")

	// Removing a file changes its package, which is tested with its importers.
	got, _, err := runIn(t, dir, "-base", base)
	if err != nil {
		t.Fatal(err)
	}
	if want := "m/a\nm/b\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRunDeletedAsset(t *testing.T) {
	dir, _ := newRepo(t)
	writeFile(t, dir, "a/embed.go", "package a\n\nimport \"embed\"\n\n//go:embed *.js\nvar tracers embed.FS\n")
	writeFile(t, dir, "a/keep.js", "{}\n")
	writeFile(t, dir, "a/tracer.js", "{}\n")
	commitAll(t, dir, "add assets")
	base := gitIn(t, dir, "rev-parse", "HEAD")
	gitIn(t, dir, "rm", "-q", "a/tracer.js")
	commitAll(t, dir, "remove one")

	// HEAD no longer says whether the asset was embedded, so importers count.
	got, _, err := runIn(t, dir, "-base", base)
	if err != nil {
		t.Fatal(err)
	}
	if want := "m/a\nm/b\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestScanRelRefs(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "x/x_test.go", `package x

import (
	"m/z"
)

var (
	parent  = filepath.Join("..")
	shared  = "../shared/f.json"
	cases   = filepath.Glob("sub/*")
	notDir  = "testdata/missing/case.json"
	imports = "github.com/foo/bar"
	source  = "m/x/sub/y"
	self    = "m/x"
	globbed = filepath.Glob("../fixtures/*.json")
	joined  = filepath.Join("..", "golden", "case_*.json")
	format  = fmt.Sprintf("../cases/case_%d.json", i)
	partial = filepath.Glob("sub/y/case-*")
)
`)
	x := &Package{ImportPath: "m/x", Dir: "x", TestGoFiles: []string{"x_test.go"}}
	pkgs := []*Package{
		x,
		{ImportPath: "m/x/sub/y", Dir: "x/sub/y"},
		{ImportPath: "m/z", Dir: "z"},
		{ImportPath: "ext/z", Dir: "../ext/z", DepOnly: true, GoFiles: []string{"z.go"}},
	}
	want := []relRef{
		{prefix: "shared/f.json", pkg: x},
		{prefix: "fixtures", pkg: x},
		{prefix: "cases", pkg: x},
		{prefix: "", pkg: x, broad: true},
		{prefix: "golden", pkg: x},
		{prefix: "x/sub", pkg: x},
		{prefix: "x/sub/y", pkg: x},
		{prefix: "x/sub/y", pkg: x, broad: true, flat: true},
	}
	if got := scanRelRefs(root, pkgs); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestPatternDir(t *testing.T) {
	cases := map[string]string{
		"../fixtures/f.json":      "../fixtures/f.json",
		"../fixtures/*.json":      "../fixtures",
		"../fixtures/case_*.json": "../fixtures",
		"../cases/case_%d.json":   "../cases",
		"sub/":                    "sub",
		"*.json":                  "",
		"a/[ab]/c":                "a",
	}
	for in, want := range cases {
		if got := patternDir(in); got != want {
			t.Errorf("patternDir(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRunErrors(t *testing.T) {
	dir, _ := newRepo(t)
	if _, _, err := runIn(t, dir); err == nil || err.Error() != "-base is required" {
		t.Errorf("got %v, want an error for a missing base", err)
	}
	if _, _, err := runIn(t, dir, "-nope"); err == nil {
		t.Error("want an error for an unknown flag")
	}
	if _, _, err := runIn(t, dir, "-base", "no-such-ref"); err == nil || !strings.Contains(err.Error(), "git diff") {
		t.Errorf("got %v, want a git diff error for an unknown base", err)
	}
	if err := os.Remove(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runIn(t, dir, "-base", "HEAD"); err == nil {
		t.Error("want an error outside a module")
	}
}

func TestDecodeFoldsVariants(t *testing.T) {
	const (
		variant = `{"ImportPath": "m/c [m/b.test]", "ForTest": "m/b", "DepOnly": true, "Dir": "/r/c", "Imports": ["m/b [m/b.test]"]}`
		plain   = `{"ImportPath": "m/c", "Dir": "/r/c", "GoFiles": ["c.go"], "TestGoFiles": ["c_test.go"], "Imports": ["m/a"], "TestImports": ["testing"]}`
	)
	c := &Package{
		ImportPath:  "m/c",
		Dir:         "c",
		GoFiles:     []string{"c.go"},
		TestGoFiles: []string{"c_test.go"},
		TestImports: []string{"testing"},
	}
	tests := []struct {
		name    string
		out     string
		imports []string
		wantErr string
	}{
		{name: "package first", out: plain + variant, imports: []string{"m/a", "m/b"}},
		{name: "variant first", out: variant + plain, imports: []string{"m/a", "m/b"}},
		{name: "variant first, package not found", out: variant + `{"ImportPath": "m/c"}`, wantErr: "could not locate m/c"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkgs, err := decodePackages(filepath.FromSlash("/r"), []byte(tt.out))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got %v, want an error containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := *c
			want.Imports = tt.imports
			if len(pkgs) != 1 || !reflect.DeepEqual(*pkgs[0], want) {
				t.Fatalf("got %+v, want [%+v]", pkgs, want)
			}
		})
	}
}
