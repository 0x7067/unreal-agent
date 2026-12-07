#!/usr/bin/env bash
# Fail when a committed generated file is not what this tree would regenerate.
#
# patches/*.patch is a pure function of script/upstream-pin and HEAD.
# tools/formal/models/coverage.json is a pure function of the Go sources and
# the classifications already recorded in the ledger. Neither file may carry
# a commit hash, a date, an author, or an abbreviated blob id.
set -euo pipefail

root=$(git rev-parse --show-toplevel)
cd "$root"

die() { printf 'check-generated: %s\n' "$*" >&2; exit 1; }

if ! git diff --quiet || ! git diff --cached --quiet; then
	die "working tree has staged or unstaged changes; commit them first"
fi

python3 tools/formal/models/check_coverage.py --refresh
if ! git diff --quiet -- tools/formal/models/coverage.json; then
	git diff --stat -- tools/formal/models/coverage.json >&2
	die "coverage.json drifted. Run: python3 tools/formal/models/check_coverage.py --refresh"
fi

FORK_REF=HEAD script/refresh-patches.sh
if ! git diff --quiet -- patches; then
	git diff --stat -- patches >&2
	die "patches drifted. Run: FORK_REF=HEAD script/refresh-patches.sh"
fi

printf 'check-generated: patches and coverage.json match HEAD\n'
