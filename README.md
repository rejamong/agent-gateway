# agent-gateway

A personal, single-user HTTP gateway that wraps the **Claude Code** and **Codex**
CLIs behind one local API. Each request runs a CLI non-interactively in an
isolated, ephemeral workspace and returns a normalized JSON response. Tool and
model are selectable per request; concurrency and timeouts are bounded.

> **Scope:** built for personal use on a single trusted host. It is **not**
> multi-tenant and **must not** be exposed to the public internet. The only
> request auth is a bearer token, and traffic is plain HTTP. See
> [Security model](#security-model).

Status: verified end-to-end against real CLIs — Claude Code `2.1.187`,
Codex `0.142.2` — for success, auth-failure, validation, default-model
injection, bounded concurrency, and Docker/LAN delivery.

---

## How it works

```mermaid
flowchart LR
  client[HTTP client] -->|POST /v1/runs + bearer| api[gateway api]
  api -->|tool+model+limits| exec[executor]
  exec -->|argv, env allowlist, pgid| cli[claude / codex]
  cli -->|stdout JSON / final file| parse[parser + classifier]
  parse -->|answer + usage / error code| api
  api -->|normalized JSON| client
  exec -.->|ephemeral 0700 dir| ws[(workspace)]
```

- One HTTP front door validates, authenticates, applies size/time/concurrency
  limits, resolves `tool`+`model`, and maps results to stable JSON.
- The executor builds explicit argv and a **whitelisted child environment**,
  runs the CLI in its own process group (clean SIGKILL on timeout), caps
  stdout/stderr, and parses the per-tool output.
- Errors are classified into a stable taxonomy (`auth_expired`, `rate_limited`,
  `quota_exceeded`, `timeout`, `output_too_large`, `tool_failed`, …) independent
  of HTTP, then mapped to status codes at the edge.

---

## API

| Method | Path | Auth | Purpose |
|---|---|---|---|
| `POST` | `/v1/runs` | bearer | Run a prompt through a tool |
| `POST` | `/v1/ask` | bearer | Compatibility alias for `/v1/runs` |
| `GET` | `/` or `/v1` | none | **Self-documenting API info** (tools, defaults, limits, schemas, error codes, example) |
| `GET` | `/healthz` | none | Liveness (`{"status":"ok"}`) |
| `GET` | `/readyz` | none | Readiness (CLI versions + workspace writable, TTL-cached) |

Discover the full contract at runtime (no auth, no external docs needed):

```bash
curl -s http://127.0.0.1:8080/ | jq .
# -> { name, tools, default_tool, default_models, auth, limits,
#      endpoints, request_schema, response_schema, error_codes, example }
```

### Request body (`POST /v1/runs`)

```jsonc
{
  "tool": "claude",            // "claude" | "codex"; omitted -> DEFAULT_TOOL
  "model": "gpt-5.3-codex-spark", // optional; omitted -> DEFAULT_*_MODEL -> CLI default
  "prompt": "Reply with PONG", // required, non-empty
  "context": "optional text",  // optional; piped to the CLI as stdin context
  "timeout_seconds": 120,      // optional; clamped to [1, MAX_TIMEOUT_S]
  "debug_retain_workspace": false // optional; keep the scratch dir for debugging
}
```

### Success response (`200`)

```jsonc
{
  "run_id": "run_19ef…",
  "tool": "claude",
  "model": "gpt-5.3-codex-spark", // omitted when empty
  "answer": "PONG",
  "usage": { "input_tokens": 6, "output_tokens": 7, "total_cost_usd": 0.39 }, // when available
  "duration_ms": 2234,
  "workspace_retained": false
}
```

`usage` is parsed for Claude; Codex v1 returns the answer only (no usage).

### Error response

```jsonc
{ "error": "auth_expired", "detail": "Not logged in · Please run /login", "tool": "claude", "run_id": "run_19ef…" }
```

`detail` is scrubbed of secrets and capped. Error code → HTTP status:

| `error` | HTTP | Meaning |
|---|---|---|
| `bad_request` | 400 | invalid tool / empty prompt / malformed or oversized body |
| `unauthorized` | 401 | missing or invalid bearer token |
| `auth_expired` | 401 | CLI not logged in / provider auth rejected |
| `quota_exceeded` | 402 | billing / quota / insufficient credit |
| `rate_limited` | 429 | provider rate limit |
| `overloaded` | 503 | no free slot within `QUEUE_TIMEOUT_S` |
| `output_too_large` | 502 | stdout / final answer exceeded caps |
| `tool_failed` | 502 | CLI exited non-zero with no more specific cause |
| `timeout` | 504 | exceeded the request deadline (process group killed) |
| `internal` | 500 | unexpected failure (malformed output, etc.) |
| `client_cancelled` | 499 | client disconnected before completion |

---

## Quick start (Docker Compose)

Prerequisites: Docker, and a host that has already logged into both CLIs
(`claude` and `codex`).

### 1. Seed credentials into `./creds` (gitignored)

The container runs Linux and cannot read the macOS Keychain, so credentials are
provided as files:

```
creds/
├── api_token                 # HTTP bearer token (any random string)
├── .claude.json              # Claude onboarding state
├── claude/.credentials.json  # Claude OAuth credentials  {"claudeAiOauth": {...}}
└── codex/
    ├── auth.json             # copied from ~/.codex/auth.json
    └── config.toml           # e.g. model = "gpt-5.3-codex-spark"
```

Seeding examples:

```bash
mkdir -p creds/claude creds/codex
openssl rand -hex 24 > creds/api_token && chmod 600 creds/api_token

# Codex: copy the file-based login
cp ~/.codex/auth.json creds/codex/auth.json && chmod 600 creds/codex/auth.json
printf 'model = "gpt-5.3-codex-spark"\nmodel_reasoning_effort = "low"\n' > creds/codex/config.toml

# Claude onboarding state
printf '{"hasCompletedOnboarding": true, "bypassPermissionsModeAccepted": true}\n' > creds/.claude.json

# Claude OAuth credentials:
#  - Linux host: cp ~/.claude/.credentials.json creds/claude/.credentials.json
#  - macOS host: extract from Keychain ("Claude Code-credentials") into
#    creds/claude/.credentials.json as {"claudeAiOauth": {...}}, or run
#    `claude setup-token` and use CLAUDE_AUTH_MODE=oauth_token instead.
```

### 2. Build and run

```bash
docker compose up -d --build
docker compose ps          # wait for "(healthy)"
```

### 3. Call it

```bash
TOK=$(cat creds/api_token)
curl -s -X POST http://127.0.0.1:8080/v1/runs \
  -H "Authorization: Bearer $TOK" -H 'content-type: application/json' \
  -d '{"tool":"claude","prompt":"Reply with exactly: PONG"}'
# {"run_id":"…","tool":"claude","answer":"PONG","usage":{…},…}
```

`tool:"codex"` uses Codex; with `model` omitted it falls back to
`DEFAULT_CODEX_MODEL` (set in `docker-compose.yml`).

---

## Run natively (development)

```bash
go build ./... && go test ./...

# Against the real host CLIs (stdlib only, no container):
CLAUDE_BIN=$(command -v claude) CODEX_BIN=$(command -v codex) \
WORKSPACE_ROOT=$(mktemp -d) DEFAULT_CODEX_MODEL=gpt-5.3-codex-spark \
go run ./cmd/agent-gateway
```

Set `SKIP_STARTUP_VERIFY=1` to boot against stub binaries without the CLI
version/flag preflight (local development only).

---

## Configuration

All configuration is read from the environment at startup. Secrets prefer
`*_FILE` mounts: when `NAME_FILE` is set, its trimmed file contents win over a
plain `NAME`.

| Var | Meaning | Default |
|---|---|---|
| `LISTEN_ADDR` | container bind address | `127.0.0.1:8080` |
| `DEFAULT_TOOL` | tool when a request omits it | `claude` |
| `DEFAULT_TIMEOUT_S` | per-call timeout | `300` |
| `MAX_TIMEOUT_S` | ceiling on request timeout | `1800` |
| `MAX_CONCURRENCY` | parallel runs; each gets an isolated per-run credential home | `1` (compose sets `3`) |
| `QUEUE_TIMEOUT_S` | wait for a free slot before `overloaded` | `30` |
| `WORKSPACE_ROOT` | scratch parent dir | `/tmp/agent` |
| `DEBUG_RETAIN_WORKSPACE` | keep scratch dirs for debugging | `false` |
| `CLAUDE_MAX_TURNS` | Claude Code turn cap | `12` |
| `DEFAULT_CLAUDE_MODEL` | model when a request omits `model` | unset = CLI default |
| `DEFAULT_CODEX_MODEL` | model when a request omits `model` (see [Codex model caveat](#codex-model-caveat)) | unset = CLI default |
| `CLAUDE_BIN` / `CODEX_BIN` | CLI paths | `claude` / `codex` |
| `CLAUDE_AUTH_MODE` | `oauth_volume` \| `oauth_token` \| `api_key` | `oauth_volume` |
| `CODEX_AUTH_MODE` | `chatgpt_volume` \| `access_token` \| `api_key` | `chatgpt_volume` |
| `HOME` / `CODEX_HOME` | credential roots for the child CLIs | `/home/app` / `/home/app/.codex` |
| `CHILD_PATH` | `PATH` given to child CLIs | `/usr/local/bin:/usr/bin:/bin` |
| `API_TOKEN(_FILE)` | HTTP bearer token; unset disables auth | unset |
| `ANTHROPIC_API_KEY(_FILE)` | Anthropic API key (`api_key` mode) | unset |
| `CLAUDE_CODE_OAUTH_TOKEN(_FILE)` | Claude OAuth token (`oauth_token` mode) | unset |
| `CODEX_API_KEY(_FILE)` / `CODEX_ACCESS_TOKEN(_FILE)` | Codex secrets | unset |
| `MAX_BODY_BYTES` | max HTTP body | `1048576` |
| `MAX_PROMPT_BYTES` | max prompt bytes | `262144` |
| `MAX_CONTEXT_BYTES` | max context (stdin) bytes | `1048576` |
| `MAX_STDOUT_BYTES` / `MAX_STDERR_BYTES` | captured output caps | `2097152` / `262144` |
| `MAX_FINAL_BYTES` | max final answer file | `2097152` |
| `SKIP_STARTUP_VERIFY` | skip CLI preflight (`1` = skip) | unset |

---

## Authentication

**Gateway auth.** If `API_TOKEN`/`API_TOKEN_FILE` is set, every `/v1/*` request
must send `Authorization: Bearer <token>` (constant-time compared). If unset,
auth is disabled — only acceptable on a fully trusted loopback.

**Provider auth.** The gateway never logs in; you provide credentials and pick a
mode. Defaults (`oauth_volume` / `chatgpt_volume`) read mounted credential files
and inject nothing extra. The executor injects provider secrets **only** for the
matching child process and only in the matching mode — `os.Environ()` is never
forwarded.

---

## Calling from another container

Recommended: put the caller on the gateway's Docker network and use the service
name (bypasses the host published port; independent of the host bind IP):

```yaml
# caller's compose file
services:
  myapp:
    networks: [gateway]
networks:
  gateway:
    external: true
    name: agent-gateway_default   # `docker network ls` to confirm the name
```

```bash
curl http://agent-gateway:8080/v1/runs -H "Authorization: Bearer $TOK" …
```

A one-off container works too:
`docker run --rm --network agent-gateway_default … curl http://agent-gateway:8080/healthz`.

`host.docker.internal:8080` only works when the host port is published on
`127.0.0.1`/`0.0.0.0` — not when bound to a specific LAN IP (see below).

## Exposing on the LAN

The host bind is configurable via `BIND_IP` and defaults to loopback. Expose to
the LAN **only** with a private address:

```bash
BIND_IP=192.168.x.y docker compose up -d   # other LAN devices: http://192.168.x.y:8080
docker compose up -d                       # (no BIND_IP) back to loopback-only
```

Never bind a public IP. The LAN address is typically DHCP and may change.

---

## Kubernetes

Manifests for an internal, single-account cluster deployment live in
[`deploy/k8s/`](deploy/k8s/) (PVC + Deployment + Service + a credential seeder).
Because OAuth login cannot run in a headless pod, you bootstrap credentials once
(copy a working `./creds` tree with `deploy/k8s/seed.sh`, or `codex login
--device-auth` inside the seeder pod) onto a writable PVC so refreshed tokens
persist across restarts. `ClusterIP` only — never a public Ingress. See
[deploy/k8s/README.md](deploy/k8s/README.md).

---

## Security model

- **Single-user, trusted host only.** Not multi-tenant; do not expose publicly.
- **Bearer token** is the only request auth; **no TLS** — traffic is plaintext.
  Keep it on loopback or a trusted LAN; never on café/public Wi-Fi.
- **Workspace isolation:** each run gets a fresh `0700` dir under
  `WORKSPACE_ROOT`, removed afterward (read-only files are chmod'd first).
- **Child environment is whitelisted** (HOME, CODEX_HOME, PATH, locale, TMPDIR,
  plus `USER`/`LOGNAME` passthrough for macOS Keychain). Provider secrets are
  scoped to the matching child only.
- **Claude permissions:** the gateway-owned settings run with
  `bypassPermissions` but a load-bearing `permissions.deny` list blocks reading
  credential/config paths — deny rules apply even in bypass mode. (Requires
  Claude Code ≥ 2.1.187 for the `sandbox.credentials` block.)
- **Bounded concurrency + per-run credential isolation:** `MAX_CONCURRENCY`
  slots run in parallel; each run gets its own copy of the credential files in a
  private `HOME`/`CODEX_HOME` (outside the workspace, denied to the agent), so
  concurrent runs never corrupt the shared store. Refreshed tokens are written
  back newest-wins under a lock. Overflow waits up to `QUEUE_TIMEOUT_S` then
  returns `overloaded`; timeouts kill the whole process group.
- Prompts are passed as argv and are visible in `ps`/`/proc` on the host —
  acceptable for single-user, noted for awareness.

---

## Operations

```bash
docker compose ps              # status / health
docker compose logs -f         # structured JSON logs (run_ok / run_err, scrubbed)
docker compose down            # stop
docker compose up -d           # start (restart: unless-stopped auto-starts on boot)
```

Probes: `GET /healthz` (liveness), `GET /readyz` (CLI versions + workspace
writable; cached, never takes a run slot).

---

## Codex model caveat

With a ChatGPT-account login, Codex only serves the models your account is
entitled to (fetched into `$CODEX_HOME/models_cache.json`). Requesting a model
**not** in that set returns
`400 invalid_request_error: "… not supported when using Codex with a ChatGPT account"`,
surfaced here as `tool_failed`. The Codex CLI's bundled `config.toml` default can
be a slug your account doesn't have (observed: `gpt-5.3-codex` vs the account's
`gpt-5.3-codex-spark`). Mitigation: set `DEFAULT_CODEX_MODEL` (or send `model`
explicitly) to a slug from `models_cache.json`.

---

## Development

```bash
go build ./...     # stdlib only, no external deps
go vet ./...
go test ./...      # config, gateway, httpapi
gofmt -l .         # must be empty
```

Layout:

```
cmd/agent-gateway/   # main: config load, startup verify, HTTP server, graceful shutdown
internal/config/     # env loading, *_FILE secrets, validation
internal/gateway/    # executor, parsers, error taxonomy, workspace, settings, verify
internal/httpapi/    # router, handlers, bearer auth, limiter, error→HTTP mapping
```

See `agent-gateway-design-revised.md` for the full design rationale.

## License

MIT — see [LICENSE](LICENSE).
