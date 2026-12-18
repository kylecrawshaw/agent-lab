#!/usr/bin/env bash
# Stop the cluster (keeps its state), or delete it with --delete.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need minikube

if [[ "${1:-}" == "--delete" ]]; then
  log "deleting minikube profile '${MINIKUBE_PROFILE}'"
  minikube delete -p "${MINIKUBE_PROFILE}"
else
  log "stopping minikube profile '${MINIKUBE_PROFILE}' (state is kept; 'make nuke' deletes it)"
  minikube stop -p "${MINIKUBE_PROFILE}"
fi
