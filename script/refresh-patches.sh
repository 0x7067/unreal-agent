#!/usr/bin/env bash
# Regenerate patches/ from the fork tree.
#
# Invariant enforced by script/verify-upstream.sh:
#   apply(script/upstream-pin, patches/*.patch) == FORK_REF (ignoring patches/)
#
# The series is a pure function of that pair. Regenerating an unchanged
# FORK_REF rewrites each patches/*.patch byte-for-byte: pinned author and
# date, no hooks, and format-patch options that ignore local git config.
# Text diffs omit index lines. Binary diffs keep full blob ids, because
# git apply rejects a binary delta that has none.
#
# The series is ordered and split into buckets so that a rebase conflict is
# isolated to the bucket that owns the file. Add changed paths to a bucket here
# when you add new work; the script refuses to run if any changed path is not
# assigned to a bucket.
set -euo pipefail

root=$(git rev-parse --show-toplevel)
cd "$root"

# Resolved to a commit now. Inside the pin worktree, HEAD is the pin, not the fork.
requested_ref=${FORK_REF:-HEAD}
FORK_REF=$(git rev-parse --verify "${requested_ref}^{commit}") || {
	printf 'refresh-patches: fork ref %s does not exist\n' "$requested_ref" >&2
	exit 1
}

die() { printf 'refresh-patches: %s\n' "$*" >&2; exit 1; }

# Text diffs do not need index lines, and abbreviated blob ids grow with the
# object store. A binary delta is not a patch git apply will accept without
# the index line, so those lines stay. --full-index makes them 40 hex digits.
strip_text_index_lines() {
	awk '
		function is_index(line) {
			return line ~ /^index [0-9a-f][0-9a-f]*\.\.[0-9a-f][0-9a-f]*/
		}
		NR == 1 { prev = $0; next }
		{
			if (is_index(prev) && $0 !~ /^GIT binary patch$/)
				prev = $0
			else {
				print prev
				prev = $0
			}
		}
		END { if (NR) print prev }
	'
}

# Command-line -c wins over repo config. Ambient GIT_CONFIG_* injections do not.
without_injected_config() {
	local n=${GIT_CONFIG_COUNT:-0} i=0 args=()
	if [ "$n" -gt 0 ]; then
		args+=(-u GIT_CONFIG_COUNT)
		while [ "$i" -lt "$n" ]; do
			args+=(-u "GIT_CONFIG_KEY_$i" -u "GIT_CONFIG_VALUE_$i")
			i=$((i + 1))
		done
	fi
	env "${args[@]}" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null "$@"
}

pin=$(tr -d '[:space:]' < script/upstream-pin)
[ -n "$pin" ] || die "script/upstream-pin is empty"
git cat-file -e "${pin}^{commit}" 2>/dev/null ||
	die "pinned commit $pin is not in this repository; run: git fetch upstream --tags"

if ! git diff --quiet || ! git diff --cached --quiet; then
	die "working tree has staged or unstaged changes; commit them first"
fi

# Ordered buckets. Paths must be disjoint. patches/ is deliberately absent:
# the series cannot contain itself.
bucket_names=(
	0001-formal-models
	0002-review-product
	0003-dag-engine
	0004-tui
	0005-build-integration
	0006-agent-skills
	0007-fork-maintenance
	0008-provider-catalogs
	0009-acp-server
	0010-bb-plugin
)
bucket_paths=(
	"tools/formal LAWS.bend PROOF.bend"
	"cmd/internal/review cmd/internal/reviewcli review cmd/internal/providers/selection.go cmd/internal/providers/selection_test.go tools/review-canary .claude/skills/verify-unreal-review"
	"cmd/internal/dag"
	"cmd/unreal-agent-tui"
	"Makefile .goreleaser.yaml .github .golangci.yml .gitattributes .dockerignore Dockerfile .gitignore cmd/unreal-agent-runner"
	".claude/skills/verify-unreal-agent-tui"
	"script"
	"LICENSE cmd/internal/agentrunner/providers_test.go cmd/internal/providers/providers.go cmd/internal/providers/providers_test.go cmd/internal/providers/opencodego_test.go harness/settings/default_settings.json harness/settings/settings_test.go harness/llm/clients/homellama harness/llm/clients/openai harness/llm/clients/opencodego harness/llm/clients/openrouter harness/llm/responsesapi/adapter.go"
	"cmd/internal/acpcli harness/llm/stream.go harness/llm/stream_test.go harness/llm/responsesapi/stream.go harness/llm/responsesapi/stream_test.go harness/llm/responsesapi/stream_items_test.go harness/llm/responsesapi/stream_delta_test.go harness/llm/messagesapi/stream.go harness/llm/messagesapi/stream_test.go harness/llm/messagesapi/fallback_test.go harness/llm/messagesapi/exchange.go harness/llm/messagesapi/block_content_builder.go harness/llm/messagesapi/stream_delta_test.go"
	"bb-plugin"
)

