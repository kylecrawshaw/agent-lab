#!/usr/bin/env bash
# Bring up the GitOps cluster (deploy/gitops/README.md): a second minikube
# profile that Argo CD deploys from this repo, with every app reachable only
# over your tailnet. Safe to re-run; each step is an install-or-upgrade.
#
#   1. minikube profile ${GITOPS_PROFILE} (hack/cluster-up.sh)
#   2. kagent + Agent Substrate (hack/kagent-install.sh)
#   3. the skills library into that cluster's registry (hack/skills-publish.sh)
#   4. Secrets and ConfigMaps from .env: model keys, Slack, connectors, the
#      Tailscale operator's OAuth client, your tailnet's domain
#   5. Argo CD (Helm), then the root app-of-apps (deploy/gitops/root-app.yaml)
#
# Nothing here touches your tailnet's policy: apply
# deploy/gitops/tailscale/policy.hujson in the admin console yourself.
set -euo pipefail
export LAB_TARGET=gitops
source "$(dirname "$0")/lib.sh"
need minikube kubectl helm jq curl go

ARGOCD_CHART_VERSION="${ARGOCD_CHART_VERSION:-10.20.12}"
GITOPS_REPO="${GITOPS_REPO:-https://github.com/kylecrawshaw/agent-lab.git}"
GITOPS_REVISION="${GITOPS_REVISION:-main}"

# --- check .env first, before anything is created ----------------------------

missing=()
for var in TS_OAUTH_CLIENT_ID TS_OAUTH_CLIENT_SECRET TS_TAILNET_DOMAIN; do
  [[ -n "${!var:-}" ]] || missing+=("${var}")
done
((${#missing[@]} == 0)) ||
  die "set ${missing[*]} in .env (see deploy/gitops/README.md, step 2)"
[[ "${TS_TAILNET_DOMAIN}" =~ ^[a-z0-9-]+(\.[a-z0-9-]+)*\.ts\.net$ ]] ||
  die "TS_TAILNET_DOMAIN '${TS_TAILNET_DOMAIN}' should look like tail1234.ts.net (admin console, DNS page)"
[[ "${GITOPS_REPO}" =~ ^https://[A-Za-z0-9./_-]+$ ]] ||
  die "GITOPS_REPO '${GITOPS_REPO}' should be an https git URL"
[[ "${GITOPS_REVISION}" =~ ^[A-Za-z0-9._/-]+$ ]] ||
  die "GITOPS_REVISION '${GITOPS_REVISION}' should be a branch, tag or commit"

# --- 1-2. cluster and kagent ---------------------------------------------------

"${ROOT}/hack/cluster-up.sh"
# kagent-install.sh and secrets.sh act on the current context only.
kubectl config use-context "${KUBE_CONTEXT}" >/dev/null
log "kubectl context is now '${KUBE_CONTEXT}'; switch back to the dev cluster with: kubectl config use-context agent-lab"
"${ROOT}/hack/kagent-install.sh"

# --- 3. skills library -------------------------------------------------------

# Agents reference localhost:5000/skills/acme@sha256:..., which atelet pulls
# from this cluster's registry addon. The digest depends only on skills/, so
# pushing from a checkout of GITOPS_REVISION gives the digest Argo CD deploys.
log "pushing the skills library to the ${KUBE_CONTEXT} registry"
kc -n kube-system port-forward svc/registry "${REGISTRY_PORT}:80" --address 127.0.0.1 >/dev/null 2>&1 &
pf=$!
trap 'kill "${pf}" 2>/dev/null || true' EXIT
for _ in $(seq 1 30); do
  curl -fsS "http://localhost:${REGISTRY_PORT}/v2/" >/dev/null 2>&1 && break
  sleep 1
done
"${ROOT}/hack/skills-publish.sh"
kill "${pf}" 2>/dev/null || true
if ! git -C "${ROOT}" diff --quiet -- agents/skills-library/skills-digest.yaml; then
  warn "skills/ here differs from what is committed: Argo CD deploys the committed digest"
  warn "from ${GITOPS_REVISION}. Commit and push agents/skills-library/skills-digest.yaml, or check out ${GITOPS_REVISION}."
fi

# --- 4. Secrets and ConfigMaps from .env -------------------------------------

for ns in tailscale observability company kagent-triggers argocd; do
  kc create namespace "${ns}" --dry-run=client -o yaml | kc apply -f - >/dev/null
done

# The operator's OAuth client, read from stdin, never from argv. The chart
# mounts this Secret when its values set no oauth.clientId.
log "secret tailscale/operator-oauth updated"
kc -n tailscale create secret generic operator-oauth --from-env-file=/dev/stdin \
  --dry-run=client -o yaml <<<"client_id=${TS_OAUTH_CLIENT_ID}
client_secret=${TS_OAUTH_CLIENT_SECRET}" | kc apply -f - >/dev/null

# Your tailnet's domain, for the links Grafana, design-studio and the Slack bot
# hand out (deploy/gitops/overlays). Kept in the cluster so it stays out of git.
for ns in observability company kagent-triggers; do
  kc -n "${ns}" create configmap agent-lab-tailnet --from-literal=domain="${TS_TAILNET_DOMAIN}" \
    --dry-run=client -o yaml | kc apply -f - >/dev/null
done
log "configmap agent-lab-tailnet (domain ${TS_TAILNET_DOMAIN}) updated"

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
Once the tailnet-access app is Healthy (and your tailnet policy is applied):

  kagent UI      https://agent-lab-kagent.${TS_TAILNET_DOMAIN}
  Grafana        https://agent-lab-grafana.${TS_TAILNET_DOMAIN}
  design-studio  https://agent-lab-studio.${TS_TAILNET_DOMAIN}
  Argo CD        https://agent-lab-argocd.${TS_TAILNET_DOMAIN}   (admin; password: make gitops-password)
  A2A API        https://agent-lab-api.${TS_TAILNET_DOMAIN}      (admin)
  webhooks       https://agent-lab-webhooks.${TS_TAILNET_DOMAIN} (admin)
  kubectl        tailscale configure kubeconfig agent-lab-k8s
MSG
