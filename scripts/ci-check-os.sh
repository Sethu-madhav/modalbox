#!/usr/bin/env bash
# Prints, as a JSON list, the systems on which CI runs `make check`.
#
# macOS runners are scarce: a job can wait 15 minutes for one and then fail
# without having started. So a merge to master skips macOS, but only if exactly
# these files have already passed there in the pull request. If that is not
# certain, it runs.
set -uo pipefail

all='["ubuntu-latest","macos-latest"]'
run_all() {
  echo "macOS runs: $1" >&2
  echo "$all"
  exit 0
}

[ "${GITHUB_EVENT_NAME:-}" = push ] || run_all "not a push"
pr="$(git rev-parse --verify --quiet 'HEAD^2')" || run_all "not a merge"
git rev-parse --verify --quiet 'HEAD^3' >/dev/null && run_all "more than two parents"

# The branch contained all of master, so what the pull request tested, its merge
# with master, was the branch itself, and that is what was merged.
git merge-base --is-ancestor 'HEAD^1' "$pr" || run_all "master had commits that the branch did not"
[ "$(git rev-parse 'HEAD^{tree}')" = "$(git rev-parse "$pr^{tree}")" ] || run_all "the merge changed files"

# Pull requests can use a cache only if a run on master saved it, and a new
# go.sum needs a new one.
git diff --quiet 'HEAD^1' HEAD -- go.mod go.sum || run_all "go.mod or go.sum changed, so the cache has to be saved"

passed="$(gh api "repos/$GITHUB_REPOSITORY/commits/$pr/check-runs?filter=latest&per_page=100" --jq \
  '[.check_runs[] | select(.name == "check (macos-latest)" and .app.slug == "github-actions")] | length > 0 and all(.conclusion == "success")')" ||
  run_all "the checks of $pr could not be read"
[ "$passed" = true ] || run_all "$pr has not passed on macOS"

echo "macOS is skipped: the same files passed there as $pr" >&2
echo '["ubuntu-latest"]'
