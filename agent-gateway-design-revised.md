# Agent Gateway — Design & Architecture

A personal, single-user HTTP service that wraps the **Claude Code** and **Codex**
command-line agents behind one local API. A request names a tool (`claude` or
`codex`) and optionally a model; the service runs the corresponding CLI in
non-interactive mode, captures its final answer, and returns a normalized JSON
response. Login credentials are persisted across container restarts via mounted
volumes or supplied per-invocation through narrowly scoped environment variables.

> Status: revised design draft. Intended for personal use on a trusted host
> (laptop, home server, or private VPS), not for multi-tenant or public exposure.
>
> Assumption: pin exact CLI versions and verify every flag at image build/startup
> by actually invoking the CLI and detecting `unknown option`, not by scraping
> `--help` (some supported flags, e.g. Claude's `--max-turns`, are hidden from help
> yet still accepted). This document targets Claude Code >= 2.1.187 (required for
> the `sandbox.credentials` settings block) and the current Codex CLI behavior as
> of 2026-06.

---

## 1. Goals and non-goals

### Goals

- One local HTTP API that routes to either Claude Code or Codex.
- Per-request selection of tool and model; sensible defaults when omitted.
- Credentials survive container restarts when using subscription/OAuth login.
- API-key mode is available as a config switch, without changing router logic.
- Fresh, isolated per-request workspace.
- Bounded concurrency, hard timeouts, and capped output sizes.
- Implemented in Go as a small process supervisor.

### Non-goals for v1

- No public internet exposure. Bind to localhost or a private network only.
- No multi-user auth, tenant isolation, quota, or billing controls.
- No multi-turn memory in the gateway. Each call is a fresh session.
- No HTTP response streaming in v1. The client waits for the final answer.
- No model allowlist. Model names pass through to the CLI; invalid names surface
  as CLI errors.
- No attempt to make subscription/OAuth auth an officially supported automation
  product surface. It is a pragmatic personal-use path; API keys remain the
  cleaner automation path.

The agents **are** allowed to use their tools (read, write, run commands), but
they run inside a per-request workspace with CLI sandbox/permission settings,
minimal child-process environment, output limits, and network egress controls.
This is a working agent gateway, not a text-in/text-out proxy.

These deferrals are choices, not permanent rejections. See section 12.

---

## 2. Language choice: Go

Go is a good fit for this workload.

**Why Go works well here.** The service is mostly a process supervisor with an
HTTP front door:

- `net/http` is enough for the API.
- `os/exec` plus `context.Context` gives subprocess spawning, cancellation, and
  timeouts.
- Goroutines plus a buffered channel make bounded concurrency straightforward.
- A single static-ish binary is easy to ship, observe, and restart.

**The caveat.** The official Claude Code and Codex SDKs are not Go-first surfaces.
That is acceptable here because v1 deliberately wraps the CLIs as subprocesses.
The tradeoff is that the gateway parses CLI output itself and does not get SDK
session objects, streaming events, or in-process tool mediation for free. If v2
needs first-class multi-turn sessions, tool-approval callbacks, or rich event
streaming, reconsider a Python/TypeScript implementation or a split design where
Go remains the HTTP supervisor and a small SDK sidecar owns agent sessions.

**Runtime caveat.** Do not assume the final runtime image must be Node-based just
because Claude Code can be installed with npm. The npm installation path needs
Node.js at install time, but Claude Code installs a native binary. A runtime image
can therefore use a slim Linux base with the `claude` and `codex` binaries on
`PATH`. Keep Node.js only if you install Claude Code via npm in the runtime image
or if you want Node.js available as a tool for the agents.

---

## 3. High-level architecture

```mermaid
flowchart LR
    client[Client\ncurl / script] -->|POST /v1/runs| api[HTTP API\nGo net/http]
    api --> auth[Optional bearer-token check]
    auth --> router[Router\ntool + model + defaults]
    router --> limits[Request/resource limits]
    limits --> sem[Concurrency limiter\nbuffered channel]
    sem --> ws[Per-request workspace\n0700 scratch dir]
    ws --> exec[CLI Executor\nos/exec + context]
    exec -->|claude -p| cc[(Claude Code CLI)]
    exec -->|codex exec| cx[(Codex CLI)]
    cc --> parse[Output parser]
    cx --> parse
    parse --> api
    cc -. reads/refreshes .-> vol1[(Claude config/auth volume)]
    cx -. reads/refreshes .-> vol2[(Codex auth volume / CODEX_HOME)]
    exec -. minimal env .-> env[Env allowlist]
    exec -. constrained outbound .-> net[Egress policy / proxy]
    vol1 --- host[(Host volumes)]
    vol2 --- host
```

Request lifecycle:

1. Client sends `POST /v1/runs` with a JSON body. Keep `/v1/ask` as an optional
   compatibility alias if existing clients already use it.
2. The API validates body size, bearer token, tool, timeout, and prompt presence.
3. The router resolves `tool` and `model`, applying defaults when omitted.
4. The concurrency limiter acquires a slot or returns `503 overloaded` after a
   queue timeout.
5. The executor creates a fresh `0700` workspace under `WORKSPACE_ROOT`.
6. The executor builds explicit argv and a minimal environment for the selected
   CLI, then spawns it with a context deadline.
7. stdout, stderr, final-message files, and logs are capped.
8. The parser extracts the final answer plus metadata.
9. The API returns normalized JSON and cleans the workspace unless debug-retain is
   enabled.

---

