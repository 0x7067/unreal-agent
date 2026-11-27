# unreal-agent-runner

Run an AI agent from a prompt or JSON request. It writes events to stdout as
JSONL and exits when the task finishes.

Install the prebuilt runner and TUI with Homebrew:

```sh
brew install unreallabsai/tap/unreal-agent
```

Or install with Go 1.27+:

```sh
go install github.com/unreallabsai/unreal-agent/cmd/unreal-agent-runner@latest
```

Set an OpenAI API key and run a prompt in the current directory:

```sh
export OPENAI_API_KEY="..."
unreal-agent-runner -p 'Inspect this project and explain how to run its tests.'
```

Or run from source at the repository root:

```sh
go run ./cmd/unreal-agent-runner -p 'Inspect this project and explain how to run its tests.'
```

Choose a workspace and save the output:

```sh
unreal-agent-runner -workspace ./my-project -p 'Summarize this project.' > run.jsonl
```

Sessions: `${XDG_STATE_HOME:-$HOME/.local/state}/unreal-agent/sessions`
(override with `-session-directory`).

You can also pass a JSON request as an argument or through stdin:

```sh
unreal-agent-runner '{"prompt":"Summarize this project."}'
unreal-agent-runner < request.json
```

OpenAI is the default provider. Set `UNREAL_HARNESS_LLM_PROVIDER` to `openai`,
`openai-codex`, `anthropic`, `opencode-go`, `openrouter`, `fireworks`, `home-llama`, or `ollama`, and
`UNREAL_HARNESS_LLM_MODEL` to choose a model.

For OpenCode Go, set `OPENCODE_API_KEY` to a Console key covered by your Go
subscription. The default model is `gpt-6-luna`.

```sh
UNREAL_HARNESS_LLM_PROVIDER=opencode-go unreal-agent-runner -p 'Summarize this project.'
unreal-agent-tui -provider opencode-go
```

The built-in OpenCode Go and OpenRouter model lists and shared model compaction
thresholds follow the [Mainplane catalog](https://dl.mainplane.ai/catalog/v1.json),
with Qwen served through Home Llama.
Context windows come from the underlying providers. OpenCode Go uses the
[translated Responses endpoint](https://opencode.ai/docs/console/harnesses#base-urls).

For local Qwen, connect to the Tailnet and set `HOME_VLLM_API_KEY` to your
llama-swap token. `home-llama` defaults to `qwen3.8-pi-cuda` at
`http://100.64.0.2/v1`. Both local Qwen entries use text-only Chat Completions
with thinking disabled. Select `qwen3.8-pi` explicitly to use the vLLM worker.

```sh
UNREAL_HARNESS_LLM_PROVIDER=home-llama unreal-agent-runner -p 'Summarize this project.'
unreal-agent-tui -provider home-llama
```

Local Qwen reuses matching token prefixes in the serving process. It reports
cache hits in `usage.prompt_tokens_details.cached_tokens`. Switching workers
on the shared GPU unloads the active worker and its cache.

Cloud prompt caching uses a stable session key. The OpenAI API requests 30-minute
implicit caching on supported models. Anthropic and Claude through OpenRouter
use a one-hour TTL. Set `ANTHROPIC_CACHE_TTL=5m` to use five minutes on the
direct Anthropic API.

Run `unreal-agent-runner -h` for options and the JSON request fields.

## ACP (Agent Client Protocol)

Run Unreal Agent as an [Agent Client Protocol](https://agentclientprotocol.com/) (ACP v1) JSON-RPC 2.0 server over stdio:

```sh
unreal-agent-runner acp
```

By default, `unreal-agent-runner acp` discovers locally configured providers (including `.env` in each session's workspace) and exposes their models as `<provider>/<model>` (for example, `openai/gpt-6-astra`, `openai-codex/gpt-6.1-sol`, `home-llama/qwen3.8-pi-cuda`), alongside `thought_level` and `mode` (`full` / `ask`) selectors. Pass `-provider <name>` to pin a single provider with bare model IDs.

ACP features:
- Real-time token and reasoning delta streaming (`agent_message_chunk`, `agent_thought_chunk`).
- Stdio and Streamable HTTP MCP server bridging (`mcpServers` in `session/new`, `load`, `resume`, and `fork`).
- Async DAG orchestration enabled by default (`-dag=true`) with live `plan` updates.
- Multi-root skill discovery across project (`.harness/skills`, `.agents/skills`, `.claude/skills`) and user (`~/.harness/skills`, `~/.agents/skills`) roots.
- Session lifecycle (`session/list`, `session/load`, `session/resume`, `session/fork`, `session/close`, `session/delete`, `session/set_title`) and the `/status` command.

Register it in BB's `provider-acp` plugin with:

```sh
bb plugin config provider-acp set customAgents '[{"id":"unreal-agent","displayName":"Unreal Agent","command":"unreal-agent-runner","args":["acp"],"nativeSkillRoots":{"user":[".harness/skills",".agents/skills"],"project":[".harness/skills",".agents/skills",".claude/skills"]}}]'
```

Run `unreal-agent-runner acp -h` for all ACP flags.

## Docker

The `unrea1labs/unreal-agent` image supports Linux on AMD64 and ARM64. Run it
with a project mounted as the workspace:

```sh
docker run --rm -i --user "$(id -u):$(id -g)" \
  -e OPENAI_API_KEY -v "$PWD:/workspace" \
  -v unreal-agent-state:/state \
  unrea1labs/unreal-agent:latest -p 'Summarize this project.'
```

Each release also publishes its Git tag (for example, `v0.1.0`) for version pinning.
