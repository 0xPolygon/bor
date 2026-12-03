#!/usr/bin/env bash
# Prints CI_SCOPE=fast for a pull request whose base is develop right now, and
# CI_SCOPE=full otherwise. The base is read live rather than from the event
# payload, so re-running a pull request's run after it moves off develop
# (retarget.yml) runs the full suite under the same check names. If the base
# can't be read, it runs the full suite rather than fail the scope job, which
# would skip every full-suite job as passed.
# Env: PR (the pull request number, empty outside pull requests), GH_TOKEN.
set -euo pipefail
scope=full
if [ -n "${PR:-}" ]; then
	if ! base=$(gh api "repos/$GITHUB_REPOSITORY/pulls/$PR" --jq .base.ref); then
		echo "ci-scope: can't read the base of #$PR, running the full suite" >&2
		base=
	fi
	if [ "$base" = develop ]; then
		scope=fast
	fi
fi
echo "CI_SCOPE=$scope"