## 4. Components

### 4.1 HTTP API server

Thin layer over `net/http`.

Responsibilities:

- Enforce `MAX_BODY_BYTES` with `http.MaxBytesReader`.
- Decode JSON with unknown-field handling decided explicitly.
- Validate required fields and simple enums.
- Enforce optional bearer-token auth.
- Apply request timeout cap.
- Call the router/executor.
- Map internal errors to stable JSON error responses.

The API layer should not know provider-specific CLI flags.

### 4.2 Router

Owns the tool/model decision:

- `tool` in `{claude, codex}`; default from `DEFAULT_TOOL`.
- `model` is a free-form string passed through to the CLI's model flag.
- If model is omitted, use the configured per-tool default. If that default is
  empty, omit the flag and let the CLI choose its own default.
- **No model allowlist in v1.** New models work without a code change. The cost is
  that a misspelled model name becomes a CLI error rather than a gateway-side
  validation error.

The router should not classify `unknown model` as `bad_request` unless the CLI
returns a clearly identifiable model-validation error. Otherwise surface it as
`tool_failed` with truncated stderr.

### 4.3 CLI executor

The core of the service. Builds argv per tool, creates the per-run workspace,
spawns via `exec.CommandContext`, enforces cancellation, and captures bounded
output.

#### Common execution behavior

- **Timeout:** `context.WithTimeout`; default `300s`, request override capped by
  `MAX_TIMEOUT_S`.
- **Process group cleanup:** kill the entire process group on cancellation, not
  only the parent CLI process.
- **Per-request workspace:** create a fresh random subdirectory under
  `WORKSPACE_ROOT`, mode `0700`, remove after the run unless debug-retain is
  enabled.
- **No ambient repo context:** default workspace is empty. If later you support
  mounting caller-provided files, copy them into the workspace rather than
  mounting sensitive host paths directly.
- **Minimal environment:** never pass `os.Environ()` wholesale. Construct a child
  environment allowlist per tool.
- **Capped IO:** cap stdout, stderr, and final output file sizes. Store truncated
  logs only after secret scrubbing.
- **stdin:** optionally pipe request-provided `context` into stdin. Keep a
  separate `MAX_CONTEXT_BYTES` limit.

#### Claude Code argv

For subscription/OAuth credentials stored in the mounted Claude config directory:

```text
claude \
  -p "$PROMPT" \
  --output-format json \
  --no-session-persistence \
  --permission-mode bypassPermissions \
  --max-turns "$CLAUDE_MAX_TURNS" \
  --settings "$GATEWAY_CLAUDE_SETTINGS_JSON"
```

For direct API-key mode:

```text
ANTHROPIC_API_KEY=... claude \
  --bare \
  -p "$PROMPT" \
  --output-format json \
  --no-session-persistence \
  --permission-mode bypassPermissions \
  --max-turns "$CLAUDE_MAX_TURNS" \
  --settings "$GATEWAY_CLAUDE_SETTINGS_JSON"
```

Notes:

- `--no-session-persistence` matches the v1 stateless goal.
- `--bare` is useful for deterministic scripted/API-key runs, but it skips
  subscription OAuth/keychain reads. Do **not** use `--bare` for mounted
  subscription-OAuth mode or `CLAUDE_CODE_OAUTH_TOKEN` mode.
- `--permission-mode bypassPermissions` avoids unattended approval prompts. It is
  not a complete filesystem boundary by itself.
- Pass gateway-managed settings explicitly with `--settings`, especially in bare
  mode, so the run does not depend on user/project auto-discovery.
- Keep `--max-turns` configurable.

#### Claude Code sandbox and permission settings

Create a gateway-owned settings file per run or at startup. Prefer absolute paths
when injecting settings programmatically so path resolution cannot surprise you.
A starter shape:

```json
{
  "permissions": {
    "deny": [
      "Read(~/.claude/**)",
      "Read(~/.claude.json)",
      "Read(~/.codex/**)",
      "Read(~/.ssh/**)",
      "Read(~/.aws/**)",
      "Read(/run/secrets/**)",
      "Read(/proc/**)"
    ]
  },
  "sandbox": {
    "enabled": true,
    "failIfUnavailable": true,
    "allowUnsandboxedCommands": false,
    "filesystem": {
      "denyRead": ["/home/app/"],
      "allowRead": ["/tmp/agent/CURRENT_RUN_ID"]
    },
    "credentials": {
      "files": [
        { "path": "~/.claude/.credentials.json", "mode": "deny" },
        { "path": "~/.claude.json", "mode": "deny" },
        { "path": "~/.codex/auth.json", "mode": "deny" },
        { "path": "~/.ssh", "mode": "deny" },
        { "path": "~/.aws", "mode": "deny" }
      ],
      "envVars": [
        { "name": "ANTHROPIC_API_KEY", "mode": "deny" },
        { "name": "ANTHROPIC_AUTH_TOKEN", "mode": "deny" },
        { "name": "CLAUDE_CODE_OAUTH_TOKEN", "mode": "deny" },
        { "name": "CODEX_API_KEY", "mode": "deny" },
        { "name": "OPENAI_API_KEY", "mode": "deny" },
        { "name": "API_TOKEN", "mode": "deny" }
      ]
    }
  }
}
```

Important limitations:

