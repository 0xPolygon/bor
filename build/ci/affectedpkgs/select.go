package main

import (
	"path"
	"regexp"
	"sort"
	"strings"
)

// Package is the subset of `go list -deps -json` output the selection needs.
// Dir and every file path are relative to the repository root, slash-separated.
// DepOnly marks a dependency outside the repository: it is never selected, but
// its imports still carry changes, because a dependency can import this
// module's packages back.
type Package struct {
	ImportPath      string
	Dir             string
	DepOnly         bool
	ForTest         string
	GoFiles         []string
	TestGoFiles     []string
	XTestGoFiles    []string
	Imports         []string
	TestImports     []string
	XTestImports    []string
	EmbedPatterns   []string
	EmbedFiles      []string
	TestEmbedFiles  []string
	XTestEmbedFiles []string
}

// Change is one changed file. Content is the file's text at HEAD; empty for
// non-Go files and deleted files. Deleted marks a file HEAD no longer has.
type Change struct {
	Path    string
	Content string
	Deleted bool
}

// Selection is either All (with the reason) or the packages to test.
type Selection struct {
	All      bool
	Reason   string
	Packages []string
}

const goExt = ".go"

var allFiles = map[string]bool{
	"go.mod": true, "go.sum": true, "go.work": true, "go.work.sum": true, "Makefile": true,
}

var nativeExts = map[string]bool{
	".c": true, ".h": true, ".cc": true, ".cpp": true, ".m": true, ".s": true, ".S": true, ".syso": true,
}

var constraintRe = regexp.MustCompile(`(?m)^(//go:build|// \+build)\s|^import\s+"C"|^\s+"C"$`)

// fallbackReason returns why a changed file forces the full suite, or "".
func fallbackReason(c Change) string {
	base := path.Base(c.Path)
	switch {
	case allFiles[base] || strings.HasSuffix(base, ".mk"):
		return c.Path + " is build configuration"
	case strings.HasPrefix(c.Path, ".github/"):
		return c.Path + " is CI configuration"
	// The pull request's own selector and sharding decide what it tests, so a
	// change to them can't be trusted to select its own tests.
	case strings.HasPrefix(c.Path, "build/ci/affectedpkgs/") || c.Path == "build/test-shard.sh":
		return c.Path + " selects or shards the tests"
	case nativeExts[path.Ext(base)]:
		return c.Path + " is a cgo or assembly source"
	case path.Ext(base) == goExt && constraintRe.MatchString(c.Content):
		return c.Path + " has build constraints or uses cgo"
	}
	return ""
}

type index struct {
	byDir     map[string]*Package
	byPath    map[string]*Package
	embeds    map[string][]*Package // non-test embedded file -> packages
	testFiles map[string][]*Package // test-only embedded file -> packages
	relRefs   []relRef
}

// relRef records that pkg's sources read the files under prefix. A broad ref
// names pkg's own directory or one above it ("..", "../.."): it still selects
// pkg, but doesn't claim the files it covers, so a file nothing else claims
// still selects everything.
type relRef struct {
	prefix string
	pkg    *Package
	broad  bool
	// flat limits the ref to files directly in prefix: an import path names
	// one package, not the tree below it (the module root's path would
	// otherwise cover every file).
	flat bool
}

func newIndex(pkgs []*Package, refs []relRef) *index {
	ix := &index{
		byDir:     map[string]*Package{},
		byPath:    map[string]*Package{},
		embeds:    map[string][]*Package{},
		testFiles: map[string][]*Package{},
		relRefs:   refs,
	}
	for _, p := range pkgs {
		ix.byDir[p.Dir] = p
		ix.byPath[p.ImportPath] = p
		for _, f := range p.EmbedFiles {
			f = path.Join(p.Dir, f)
			ix.embeds[f] = append(ix.embeds[f], p)
		}
		for _, f := range concat(p.TestEmbedFiles, p.XTestEmbedFiles) {
			f = path.Join(p.Dir, f)
			ix.testFiles[f] = append(ix.testFiles[f], p)
		}
	}
	return ix
}

// owner returns the package whose directory holds file, looking up through
// testdata only.
func (ix *index) owner(file string) *Package {
	dir := path.Dir(file)
	if p := ix.byDir[dir]; p != nil {
		return p
	}
	for d := dir; d != "."; d = path.Dir(d) {
		if path.Base(d) != "testdata" {
			continue
		}
		if p := ix.byDir[path.Dir(d)]; p != nil {
			return p
		}
	}
	return nil
}

// propagates reports whether a change to file reaches the importers of the
// package p whose directory holds it: true for non-test Go files.
func propagates(c Change, p *Package) bool {
	if strings.HasSuffix(c.Path, "_test.go") {
		return false
	}
	// HEAD's EmbedFiles no longer lists a deleted file, so when p embeds
	// anything, a pattern may have matched it: treat it like a source change.
	if c.Deleted && len(p.EmbedPatterns) > 0 {
		return true
	}
	return path.Dir(c.Path) == p.Dir && path.Ext(c.Path) == goExt
}

