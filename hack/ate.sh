#!/usr/bin/env bash
# Run Agent Substrate's kubectl-ate plugin as the install's ate-client identity,
# which the kagent install makes a Substrate owner. Read-only examples:
#
#   hack/ate.sh get actors -a kagent         # one actor per kagent Session
#   hack/ate.sh get actor <name> -a kagent -o yaml
#   hack/ate.sh get workers                  # sandbox worker pods
#
# kubectl-ate is not installed by this repo: download v1.1.0 from the Agent
# Substrate releases (kagent 1.1.0 runs Substrate 1.1.0).
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need kubectl kubectl-ate

kubectl ate --context "${KUBE_CONTEXT}" \
  --token-file <(kc -n ate-system create token ate-client --duration 15m) \
  "$@"
