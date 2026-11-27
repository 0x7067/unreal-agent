Run BB threads backed by `unreal-agent-runner acp` with the Unreal Labs brand icon.

## What you get

- Registers the `acp-unreal-agent` (`Unreal Agent`) ACP v1 provider across enrolled machines.
- Ships the monochrome Unreal Labs icon mask for light and dark BB themes.
- Exposes multi-provider model selection, reasoning effort levels, permission modes (`full` / `ask`), live DAG plan updates, and workspace/user skills under `.harness/skills`, `.agents/skills`, and `.claude/skills`.

## Requirements

- Install `unreal-agent-runner` (from [the repository](https://github.com/0x7067/unreal-agent)) on `PATH` on each target machine, with local LLM credentials configured (for example `~/.codex/auth.json` or provider API key environment variables).
