#!/usr/bin/env bash
# Prints the packages read on stdin that belong to shard SHARD of SHARDS.
# Packages go heaviest-first to the currently lightest shard (weights from
# build/test-durations.txt, plus a fixed per-package cost for build and
# startup), so every shard job computes the same split.
set -euo pipefail

shards=${1:?usage: test-shard.sh SHARDS SHARD}
shard=${2:?usage: test-shard.sh SHARDS SHARD}
durations=$(dirname "$0")/test-durations.txt

awk -v durations="$durations" '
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
'
