#!/usr/bin/env bash
# Prints the unit-test packages (everything but cmd/) that belong to shard
# SHARD of SHARDS. Packages go heaviest-first to the currently lightest shard
# (weights from build/test-durations.txt, plus a fixed per-package cost for
# build and startup), so every shard job computes the same split.
#
# Exits non-zero if package discovery fails or the shard comes out empty: go
# test given no packages would silently test only the repository root.
set -euo pipefail

shards=${1:?usage: test-shard.sh SHARDS SHARD}
shard=${2:?usage: test-shard.sh SHARDS SHARD}
durations=$(dirname "$0")/test-durations.txt

if ! [ "$shard" -ge 0 ] 2>/dev/null || ! [ "$shard" -lt "$shards" ]; then
	echo "invalid shard $shard of $shards" >&2
	exit 1
fi

all=$(go list ./...)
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

echo "$selected"