// readers returns the packages whose sources reference file through a
// relative path, and whether any of those references is specific to it.
func (ix *index) readers(file string) ([]*Package, bool) {
	var out []*Package
	specific := false
	for _, r := range ix.relRefs {
		if r.covers(file) {
			out = append(out, r.pkg)
			specific = specific || !r.broad
		}
	}
	return out, specific
}

func (r relRef) covers(file string) bool {
	if !r.flat {
		return within(file, r.prefix)
	}
	dir := path.Dir(file)
	if dir == "." {
		dir = ""
	}
	return dir == r.prefix
}

// within reports whether file is dir or lies below it. The empty dir is the
// repository root.
func within(file, dir string) bool {
	return dir == "" || file == dir || strings.HasPrefix(file, dir+"/")
}

// Select maps the changed files to the packages whose tests they can affect.
func Select(pkgs []*Package, refs []relRef, changes []Change) Selection {
	if len(changes) == 0 {
		return Selection{All: true, Reason: "no changed files"}
	}
	ix := newIndex(pkgs, refs)
	seeds, direct := map[string]bool{}, map[string]bool{}
	for _, c := range changes {
		if reason := fallbackReason(c); reason != "" {
			return Selection{All: true, Reason: reason}
		}
		if !ix.classify(c, seeds, direct) {
			return Selection{All: true, Reason: c.Path + " is not in a Go package or read by one"}
		}
	}
	// Test importers are found from the propagated closure only: a change to a
	// package's tests or testdata doesn't reach other packages' tests.
	closure := reverseClosure(pkgs, seeds)
	addTestImporters(pkgs, closure)
	for _, p := range sortedKeys(direct) {
		closure[p] = true
	}
	for _, p := range pkgs {
		if p.DepOnly {
			closure[p.ImportPath] = false
		}
	}
	return Selection{Packages: sortedKeys(closure)}
}

// classify records the packages a changed file affects. seeds propagate to
// importers; direct do not. It reports false when no package claims the file.
func (ix *index) classify(c Change, seeds, direct map[string]bool) bool {
	readers, claimed := ix.readers(c.Path)
	mark(direct, readers)
	// Every package embedding the file is affected, and those embedding it in
	// non-test code carry the change to their importers.
	embedders, testEmbedders := ix.embeds[c.Path], ix.testFiles[c.Path]
	mark(seeds, embedders)
	mark(direct, testEmbedders)
	claimed = claimed || len(embedders) > 0 || len(testEmbedders) > 0
	p := ix.owner(c.Path)
	// Any deleted file but a package's own test file may have been embedded by
	// a package at or above it, Go sources included (`//go:embed sub` covers
	// sub's Go files).
	isGo := path.Ext(c.Path) == goExt
	ownTest := p != nil && path.Dir(c.Path) == p.Dir && strings.HasSuffix(c.Path, "_test.go")
	if c.Deleted && !ownTest && ix.markEmbeddingAncestors(c.Path, seeds, direct) {
		// A Go file no package holds may belong to a deleted package, which has
		// to select everything: the embedding ancestors count but don't claim it.
		claimed = claimed || !isGo || p != nil
	}
	if p == nil {
		return claimed
	}
	if propagates(c, p) {
		seeds[p.ImportPath] = true
	} else {
		direct[p.ImportPath] = true
	}
	return true
}

// markEmbeddingAncestors marks the packages in file's directory or above it
// that embed anything: HEAD's embed lists no longer name a deleted file, and an
// embed pattern in any of them may have matched it. It reports whether it
// marked one.
func (ix *index) markEmbeddingAncestors(file string, seeds, direct map[string]bool) bool {
	found := false
	for d := path.Dir(file); ; d = path.Dir(d) {
		if p := ix.byDir[d]; p != nil {
			switch {
			case len(p.EmbedPatterns) > 0:
				seeds[p.ImportPath] = true
				found = true
			case len(p.TestEmbedFiles)+len(p.XTestEmbedFiles) > 0:
				direct[p.ImportPath] = true
				found = true
			}
		}
		if d == "." {
			return found
		}
	}
}

func mark(set map[string]bool, pkgs []*Package) {
	for _, p := range pkgs {
		set[p.ImportPath] = true
	}
}

// reverseClosure returns seeds plus every package that imports one of them,
// transitively, through non-test imports.
func reverseClosure(pkgs []*Package, seeds map[string]bool) map[string]bool {
	importers := map[string][]string{}
	for _, p := range pkgs {
		for _, imp := range p.Imports {
			importers[imp] = append(importers[imp], p.ImportPath)
		}
	}
	queue := sortedKeys(seeds)
	out := make(map[string]bool, len(queue))
	for _, s := range queue {
		out[s] = true
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, imp := range importers[cur] {
			if !out[imp] {
				out[imp] = true
				queue = append(queue, imp)
			}
		}
	}
	return out
}

// addTestImporters adds every package whose tests import a package in set.
// Test imports don't propagate: no other package compiles them.
func addTestImporters(pkgs []*Package, set map[string]bool) {
	var add []string
	for _, p := range pkgs {
		for _, imp := range concat(p.TestImports, p.XTestImports) {
			if set[imp] {
				add = append(add, p.ImportPath)
				break
			}
		}
	}
	for _, p := range add {
		set[p] = true
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k, ok := range m {
		if ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
