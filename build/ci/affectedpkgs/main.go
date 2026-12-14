// Command affectedpkgs prints the packages whose tests a change can affect: the
// packages holding the changed files, every package that imports them
// (transitively, tests included), and packages whose sources read a changed
// file through a ../ path. It prints "all" instead when the change touches
// build or CI configuration, a build-constrained or cgo file, or a file no
// package claims.
//
// Usage, from the repository root: go run ./build/ci/affectedpkgs -base <ref>
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "affectedpkgs:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("affectedpkgs", flag.ContinueOnError)
	flags.SetOutput(stderr)
	base := flags.String("base", "", "ref to diff against; the merge base with HEAD is used")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *base == "" {
		return errors.New("-base is required")
	}
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	pkgs, err := listPackages(root)
	if err != nil {
		return err
	}
	changes, err := changedFiles(*base)
	if err != nil {
		return err
	}
	sel := Select(pkgs, scanRelRefs(root, pkgs), changes)
	if sel.All {
		fmt.Fprintln(stderr, "affectedpkgs: testing all packages:", sel.Reason)
		fmt.Fprintln(stdout, "all")
		return nil
	}
	fmt.Fprintf(stderr, "affectedpkgs: %d packages affected by %d changed files\n", len(sel.Packages), len(changes))
	for _, p := range sel.Packages {
		fmt.Fprintln(stdout, p)
	}
	return nil
}

func output(name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(context.Background(), name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, stderr.String())
	}
	return out, nil
}

func listPackages(root string) ([]*Package, error) {
	// -test brings in the dependencies only tests import, so an edge that leaves
	// the module through a test-only import and comes back still counts.
	out, err := output("go", "list", "-e", "-deps", "-test", "-json", "./...")
	if err != nil {
		return nil, err
	}
	return decodePackages(root, out)
}

