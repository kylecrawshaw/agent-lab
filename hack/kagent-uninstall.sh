#!/usr/bin/env bash
# Remove kagent and Agent Substrate but keep the cluster.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need kagent kubectl

current="$(kubectl config current-context 2>/dev/null || true)"
[[ "${current}" == "${KUBE_CONTEXT}" ]] ||
  die "current kubectl context is '${current}', expected '${KUBE_CONTEXT}'"

log "uninstalling kagent and Agent Substrate from ${KUBE_CONTEXT}"
kagent --namespace "${KAGENT_NAMESPACE}" uninstall --delete-worker-pools