message_for() {
	case "$1" in
	0001-formal-models)
		printf '%s\n\n%s\n' \
			"formal: add Bend models, source-linked contracts, and proof tooling" \
			"Adds the Bend/TLA/Lean model tree together with the Python drivers that gate the restricted Go predicates and generated API enums. Additive: no upstream file is touched."
		;;
	0002-review-product)
		printf '%s\n\n%s\n' \
			"review: add the automated code review pipeline" \
			"Adds the review command (diff acquisition, planning, focused/planned strategies, findings, GitHub rendering) plus its offline and live canaries. Depends only on upstream public packages plus the fork's own provider selection."
		;;
	0003-dag-engine)
		printf '%s\n\n%s\n' \
			"dag: add async-first DAG task decomposition engine" \
			"Adds the pure DAG reducer, git worktree isolation with auto-apply, agent/shell node executors, async supervisor runtime, and RemoteJobHandler/Registry wrapper. Additive: no upstream harness file is touched."
		;;
	0004-tui)
		printf '%s\n\n%s\n' \
			"tui: add /review and /dag integration and presentation improvements" \
			"Declared soft-fork: modifies upstream TUI files (command picker, review command, live DAG panel/controls, tool details, scroll coalescing, terminal-text sanitizers). Conflicts here are expected on upstream sync; git rerere is recommended."
		;;
	0005-build-integration)
		printf '%s\n\n%s\n' \
			"build: integrate the review command and fork release" \
			"Seven lines in the runner entry point dispatch the review subcommand, plus the fork's Makefile targets, release configuration, CI jobs, Dockerfile and lint config."
		;;
	0006-agent-skills)
		printf '%s\n\n%s\n' \
			"agent skills: add TUI verification scripts" \
			"Adds the agent-facing scripts used to drive and inspect the TUI during verification."
		;;
	0007-fork-maintenance)
		printf '%s\n\n%s\n' \
			"maintenance: add upstream patch series tooling" \
			"Pins the upstream base and adds the scripts that refresh, verify and rebase the fork delta. Applying the series reproduces the fork tree; CI enforces that invariant."
		;;
	0008-provider-catalogs)
		printf '%s\n\n%s\n' \
			"providers: refresh model catalogs and prompt caching" \
			"Adds OpenCode Go and local Qwen, and ports the applicable Mainplane model catalog and cache settings."
		;;
	0009-acp-server)
		printf '%s\n\n%s\n' \
			"acp: add ACP v1 JSON-RPC server subcommand" \
			"Adds the Agent Client Protocol (ACP) v1 stdio server under cmd/internal/acpcli and exposes it via unreal-agent-runner acp."
		;;
	0010-bb-plugin)
		printf '%s\n\n%s\n' \
			"bb-plugin: add BB provider plugin with Unreal Labs icon" \
			"Adds a self-contained BB ACP provider plugin in bb-plugin/ registering acp-unreal-agent with the monochrome Unreal Labs SVG icon."
		;;
	*) die "no commit message for bucket $1" ;;
	esac
}

# Refuse to silently drop changed paths that belong to no bucket.
all_paths=$(git diff --name-only "${pin}..${FORK_REF}" | LC_ALL=C sort -u | grep -v '^patches/' || true)
bucketed=$(
	for paths in "${bucket_paths[@]}"; do
		# shellcheck disable=SC2086 # intentional path splitting
		git diff --name-only "${pin}..${FORK_REF}" -- $paths
	done | LC_ALL=C sort -u
)
leftover=$(LC_ALL=C comm -23 <(printf '%s\n' "$all_paths") <(printf '%s\n' "$bucketed") | sed '/^$/d')
if [ -n "$leftover" ]; then
	printf 'refresh-patches: these changed paths are not assigned to any bucket:\n%s\n' "$leftover" >&2
	die "add them to bucket_paths in script/refresh-patches.sh and document them in patches/README.md"