- Claude's `sandbox.*` settings (including `sandbox.credentials`) constrain only
  the Bash tool and its subprocesses, **not** the built-in Read/Edit file tools.
  The primary defense that stops the agent's own Read tool from reading credential
  files is therefore `permissions.deny`, which is honored in every permission mode
  including `bypassPermissions`. Treat `permissions.deny` as the load-bearing
  control and `sandbox.credentials` as defense-in-depth for shelled-out commands.
- `sandbox.credentials` requires Claude Code >= 2.1.187. On older builds the block
  is silently ignored, so pin the version and verify it at startup.
- To strip provider credentials from every subprocess regardless of sandboxing,
  also set `CLAUDE_CODE_SUBPROCESS_ENV_SCRUB`, and keep the Go-level env allowlist.

#### Codex argv

Use non-interactive `exec` with explicit workspace, no approval prompts, no
session persistence, and a final-message file:

```text
codex exec \
  --cd "$WORKDIR" \
  --sandbox workspace-write \
  --skip-git-repo-check \
  --ephemeral \
  --color never \
  --output-last-message "$FINAL_PATH" \
  "$PROMPT"
```

Add `--model "$MODEL"` when a model is specified.

Notes:

- `--cd` makes Codex's workspace root explicit; still set `cmd.Dir = workdir` for
  consistency.
- `codex exec` is non-interactive and defaults to a read-only sandbox, so it does
  not prompt for approvals. `--ask-for-approval` is documented as a global flag for
  the interactive `codex` command and is **not** listed under `codex exec`; do not
  pass it to `exec` unless the pinned build's startup check confirms it is accepted.
  `--sandbox workspace-write` is what grants write access.
- `--ephemeral` matches the v1 stateless goal by avoiding persisted session
  rollout files.
- `--output-last-message` gives a robust final answer artifact. Codex still writes
  formatted output to stdout, but the file is easier to parse.
- Do **not** use `--dangerously-bypass-approvals-and-sandbox` unless the whole
  runner is an externally hardened disposable VM/container and you understand the
  tradeoff.

#### Tool use policy

Tool use is allowed because these CLIs are valuable precisely when they can read,
write, and run commands. The policy is not “no tools”; it is “tools only inside a
short-lived workspace, under explicit CLI sandbox/permission settings, with
minimal environment and network controls.”

### 4.4 Output parser

Per-tool, because output formats differ.

- **Claude Code:** `--output-format json` emits one JSON object for print mode.
  Parse defensively. Prefer `result` when present, but keep a raw-output fallback
  because field names can shift across CLI versions. Usage/cost metadata is
  available in this payload when the installed version provides it.
- **Codex:** v1 uses `--output-last-message <path>` and reads that file. This
  avoids consuming JSONL event streams when all the API needs is the final answer.
  If future usage/cost/event reporting matters, add a second parser mode that
  also consumes `--json` newline-delimited events.

Normalize into one internal struct:

```go
type RunResult struct {
    RunID        string
    Tool         string
    Model        string
    Answer       string
    Usage        *Usage
    DurationMS   int64
    ExitCode     int
    StderrTail   string // only when debug or error; always capped/scrubbed
    WorkspaceKept bool
}
```

### 4.5 Credential layer

The executor does not implement OAuth itself. It relies on the installed CLIs
finding valid credentials in their configured locations or receiving one scoped
environment variable for the single invocation.

Two supported auth modes per tool:

1. **Persisted login mode:** mounted CLI config/auth volumes.
2. **Per-invocation key/token mode:** the gateway injects only the variable needed
   by that specific child process and never passes the HTTP `API_TOKEN` to a CLI.

---

## 5. API design

### `POST /v1/runs`

`/v1/ask` may remain as an alias, but `/v1/runs` better reflects that the service
can execute tools and write files inside a workspace.

Request:

```json
{
  "tool": "claude",
  "model": "claude-sonnet-4-6",
  "prompt": "Explain EIP-7702 in two sentences.",
  "context": "optional text piped to stdin",
  "timeout_seconds": 120,
  "debug_retain_workspace": false
}
```

Response:

```json
{
  "run_id": "run_01J...",
  "tool": "claude",
  "model": "claude-sonnet-4-6",
  "answer": "…",
  "usage": { "input_tokens": 0, "output_tokens": 0, "total_cost_usd": 0.0 },
  "duration_ms": 4210,
  "workspace_retained": false
}
```

Error response:

```json
{
  "error": "auth_expired",
  "detail": "claude exited 1: please run claude auth login",
  "tool": "claude",
  "run_id": "run_01J..."
}
```

Suggested error taxonomy:

| error              | when                                                      | status |
|--------------------|-----------------------------------------------------------|--------|
| `bad_request`      | malformed JSON, missing prompt, unknown tool              | 400    |
| `unauthorized`     | HTTP bearer token missing/invalid                         | 401    |
| `auth_expired`     | CLI reports re-auth needed or missing credentials          | 401    |
| `rate_limited`     | CLI/provider reports rate limit                           | 429    |
| `quota_exceeded`   | CLI/provider reports quota/billing exhaustion             | 402/429 |
| `timeout`          | context deadline exceeded                                 | 504    |
| `overloaded`       | concurrency limit queue timeout                           | 503    |
| `output_too_large` | stdout/stderr/final answer exceeded configured cap         | 502    |
| `client_cancelled` | HTTP client disconnected before run completed             | 499-like internal log; usually no response |
| `tool_failed`      | non-zero CLI exit, not classified above                    | 502    |
| `internal`         | spawn, parser, workspace, or filesystem failure            | 500    |

### `GET /healthz`

Liveness only. Return 200 if the Go process is alive. Do not spawn CLIs.

