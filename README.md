# claude-code-bridge

An **OpenAI-compatible HTTP bridge to the [Claude Code](https://www.anthropic.com/claude-code) CLI.**

Point any OpenAI Chat Completions client at this server and your prompts are
answered by Claude Code — with its full agentic tool loop — behind a standard
`/v1/chat/completions` endpoint. No API keys to wire up: the bridge uses whatever
account the `claude` CLI is already logged into on your machine.

![claude-code-bridge architecture](docs/architecture.svg)

## Why

Lots of tools already speak the OpenAI Chat Completions protocol. Claude Code does
not — it is an agent runtime with its own tool loop, sessions and permissions.
This bridge adapts one to the other, so any OpenAI-compatible client can use Claude
Code as its model, including an optional **code mode** where the CLI writes and runs
a script and the resulting calls are replayed to your client as OpenAI `tool_calls`.

## Features

- **Drop-in OpenAI endpoint** — `POST /v1/chat/completions`, `GET /v1/models`, `GET /health`.
- **Uses your existing Claude Code login** — no API key plumbing; the placeholder
  `Authorization` header is not checked.
- **Model selection** — `claude-code` (CLI default) or `opus` / `sonnet` / `haiku`
  / a full model ID, chosen per request.
- **Code mode** (`-code-mode`) — for tool-bearing requests the CLI writes and runs a
  script against generated stubs; recorded calls come back as `tool_calls`.
- **Session reuse** — one CLI session per conversation (`--resume`) to warm the
  prompt cache and send only new messages.
- **Account pool** — round-robin + failover across several `CLAUDE_CONFIG_DIR`
  logins with `-pool`.
- **Zero dependencies** — pure Go standard library.

## Prerequisites

1. **Claude Code CLI** installed and logged in. Verify with:
   ```bash
   claude --version
   ```
   If `claude` is not on your `PATH`, pass its full path with `-binary`.
2. **Go 1.26+** to build from source (only needed to produce the binary).
3. **Python 3** on your `PATH` (only needed for code mode).

## Quick start

```bash
# 1. Clone and build
git clone https://github.com/vignesh-user/claude-code-bridge.git
cd claude-code-bridge
go build -o bridge ./cmd/bridge        # produces ./bridge (bridge.exe on Windows)

# 2. Run (code mode on, default model opus)
./bridge -code-mode

# 3. In another terminal, test it
curl http://localhost:9898/health
curl http://localhost:9898/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-code","messages":[{"role":"user","content":"Reply with: BRIDGE OK"}],"stream":false}'
```

Prefer a one-command launcher? Use the scripts in [`scripts/`](scripts/):

```powershell
# Windows (PowerShell): build + start on 0.0.0.0:9898, model opus, effort high
powershell -ExecutionPolicy Bypass -File .\scripts\start-bridge.ps1 -Build
```

```bash
# macOS / Linux
./scripts/start-bridge.sh --build
```

## Connecting a client

Configure your OpenAI-compatible client with:

| Setting   | Value                               |
|-----------|-------------------------------------|
| Base URL  | `http://localhost:9898/v1`          |
| Model     | `claude-code` (or `opus`/`sonnet`/`haiku`) |
| API key   | any non-empty string (not checked)  |
| Streaming | **off** (see Limitations)           |

**Network access.** The bridge listens on `0.0.0.0`, so other machines can reach it at
`http://<this-machine-ip>:9898/v1`. It does not check the API key: anyone who can
reach the port can use your Claude login and, in code mode, run Python on this
machine. Restrict the port with a firewall, or pass `-addr 127.0.0.1:9898` for
local-only access.

**Client running in Docker?** Containers can't reach the host on `localhost`. Use
`http://host.docker.internal:9898/v1` as the base URL (on Linux, run the container
with `--add-host=host.docker.internal:host-gateway`).

## Using it with ARTEX

[ARTEX](https://github.com/BaaRai/ARTEX) is a self-hosted, LLM-driven penetration
testing platform that talks to any OpenAI-compatible endpoint. Point it at this
bridge and **Claude Code becomes ARTEX's reasoning engine** — planning intents,
dispatching workers and recording findings — while ARTEX stays the orchestrator
and enforcement point (scope gate, approvals, recording proxy). Pair it with
`-code-mode` so a whole round of ARTEX tool calls is produced by one script.

**Step 1 — start the bridge** on the host, next to a signed-in Claude Code CLI:

```powershell
# Windows
powershell -ExecutionPolicy Bypass -File .\scripts\start-bridge.ps1 -Build -CodeModel opus -Effort high
```
```bash
# macOS / Linux
./scripts/start-bridge.sh --build --code-model opus --effort high
```

**Step 2 — add an LLM profile in ARTEX.** In the console, go to **System → LLM**
and click **Create**, then fill the new model profile:

| Field     | Value                                        |
|-----------|----------------------------------------------|
| Name      | `Claude Code (bridge)` (anything)            |
| Format    | **OpenAI (Chat Completions)**                |
| Model     | `claude-code`                                |
| Base URL  | `http://host.docker.internal:9898/v1`        |
| API Key   | any non-empty string (the bridge ignores it) |

ARTEX runs in Docker, so it reaches the bridge on the host via
`host.docker.internal` (on Linux, start the container with
`--add-host=host.docker.internal:host-gateway`).

> **About the API Key field — no real key is needed.** The bridge does **not**
> validate the `Authorization` header; it authenticates to Anthropic through the
> account your local `claude` CLI is already logged into. ARTEX's form just
> requires the field to be non-empty, so type any placeholder — for example
> `local`, `none`, or `sk-not-used`. Never paste a real OpenAI or Anthropic API
> key here; it would be stored and sent, and the bridge ignores it anyway.

![Add the bridge as an OpenAI LLM profile in ARTEX](docs/artex-add-llm-profile.png)

**Step 3 — turn Streaming output off.** The bridge is non-streaming (it returns
the full response in one shot and rejects `stream: true`), so flip this toggle off
in the same form:

![Set Streaming output to off](docs/artex-streaming-off.png)

**Step 4 — activate it.** Save the profile, then **Set as active** on its card to
make it the default (or give it a high **Pool priority** to use it as a failover
target). Create a task with a tight scope and ARTEX will plan and act through
Claude Code.

> **Tip:** pause ARTEX tasks before restarting the bridge. ARTEX trips a circuit
> breaker when its LLM endpoint disappears — that's correct behavior, just worth
> knowing when you restart the host process.

## Start script

`scripts/start-bridge.ps1` (Windows) and `scripts/start-bridge.sh` (macOS/Linux)
build the binary if needed, stop any previous instance, start a fresh one and wait
for `/health`.

| Option (ps1 / sh)                 | Default | Description                                         |
|-----------------------------------|---------|-----------------------------------------------------|
| `-Build` / `--build`              | off     | Recompile the binary before starting                |
| `-BridgePort` / `--port`          | `9898`  | Listen port                                         |
| `-CodeModel` / `--code-model`     | `opus`  | Model for code-mode rounds (`opus`/`sonnet`/`haiku`)|
| `-Effort` / `--effort`            | `high`  | Reasoning effort (`low`..`max`)                     |
| `-MaxTurns` / `--max-turns`       | `12`    | Agent-turn cap per request                          |

## Full flag reference

Run `./bridge -h`, or:

| Flag                    | Default   | Description                                                                 |
|-------------------------|-----------|-----------------------------------------------------------------------------|
| `-addr`                 | `0.0.0.0:9898` | Listen address (all interfaces)                                                     |
| `-code-mode`            | `false`   | Route tool-bearing requests through the code-execution path                 |
| `-code-model`           | `opus`    | Model for code-mode rounds when the client sends none (empty = CLI default) |
| `-effort`               | `high`    | CLI reasoning effort: `low`/`medium`/`high`/`xhigh`/`max`                    |
| `-code-max-turns`       | `10`      | Agent-turn cap for code-mode rounds                                         |
| `-max-turns`            | `12`      | Agent-turn cap for non-code-mode requests                                   |
| `-model`                | *(empty)* | Override CLI model for requests without tools                               |
| `-max-concurrent`       | `5`       | Maximum simultaneous CLI processes                                          |
| `-timeout`              | `10m`     | Per-request timeout                                                         |
| `-session-reuse`        | `true`    | Reuse one CLI session per conversation (`--resume`)                         |
| `-binary`               | `claude`  | Path to the `claude` CLI binary                                            |
| `-work-dir`             | *(empty)* | Working directory for the CLI process                                      |
| `-autocompact`          | `auto`    | CLI context compaction (`auto`, a token count, or empty)                    |
| `-skip-permissions`     | `false`   | Pass `--dangerously-skip-permissions` (not needed for code mode)           |
| `-disallowed-tools`     | *(net tools)* | Comma-separated CLI tools/patterns to deny                             |
| `-append-system-prompt` | *(empty)* | Trusted system prompt appended to the CLI default (empty = none)           |
| `-pool`                 | *(empty)* | Comma-separated `CLAUDE_CONFIG_DIR` paths for round-robin + failover        |
| `-debug-dir`            | *(empty)* | Dump raw request bodies and keep code-mode work dirs here                   |

## Code mode

With `-code-mode`, a request that carries `tools` is handled by letting the CLI
**write and run a script** against auto-generated Python stubs of those tools. The
calls the script makes are captured and returned to your client as OpenAI
`tool_calls`, so your orchestrator executes them exactly as it would for a native
model. Requests without tools are answered normally. Code mode pre-approves
only writing `round.py` in its work dir and running `python round.py`; other
permission checks stay on. That script is still arbitrary Python on your machine, so
run the bridge in a controlled environment. Python must be on your `PATH`.

## Multiple accounts (pool)

```bash
./bridge -code-mode -pool "/path/to/account-a,/path/to/account-b"
```

Each path is a separate `CLAUDE_CONFIG_DIR`. Requests are spread round-robin.
Requests without tools also fail over to the next account on error or quota
exhaustion; a code-mode round returns the error to the client instead.

## Limitations

- **Streaming is not supported.** Send `stream: false` (the bridge returns `400` for
  streaming requests). Most clients have a per-profile "disable streaming" toggle.
- **Latency.** Each request launches the CLI, so expect cold-start latency per round;
  session reuse and prompt caching reduce it on later rounds of a conversation.
- **Concurrency.** `-max-concurrent` caps simultaneous CLI processes; requests beyond
  it queue. Raise it only as far as your machine can handle.

## Endpoints

| Method | Path                    | Purpose                              |
|--------|-------------------------|--------------------------------------|
| POST   | `/v1/chat/completions`  | Submit a prompt, return a completion |
| GET    | `/v1/models`            | List available model names           |
| GET    | `/health`               | Bridge + CLI health check            |

## License

[MIT](LICENSE)
