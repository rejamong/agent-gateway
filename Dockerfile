# syntax=docker/dockerfile:1

# ---- Stage 1: build the Go service ------------------------------------------
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod ./
# COPY go.sum ./   # add once external deps exist (none in v1; stdlib only)
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOFLAGS=-trimpath go build -ldflags="-s -w" -o /out/service ./cmd/agent-gateway

# ---- Stage 2: runtime --------------------------------------------------------
FROM debian:bookworm-slim AS runtime

# Pin exact CLI versions. Claude Code must be >= 2.1.187 so the
# sandbox.credentials settings block is honored (older builds silently ignore it).
ARG CLAUDE_CODE_VERSION=2.1.187
ARG CODEX_VERSION=0.142.2
ARG TARGETARCH

ENV HOME=/home/app \
    CODEX_HOME=/home/app/.codex \
    WORKSPACE_ROOT=/tmp/agent \
    PATH=/usr/local/bin:/usr/bin:/bin

# Runtime + agent tools and the Linux sandbox dependencies (bubblewrap + socat)
# Claude Code's Bash sandbox needs on this base image.
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates curl git ripgrep jq python3 build-essential \
        bubblewrap socat \
    && rm -rf /var/lib/apt/lists/*

# --- Install the Claude Code native binary -----------------------------------
# VERIFY against current setup docs before building: install URL, version-pin
# mechanism, and resulting binary path can change.
#   https://code.claude.com/docs/en/setup
RUN curl -fsSL https://claude.ai/install.sh | bash -s "${CLAUDE_CODE_VERSION}"; \
    claude_src="$(command -v claude || true)"; \
    [ -n "$claude_src" ] || claude_src="$HOME/.local/bin/claude"; \
    install -m 0755 "$claude_src" /usr/local/bin/claude

# --- Install the Codex native binary -----------------------------------------
# VERIFY against current release assets before building: asset naming and the
# download URL can change.
#   https://github.com/openai/codex/releases  /  https://developers.openai.com/codex
RUN set -eux; \
    case "${TARGETARCH}" in \
      amd64) CODEX_ARCH="x86_64-unknown-linux-musl" ;; \
      arm64) CODEX_ARCH="aarch64-unknown-linux-musl" ;; \
      *) echo "unsupported arch: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/codex.tar.gz \
      "https://github.com/openai/codex/releases/download/rust-v${CODEX_VERSION}/codex-${CODEX_ARCH}.tar.gz"; \
    tar -xzf /tmp/codex.tar.gz -C /usr/local/bin; \
    mv "/usr/local/bin/codex-${CODEX_ARCH}" /usr/local/bin/codex; \
    rm -f /tmp/codex.tar.gz; \
    chmod 0755 /usr/local/bin/codex

# Fail the build if the pinned binaries or required flags are unavailable.
RUN claude --version && codex --version

# Non-root user that owns its config/auth dirs and the workspace root. debian-slim
# omits the passwd package (no useradd), so register the account directly.
RUN echo 'app:x:1000:1000::/home/app:/usr/sbin/nologin' >> /etc/passwd \
    && echo 'app:x:1000:' >> /etc/group \
    && mkdir -p /home/app/.claude /home/app/.codex /tmp/agent \
    && chown -R 1000:1000 /home/app /tmp/agent

COPY --from=build /out/service /usr/local/bin/service

USER 1000:1000
WORKDIR /home/app

EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/service"]
