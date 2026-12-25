#!/usr/bin/env bash
# Run tilt with .env loaded, so the Tiltfile sees the same ports and profile
# as the hack/ scripts:  hack/tilt.sh up | down | ci ...
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need tilt
export MINIKUBE_PROFILE KAGENT_NAMESPACE KAGENT_UI_PORT KAGENT_API_PORT GRAFANA_PORT BRIDGE_PORT
export KEYCLOAK_PORT ACCESS_BROKER_PORT
cd "${ROOT}"
exec tilt "$@"