fi

tmp=$(mktemp -d)
cleanup() {
	git worktree remove --force "$tmp/tree" >/dev/null 2>&1 || true
	rm -rf "$tmp"
}
trap cleanup EXIT
git worktree prune
git worktree add --detach "$tmp/tree" "$pin" >/dev/null

# Fixed to the pinned base so repeated refreshes are byte-stable.
date=$(git show -s --format=%cI "$pin")
mkdir -p "$root/patches" "$tmp/hooks"
rm -f "$root/patches"/*.patch

(
	cd "$tmp/tree"
	for i in "${!bucket_names[@]}"; do
		name=${bucket_names[$i]}
		paths=${bucket_paths[$i]}

		# Files the fork deleted relative to upstream.
		while IFS= read -r f; do
			[ -n "$f" ] && git rm -q -f --ignore-unmatch -- "$f"
		done < <(git -C "$root" diff --name-only --diff-filter=D "${pin}..${FORK_REF}" -- $paths)

		if [ -z "$(git -C "$root" ls-tree -r --name-only "$FORK_REF" -- $paths)" ]; then
			die "bucket $name matches no files at $FORK_REF"
		fi
		# shellcheck disable=SC2086 # intentional path splitting
		git checkout "$FORK_REF" -- $paths
		git add -A
		if git diff --cached --quiet; then
			printf 'refresh-patches: bucket %s is empty, skipping\n' "$name" >&2
			continue
		fi
		message_for "$name" >"$tmp/message"
		# --no-verify does not skip prepare-commit-msg, which would append a
		# machine-specific trailer and change every patch. The empty hooks
		# path is the whole disable. Identity and the diff algorithm are pinned
		# so a local user.name or diff.algorithm cannot move hunk line numbers.
		LC_ALL=C \
			GIT_AUTHOR_NAME=unreal-agent \
			GIT_AUTHOR_EMAIL=fork@unreal-agent.invalid \
			GIT_COMMITTER_NAME=unreal-agent \
			GIT_COMMITTER_EMAIL=fork@unreal-agent.invalid \
			GIT_AUTHOR_DATE="$date" \
			GIT_COMMITTER_DATE="$date" \
			git -c core.hooksPath="$tmp/hooks" -c commit.gpgsign=false \
			commit -q --no-verify --no-gpg-sign -F "$tmp/message"
		# -c overrides repo and global config. Clearing GIT_CONFIG_* drops
		# ambient injections (this environment sets core.quotePath that way).
		# --no-signoff is required: format.signOff appends the current
		# committer and --no-signature does not disable it.
		without_injected_config LC_ALL=C git \
			-c diff.algorithm=myers \
			-c diff.context=3 \
			-c diff.renames=false \
			-c diff.mnemonicPrefix=false \
			-c diff.noprefix=false \
			-c diff.suppressBlankEmpty=false \
			-c diff.indentHeuristic=true \
			-c diff.srcPrefix=a/ \
			-c diff.dstPrefix=b/ \
			-c diff.external= \
			-c core.quotePath=false \
			-c format.signOff=false \
			-c format.subjectPrefix=PATCH \
			-c format.numbered=false \
			-c format.from=false \
			-c format.notes= \
			-c format.encodeEmailHeaders=false \
			-c format.useAutoBase=false \
			-c format.signature= \
			format-patch -1 HEAD --stdout --full-index \
			--no-signature --zero-commit --no-base \
			--no-signoff --no-numbered --subject-prefix=PATCH \
			--no-force-in-body-from \
			| strip_text_index_lines >"$root/patches/$name.patch"
	done
)

printf 'refresh-patches: wrote %s patch file(s) from %s (%s)\n' "$(ls -1 "$root/patches"/*.patch 2>/dev/null | wc -l | tr -d ' ')" "$requested_ref" "$FORK_REF"
