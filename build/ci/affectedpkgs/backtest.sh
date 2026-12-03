#!/usr/bin/env bash
# Replays the last N first-parent commits of a branch and checks, for each,
# that affectedpkgs selected every package whose test binary the commit
# changed. Go reuses a cached `go test -run '^$'` result only when the test
# binary is unchanged, so after building the parent, the packages that don't
# report (cached) on the commit are exactly the ones whose tests it can change.
#
# -run '^$' opens no files, so that pass can't see a test whose data file
# changed. For commits that change non-Go files, a second pass runs the real
# tests of every package that may read them: the packages at or above each
# changed file, and those whose test files name it. A real result is cached
# against the files the test opened, so a candidate that stops reporting
# (cached) read a changed file and must have been selected. Packages whose
# tests fail on the parent are never cached and are left out.
#
# Usage, from the repository root: build/ci/affectedpkgs/backtest.sh [branch] [N]
# Prints one row per commit and exits non-zero if any selection missed a package.
set -euo pipefail

branch=${1:-origin/develop}
n=${2:-30}
work=$(mktemp -d)
tree=$work/tree
tool=$work/affectedpkgs

go build -o "$tool" ./build/ci/affectedpkgs
git worktree add -q --detach "$tree" "$branch~$n"
trap 'git worktree remove --force "$tree"; rm -rf "$work"' EXIT

# A cache of its own, so no result from outside the backtest is reused.
export GOCACHE=$work/gocache

# Prints the packages whose test binary isn't in the build cache. Fails when go
# test couldn't load the packages, instead of reporting nothing rebuilt.
rebuilt() {
	local out=$work/gotest.out
	(cd "$tree" && go test -short -run '^$' ./...) >"$out" 2>&1 || true
	if grep '^go: ' "$out" | grep -qv '^go: downloading ' || ! grep -qE '^(ok|FAIL|\?)[[:space:]]' "$out"; then
		echo "go test could not load the packages:" >&2
		grep -vE '^(ok|\?) ' "$out" | head -20 >&2
		return 1
	fi
	awk '$1 == "ok" && $3 != "(cached)" { print $2 } $1 == "FAIL" && NF >= 2 { print $2 }' "$out" | sort -u
}

# Prints the package directories whose tests may read a non-Go file changed
# since $1, chosen without the selector: every directory with Go files at or
# above the changed file, and every package whose test files name it.
data_candidates() {
	local f d
	git -C "$tree" diff --name-only --no-renames "$1" HEAD -- . ':(exclude)*.go' | while read -r f; do
		d=$(dirname "$f")
		while [ "$d" != . ]; do
			compgen -G "$tree/$d/*.go" >/dev/null && echo "./$d"
			d=$(dirname "$d")
		done
		{ git -C "$tree" grep -lF "$(basename "$f")" -- '*_test.go' || true; } | sed 's|/[^/]*$||; s|^|./|'
	done | sort -u
}

# Runs the tests of the given package directories that exist in the tree, and
# prints "ok <pkg> <cached|ran>" or "FAIL <pkg>" per package.
run_real() {
	local dirs=() d pkgs out=$work/real.out
	for d in "$@"; do
		compgen -G "$tree/$d/*.go" >/dev/null && dirs+=("$d")
	done
	[ ${#dirs[@]} -gt 0 ] || return 0
	# go test runs nothing if one named package fails to load, such as ./build,
	# whose files are all behind build tags: pass only the ones that load.
	pkgs=$(cd "$tree" && go list -e -f '{{if not .Error}}{{.ImportPath}}{{end}}' "${dirs[@]}")
	[ -n "$pkgs" ] || return 0
	# shellcheck disable=SC2086
	(cd "$tree" && go test -short -timeout 20m $pkgs) >"$out" 2>&1 || true
	if grep '^go: ' "$out" | grep -qv '^go: downloading ' || ! grep -qE '^(ok|FAIL|\?)[[:space:]]' "$out"; then
		echo "go test could not load the data-file candidates:" >&2
		grep -vE '^(ok|\?) ' "$out" | head -20 >&2
		return 1
	fi
	awk '$1 == "ok" { print "ok", $2, ($3 == "(cached)" ? "cached" : "ran") } $1 == "FAIL" && NF >= 2 { print "FAIL", $2 }' "$out"
}

checkout() {
	git -C "$tree" checkout -q --detach "$1"
	git -C "$tree" submodule -q update --init --recursive 2>/dev/null || true
}

# Prints the packages among the commit's data-file candidates whose real test
# result the commit changed. Empty when the commit changes no non-Go file.
data_changed() {
	local cands
	go clean -testcache
	checkout "$commit"
	# Package directories hold no spaces, so plain word splitting is safe.
	# shellcheck disable=SC2207
	cands=($(data_candidates "$parent"))
	[ ${#cands[@]} -gt 0 ] || return 0
	checkout "$parent"
	run_real "${cands[@]}" >"$work/data.parent"
	checkout "$commit"
	run_real "${cands[@]}" >"$work/data.commit"
	# Failing on the parent means never cached, so not evidence either way.
	awk 'NR == FNR { if ($1 == "FAIL") bad[$2] = 1; next }
		!($2 in bad) && ($1 == "FAIL" || $3 == "ran") { print $2 }' \
		"$work/data.parent" "$work/data.commit" | sort -u
}

missed_total=0
printf '%-12s %-8s %-9s %-6s %-7s %s\n' commit selected rebuilt data missed subject
for ((i = n; i >= 1; i--)); do
	parent=$(git rev-parse "$branch~$i")
	commit=$(git rev-parse "$branch~$((i - 1))")
	data_changed >"$work/data"
	# Only the parent's results may be cached when the commit runs: an older
	# result for the same binary would hide a change the commit reverts.
	go clean -testcache
	checkout "$parent"
	rebuilt >/dev/null
	checkout "$commit"
	rebuilt >"$work/rebuilt"
	sort -u "$work/rebuilt" "$work/data" >"$work/changed"
	if ! (cd "$tree" && "$tool" -base "$parent") >"$work/selected.raw" 2>"$work/tool.err"; then
		cat "$work/tool.err" >&2
		exit 1
	fi
	sort -u "$work/selected.raw" >"$work/selected"
	if grep -qx all "$work/selected"; then
		selected=all
		missed=0
	else
		selected=$(wc -l <"$work/selected" | tr -d ' ')
		missed=$(comm -23 "$work/changed" "$work/selected" | wc -l | tr -d ' ')
		comm -23 "$work/changed" "$work/selected" | sed 's/^/  missed: /'
	fi
	missed_total=$((missed_total + missed))
	printf '%-12s %-8s %-9s %-6s %-7s %s\n' "${commit:0:10}" "$selected" "$(wc -l <"$work/rebuilt" | tr -d ' ')" \
		"$(wc -l <"$work/data" | tr -d ' ')" "$missed" "$(git log -1 --format=%s "$commit" | cut -c1-60)"
done
echo "missed packages in total: $missed_total"
[ "$missed_total" -eq 0 ]
