#!/usr/bin/env bash
# Prints CI_SCOPE=fast for a pull request whose base is develop right now, and
# CI_SCOPE=full otherwise. The base is read live rather than from the event
# payload, so re-running a pull request's run after it moves off develop
# (retarget.yml) runs the full suite under the same check names. If the base
# can't be read, it runs the full suite rather than fail the scope job, which
# would skip every full-suite job as passed.
#
# It also prints MERGE_SHA, the commit refs/pull/<PR>/merge points to now, for
# every job of the run to check out. A re-run of failed jobs keeps this job's
# outputs, so it tests the same commit (and the same shard split) as the jobs
# that passed; a full re-run reads it again. Empty when it can't be read: the
# jobs then check out the live ref.
# Env: PR (the pull request number, empty outside pull requests), GH_TOKEN.
set -euo pipefail
scope=full
merge=
if [ -n "${PR:-}" ]; then
	if ! base=$(gh api "repos/$GITHUB_REPOSITORY/pulls/$PR" --jq .base.ref); then
		echo "ci-scope: can't read the base of #$PR, running the full suite" >&2
		base=
	fi
	if [ "$base" = develop ]; then
		scope=fast
	fi
	if ! merge=$(git ls-remote origin "refs/pull/$PR/merge" | cut -f1); then
		echo "ci-scope: can't read refs/pull/$PR/merge, jobs check out the live ref" >&2
		merge=
	fi
fi
echo "CI_SCOPE=$scope"
echo "MERGE_SHA=$merge"