### `GET /readyz`

Optional readiness. Cache results for a short TTL because each check may spawn a
CLI.

Suggested checks:

- Binary presence and version: `claude --version`, `codex --version`.
- Claude auth: `claude auth status`.
- Codex auth: `codex login status`.
- Workspace root exists and is writable.
- Effective config values are sane.

Do not expose raw token values, account identifiers, or full stderr in readiness
responses.

### `GET /` and `GET /v1`

Self-documenting discovery endpoint. Returns a JSON description of the API:
available tools, `default_tool`, `default_models`, `auth` (whether a bearer
token is required), request limits, the endpoint list, the request/response
schemas, the `error_code -> HTTP status` map (derived from the live mapping so
it cannot drift), and an example `curl` built from the request `Host`.
Unauthenticated and exposes no secrets, so a client can discover the full
contract without external docs. `GET /{$}` matches only the exact root, not a
catch-all.

---

## 6. Credential persistence design

### 6.1 Claude Code credentials

On Linux, Claude Code stores subscription/login credentials under the Claude
config directory, commonly `~/.claude/.credentials.json`, and other state under
`~/.claude/` plus `~/.claude.json`. If `CLAUDE_CONFIG_DIR` is set, credentials
move under that directory instead.

Mount both the directory and the loose JSON file when using persisted login mode:

```text
-v claude-home:/home/app/.claude
-v ./creds/.claude.json:/home/app/.claude.json
```

Practical notes:

- The files must be writable so refresh/login state can be updated.
- Run the container as a fixed non-root UID and ensure mounted files are owned by
  that UID.
- Keep these files out of git, shared backups, and logs.

### 6.2 Codex credentials

Codex stores local state under `CODEX_HOME`, defaulting to `~/.codex`. File-based
credentials commonly live in `auth.json` under that directory, and Codex may
refresh/update it in place.

Recommended container env:

```text
HOME=/home/app
CODEX_HOME=/home/app/.codex
```

Mount:

```text
-v codex-home:/home/app/.codex
```

### 6.3 Initial login

OAuth/browser login is a one-time manual step.

#### Claude persisted login

Use one of these:

```bash
claude auth login
# or run interactive `claude` once and complete the login flow
```

Do this with the same mounted home/config paths that the service will use. After
login, keep the volume writable so Claude Code can maintain its state.

#### Claude long-lived OAuth token

`claude setup-token` generates and prints a long-lived OAuth token; it does not
save it to `~/.claude` for you. To use this mode, store the token securely outside
the image and inject it as `CLAUDE_CODE_OAUTH_TOKEN` only for Claude invocations.
Do not combine this mode with `--bare`, because bare mode does not read that OAuth
token path.

#### Claude API-key mode

Inject `ANTHROPIC_API_KEY` only for the `claude` child process. In this mode,
`--bare` is useful and recommended for deterministic scripted runs.

#### Codex persisted login

Use one of these:

```bash
codex login
codex login --device-auth
printenv CODEX_ACCESS_TOKEN | codex login --with-access-token
printenv OPENAI_API_KEY | codex login --with-api-key
```

Persist the resulting `CODEX_HOME` directory as a volume.

#### Codex per-invocation API-key mode

For a single non-interactive run, inject `CODEX_API_KEY` only into the `codex exec`
child process. Do not pass it as a global container/job environment variable if
untrusted code can run in that same environment.

### 6.4 Auth selection rules

Suggested gateway config:

```text
CLAUDE_AUTH_MODE=oauth_volume | oauth_token | api_key
CODEX_AUTH_MODE=chatgpt_volume | access_token | api_key
```

Behavior:

- `CLAUDE_AUTH_MODE=oauth_volume`: use mounted Claude config; no `--bare`.
- `CLAUDE_AUTH_MODE=oauth_token`: pass `CLAUDE_CODE_OAUTH_TOKEN`; no `--bare`.
- `CLAUDE_AUTH_MODE=api_key`: pass `ANTHROPIC_API_KEY`; use `--bare`.
- `CODEX_AUTH_MODE=chatgpt_volume`: use mounted `CODEX_HOME`.
- `CODEX_AUTH_MODE=access_token`: pass `CODEX_ACCESS_TOKEN` only if the selected
  Codex flow supports the intended non-interactive usage; otherwise first persist
  it through `codex login --with-access-token`.
- `CODEX_AUTH_MODE=api_key`: pass `CODEX_API_KEY` only to `codex exec`.

Avoid relying on `OPENAI_API_KEY` as an implicit per-run Codex fallback. Use it to
seed a persisted Codex login when appropriate, or configure provider-specific
Codex settings explicitly. For `codex exec`, prefer `CODEX_API_KEY` for the single
invocation.

> **Verified caveat — Codex model name must match the account's available set.**
> With ChatGPT-account auth, `codex` fetches the account's available models from
> the `chatgpt.com` backend and caches them in `$CODEX_HOME/models_cache.json`.
> Requesting a model **not in that set** returns
> `400 invalid_request_error: "The '<model>' model is not supported when using
> Codex with a ChatGPT account."` — even on an entitled plan. This is not a gateway
> fault (auth, env, sandbox, and argv are all correct; the request reaches the API
> and is rejected); the gateway surfaces it as `tool_failed` (HTTP 502) with the
> provider message in `detail`.
>
> Observed in practice: codex-cli 0.142.2 shipped a stale `config.toml` default of
> `gpt-5.3-codex`, which was absent from a Pro account whose actual codex slug was
> `gpt-5.3-codex-spark` (the CLI also logs `WARN ... Unknown model gpt-5.3-codex`).
> Because the gateway only passes `--model` when the request sets one, a request
> without `model` inherits this possibly-stale CLI default and fails. Mitigation:
> always send an explicit per-request `model` chosen from the account's available
> set (inspect `$CODEX_HOME/models_cache.json`), or fix the CLI's `config.toml`
> default. (`CODEX_API_KEY` and `CODEX_ACCESS_TOKEN` are confirmed supported auth
> env vars in codex-cli 0.142.2.)

