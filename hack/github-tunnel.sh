#!/usr/bin/env bash
# Publish the trigger bridge's GitHub listener through a temporary Cloudflare
# quick tunnel (https://<random>.trycloudflare.com). No Cloudflare account or
# token is needed, and nothing runs in the cluster: cloudflared runs here and
# forwards to Tilt's port-forward on localhost:${BRIDGE_GITHUB_PORT}.
#
# The URL changes every time this starts. It is written to .tunnel/github-url,
# and when GITHUB_APP_ID is set in .env the GitHub App's webhook URL (and the
# AGENT_BRIDGE_URL variable of GITHUB_BRIDGE_URL_REPOS) is updated to match;
# see hack/github-app-url.sh. Tilt runs this as the github-tunnel resource.
#
# Only the GitHub routes are behind that port, and they authenticate every
# request (see triggers/github/README.md), so the random URL is not the gate.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need cloudflared

url_file="${ROOT}/.tunnel/github-url"
mkdir -p "$(dirname "${url_file}")"
rm -f "${url_file}"
trap 'rm -f "${url_file}"' EXIT

log "starting a quick tunnel to http://localhost:${BRIDGE_GITHUB_PORT}"
# cloudflared will not start a quick tunnel while ~/.cloudflared/config.yaml
# exists (a named tunnel's config); move that file aside if it complains.
cloudflared tunnel --no-autoupdate \
  --url "http://localhost:${BRIDGE_GITHUB_PORT}" 2>&1 |
  while IFS= read -r line; do
    printf '%s\n' "${line}"
    if [[ ! -s "${url_file}" && "${line}" =~ (https://[a-z0-9-]+\.trycloudflare\.com) ]]; then
      url="${BASH_REMATCH[1]}"
      printf '%s\n' "${url}" >"${url_file}"
      log "GitHub App webhook URL: ${url}/github/webhook"
      log "Actions bridge-url:     ${url}"
      if [[ -n "${GITHUB_APP_ID:-}" ]]; then
        "${ROOT}/hack/github-app-url.sh" "${url}" || warn "could not update the GitHub App; run 'make github-app-url' once it is fixed"
      else
        log "set GITHUB_APP_ID in .env to update the GitHub App automatically, or run 'make github-app-url'"
      fi
    fi
  done
