# Deploying agent-gateway on Kubernetes

Internal, single-account deployment. Same model as the Docker Compose setup: one
running instance = one Claude account + one Codex account + one bearer token.
For several accounts, deploy several times (separate namespaces/releases).

## Files

| File | Purpose |
|---|---|
| `pvc.yaml` | Writable, durable credential store (survives pod restarts; allows token refresh) |
| `deployment.yaml` | The gateway (single replica, `Recreate`, internal only) |
| `service.yaml` | `ClusterIP` Service — internal access only |
| `seeder.yaml` | One-off pod to seed credentials onto the PVC |
| `kustomization.yaml` | `kubectl apply -k` for PVC + Deployment + Service |
| `seed.sh` | Seeds the PVC + token Secret from a local `./creds` tree |

## Why a PVC and a Secret (the credential persistence model)

Browser/OAuth login cannot run inside a headless pod, so you **bootstrap
credentials once where a browser or phone exists, then inject them.** Two storage
types, picked by whether the credential is rewritten at runtime:

| Credential | Refreshed & written back? | Store | Survives pod restart |
|---|---|---|---|
| Claude `oauth_volume` → `.claude/.credentials.json` | yes | **PVC (writable)** | yes (PVC is durable) |
| Codex `chatgpt_volume` → `.codex/auth.json` | yes | **PVC (writable)** | yes |
| API bearer token (`api_token`) | no | Secret (read-only) | yes (Secret is durable) |

A k8s Secret mounts **read-only**, so it cannot hold the refreshable Claude/Codex
files — those need the PVC. (`claude setup-token` would let Claude live in a
read-only Secret, but Codex has no equivalent long-lived token, so the PVC is
required anyway; keeping both tools on one PVC is simplest.)

> Persistence across restarts is provided by *both* the PVC and the Secret —
> they live in cluster storage, not the pod's ephemeral filesystem. The PVC is
> specifically needed because the CLIs must **write refreshed tokens back**.

## 1. Build and push the image

```bash
# from the repo root
docker build -t ghcr.io/rejamong/agent-gateway:0.142.2 .
docker push ghcr.io/rejamong/agent-gateway:0.142.2
```
Override the registry/tag in `kustomization.yaml` (`images:`) as needed. For a
local cluster (kind/minikube/Docker Desktop) load the image instead of pushing,
e.g. `kind load docker-image ghcr.io/rejamong/agent-gateway:0.142.2`.

## 2. Seed credentials (one-time)

### Option A — copy a working `./creds` tree (easiest)

If you already have a working `./creds` (the Compose layout), just run:

```bash
cd deploy/k8s
NAMESPACE=default ./seed.sh          # uses ../../creds
```
This creates the PVC, copies `.claude/`, `.claude.json`, `.codex/` onto it,
creates the `agent-gateway-token` Secret from `creds/api_token`, then deletes the
seeder pod.

### Option B — log in headlessly inside the cluster (no browser redirect)

```bash
kubectl apply -f pvc.yaml -f seeder.yaml
kubectl wait --for=condition=Ready pod/agent-gateway-seeder --timeout=180s
kubectl exec -it agent-gateway-seeder -- sh
  # inside the pod:
  export HOME=/seed CODEX_HOME=/seed/.codex
  codex login --device-auth          # open the printed URL + code on any device
  claude                             # complete the Claude login flow
  printf '{"hasCompletedOnboarding":true,"bypassPermissionsModeAccepted":true}\n' > /seed/.claude.json
  printf 'model = "gpt-5.3-codex-spark"\n' > /seed/.codex/config.toml
  exit
# create the bearer-token Secret (any random string):
kubectl create secret generic agent-gateway-token \
  --from-literal=api_token="$(openssl rand -hex 24)"
kubectl delete pod agent-gateway-seeder
```

## 3. Deploy

```bash
kubectl apply -k deploy/k8s
kubectl rollout status deploy/agent-gateway
```

## 4. Verify

```bash
# from any pod in the cluster
curl -s http://agent-gateway.default.svc.cluster.local:8080/readyz | jq .
# ready:true means both CLIs are logged in and the workspace is writable

TOK=<your api_token>
curl -s -X POST http://agent-gateway.default.svc.cluster.local:8080/v1/runs \
  -H "Authorization: Bearer $TOK" -H 'content-type: application/json' \
  -d '{"tool":"claude","prompt":"Reply with exactly: PONG"}'
```
`GET /` returns the self-documenting API contract (no auth).

## Operations

- **Restarts:** credentials persist on the PVC and Secret; no re-login needed.
  The CLIs refresh expiring tokens in place on the PVC.
- **Re-auth:** only when a refresh token is revoked or expires after long idle —
  re-run the seeder (Option A/B) to refresh the PVC contents.
- **Rotate the bearer token:**
  ```bash
  kubectl create secret generic agent-gateway-token \
    --from-literal=api_token="$(openssl rand -hex 24)" \
    --dry-run=client -o yaml | kubectl apply -f -
  kubectl rollout restart deploy/agent-gateway
  ```
- **Single replica only:** the RWO PVC, single shared account, and
  `MAX_CONCURRENCY=1` mean do not scale `replicas` > 1.

## Alternative: API-key mode (no login, no PVC)

If you accept per-token API billing instead of subscription plans, drop the PVC
and use read-only Secrets only. In `deployment.yaml` set:

```yaml
- { name: CLAUDE_AUTH_MODE, value: "api_key" }
- { name: CODEX_AUTH_MODE,  value: "api_key" }
- { name: ANTHROPIC_API_KEY_FILE, value: /run/secrets/keys/anthropic }
- { name: CODEX_API_KEY_FILE,     value: /run/secrets/keys/openai }
```
mount a Secret with those keys, and remove the `creds` PVC volume/mounts. This
needs no seeder and may scale to multiple replicas.

## Security

- `ClusterIP` only. Never expose via public `LoadBalancer`/`Ingress` — plain
  HTTP + single static token + a CLI that writes files. For cross-namespace
  hardening, add NetworkPolicies and/or a service-mesh mTLS sidecar.
- Never commit real credentials. `creds/` and `*_token` are gitignored; the
  Secret is created at deploy time with `kubectl`, not stored in this repo.
