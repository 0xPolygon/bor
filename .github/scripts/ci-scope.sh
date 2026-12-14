#!/usr/bin/env bash
# Prints CI_SCOPE=fast for a pull request whose base is develop right now, and
# CI_SCOPE=full otherwise. The base is read live rather than from the event
# payload, so re-running a pull request's run after it moves off develop
# (retarget.yml) runs the full suite under the same check names. If the base
# can't be read, a first attempt runs the full suite rather than fail the scope
# job, which would skip every full-suite job as passed; a re-run retries the
# read for up to 5 minutes, then fails, since it can't tell whether it was
# retargeted (see MERGE_SHA below).
#
# It also prints MERGE_SHA, the commit every job of the run checks out: the
# commit refs/pull/<PR>/merge points to now, so a re-run after a retarget tests
# the pull request merged into its new base. A re-run of failed jobs keeps this
# job's outputs, so it tests the same commit (and the same shard split) as the
# jobs that passed. The live merge commit is used only once it is verified:
# GitHub has rebuilt it for the current base (mergeable, and it is the pull
# request's merge_commit_sha), its base side is on that base, and it merges the
# head the event was for (PR_HEAD), so a run approved for one head never builds
# a head pushed later. Otherwise it's the event's own merge commit (GITHUB_SHA)
# on a first attempt, or on a re-run whose base is still the event's
# (GITHUB_BASE_REF). A first attempt that falls back to it after a retarget
# runs the full suite, since that commit merges with the old base. On a re-run
# after a retarget that commit is on the old base, so it prints none and fails
# instead: the jobs then fail on checkout rather than pass on the old base. Empty outside pull requests.
# BASE_REF is the live base it read, empty if it couldn't.
# Only name=value lines go to stdout, which callers append to GITHUB_OUTPUT.
# Env: PR (the pull request number, empty outside pull requests), PR_HEAD,
# GH_TOKEN, GITHUB_RUN_ATTEMPT, GITHUB_BASE_REF.
set -euo pipefail

# verify_live sets live to refs/pull/$PR/merge and succeeds only if it can be
# trusted for this run; otherwise it prints why to stderr.
verify_live() {
	live=$(git ls-remote origin "refs/pull/$PR/merge" | cut -f1) || live=
	if [ -z "$live" ]; then
		echo "ci-scope: can't read refs/pull/$PR/merge" >&2
		return 1
	fi
	# Right after a retarget GitHub may not have rebuilt the merge ref yet, and
	# it never does while the pull request conflicts with the new base.
	if [ "$mergeable" != true ] || [ "$live" != "$expected" ]; then
		echo "ci-scope: refs/pull/$PR/merge ($live) isn't GitHub's merge for ${base:-the base} yet (mergeable=${mergeable:-unreadable}, merge_commit_sha=${expected:-none})" >&2
		return 1
	fi
	local parents merged_base head rel
	if ! parents=$(gh api "repos/$GITHUB_REPOSITORY/commits/$live" --jq '[.parents[].sha] | join(" ")'); then
		echo "ci-scope: can't read the parents of $live" >&2
		return 1
	fi
	read -r merged_base head _ <<<"$parents"
	if [ "${head:-}" != "$PR_HEAD" ]; then
		echo "ci-scope: refs/pull/$PR/merge now merges ${head:-nothing}, not $PR_HEAD" >&2
		return 1
	fi
	if ! rel=$(gh api "repos/$GITHUB_REPOSITORY/compare/$merged_base...$base" --jq .status 2>/dev/null) || { [ "$rel" != identical ] && [ "$rel" != ahead ]; }; then
		echo "ci-scope: refs/pull/$PR/merge merges into $merged_base, which isn't on ${base:-the base} (${rel:-unreadable})" >&2
		return 1
	fi
}

read_pr() {
	local pr
	if ! pr=$(gh api "repos/$GITHUB_REPOSITORY/pulls/$PR" --jq '[.base.ref, (.mergeable | tostring), (.merge_commit_sha // "")] | join(" ")'); then
		echo "ci-scope: can't read #$PR, running the full suite" >&2
		pr=
	fi
	read -r base mergeable expected _ <<<"$pr"
}

scope=full
merge=
base=
rc=0
if [ -n "${PR:-}" ]; then
	read_pr
	# GitHub computes mergeability lazily and reports null until it's done, often
	# right after the base moves, and a re-run can't fall back without the base,
	# so a re-run retries both; a first attempt needs neither.
	if [ "${GITHUB_RUN_ATTEMPT:-1}" != 1 ]; then
		for _ in $(seq 30); do
			[ -z "${base:-}" ] || [ "$mergeable" = null ] || break
			sleep 10
			read_pr
		done
	fi
	if [ "${base:-}" = develop ]; then
		scope=fast
	fi
	if verify_live; then
		merge=$live
	elif [ "${GITHUB_RUN_ATTEMPT:-1}" = 1 ]; then
		echo "ci-scope: checking out the event's merge commit" >&2
		merge=$GITHUB_SHA
		# That commit is on the event's base. If the pull request has moved
		# since, a fast gate would pass a merge with the old base, and
		# retarget.yml re-runs nothing on a move to develop.
		if [ -n "${base:-}" ] && [ "$base" != "${GITHUB_BASE_REF:-}" ]; then
			echo "::warning::the base is now $base but this run tests the merge with ${GITHUB_BASE_REF:-the old base}; running the full suite, push a commit to test against $base" >&2
			scope=full
		fi
	elif [ -n "${base:-}" ] && [ "$base" = "${GITHUB_BASE_REF:-}" ]; then
		# The base hasn't changed since the event, so its merge commit is still
		# on the right branch, as on any re-run before retargets were handled.
		echo "ci-scope: the base is still $base, checking out the event's merge commit" >&2
		merge=$GITHUB_SHA
	else
		echo "::error::no verified merge commit for #$PR on this re-run, so it would test the event's old merge; push a commit or re-run once refs/pull/$PR/merge is up to date" >&2
		rc=1
	fi
fi
echo "CI_SCOPE=$scope"
echo "BASE_REF=${base:-}"
echo "MERGE_SHA=$merge"
exit $rc
