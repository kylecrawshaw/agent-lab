#!/usr/bin/env bash
# Stop the GitOps cluster (keeps its state), or delete it with --delete.
#
# Before a delete, the Tailscale ingresses are removed while the operator is
# still running, so it takes their agent-lab-* devices off your tailnet. The
# operator's own device (agent-lab-k8s) stays as an offline machine; remove it
# in the admin console.
set -euo pipefail
export LAB_TARGET=gitops
source "$(dirname "$0")/lib.sh"
need minikube kubectl

if [[ "${1:-}" == "--delete" ]] && kc get --raw /readyz >/dev/null 2>&1; then
  log "removing the tailnet ingresses so the operator logs their devices out"
  # Stop Argo CD first, or selfHeal puts the ingresses straight back.
  kc -n argocd scale statefulset argocd-application-controller --replicas=0 >/dev/null 2>&1 || true
  kc delete ingress -A -l agent-lab.dev/tailnet=true --ignore-not-found --wait=true --timeout=90s >/dev/null || true
  sleep 10
elif [[ "${1:-}" == "--delete" ]]; then
  warn "${MINIKUBE_PROFILE} isn't running, so its tailnet devices stay. Remove the agent-lab-* machines in the admin console, or the next gitops-up stops and asks you to."
fi
exec "$(dirname "$0")/cluster-down.sh" "$@"
