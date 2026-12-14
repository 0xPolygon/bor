package main

import (
	"reflect"
	"testing"
)

// a <- b <- c through non-test imports, and i imports both a and b; d's tests
// import b; e's external tests import c; f embeds files; g imports f and
// reads ../shared; h embeds a file for its external tests.
func testPackages() []*Package {
	return []*Package{
		{ImportPath: "m/a", Dir: "a"},
		{ImportPath: "m/b", Dir: "b", Imports: []string{"m/a"}},
		{ImportPath: "m/c", Dir: "c", Imports: []string{"m/b"}},
		{ImportPath: "m/d", Dir: "d", TestImports: []string{"m/b"}},
		{ImportPath: "m/e", Dir: "e", XTestImports: []string{"m/c"}},
		{ImportPath: "m/f", Dir: "f", EmbedPatterns: []string{"assets/*"}, EmbedFiles: []string{"assets/x.json"}, TestEmbedFiles: []string{"golden/y.json"}},
		{ImportPath: "m/g", Dir: "g/sub", Imports: []string{"m/f"}},
		{ImportPath: "m/h", Dir: "h", XTestEmbedFiles: []string{"cases/z.json"}},
		{ImportPath: "m/i", Dir: "i", Imports: []string{"m/a", "m/b"}},
		// A dependency outside the module that imports m/a back, and the
		// package that reaches m/a only through it.
		{ImportPath: "ext/x", Dir: "../mod/ext/x", DepOnly: true, Imports: []string{"m/a"}},
		{ImportPath: "m/j", Dir: "j", Imports: []string{"ext/x"}},
	}
}

func testRefs(pkgs []*Package) []relRef {
	return []relRef{{prefix: "shared/fixtures", pkg: pkgs[6]}}
}

func TestSelect(t *testing.T) {
	tests := []struct {
		name    string
		changes []Change
		want    []string
	}{
		{"library change reaches importers and their test importers", []Change{{Path: "a/a.go"}}, []string{"m/a", "m/b", "m/c", "m/d", "m/e", "m/i", "m/j"}},
		{"middle library change", []Change{{Path: "b/b.go"}}, []string{"m/b", "m/c", "m/d", "m/e", "m/i"}},
		{"Go file in testdata stays local", []Change{{Path: "b/testdata/gen.go"}}, []string{"m/b"}},
		{"leaf library change", []Change{{Path: "c/c.go"}}, []string{"m/c", "m/e"}},
		{"test file change stays local", []Change{{Path: "a/a_test.go"}}, []string{"m/a"}},
		{"non-Go file in package dir stays local", []Change{{Path: "b/README.md"}}, []string{"m/b"}},
		{"testdata stays local", []Change{{Path: "b/testdata/deep/case.json"}}, []string{"m/b"}},
		{"embedded file propagates", []Change{{Path: "f/assets/x.json"}}, []string{"m/f", "m/g"}},
		{"deleted file of an embedding package propagates", []Change{{Path: "f/old.js", Deleted: true}}, []string{"m/f", "m/g"}},
		{"deleted file of a package without embeds stays local", []Change{{Path: "b/old.txt", Deleted: true}}, []string{"m/b"}},
		{"deleted Go file propagates", []Change{{Path: "b/old.go", Deleted: true}}, []string{"m/b", "m/c", "m/d", "m/e", "m/i"}},
		{"deleted test file of a package without embeds stays local", []Change{{Path: "b/b_test.go", Deleted: true}}, []string{"m/b"}},
		{"deleted testdata file stays local", []Change{{Path: "b/testdata/case.json", Deleted: true}}, []string{"m/b"}},
		{"test-embedded file stays local", []Change{{Path: "f/golden/y.json"}}, []string{"m/f"}},
		{"external-test-embedded file stays local", []Change{{Path: "h/cases/z.json"}}, []string{"m/h"}},
		{"../ fixture reaches its reader only", []Change{{Path: "shared/fixtures/genesis.json"}}, []string{"m/g"}},
		{"several changes union", []Change{{Path: "c/c_test.go"}, {Path: "f/golden/y.json"}}, []string{"m/c", "m/f"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkgs := testPackages()
			got := Select(pkgs, testRefs(pkgs), tt.changes)
			if got.All {
				t.Fatalf("got all (%s), want %v", got.Reason, tt.want)
			}
			if !reflect.DeepEqual(got.Packages, tt.want) {
				t.Fatalf("got %v, want %v", got.Packages, tt.want)
			}
		})
	}
}

