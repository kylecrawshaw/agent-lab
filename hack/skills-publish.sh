#!/usr/bin/env bash
# Package each skills library as an OCI image and push it to the minikube
# registry, then record its digest for kustomize.
#
#   skills/acme -> localhost:5000/skills/acme@sha256:...
#               -> agents/skills-library/skills-digest.yaml
#
# Needs the registry port-forward on localhost:${REGISTRY_PORT} (Tilt's
# `registry` resource runs it). Agents always reference localhost:5000, which
# atelet rewrites to the in-cluster registry, so REGISTRY_PORT only changes
# where this script pushes (macOS uses 5000 for AirPlay Receiver). With --no-push it only refreshes the digest file, which
# is what `make skills` does before you commit a skill change.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need go

push=(--push)
[[ "${1:-}" == "--no-push" ]] && push=()

cd "${ROOT}/tools/skillpack"
go run . --dir "${ROOT}/skills/acme" --ref localhost:5000/skills/acme \
  --push-registry "localhost:${REGISTRY_PORT}" \
  --write "${ROOT}/agents/skills-library/skills-digest.yaml" ${push[@]+"${push[@]}"}