---

## 7. Container design

The runtime image must contain:

- The Go service binary.
- `claude` CLI binary.
- `codex` CLI binary.
- Common agent tools installed at build time: `git`, `ripgrep`, `curl`,
  `ca-certificates`, `jq`, `python3`, `build-essential`, and project-specific
  tools you expect agents to use.
- Linux sandbox dependencies where needed, such as `bubblewrap`, if your chosen
  Claude/Codex sandbox modes require them on your base image.

### Recommended image strategy

Use a multi-stage build:

```text
Stage 1: golang:1.x
  - build /service

Stage 2: debian:bookworm-slim or ubuntu:24.04
  - apt-get install runtime tools and sandbox dependencies
  - install pinned Claude Code binary
  - install pinned Codex binary
  - verify versions and checksums/signatures where supported
  - create non-root user app (UID 1000)
  - set HOME=/home/app and CODEX_HOME=/home/app/.codex
  - create /home/app/.claude /home/app/.codex /tmp/agent, chown to app
  - copy /service to /usr/local/bin/service
  - ENTRYPOINT ["/usr/local/bin/service"]
```

Use `node:20-slim` only if you intentionally install Claude Code with npm in the
runtime stage or want Node available as an agent tool. The `claude` binary itself
should not force a Node runtime dependency when installed via native/package
binary methods.

### Version pinning

Pin and log versions:

```text
CLAUDE_CODE_VERSION=...
CODEX_VERSION=...
claude --version
codex --version
```

Fail startup if a required flag is unavailable. Verify by invoking the CLI and
detecting an `unknown option` error rather than scraping `--help`; supported flags
can be hidden from help. Pin Claude Code >= 2.1.187 so the `sandbox.credentials`
block is honored.

### Compose sketch

```yaml
services:
  agent-gateway:
    build: .
    ports:
      - "127.0.0.1:8080:8080"
    user: "1000:1000"
    mem_limit: 6g
    environment:
      - LISTEN_ADDR=0.0.0.0:8080
      - DEFAULT_TOOL=claude
      - HOME=/home/app
      - CODEX_HOME=/home/app/.codex
      - WORKSPACE_ROOT=/tmp/agent
      - MAX_CONCURRENCY=3
      - CLAUDE_AUTH_MODE=oauth_volume
      - CODEX_AUTH_MODE=chatgpt_volume
      # Do not set API_TOKEN/ANTHROPIC_API_KEY/CODEX_API_KEY here unless
      # the container environment is trusted and the executor still strips
      # them from unrelated child processes.
    volumes:
      - claude-home:/home/app/.claude
      - ./creds/.claude.json:/home/app/.claude.json
      - codex-home:/home/app/.codex
    read_only: false
    tmpfs:
      - /tmp:size=2g,mode=1777
volumes:
  claude-home:
  codex-home:
```

Memory note: each parallel run spawns a full CLI process, so size
`MAX_CONCURRENCY` to the container memory budget. With a `6g` limit, `3` is a
safe starting point; measure real per-run memory before going higher.

### Network policy placement

Prefer network enforcement **outside** the agent process container:

1. Host firewall / Docker network policy / Kubernetes NetworkPolicy.
2. Transparent egress proxy sidecar with hostname/SNI policy.
3. In-container nftables only if the rules are installed before the service starts
   and the capability is dropped before any agent subprocess can run.

Avoid leaving `NET_ADMIN` available in the same long-lived container that runs
agent-controlled commands.

---

## 8. Concurrency and resource model

Each request spawns a heavyweight CLI process. Bound every dimension:

- **Concurrency:** semaphore size from `MAX_CONCURRENCY`. Runs execute in
  parallel, each in a private per-run `HOME`/`CODEX_HOME` seeded with a copy of
  the credential files, so concurrent token refreshes cannot corrupt the shared
  store; refreshed credentials are written back newest-wins under a lock. Bound
  the value by container memory and the single account's provider rate limits.
- **Queueing:** wait up to `QUEUE_TIMEOUT_S`, then return `503 overloaded`.
- **Per-call timeout:** always set one. Default `300s`; cap at `MAX_TIMEOUT_S`.
- **Request size:** `MAX_BODY_BYTES`.
- **Prompt/context size:** `MAX_PROMPT_BYTES`, `MAX_CONTEXT_BYTES`.
- **Output size:** `MAX_STDOUT_BYTES`, `MAX_STDERR_BYTES`, `MAX_FINAL_BYTES`.
- **Workspace disk:** use tmpfs or a size-limited volume where possible.
- **Logs:** truncate and scrub before persisting. Do not log full prompts by
  default.

For v1, there is no warm pool. Every request pays CLI startup cost. If latency
becomes a problem, see section 12.

---

## 9. Configuration

Environment variables read at startup:

