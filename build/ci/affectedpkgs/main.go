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
	cmd := exec.Command(name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, stderr.String())
	}
	return out, nil
}

func listPackages(root string) ([]*Package, error) {
	out, err := output("go", "list", "-e", "-deps", "-json", "./...")
	if err != nil {
		return nil, err
	}
	return decodePackages(root, out)
}

func decodePackages(root string, out []byte) ([]*Package, error) {
	var pkgs []*Package
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		p := new(Package)
		if err := dec.Decode(p); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
		if p.Dir == "" && !p.DepOnly {
			return nil, fmt.Errorf("go list could not locate %s", p.ImportPath)
		}
		if p.Dir == "" { // a dependency go list could not find
			continue
		}
		rel, err := filepath.Rel(root, p.Dir)
		if err != nil {
			return nil, err
		}
		p.Dir = filepath.ToSlash(rel)
	}
	return pkgs, nil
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
		case err == nil && path.Ext(name) == ".go":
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
)

// scanRelRefs finds the ../ paths each package's sources mention.
func scanRelRefs(root string, pkgs []*Package) []relRef {
	var refs []relRef
	for _, p := range pkgs {
		if p.DepOnly {
			continue
		}
		for _, f := range concat(p.GoFiles, p.TestGoFiles, p.XTestGoFiles) {
			refs = append(refs, fileRefs(root, p, f)...)
		}
	}
	return refs
}

// fileRefs returns the in-repository ../ paths that source file f of p mentions.
func fileRefs(root string, p *Package, f string) []relRef {
	src, err := os.ReadFile(filepath.Join(root, p.Dir, f))
	if err != nil {
		return nil
	}
	var refs []relRef
	for _, rel := range relPaths(string(src)) {
		if prefix, ok := resolve(p.Dir, rel); ok {
			refs = append(refs, relRef{prefix: prefix, pkg: p})
		}
	}
	return refs
}

// relPaths returns the paths relative to the package directory that src
// mentions: ../ string literals, filepath.Join("..", ...), and the constant
// tail of filepath.Join(<expression>, ...).
func relPaths(src string) []string {
	var out []string
	for _, m := range relLiteralRe.FindAllStringSubmatch(src, -1) {
		out = append(out, m[1])
	}
	for _, m := range relJoinRe.FindAllStringSubmatch(src, -1) {
		out = append(out, joinQuoted("..", m[1]))
	}
	for _, m := range dirJoinRe.FindAllStringSubmatch(src, -1) {
		if p := joinQuoted("", m[1]); p != "" {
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

func concat(lists ...[]string) []string {
	var out []string
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}
