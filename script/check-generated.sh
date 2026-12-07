#!/usr/bin/env bash
# Fail when a committed generated file is not what this tree would regenerate.
#
# patches/*.patch is a pure function of script/upstream-pin and HEAD.
# tools/formal/models/coverage.json is a pure function of the Go sources and
# the classifications already recorded in the ledger. Neither file may carry
# a commit hash, a date, or an author. git diff ignores untracked files, so
# a missing patch that regeneration creates would otherwise pass.
set -euo pipefail

root=$(git rev-parse --show-toplevel)
cd "$root"

die() { printf 'check-generated: %s\n' "$*" >&2; exit 1; }

if ! git diff --quiet || ! git diff --cached --quiet; then
	die "working tree has staged or unstaged changes; commit them first"
fi

python3 tools/formal/models/check_coverage.py --refresh
coverage_drift=$(git status --porcelain -- tools/formal/models/coverage.json)
if [ -n "$coverage_drift" ]; then
	printf '%s\n' "$coverage_drift" >&2
	die "coverage.json drifted. Run: python3 tools/formal/models/check_coverage.py --refresh"
fi

FORK_REF=HEAD script/refresh-patches.sh
patches_drift=$(git status --porcelain -- patches)
if [ -n "$patches_drift" ]; then
	printf '%s\n' "$patches_drift" >&2
	die "patches drifted. Run: FORK_REF=HEAD script/refresh-patches.sh"
fi

printf 'check-generated: patches and coverage.json match HEAD\n'
