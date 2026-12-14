#!/usr/bin/env bash
# Prints the unit-test packages (everything but cmd/) that belong to shard
# SHARD of SHARDS. Packages go heaviest-first to the currently lightest shard
# (weights from build/test-durations.txt, plus a fixed per-package cost for
# build and startup), so every shard job computes the same split.
#
# With PKGS_FILE (one package per line, or the single line "all", as printed by
# build/ci/affectedpkgs), prints only the shard's packages listed there. Each
# package keeps the shard it has in the full split, so it finds its results in
# that shard's build cache. Such a shard may be empty.
#
# Exits non-zero if package discovery fails, PKGS_FILE lists a path that isn't a
# package, or a full shard comes out empty:
# go test given no packages would silently test only the repository root.
set -euo pipefail

usage="usage: test-shard.sh SHARDS SHARD [PKGS_FILE]"
shards=${1:?$usage}
shard=${2:?$usage}
pkgs_file=${3:-}
durations=$(dirname "$0")/test-durations.txt

if [ -n "$pkgs_file" ] && ! [ -r "$pkgs_file" ]; then
	echo "cannot read $pkgs_file" >&2
	exit 1
fi
if [ -n "$pkgs_file" ] && [ "$(cat "$pkgs_file")" = all ]; then
	pkgs_file=
fi

if ! [ "$shard" -ge 0 ] 2>/dev/null || ! [ "$shard" -lt "$shards" ]; then
	echo "invalid shard $shard of $shards" >&2
	exit 1
fi

all=$(go list ./...)
# A listed path no package matches would be filtered out below, and a list of
# only such paths would leave every shard empty and passing.
if [ -n "$pkgs_file" ]; then
	unknown=$(grep -Fvxf <(echo "$all") "$pkgs_file" || true)
	if [ -n "$unknown" ]; then
		echo "$pkgs_file lists unknown packages:" >&2
		echo "$unknown" >&2
		exit 1
	fi
fi
selected=$(grep -v 'go-ethereum/cmd/' <<<"$all" | awk -v durations="$durations" '
	BEGIN {
		while ((getline line < durations) > 0) {
			if (line ~ /^#/ || line == "") continue
			split(line, f, " ")
			weight[f[1]] = f[2]
		}
	}
	{ w = ($0 in weight) ? weight[$0] : 1; print w + 2, $0 }
' | sort -k1,1nr -k2,2 | awk -v shards="$shards" -v shard="$shard" '
	{
		best = 0
		for (i = 1; i < shards; i++) if (load[i] < load[best]) best = i
		load[best] += $1
		if (best == shard) print $2
	}
')

if [ -z "$selected" ]; then
	echo "shard $shard of $shards selected no packages" >&2
	exit 1
fi

if [ -n "$pkgs_file" ]; then
	grep -Fxf "$pkgs_file" <<<"$selected" || true
	exit 0
fi

echo "$selected"
