#!/usr/bin/env bash
# Bring up the GitOps cluster (deploy/gitops/README.md): a second minikube
# profile that Argo CD deploys from this repo, with every app reachable only
# over your tailnet. Safe to re-run; each step is an install-or-upgrade.
#
#   0. preflight: .env, the Tailscale OAuth client, the git revision, memory,
#      ports. Nothing is created until all of it passes.
#   1. minikube profile ${GITOPS_PROFILE} (hack/cluster-up.sh)
#   2. kagent + Agent Substrate (hack/kagent-install.sh)
#   3. the skills library into that cluster's registry (hack/skills-publish.sh)
#   4. Secrets and ConfigMaps from .env: model keys, Slack, connectors, the
#      Tailscale operator's OAuth client, your tailnet's domain
#   5. Argo CD (Helm), then the root app-of-apps (deploy/gitops/root-app.yaml)
#
# Nothing here touches your tailnet's policy: apply
# deploy/gitops/tailscale/policy.hujson in the admin console yourself.
# Your kubectl context is left as it was; the steps use a private kubeconfig.
set -euo pipefail
export LAB_TARGET=gitops
source "$(dirname "$0")/lib.sh"
need minikube kubectl helm jq curl go git docker

ARGOCD_CHART_VERSION="${ARGOCD_CHART_VERSION:-10.20.12}"
GITOPS_REPO="${GITOPS_REPO:-https://github.com/kylecrawshaw/agent-lab.git}"
GITOPS_REVISION="${GITOPS_REVISION:-main}"
DEV_PROFILE="${MINIKUBE_DEV_PROFILE:-agent-lab}"

pf="" tmp_kubeconfig=""
cleanup() {
  if [[ -n "${pf}" ]]; then kill "${pf}" 2>/dev/null || true; fi
  if [[ -n "${tmp_kubeconfig}" ]]; then rm -f "${tmp_kubeconfig}"; fi
}
trap cleanup EXIT

# --- 0. preflight ------------------------------------------------------------

missing=()
for var in TS_OAUTH_CLIENT_ID TS_OAUTH_CLIENT_SECRET TS_TAILNET_DOMAIN OPENROUTER_API_KEY; do
  [[ -n "${!var:-}" ]] || missing+=("${var}")