| Var | Meaning | Default |
|---|---|---|
| `LISTEN_ADDR` | bind address | `127.0.0.1:8080` |
| `DEFAULT_TOOL` | tool when request omits it | `claude` |
| `DEFAULT_TIMEOUT_S` | per-call timeout | `300` |
| `MAX_TIMEOUT_S` | ceiling on request timeout | `1800` |
| `MAX_CONCURRENCY` | semaphore size | `1` |
| `QUEUE_TIMEOUT_S` | wait for free slot | `30` |
| `WORKSPACE_ROOT` | scratch parent dir | `/tmp/agent` |
| `DEBUG_RETAIN_WORKSPACE` | allow retaining workspaces for debugging | `false` |
| `CLAUDE_MAX_TURNS` | Claude Code turn cap | `12` |
| `DEFAULT_CLAUDE_MODEL` | model used when a request omits `model` | unset = Claude CLI default |
| `DEFAULT_CODEX_MODEL` | model used when a request omits `model`; set this to avoid inheriting the Codex CLI's possibly-stale `config.toml` default (see §6.4 caveat). Pick a slug from `$CODEX_HOME/models_cache.json` | unset = Codex CLI default |
| `CLAUDE_BIN` | path to Claude CLI | `claude` |
| `CODEX_BIN` | path to Codex CLI | `codex` |
| `CLAUDE_AUTH_MODE` | `oauth_volume`, `oauth_token`, or `api_key` | `oauth_volume` |
| `CODEX_AUTH_MODE` | `chatgpt_volume`, `access_token`, or `api_key` | `chatgpt_volume` |
| `CLAUDE_CODE_OAUTH_TOKEN_FILE` | optional file containing Claude OAuth token | unset |
| `ANTHROPIC_API_KEY_FILE` | optional file containing Anthropic API key | unset |
| `CODEX_API_KEY_FILE` | optional file containing Codex API key | unset |
| `CODEX_ACCESS_TOKEN_FILE` | optional file containing Codex access token | unset |
| `API_TOKEN_FILE` | optional HTTP bearer token file | unset |
| `MAX_BODY_BYTES` | max HTTP body | `1048576` |
| `MAX_PROMPT_BYTES` | max prompt bytes | `262144` |
| `MAX_CONTEXT_BYTES` | max stdin context bytes | `1048576` |
| `MAX_STDOUT_BYTES` | max captured stdout | `2097152` |
| `MAX_STDERR_BYTES` | max captured stderr | `262144` |
| `MAX_FINAL_BYTES` | max final answer file | `2097152` |

Prefer `*_FILE` secret mounts over raw env vars. The Go service can read the file
and inject the relevant secret only into the matching child process.

---

## 10. Error handling and failure modes

- **Auth expired / missing:** detect known stderr patterns and readiness failures;
  return `401 auth_expired`.
- **Timeout:** kill the whole process group; return `504 timeout`.
- **Permission prompt hang:** should be prevented by explicit non-interactive
  flags. If it happens, treat it as a configuration bug and inspect CLI version.
- **Malformed output:** return `500 internal`; log capped stdout/stderr tails.
- **Output too large:** stop reading after caps and return `502 output_too_large`.
- **OOM:** appears as an abrupt CLI kill. Lower concurrency or raise memory.
- **Sandbox unavailable:** fail closed. For Claude, use `failIfUnavailable`. For
  Codex, verify sandbox behavior on the target base image and avoid dangerous
  bypass flags.
- **Provider rate/quota:** classify separately from generic `tool_failed` where
  possible, because the user action is different.
- **Client disconnect:** cancel the child process unless the API later adds a
  deliberate detached-run mode.

---

## 11. Security model

This is a personal tool, but it runs agentic CLIs with file and command tools.
Treat it as a local privileged automation service.

### 11.1 Boundaries and what they protect

- **Local/private binding protects the API surface.** Do not expose the HTTP port
  publicly. Use SSH tunnel or VPN for remote access.
- **Optional bearer token protects against accidental LAN access.** It is not a
  multi-user auth system.
- **Container/process isolation protects the host.** Do not mount sensitive host
  repos or directories by default.
- **Per-request workspace limits blast radius.** The agent gets a scratch dir, not
  the service source tree or your home directory.
- **CLI sandbox/permission settings restrict tool behavior.** Use them even
  though they are not the only boundary.
- **Minimal child environment protects ambient secrets.** Do not pass the service
  process environment wholesale.
- **Egress policy reduces arbitrary exfiltration.** It is necessary but not
  sufficient by itself.

### 11.2 Credential confidentiality

The live credential files are inside the container when using persisted login
mode. That means container isolation alone does not protect them from the agent.
A prompt-injected run could attempt to read `~/.claude/.credentials.json` or
`~/.codex/auth.json`.

Use layered controls:

1. Keep credentials outside the workspace.
2. Deny reads of credential paths with Claude permission rules and sandbox
   credential settings.
3. Use Codex workspace/sandbox mode and keep `CODEX_HOME` outside the workspace.
4. Pass a minimal environment; never expose unrelated API keys to child processes.
5. Scrub logs and error details.
6. Use egress restrictions to block arbitrary outbound hosts.

Important privacy limitation: egress allowlisting model-provider endpoints does
not stop the model provider from seeing prompts, tool observations, or final
answers. If an agent is allowed to read a secret and then uses that content in its
reasoning, the provider endpoint is already on the allowed path. Therefore, do not
rely on egress alone to protect secrets; prevent the read in the first place.

### 11.3 Egress policy

