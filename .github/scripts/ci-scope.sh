#!/usr/bin/env bash
# Prints CI_SCOPE=fast for a pull request whose base is develop right now, and
# CI_SCOPE=full otherwise. The base is read live rather than from the event
# payload, so re-running a pull request's run after it moves off develop
# (retarget.yml) runs the full suite under the same check names.
# Env: PR (the pull request number, empty outside pull requests), GH_TOKEN.
set -euo pipefail
scope=full
if [ -n "${PR:-}" ]; then
	base=$(gh api "repos/$GITHUB_REPOSITORY/pulls/$PR" --jq .base.ref)
	if [ "$base" = develop ]; then
		scope=fast
	fi
fi
echo "CI_SCOPE=$scope"