func TestSelectAll(t *testing.T) {
	tests := []struct {
		name    string
		changes []Change
		reason  string
	}{
		{"no changes", nil, "no changed files"},
		{"go.mod", []Change{{Path: "go.mod"}}, "go.mod is build configuration"},
		{"nested go.sum", []Change{{Path: "a/b.go"}, {Path: "tools/go.sum"}}, "tools/go.sum is build configuration"},
		{"go.work", []Change{{Path: "go.work"}}, "go.work is build configuration"},
		{"go.work.sum", []Change{{Path: "go.work.sum"}}, "go.work.sum is build configuration"},
		{"Makefile", []Change{{Path: "Makefile"}}, "Makefile is build configuration"},
		{"make include", []Change{{Path: "build/rules.mk"}}, "build/rules.mk is build configuration"},
		{"workflow", []Change{{Path: ".github/workflows/ci.yml"}}, ".github/workflows/ci.yml is CI configuration"},
		{"selector source", []Change{{Path: "build/ci/affectedpkgs/select.go", Content: "package main\n"}}, "build/ci/affectedpkgs/select.go selects or shards the tests"},
		{"selector test data", []Change{{Path: "build/ci/affectedpkgs/backtest.sh"}}, "build/ci/affectedpkgs/backtest.sh selects or shards the tests"},
		{"shard script", []Change{{Path: "build/test-shard.sh"}}, "build/test-shard.sh selects or shards the tests"},
		{"cgo source", []Change{{Path: "a/native.c"}}, "a/native.c is a cgo or assembly source"},
		{"header", []Change{{Path: "a/native.h"}}, "a/native.h is a cgo or assembly source"},
		{"assembly", []Change{{Path: "a/asm_amd64.s"}}, "a/asm_amd64.s is a cgo or assembly source"},
		{"preprocessed assembly", []Change{{Path: "a/asm_arm64.S"}}, "a/asm_arm64.S is a cgo or assembly source"},
		{"C++ source", []Change{{Path: "a/native.cc"}}, "a/native.cc is a cgo or assembly source"},
		{"C++ source cpp", []Change{{Path: "a/native.cpp"}}, "a/native.cpp is a cgo or assembly source"},
		{"Objective-C source", []Change{{Path: "a/native.m"}}, "a/native.m is a cgo or assembly source"},
		{"syso object", []Change{{Path: "a/rsrc.syso"}}, "a/rsrc.syso is a cgo or assembly source"},
		{"go:build tag", []Change{{Path: "a/x.go", Content: "//go:build linux\n\npackage a\n"}}, "a/x.go has build constraints or uses cgo"},
		{"legacy +build tag", []Change{{Path: "a/x.go", Content: "// +build linux\n\npackage a\n"}}, "a/x.go has build constraints or uses cgo"},
		{"import C", []Change{{Path: "a/x.go", Content: "package a\n\nimport \"C\"\n"}}, "a/x.go has build constraints or uses cgo"},
		{"grouped import C", []Change{{Path: "a/x.go", Content: "package a\n\nimport (\n\t\"C\"\n\t\"fmt\"\n)\n"}}, "a/x.go has build constraints or uses cgo"},
		{"file outside packages", []Change{{Path: "docs/guide.md"}}, "docs/guide.md is not in a Go package or read by one"},
		{"non-testdata subdir of a package", []Change{{Path: "b/scripts/run.sh"}}, "b/scripts/run.sh is not in a Go package or read by one"},
		{"deleted package dir", []Change{{Path: "gone/gone.go", Content: "package gone\n"}}, "gone/gone.go is not in a Go package or read by one"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkgs := testPackages()
			got := Select(pkgs, testRefs(pkgs), tt.changes)
			if !got.All || got.Reason != tt.reason {
				t.Fatalf("got %+v, want all with reason %q", got, tt.reason)
			}
		})
	}
}

