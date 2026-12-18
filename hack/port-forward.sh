#!/usr/bin/env bash
# Keep a kubectl port-forward up across pod restarts. Tilt runs this as a
# serve_cmd: hack/port-forward.sh <namespace> <service> <local>:<remote>
set -uo pipefail
source "$(dirname "$0")/lib.sh"
ns="$1" svc="$2" ports="$3"
while true; do
  kc -n "${ns}" port-forward "svc/${svc}" "${ports}" --address 127.0.0.1
  warn "port-forward to ${ns}/${svc} exited; retrying in 2s"
  sleep 2
done