Allow only what the CLIs need to talk to the model providers and perform auth/token
refresh. DNS should be controlled as part of the same policy. Avoid allowing broad
hosts such as `github.com` unless the specific run truly needs them.

Options:

- **External egress proxy or host firewall:** preferred. Keeps network control out
  of the agent container.
- **Transparent proxy sidecar:** stronger than IP allowlists because it can reason
  about hostnames/SNI and avoid CDN IP rotation problems. For high assurance,
  use a proxy that terminates and inspects TLS according to your policy.
- **In-container nftables:** acceptable only as a personal-use fallback if the
  service installs rules before accepting requests and then drops `NET_ADMIN`.
- **Proxy environment variables only:** not a security boundary. A malicious
  process can ignore them and open direct sockets unless the network layer blocks
  that path.

### 11.4 Workspace hygiene

- Random run ID path under `WORKSPACE_ROOT`.
- Mode `0700`.
- `TMPDIR` points inside the workspace or size-limited `/tmp`.
- Cleanup with `defer`; debug retain is opt-in.
- Do not follow symlinks when collecting final artifacts.
- Final message file path is fixed inside the workspace.
- Consider periodic janitor cleanup for abandoned run dirs after crashes.

### 11.5 Operational posture

- Run as non-root.
- Do not run Docker socket, cloud metadata credentials, SSH keys, or host home
  directories inside the container.
- Keep credential volumes off shared storage.
- Treat all prompt/context data as data sent to the chosen model provider.
- Log only metadata by default: run ID, tool, model, duration, exit class, output
  byte counts.

---

## 12. Future extensions

- **Streaming:** Claude supports stream-style JSON output and Codex supports JSONL
  events. Add SSE/WebSocket once the v1 final-answer path is stable.
- **Multi-turn sessions:** add a session store and explicit resume endpoints. v1
  remains stateless.
- **Warm workers:** keep agents resident or use SDK/server modes to reduce cold
  start latency.
- **Artifact upload/download:** support caller-provided files and returned files
  with strict size/type/path rules.
- **Codex usage reporting:** consume JSONL events in addition to final-message
  files.
- **Domain-aware egress proxy:** replace IP allowlists with a policy proxy.
- **Metrics:** call counts, durations, exit classes, queue wait, timeout count,
  memory/OOM signals.
- **Model allowlist:** useful if the API becomes shared or if costs need tighter
  control.

---

## 13. Decisions locked for v1

1. **Tool use:** allowed, but only in a fresh workspace with explicit CLI
   sandbox/permission settings.
2. **API endpoint:** prefer `POST /v1/runs`; `/v1/ask` can be an alias.
3. **Models:** pass-through; no gateway allowlist.
4. **Stateless:** Claude gets `--no-session-persistence`; Codex gets
   `--ephemeral`.
5. **Claude auth modes:** mounted OAuth and token OAuth do not use `--bare`; API
   key mode uses `--bare`.
6. **Codex auth modes:** persisted `CODEX_HOME` login or per-invocation
   `CODEX_API_KEY`.
7. **Environment:** child env is allowlisted, never `os.Environ()`.
8. **Network:** prefer external egress policy/proxy; do not leave `NET_ADMIN`
   available to agent subprocesses.

Implementation items to verify:

- Installed Claude Code accepts all chosen flags.
- Installed Codex accepts all chosen flags.
- Claude JSON output fields for the pinned version.
- Codex final-message file behavior for the pinned version.
- Sandbox dependencies work in the chosen base image.
- Provider/auth domains required by your account and region.

---

## Appendix A: executor sketch (Go, illustrative)

This is not drop-in production code. It shows the important shape: explicit argv,
per-tool auth mode, minimal env, capped output, and process-group cancellation.