done
key_var="$(provider_key_var "${MODEL_PROVIDER}")"
if [[ -n "${key_var}" && -z "${!key_var:-}" ]]; then missing+=("${key_var}"); fi
((${#missing[@]} == 0)) ||
  die "set ${missing[*]} in .env (deploy/gitops/README.md, step 3; the company agents run on OPENROUTER_API_KEY)"
[[ "${TS_TAILNET_DOMAIN}" =~ ^[a-z0-9-]+(\.[a-z0-9-]+)*\.ts\.net$ ]] ||
  die "TS_TAILNET_DOMAIN '${TS_TAILNET_DOMAIN}' should look like tail1234.ts.net (admin console, DNS page)"
[[ "${GITOPS_REPO}" =~ ^https://[A-Za-z0-9./_-]+$ ]] ||
  die "GITOPS_REPO '${GITOPS_REPO}' should be an https git URL"
[[ "${GITOPS_REVISION}" =~ ^[A-Za-z0-9._/-]+$ ]] ||
  die "GITOPS_REVISION '${GITOPS_REVISION}' should be a branch, tag or commit"
if [[ -z "${SLACK_BOT_TOKEN:-}" || -z "${SLACK_APP_TOKEN:-}" ]]; then
  warn "no SLACK_BOT_TOKEN/SLACK_APP_TOKEN in .env: the slack-bot app stays Degraded until you add them"
fi

# The operator can't start without a working OAuth client, so check it first.
# printf is a shell builtin and curl reads the body and header from stdin, so
# neither the secret nor the token shows up in a process list.
log "checking the Tailscale OAuth client"
ts_token="$(printf 'client_id=%s&client_secret=%s' "${TS_OAUTH_CLIENT_ID}" "${TS_OAUTH_CLIENT_SECRET}" |
  curl -fsS --data-binary @- https://api.tailscale.com/api/v2/oauth/token 2>/dev/null |
  jq -r '.access_token // empty')" || true
[[ -n "${ts_token}" ]] ||
  die "Tailscale rejected TS_OAUTH_CLIENT_ID/TS_OAUTH_CLIENT_SECRET (wrong, revoked or mistyped)"

# Devices left from an earlier cluster make the new ones come up as
# agent-lab-kagent-1 and so on, which breaks every link and kubeconfig. A
# stopped profile keeps its devices' state, so only check for a new one.
if ! minikube profile list -o json 2>/dev/null |
  jq -e --arg p "${MINIKUBE_PROFILE}" '.valid[]? | select(.Name == $p)' >/dev/null; then
  leftover="$(printf 'header = "Authorization: Bearer %s"\n' "${ts_token}" |
    curl -fsS -K - https://api.tailscale.com/api/v2/tailnet/-/devices 2>/dev/null |
    jq -r '[.devices[]? | .hostname | select(startswith("agent-lab-"))] | unique | join(" ")' || true)"
  if [[ -n "${leftover}" ]]; then
    die "your tailnet still has ${leftover} from an earlier cluster. Remove them on the Machines page, then run again."
  fi
fi
unset ts_token

# Argo CD would only fail later, with "path does not exist".
if [[ ! "${GITOPS_REVISION}" =~ ^[0-9a-f]{7,40}$ ]]; then
  git ls-remote --exit-code "${GITOPS_REPO}" "refs/heads/${GITOPS_REVISION}" "refs/tags/${GITOPS_REVISION}" >/dev/null 2>&1 ||
    die "'${GITOPS_REVISION}' is not a branch or tag in ${GITOPS_REPO}. Push it, or set GITOPS_REVISION."
fi
# The skills image pushed below must be the one that revision's digest names.
git -C "${ROOT}" fetch -q "${GITOPS_REPO}" "${GITOPS_REVISION}" ||
  die "could not fetch ${GITOPS_REVISION} from ${GITOPS_REPO}"
cmp -s <(git -C "${ROOT}" show FETCH_HEAD:agents/skills-library/skills-digest.yaml) \
  "${ROOT}/agents/skills-library/skills-digest.yaml" ||
  die "skills/ here differs from ${GITOPS_REVISION}, so the agents would ask for a skills image this run doesn't push. Check out ${GITOPS_REVISION}, or set GITOPS_REVISION to this branch."

if [[ "$(minikube status -p "${DEV_PROFILE}" --format '{{.Host}}' 2>/dev/null || true)" == Running ]]; then
  warn "the dev cluster '${DEV_PROFILE}' is running too; both need about 26 GB of Docker memory ('make stop' frees it)"
fi
docker_mem="$(docker info --format '{{.MemTotal}}' 2>/dev/null || echo 0)"
want_gib="${MINIKUBE_MEMORY%g}"
if [[ "${want_gib}" =~ ^[0-9]+$ && "${docker_mem}" =~ ^[0-9]+$ ]] &&
  ((docker_mem > 0 && docker_mem < (want_gib + 1) * 1024 * 1024 * 1024)); then
  die "Docker has $((docker_mem / 1024 / 1024 / 1024)) GB of memory and this cluster asks for ${MINIKUBE_MEMORY}. Raise it in Docker Desktop (Settings > Resources) or lower GITOPS_MEMORY."
fi

# macOS AirPlay Receiver holds 5000 and Tilt's dev forward may hold its port;
# a forward that silently lands on the dev registry would push to the wrong
# cluster, so insist on a free port.
if curl -s -o /dev/null --max-time 2 "http://127.0.0.1:${REGISTRY_PORT}/"; then
  die "localhost:${REGISTRY_PORT} is in use (Tilt, AirPlay Receiver or an old port-forward). Set GITOPS_REGISTRY_PORT in .env."
fi

# --- 1-2. cluster and kagent ---------------------------------------------------

orig_context="$(kubectl config current-context 2>/dev/null || true)"
"${ROOT}/hack/cluster-up.sh"
# minikube start makes the new profile your current context. Put yours back
# and run the rest against a private copy (mode 600, deleted on exit, since it
# holds the cluster's client key).
if [[ -n "${orig_context}" && "${orig_context}" != "${KUBE_CONTEXT}" ]]; then
  kubectl config use-context "${orig_context}" >/dev/null
fi
tmp_kubeconfig="$(mktemp)"
kubectl config view --raw --minify --flatten --context "${KUBE_CONTEXT}" >"${tmp_kubeconfig}"
export KUBECONFIG="${tmp_kubeconfig}"
kubectl config use-context "${KUBE_CONTEXT}" >/dev/null

"${ROOT}/hack/kagent-install.sh"

# --- 3. skills library -------------------------------------------------------

# Agents reference localhost:5000/skills/acme@sha256:..., which atelet pulls
# from this cluster's registry addon. kubectl is started directly (not through
# kc) so that $! is kubectl itself and the trap really stops it.
log "pushing the skills library to the ${KUBE_CONTEXT} registry (via localhost:${REGISTRY_PORT})"
kubectl --context "${KUBE_CONTEXT}" -n kube-system port-forward svc/registry "${REGISTRY_PORT}:80" \
  --address 127.0.0.1 >/dev/null 2>&1 &
pf=$!
ready=0
for _ in $(seq 1 30); do
  kill -0 "${pf}" 2>/dev/null || die "the registry port-forward exited (kubectl -n kube-system get pods -l kubernetes.io/minikube-addons=registry)"
  if curl -fsS "http://127.0.0.1:${REGISTRY_PORT}/v2/" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 1
done
((ready)) || die "the ${KUBE_CONTEXT} registry did not answer on localhost:${REGISTRY_PORT}"
"${ROOT}/hack/skills-publish.sh"
kill "${pf}" 2>/dev/null || true
pf=""

# --- 4. Secrets and ConfigMaps from .env -------------------------------------

for ns in tailscale observability company kagent-triggers argocd; do
  kc create namespace "${ns}" --dry-run=client -o yaml | kc apply -f - >/dev/null
done

# The operator's OAuth client, piped in so it is never on a command line or in
# a temp file. The chart mounts this Secret when its values set no
# oauth.clientId.
printf 'client_id=%s\nclient_secret=%s\n' "${TS_OAUTH_CLIENT_ID}" "${TS_OAUTH_CLIENT_SECRET}" |
  kc -n tailscale create secret generic operator-oauth --from-env-file=/dev/stdin \
    --dry-run=client -o yaml | kc apply -f - >/dev/null
log "secret tailscale/operator-oauth updated"

# Your tailnet's domain, for the links Grafana, design-studio and the Slack bot
# hand out (deploy/gitops/overlays). Kept in the cluster so it stays out of git.
for ns in observability company kagent-triggers; do
  kc -n "${ns}" create configmap agent-lab-tailnet --from-literal=domain="${TS_TAILNET_DOMAIN}" \
    --dry-run=client -o yaml | kc apply -f - >/dev/null
done
log "configmap agent-lab-tailnet (domain ${TS_TAILNET_DOMAIN}) updated"

# Grafana's admin password (teammates sign in anonymously as Editor; this is
# for you and mcp-grafana). Made once and kept, so re-runs don't change it.
if ! kc -n observability get secret grafana-admin >/dev/null 2>&1; then
  printf 'password=%s\n' "$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom | head -c 32)" |
    kc -n observability create secret generic grafana-admin --from-env-file=/dev/stdin >/dev/null
  log "secret observability/grafana-admin created (make gitops-password shows it)"
fi

"${ROOT}/hack/secrets.sh"

# --- 5. Argo CD and the root app ---------------------------------------------

log "installing Argo CD (argo-cd chart ${ARGOCD_CHART_VERSION})"
helm --kube-context "${KUBE_CONTEXT}" upgrade --install argocd \
  oci://ghcr.io/argoproj/argo-helm/argo-cd --version "${ARGOCD_CHART_VERSION}" \
  --namespace argocd -f "${ROOT}/deploy/gitops/argocd-values.yaml" --wait --timeout 10m

log "applying the root app: ${GITOPS_REPO} @ ${GITOPS_REVISION}"
sed -e "s|__REPO__|${GITOPS_REPO}|g" -e "s|__REVISION__|${GITOPS_REVISION}|g" \
  "${ROOT}/deploy/gitops/root-app.yaml" | kc apply -f - >/dev/null

cat >&2 <<MSG

Argo CD is syncing. Watch it with: make gitops-status
Your kubectl context is unchanged; this cluster is context '${KUBE_CONTEXT}'.
Once the tailnet-access app is Healthy (and your tailnet policy is applied):

  Grafana        https://agent-lab-grafana.${TS_TAILNET_DOMAIN}   (teammates sign in as Editor)
  design-studio  https://agent-lab-studio.${TS_TAILNET_DOMAIN}
  kagent UI      https://agent-lab-kagent.${TS_TAILNET_DOMAIN}    (admins)
  Argo CD        https://agent-lab-argocd.${TS_TAILNET_DOMAIN}    (admins; user admin, make gitops-password)
  A2A API        https://agent-lab-api.${TS_TAILNET_DOMAIN}       (admins)
  webhooks       https://agent-lab-webhooks.${TS_TAILNET_DOMAIN}  (admins)
  kubectl        tailscale configure kubeconfig agent-lab-k8s
MSG