func TestFallbackReasonIgnoresPlainGo(t *testing.T) {
	for _, content := range []string{
		"package a\n\n// see //go:build docs\n",
		"package a\n\nvar s = []string{\n\t\"C\",\n}\n",
		"package a\n\nimport \"fmt\"\n",
	} {
		if r := fallbackReason(Change{Path: "a/x.go", Content: content}); r != "" {
			t.Errorf("fallbackReason(%q) = %q, want none", content, r)
		}
	}
}

func TestRelPaths(t *testing.T) {
	src := `package x
var a = "../tests/bor/testdata/genesis.json"
var b = filepath.Join("..", "..", "tests", "testdata", "KeyStoreTests")
var c = filepath.Join("..")
var d = "./local"
var e = filepath.Join(dir, "..", "x")
var f = filepath.Join(filepath.Dir(thisFile), "blockstm", "testdata")
var g = filepath.Join(dir, "")
var h = filepath.Join(dir, name)
`
	want := []string{
		"../tests/bor/testdata/genesis.json", "../../tests/testdata/KeyStoreTests", "..",
		"../x", "blockstm/testdata",
	}
	if got := relPaths(src); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestResolve(t *testing.T) {
	tests := []struct {
		dir, rel, want string
		ok             bool
	}{
		{"accounts/keystore", "../../tests/testdata", "tests/testdata", true},
		{"core", "../builder/files/genesis.json", "builder/files/genesis.json", true},
		{"core", "..", "", true},
		{"core", "../..", "", false},
		{"core", "../../outside", "", false},
	}
	for _, tt := range tests {
		got, ok := resolve(tt.dir, tt.rel)
		if got != tt.want || ok != tt.ok {
			t.Errorf("resolve(%q, %q) = %q, %v; want %q, %v", tt.dir, tt.rel, got, ok, tt.want, tt.ok)
		}
	}
}

func TestReaderRefs(t *testing.T) {
	tests := []struct {
		name   string
		ref    relRef
		change string
		want   []string // nil: everything
	}{
		{"specific ref claims a file", relRef{prefix: "docs"}, "docs/guide.md", []string{"m/d"}},
		{"ref matches on a path boundary only", relRef{prefix: "doc"}, "docs/guide.md", nil},
		{"broad ref doesn't claim a file", relRef{prefix: "", broad: true}, "docs/guide.md", nil},
		{"broad ref still selects its reader", relRef{prefix: "", broad: true}, "a/a_test.go", []string{"m/a", "m/d"}},
		{"import-path ref covers its directory only", relRef{prefix: "", broad: true, flat: true}, "a/a_test.go", []string{"m/a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkgs := testPackages()
			tt.ref.pkg = pkgs[3]
			got := Select(pkgs, []relRef{tt.ref}, []Change{{Path: tt.change}})
			if tt.want == nil {
				if !got.All {
					t.Fatalf("got %v, want all", got.Packages)
				}
				return
			}
			if got.All || !reflect.DeepEqual(got.Packages, tt.want) {
				t.Fatalf("got %+v, want %v", got, tt.want)
			}
		})
	}
}

// f/assets/x.json is embedded by m/f and by m/l, whose directory holds it;
// m/n imports m/l. Both embedders and their importers are affected.
func TestSelectSharedEmbed(t *testing.T) {
	pkgs := append(testPackages(),
		&Package{ImportPath: "m/l", Dir: "f/assets", EmbedFiles: []string{"x.json"}},
		&Package{ImportPath: "m/n", Dir: "n", Imports: []string{"m/l"}},
	)
	got := Select(pkgs, nil, []Change{{Path: "f/assets/x.json"}})
	if want := []string{"m/f", "m/g", "m/l", "m/n"}; got.All || !reflect.DeepEqual(got.Packages, want) {
		t.Fatalf("got %+v, want %v", got, want)
	}
}

// HEAD no longer lists a deleted asset, so every package above it that embeds
// anything counts: m/f's assets/* may have matched it. m/h embeds test files
// only, so it is selected but doesn't propagate.
func TestSelectDeletedSharedEmbed(t *testing.T) {
	pkgs := append(testPackages(),
		&Package{ImportPath: "m/l", Dir: "f/assets", EmbedFiles: []string{"y.json"}},
		&Package{ImportPath: "m/n", Dir: "n", Imports: []string{"m/l"}},
		&Package{ImportPath: "m/p", Dir: "h/data", Imports: []string{"m/a"}},
		&Package{ImportPath: "m/q", Dir: "f/sub"},
	)
	// HEAD: m/f's pattern no longer matches the deleted x.json.
	pkgs[5].EmbedFiles = []string{"assets/y.json"}
	cases := []struct {
		name   string
		change Change
		want   []string
	}{
		{"embedding ancestor", Change{Path: "f/assets/x.json", Deleted: true}, []string{"m/f", "m/g", "m/l"}},
		{"test-embedding ancestor", Change{Path: "h/data/old.json", Deleted: true}, []string{"m/h", "m/p"}},
		{"embedding ancestor of a directory without a package", Change{Path: "f/static/old.css", Deleted: true}, []string{"m/f", "m/g"}},
		{"test-embedding ancestor of a directory without a package", Change{Path: "h/static/old.json", Deleted: true}, []string{"m/h"}},
		{"ancestor without embeds", Change{Path: "b/data/old.txt", Deleted: true}, nil},
		{"Go file without a package may be a deleted package", Change{Path: "f/static/tmpl.go", Deleted: true}, nil},
		{"deleted package below an embedding package", Change{Path: "f/gone/gone.go", Deleted: true}, nil},
		{"embedded Go file in testdata", Change{Path: "f/testdata/tmpl.go", Deleted: true}, []string{"m/f", "m/g"}},
		{"Go source of a package below an embedding package", Change{Path: "f/sub/x.go", Deleted: true}, []string{"m/f", "m/g", "m/q"}},
		{"own test file of an embedding package", Change{Path: "f/f_test.go", Deleted: true}, []string{"m/f", "m/g"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Select(pkgs, nil, []Change{c.change})
			if c.want == nil {
				if !got.All {
					t.Fatalf("got %+v, want all", got)
				}
				return
			}
			if got.All || !reflect.DeepEqual(got.Packages, c.want) {
				t.Fatalf("got %+v, want %v", got, c.want)
			}
		})
	}
}

// m/b reads f/static by relative path, which claims the deleted Go file; m/f's
// embed pattern may have matched it too, so m/f and its importers still count.
func TestSelectDeletedGoFileReadAndEmbedded(t *testing.T) {
	pkgs := testPackages()
	refs := []relRef{{prefix: "f/static", pkg: pkgs[1]}}
	got := Select(pkgs, refs, []Change{{Path: "f/static/tmpl.go", Deleted: true}})
	want := []string{"m/b", "m/f", "m/g"}
	if got.All || !reflect.DeepEqual(got.Packages, want) {
		t.Fatalf("got %+v, want %v", got, want)
	}
}

// A dependency only m/b's tests import, which imports m/a back, is listed only
// as a test variant; changing m/a must still select m/b.
func TestDecodeTestVariants(t *testing.T) {
	out := []byte(`{"ImportPath":"m/a","Dir":"/repo/a"}
{"ImportPath":"m/b","Dir":"/repo/b","Imports":["fmt"],"TestImports":["ext/helper","m/t"]}
{"ImportPath":"ext/helper [m/b.test]","Dir":"/mod/ext/helper","DepOnly":true,"ForTest":"m/b","Imports":["m/a"]}
{"ImportPath":"m/b [m/b.test]","Dir":"/repo/b","ForTest":"m/b","Imports":["fmt","m/t"]}
{"ImportPath":"m/c [m/b.test]","Dir":"/repo/c","ForTest":"m/b","Imports":["m/b [m/b.test]"]}
{"ImportPath":"m/b_test [m/b.test]","Dir":"/repo/b","ForTest":"m/b","Imports":["m/b [m/b.test]"]}
{"ImportPath":"m/b.test","Dir":"/cache/b"}
{"ImportPath":"m/t","Dir":"/repo/t"}`)
	pkgs, err := decodePackages("/repo", out)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, p := range pkgs {
		paths = append(paths, p.ImportPath)
	}
	if want := []string{"m/a", "m/b", "ext/helper", "m/c", "m/t"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("packages = %v, want %v", paths, want)
	}
	// m/b's own test variant isn't folded in: m/t is a test-only import.
	if got := pkgs[1].Imports; !reflect.DeepEqual(got, []string{"fmt"}) {
		t.Errorf("m/b imports = %v, want [fmt]", got)
	}
	if got := pkgs[3].Imports; !reflect.DeepEqual(got, []string{"m/b"}) {
		t.Errorf("m/c imports = %v, want the variant's [m/b]", got)
	}
	// m/b reaches m/a only through a test import, so m/b's importers don't.
	got := Select(pkgs, nil, []Change{{Path: "a/a.go"}})
	if want := []string{"m/a", "m/b"}; got.All || !reflect.DeepEqual(got.Packages, want) {
		t.Errorf("Select = %+v, want %v", got, want)
	}
	// m/t is only a test import of m/b: m/b's importers aren't affected.
	got = Select(pkgs, nil, []Change{{Path: "t/t.go"}})
	if want := []string{"m/b", "m/t"}; got.All || !reflect.DeepEqual(got.Packages, want) {
		t.Errorf("Select = %+v, want %v", got, want)
	}
}

func TestDecodePackages(t *testing.T) {
	out := []byte(`{"ImportPath":"m","Dir":"/repo"}
{"ImportPath":"missing/pkg","DepOnly":true}
{"ImportPath":"m/a/b","Dir":"/repo/a/b","Imports":["fmt"]}`)
	pkgs, err := decodePackages("/repo", out)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 3 || pkgs[0].Dir != "." || pkgs[1].Dir != "" || !pkgs[1].DepOnly || pkgs[2].Dir != "a/b" || pkgs[2].Imports[0] != "fmt" {
		t.Fatalf("unexpected packages: %+v %+v %+v", pkgs[0], pkgs[1], pkgs[2])
	}
	for _, bad := range []string{`{"Dir":"/repo","Imports":1}`, `{"Dir":"relative"}`, `{"ImportPath":"./..."}`, `{"ImportPath":"m/x [m/b.test]","ForTest":"m/b"}`} {
		if _, err := decodePackages("/repo", []byte(bad)); err == nil {
			t.Errorf("decodePackages(%s): want an error", bad)
		}
	}
}

func TestImportPathRefToRootPackage(t *testing.T) {
	root := &Package{ImportPath: "m", Dir: "."}
	reader := &Package{ImportPath: "m/r", Dir: "r"}
	mod := module{byImport: map[string]string{"m": ".", "m/r": "r"}}
	refs := importPathRefs("package r\n\nvar target = \"m\"\n", reader, mod)
	got := Select([]*Package{root, reader}, refs, []Change{{Path: "root_test.go"}})
	if want := []string{"m", "m/r"}; got.All || !reflect.DeepEqual(got.Packages, want) {
		t.Fatalf("got %+v, want %v", got, want)
	}
}
