#!/usr/bin/env bash
# Seed the agent-gateway credential PVC + bearer-token Secret from a local creds
# tree (the same ./creds layout used by docker-compose), then remove the seeder.
#
# Usage:
#   ./seed.sh                       # uses ../../creds and the current kube context
#   CREDS_DIR=/path/to/creds ./seed.sh
#   NAMESPACE=agents ./seed.sh
#
# Prereqs: kubectl pointed at the target cluster; a creds tree containing:
#   creds/api_token  creds/claude/.credentials.json  creds/.claude.json
#   creds/codex/auth.json  creds/codex/config.toml
# No browser? Skip the copy and log in headlessly inside the seeder instead
# (see README.md, option B: `codex login --device-auth`).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CREDS_DIR="${CREDS_DIR:-$(cd "$SCRIPT_DIR/../.." && pwd)/creds}"
NAMESPACE="${NAMESPACE:-default}"
SEEDER="agent-gateway-seeder"
SECRET="agent-gateway-token"
KC=(kubectl -n "$NAMESPACE")

command -v kubectl >/dev/null || { echo "kubectl not found"; exit 1; }
[ -f "$CREDS_DIR/api_token" ] || { echo "missing $CREDS_DIR/api_token"; exit 1; }
[ -d "$CREDS_DIR/claude" ]    || { echo "missing $CREDS_DIR/claude/";   exit 1; }
[ -d "$CREDS_DIR/codex" ]     || { echo "missing $CREDS_DIR/codex/";    exit 1; }

echo "==> namespace=$NAMESPACE  creds=$CREDS_DIR"

echo "==> creating PVC + seeder pod"
"${KC[@]}" apply -f "$SCRIPT_DIR/pvc.yaml"
"${KC[@]}" apply -f "$SCRIPT_DIR/seeder.yaml"
"${KC[@]}" wait --for=condition=Ready "pod/$SEEDER" --timeout=180s

echo "==> bearer-token Secret ($SECRET)"
"${KC[@]}" create secret generic "$SECRET" \
  --from-file=api_token="$CREDS_DIR/api_token" \
  --dry-run=client -o yaml | "${KC[@]}" apply -f -

echo "==> copying credential trees onto the PVC"
"${KC[@]}" cp "$CREDS_DIR/claude"      "$SEEDER:/seed/.claude"
"${KC[@]}" cp "$CREDS_DIR/codex"       "$SEEDER:/seed/.codex"
if [ -f "$CREDS_DIR/.claude.json" ]; then
  "${KC[@]}" cp "$CREDS_DIR/.claude.json" "$SEEDER:/seed/.claude.json"
fi

echo "==> verifying on-PVC layout"
"${KC[@]}" exec "$SEEDER" -- sh -c 'ls -la /seed && echo --- && ls -la /seed/.claude /seed/.codex'

echo "==> removing seeder pod"
"${KC[@]}" delete pod "$SEEDER" --wait=true

cat <<EOF

Done. Deploy the gateway:
  kubectl -n $NAMESPACE apply -k "$SCRIPT_DIR"
  kubectl -n $NAMESPACE rollout status deploy/agent-gateway

Smoke test (from another pod in the cluster):
  TOK=\$(cat "$CREDS_DIR/api_token")
  curl -s http://agent-gateway.$NAMESPACE.svc.cluster.local:8080/readyz
  curl -s -X POST http://agent-gateway.$NAMESPACE.svc.cluster.local:8080/v1/runs \\
    -H "Authorization: Bearer \$TOK" -H 'content-type: application/json' \\
    -d '{"tool":"claude","prompt":"Reply with exactly: PONG"}'
EOF