// decodePackages reads go list -test output. Test variants ("p [q.test]") fold
// into p, with their imports added, so an edge only a test build has still
// counts; the generated test mains (q.test) and external test packages
// (q_test) are dropped, since q's TestImports and XTestImports cover them.
func decodePackages(root string, out []byte) ([]*Package, error) {
	var pkgs []*Package
	byPath := map[string]*Package{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		p := new(Package)
		if err := dec.Decode(p); err != nil {
			return nil, err
		}
		if !normalize(p) {
			continue
		}
		if seen := byPath[p.ImportPath]; seen != nil {
			if err := fold(root, seen, p); err != nil {
				return nil, err
			}
			continue
		}
		if err := relDir(root, p); err != nil {
			return nil, err
		}
		byPath[p.ImportPath] = p
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

// fold merges p into seen, the entry kept for the same import path. go list
// prints a package before its test variants, but if a variant came first the
// plain package's fields (DepOnly, test files, embeds) replace it, so the
// result doesn't depend on that order.
func fold(root string, seen, p *Package) error {
	if seen.ForTest == "" || p.ForTest != "" {
		seen.Imports = union(seen.Imports, p.Imports)
		return nil
	}
	if err := relDir(root, p); err != nil {
		return err
	}
	p.Imports = union(p.Imports, seen.Imports)
	*seen = *p
	return nil
}

// normalize strips test-variant suffixes from p's paths, and reports whether
// to keep p: not a generated test main, an external test or p's own test
// variant.
func normalize(p *Package) bool {
	p.ImportPath = basePath(p.ImportPath)
	p.Imports = basePaths(p.Imports)
	switch {
	case strings.HasSuffix(p.ImportPath, ".test"):
		return false
	case p.ForTest != "" && p.ImportPath == p.ForTest:
		// p's own test variant: its Imports add p's test imports, which must
		// not propagate. TestImports already carries them.
		return false
	}
	return p.ForTest == "" || !strings.HasSuffix(p.ImportPath, "_test")
}

// relDir makes p.Dir relative to root. A dependency go list could not find
// keeps an empty Dir; a module package must have one.
func relDir(root string, p *Package) error {
	if p.Dir == "" {
		if p.DepOnly {
			return nil
		}
		return fmt.Errorf("go list could not locate %s", p.ImportPath)
	}
	rel, err := filepath.Rel(root, p.Dir)
	if err != nil {
		return err
	}
	p.Dir = filepath.ToSlash(rel)
	return nil
}

// changedFiles lists the files that differ between the merge base of base and
// HEAD, with the content of the Go files that still exist. A deleted Go file
// needs no content check: deleting it changes only its own package, which is
// selected with its importers, and deleting a whole package leaves files no
// package claims, which selects everything.
func changedFiles(base string) ([]Change, error) {
	out, err := output("git", "diff", "--merge-base", "--name-only", "--no-renames", "-z", base, "HEAD")
	if err != nil {
		return nil, err
	}
	var changes []Change
	for _, name := range strings.Split(string(out), "\x00") {
		if name == "" {
			continue
		}
		c := Change{Path: name}
		b, err := os.ReadFile(name)
		// Other read errors (a submodule path is a directory) leave the change
		// without content; such paths aren't in a package and select all.
		switch {
		case errors.Is(err, fs.ErrNotExist):
			c.Deleted = true
		case err == nil && path.Ext(name) == goExt:
			c.Content = string(b)
		}
		changes = append(changes, c)
	}
	return changes, nil
}

var (
	relLiteralRe = regexp.MustCompile(`"(\.\./[^"]*)"`)
	relJoinRe    = regexp.MustCompile(`Join\(\s*"\.\."((?:\s*,\s*"[^"]*")*)`)
	// filepath.Join(<expression>, "a", "b"): the expression is usually the
	// package's own directory (runtime.Caller, os.Getwd), as in core's
	// Join(filepath.Dir(thisFile), "blockstm", "testdata"). Reading it as a
	// path below the package over-selects at worst.
	dirJoinRe = regexp.MustCompile(`Join\((?:[^"(),]|\([^()]*\))+((?:\s*,\s*"[^"]*")+)\s*\)`)
	quotedRe  = regexp.MustCompile(`"([^"]*)"`)
	// Import declarations, single or grouped: their paths are already edges.
	importDeclRe = regexp.MustCompile(`(?ms)^import\s*\(.*?^\)|^import\s+[^\n]*`)
	// "a/b" with no leading . or /, space or colon: excludes ../ and ./
	// paths, absolute paths and URLs.
	forwardRe = regexp.MustCompile(`"([^"\s:./][^"\s:]*/[^"\s:]*)"`)
)

// module holds the repository's package directories (and every directory
// above them), and each package's directory by import path.
type module struct {
	dirs     map[string]bool
	byImport map[string]string
}

// scanRelRefs finds the paths each package's sources read.
func scanRelRefs(root string, pkgs []*Package) []relRef {
	mod := module{dirs: packageDirs(pkgs), byImport: map[string]string{}}
	for _, p := range pkgs {
		if !p.DepOnly {
			mod.byImport[p.ImportPath] = p.Dir
		}
	}
	var refs []relRef
	for _, p := range pkgs {
		if p.DepOnly {
			continue
		}
		for _, f := range concat(p.GoFiles, p.TestGoFiles, p.XTestGoFiles) {
			refs = append(refs, fileRefs(root, p, f, mod)...)
		}
	}
	return refs
}

// packageDirs returns the module's package directories and every directory
// above them.
func packageDirs(pkgs []*Package) map[string]bool {
	dirs := map[string]bool{}
	for _, p := range pkgs {
		if p.DepOnly {
			continue
		}
		for d := p.Dir; d != "." && d != "" && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	return dirs
}

// fileRefs returns the in-repository paths that source file f of p reads: its
// ../ paths, the paths below p.Dir that lead to another package's directory,
// such as a test globbing its subpackages' fixtures, and the directories of the
// module packages it names by import path outside its imports, such as
// rlp/rlpgen's tests loading rlp's source.
func fileRefs(root string, p *Package, f string, mod module) []relRef {
	b, err := os.ReadFile(filepath.Join(root, p.Dir, f))
	if err != nil {
		return nil
	}
	src := string(b)
	var refs []relRef
	for _, rel := range relPaths(src) {
		if prefix, ok := resolve(p.Dir, rel); ok {
			refs = append(refs, relRef{prefix: prefix, pkg: p, broad: within(p.Dir, prefix)})
		}
	}
	for _, rel := range forwardPaths(src) {
		if prefix, ok := resolve(p.Dir, rel); ok && mod.dirs[prefix] && prefix != p.Dir {
			refs = append(refs, relRef{prefix: prefix, pkg: p})
		}
	}
	return append(refs, importPathRefs(src, p, mod)...)
}

// importPathRefs returns refs to the directories of the module packages src
// names by import path outside its import declarations. They're broad: the
// reader is selected for the named package's changes, but doesn't claim files
// in its subdirectories.
func importPathRefs(src string, p *Package, mod module) []relRef {
	var refs []relRef
	for _, q := range quotedRe.FindAllStringSubmatch(importDeclRe.ReplaceAllString(src, ""), -1) {
		if dir, ok := mod.byImport[q[1]]; ok && dir != p.Dir {
			// Package dirs name the root ".", ref prefixes "" (see resolve).
			if dir == "." {
				dir = ""
			}
			refs = append(refs, relRef{prefix: dir, pkg: p, broad: true, flat: true})
		}
	}
	return refs
}

// forwardPaths returns the string literals in src that look like paths below
// the package directory, cut to the directory before any glob or format verb.
func forwardPaths(src string) []string {
	var out []string
	for _, m := range forwardRe.FindAllStringSubmatch(src, -1) {
		if s := patternDir(m[1]); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// patternDir cuts a path at its first glob or format verb, back to the
// directory holding it: "../fixtures/case_*.json" reads "../fixtures".
func patternDir(s string) string {
	if i := strings.IndexAny(s, "*?[%"); i >= 0 {
		s = s[:strings.LastIndex(s[:i], "/")+1]
	}
	return strings.TrimSuffix(s, "/")
}

// relPaths returns the paths relative to the package directory that src
// mentions: ../ string literals, filepath.Join("..", ...), and the constant
// tail of filepath.Join(<expression>, ...), each cut to the directory before
// any glob or format verb.
func relPaths(src string) []string {
	var out []string
	for _, m := range relLiteralRe.FindAllStringSubmatch(src, -1) {
		out = append(out, patternDir(m[1]))
	}
	for _, m := range relJoinRe.FindAllStringSubmatch(src, -1) {
		out = append(out, patternDir(joinQuoted("..", m[1])))
	}
	for _, m := range dirJoinRe.FindAllStringSubmatch(src, -1) {
		if p := patternDir(joinQuoted("", m[1])); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// joinQuoted joins first and the quoted strings in args with slashes, skipping
// empty elements.
func joinQuoted(first, args string) string {
	var parts []string
	if first != "" {
		parts = append(parts, first)
	}
	for _, q := range quotedRe.FindAllStringSubmatch(args, -1) {
		if q[1] != "" {
			parts = append(parts, q[1])
		}
	}
	return strings.Join(parts, "/")
}

// resolve joins rel onto dir, and rejects paths that leave the repository. The
// repository root resolves to the empty prefix, which matches every file.
func resolve(dir, rel string) (string, bool) {
	p := path.Join(dir, rel)
	switch {
	case p == ".." || strings.HasPrefix(p, "../"):
		return "", false
	case p == ".":
		return "", true
	}
	return p, true
}

// basePath strips a test variant's " [q.test]" suffix.
func basePath(importPath string) string {
	if i := strings.Index(importPath, " ["); i >= 0 {
		return importPath[:i]
	}
	return importPath
}

func basePaths(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = basePath(p)
	}
	return out
}

// union returns a followed by the elements of b that a lacks.
func union(a, b []string) []string {
	have := make(map[string]bool, len(a))
	for _, s := range a {
		have[s] = true
	}
	for _, s := range b {
		if !have[s] {
			have[s] = true
			a = append(a, s)
		}
	}
	return a
}

func concat(lists ...[]string) []string {
	var out []string
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}
