#!/usr/bin/env bash
# Replays the last N first-parent commits of a branch and checks, for each,
# that affectedpkgs selected every package whose test binary the commit
# changed. Go reuses a cached `go test -run '^$'` result only when the test
# binary is unchanged, so after building the parent, the packages that don't
# report (cached) on the commit are exactly the ones whose tests it can change.
# That covers compile-time dependencies only: -run '^$' opens no files, so a
# test whose data file changed stays (cached). The testdata, embed and
# relative-path rules are covered by the unit tests, not by this replay.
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
	if grep '^go: ' "$out" | grep -qv '^go: downloading ' || ! grep -qE '^(ok|FAIL|\?) ' "$out"; then
		echo "go test could not load the packages:" >&2
		grep -vE '^(ok|\?) ' "$out" | head -20 >&2
		return 1
	fi
	awk '$1 == "ok" && $3 != "(cached)" { print $2 } $1 == "FAIL" && NF >= 2 { print $2 }' "$out" | sort -u
}

checkout() {
	git -C "$tree" checkout -q --detach "$1"
	git -C "$tree" submodule -q update --init --recursive 2>/dev/null || true
}

missed_total=0
printf '%-12s %-8s %-9s %-7s %s\n' commit selected rebuilt missed subject
for ((i = n; i >= 1; i--)); do
	parent=$(git rev-parse "$branch~$i")
	commit=$(git rev-parse "$branch~$((i - 1))")
	# Only the parent's results may be cached when the commit runs: an older
	# result for the same binary would hide a change the commit reverts.
	go clean -testcache
	checkout "$parent"
	rebuilt >/dev/null
	checkout "$commit"
	rebuilt >"$work/rebuilt"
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
		missed=$(comm -23 "$work/rebuilt" "$work/selected" | wc -l | tr -d ' ')
		comm -23 "$work/rebuilt" "$work/selected" | sed 's/^/  missed: /'
	fi
	missed_total=$((missed_total + missed))
	printf '%-12s %-8s %-9s %-7s %s\n' "${commit:0:10}" "$selected" "$(wc -l <"$work/rebuilt" | tr -d ' ')" "$missed" \
		"$(git log -1 --format=%s "$commit" | cut -c1-60)"
done
echo "missed packages in total: $missed_total"
[ "$missed_total" -eq 0 ]
