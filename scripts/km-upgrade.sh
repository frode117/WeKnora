#!/usr/bin/env bash
# Rehearse an upstream upgrade in a separate worktree so the working directory
# that runs the dev server is never touched. See docs/ext/branching.md.
#
# Usage: scripts/km-upgrade.sh [ref]     (default: upstream/main; e.g. v0.9.2)
set -euo pipefail

BASE="${KM_BASE:-feat/km-ext}"
TARGET="${1:-upstream/main}"
cd "$(git rev-parse --show-toplevel)"

git fetch upstream --tags
git rev-parse --verify -q "$TARGET^{commit}" >/dev/null || { echo "unknown ref: $TARGET"; exit 1; }
git rev-parse --verify -q "$BASE^{commit}" >/dev/null || { echo "unknown base branch: $BASE"; exit 1; }

if git merge-base --is-ancestor "$TARGET" "$BASE"; then
  echo "$BASE already contains $TARGET, nothing to do."
  exit 0
fi

name="km/upgrade-$(echo "$TARGET" | tr '/' '-')"
dir="$(dirname "$PWD")/WeKnora-km-upgrade"
[ -e "$dir" ] && { echo "worktree $dir already exists; remove it first: git worktree remove $dir"; exit 1; }
git rev-parse --verify -q "$name" >/dev/null && { echo "branch $name already exists; delete it first: git branch -D $name"; exit 1; }

tag="km-base-$(date +%Y%m%d-%H%M%S)"
git tag "$tag" "$BASE"
echo "backup tag: $tag -> $(git rev-parse --short "$BASE")"

git worktree add -b "$name" "$dir" "$BASE"
cd "$dir"

if ! git merge --no-ff "$TARGET" -m "merge: $TARGET into $BASE"; then
  echo
  echo "CONFLICTS in $dir. Files:"
  git diff --name-only --diff-filter=U
  echo "Keep upstream content, then re-apply the lines listed in docs/ext/upstream-touchpoints.md."
  echo "Then: git add -A && git commit && scripts/km-verify.sh"
  exit 2
fi

echo "merged cleanly, verifying..."
./scripts/km-verify.sh

cat <<MSG

Upgrade branch $name verified in $dir.
To adopt it (stop the dev backend first; back up the dev database, migrations are one-way):
  git switch $BASE && git merge --no-ff $name
  git worktree remove $dir && git branch -d $name
To discard it:
  git worktree remove --force $dir && git branch -D $name && git tag -d $tag
MSG
