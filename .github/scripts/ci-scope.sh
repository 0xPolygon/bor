#!/usr/bin/env bash
# Prints CI_SCOPE=fast for a pull request whose base is develop right now, and
# CI_SCOPE=full otherwise. The base is read live rather than from the event
# payload, so re-running a pull request's run after it moves off develop
# (retarget.yml) runs the full suite under the same check names. If the base
# can't be read, it runs the full suite rather than fail the scope job, which
# would skip every full-suite job as passed.
#
# It also prints MERGE_SHA, the commit every job of the run checks out: the
# commit refs/pull/<PR>/merge points to now, so a re-run after a retarget tests
# the pull request merged into its new base. A re-run of failed jobs keeps this
# job's outputs, so it tests the same commit (and the same shard split) as the
# jobs that passed. The live merge commit is used only if it merges the head
# the event was for (PR_HEAD), so a run approved for one head never builds a
# head pushed later, and only if its base side is on the base read above, so a
# merge ref GitHub hasn't rebuilt since a retarget isn't taken. Otherwise, or if it can't be read, it's the event's own merge
# commit (GITHUB_SHA) on a first attempt. On a re-run that commit may predate a
# retarget, so it prints none and fails instead: the jobs then fail on checkout
# rather than pass on the old base. Empty outside pull requests.
# BASE_REF is the live base it read, empty if it couldn't.
# Env: PR (the pull request number, empty outside pull requests), PR_HEAD,
# GH_TOKEN, GITHUB_RUN_ATTEMPT.
set -euo pipefail
scope=full
merge=
base=
rc=0
if [ -n "${PR:-}" ]; then
	if ! base=$(gh api "repos/$GITHUB_REPOSITORY/pulls/$PR" --jq .base.ref); then
		echo "ci-scope: can't read the base of #$PR, running the full suite" >&2
		base=
	fi
	if [ "$base" = develop ]; then
		scope=fast
	fi
	merge=$GITHUB_SHA
	if ! live=$(git ls-remote origin "refs/pull/$PR/merge" | cut -f1) || [ -z "$live" ]; then
		echo "ci-scope: can't read refs/pull/$PR/merge, checking out the event's merge commit" >&2
	elif ! parents=$(gh api "repos/$GITHUB_REPOSITORY/commits/$live" --jq '[.parents[].sha] | join(" ")'); then
		echo "ci-scope: can't read the parents of $live, checking out the event's merge commit" >&2
	elif read -r merged_base head _ <<<"$parents" && [ "${head:-}" != "$PR_HEAD" ]; then
		echo "ci-scope: refs/pull/$PR/merge now merges ${head:-nothing}, not $PR_HEAD; checking out the event's merge commit" >&2
	# Right after a retarget GitHub may not have rebuilt the merge ref yet, so
	# its base side has to be on the current base too.
	elif ! rel=$(gh api "repos/$GITHUB_REPOSITORY/compare/$merged_base...$base" --jq .status 2>/dev/null) || { [ "$rel" != identical ] && [ "$rel" != ahead ]; }; then
		echo "ci-scope: refs/pull/$PR/merge merges into $merged_base, which isn't on ${base:-the base} (${rel:-unreadable}); checking out the event's merge commit" >&2
	else
		merge=$live
	fi
	if [ "$merge" != "${live:-}" ] && [ "${GITHUB_RUN_ATTEMPT:-1}" != 1 ]; then
		echo "::error::no verified merge commit for #$PR on this re-run, so it would test the event's old merge; push a commit or re-run once refs/pull/$PR/merge is up to date"
		merge=
		rc=1
	fi
fi
echo "CI_SCOPE=$scope"
echo "BASE_REF=${base:-}"
echo "MERGE_SHA=$merge"
exit $rc