```go
package gateway

import (
    "bytes"
    "context"
    "errors"
    "fmt"
    "os/exec"
    "path/filepath"
    "strconv"
    "syscall"
    "time"
)

type Usage struct {
    InputTokens  int     `json:"input_tokens,omitempty"`
    OutputTokens int     `json:"output_tokens,omitempty"`
    TotalCostUSD float64 `json:"total_cost_usd,omitempty"`
}

type Config struct {
    ClaudeBin       string
    CodexBin        string
    ClaudeAuthMode  string // oauth_volume | oauth_token | api_key
    CodexAuthMode   string // chatgpt_volume | access_token | api_key
    ClaudeMaxTurns  int
    ChildPath       string
    Home            string
    CodexHome       string
    AnthropicAPIKey string
    ClaudeOAuthTok  string
    CodexAPIKey     string
    CodexAccessTok  string
    MaxStdoutBytes  int64
    MaxStderrBytes  int64
}

type Tool struct {
    Name  string // claude | codex
    Bin   string
    Args  func(cfg Config, prompt, model, workdir, finalPath, settingsPath string) []string
    Parse func(stdout []byte, finalPath string) (answer string, usage *Usage, err error)
}

func claudeArgs(cfg Config, prompt, model, workdir, finalPath, settingsPath string) []string {
    args := []string{}
    if cfg.ClaudeAuthMode == "api_key" {
        // Bare mode skips subscription OAuth/keychain reads; use only with API-key/helper auth.
        args = append(args, "--bare")
    }
    args = append(args,
        "-p", prompt,
        "--output-format", "json",
        "--no-session-persistence",
        "--permission-mode", "bypassPermissions",
        "--max-turns", strconv.Itoa(cfg.ClaudeMaxTurns),
    )
    if settingsPath != "" {
        args = append(args, "--settings", settingsPath)
    }
    if model != "" {
        args = append(args, "--model", model)
    }
    return args
}

func codexArgs(cfg Config, prompt, model, workdir, finalPath, settingsPath string) []string {
    args := []string{
        "exec",
        "--cd", workdir,
        "--sandbox", "workspace-write",
        "--skip-git-repo-check",
        "--ephemeral",
        "--color", "never",
        "--output-last-message", finalPath,
    }
    if model != "" {
        args = append(args, "--model", model)
    }
    args = append(args, prompt)
    return args
}

func baseEnv(cfg Config, workdir string) []string {
    env := []string{
        "HOME=" + cfg.Home,
        "CODEX_HOME=" + cfg.CodexHome,
        "PATH=" + cfg.ChildPath,
        "LANG=C.UTF-8",
        "LC_ALL=C.UTF-8",
        "TMPDIR=" + workdir,
        "NO_COLOR=1",
    }
    // Identity passthrough (verified necessary): on macOS the login Keychain
    // lookup keys off USER, so subscription / oauth_volume auth fails ("Not
    // logged in") with a fully stripped env. USER/LOGNAME carry no secrets;
    // forward them when present. On Linux they are unset/benign and the CLIs
    // read credentials from the mounted $HOME instead.
    for _, k := range []string{"USER", "LOGNAME"} {
        if v := os.Getenv(k); v != "" {
            env = append(env, k+"="+v)
        }
    }
    return env
}

func claudeEnv(cfg Config, workdir string) []string {
    env := baseEnv(cfg, workdir)
    switch cfg.ClaudeAuthMode {
    case "api_key":
        env = append(env, "ANTHROPIC_API_KEY="+cfg.AnthropicAPIKey)
    case "oauth_token":
        env = append(env, "CLAUDE_CODE_OAUTH_TOKEN="+cfg.ClaudeOAuthTok)
    }
    return env
}

func codexEnv(cfg Config, workdir string) []string {
    env := baseEnv(cfg, workdir)
    switch cfg.CodexAuthMode {
    case "api_key":
        env = append(env, "CODEX_API_KEY="+cfg.CodexAPIKey)
    case "access_token":
        env = append(env, "CODEX_ACCESS_TOKEN="+cfg.CodexAccessTok)
    }
    return env
}

type cappedBuffer struct {
    buf bytes.Buffer
    max int64
    hit bool
}

func (w *cappedBuffer) Write(p []byte) (int, error) {
    if int64(w.buf.Len()+len(p)) > w.max {
        remain := int(w.max) - w.buf.Len()
        if remain > 0 {
            _, _ = w.buf.Write(p[:remain])
        }
        w.hit = true
        return len(p), nil
    }
    return w.buf.Write(p)
}

func (w *cappedBuffer) Bytes() []byte { return w.buf.Bytes() }
func (w *cappedBuffer) String() string { return w.buf.String() }

func run(
    ctx context.Context,
    cfg Config,
    tool Tool,
    prompt string,
    model string,
    workdir string,
    settingsPath string,
) (string, *Usage, error) {
    finalPath := filepath.Join(workdir, ".final.txt")
    cmd := exec.CommandContext(ctx, tool.Bin, tool.Args(cfg, prompt, model, workdir, finalPath, settingsPath)...)
    cmd.Dir = workdir

    switch tool.Name {
    case "claude":
        cmd.Env = claudeEnv(cfg, workdir)
    case "codex":
        cmd.Env = codexEnv(cfg, workdir)
    default:
        cmd.Env = baseEnv(cfg, workdir)
    }

    cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
    cmd.Cancel = func() error {
        if cmd.Process == nil {
            return nil
        }
        return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
    }
    cmd.WaitDelay = 10 * time.Second

    out := &cappedBuffer{max: cfg.MaxStdoutBytes}
    errb := &cappedBuffer{max: cfg.MaxStderrBytes}
    cmd.Stdout = out
    cmd.Stderr = errb

    err := cmd.Run()
    if out.hit || errb.hit {
        return "", nil, errors.New("output_too_large")
    }
    if err != nil {
        return "", nil, classify(ctx, err, errb.String())
    }

    answer, usage, parseErr := tool.Parse(out.Bytes(), finalPath)
    if parseErr != nil {
        return "", nil, fmt.Errorf("parse output: %w", parseErr)
    }
    return answer, usage, nil
}
```

Missing from this sketch: HTTP handlers, request validation, bearer-token check,
workspace creation/cleanup, generated Claude settings file, final-file symlink
safety checks, parsers, error classifier, metrics, and log scrubbing.

---

## Appendix B: implementation references

Verify against the current official docs before pinning an image:

- Claude Code CLI reference: <https://code.claude.com/docs/en/cli-reference>
- Claude Code headless/non-interactive mode: <https://code.claude.com/docs/en/headless>
- Claude Code authentication: <https://docs.anthropic.com/en/docs/claude-code/iam>
- Claude Code sandboxing: <https://code.claude.com/docs/en/sandboxing>
- Claude Code setup/installation: <https://code.claude.com/docs/en/setup>
- Codex CLI reference: <https://developers.openai.com/codex/cli/reference>
- Codex non-interactive mode: <https://developers.openai.com/codex/noninteractive>
- Codex authentication: <https://developers.openai.com/codex/auth>
- Codex environment variables: <https://developers.openai.com/codex/environment-variables>
- Codex advanced configuration: <https://developers.openai.com/codex/config-advanced>
