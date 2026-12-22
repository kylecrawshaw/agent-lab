#!/usr/bin/env bash
# Point the GitHub App's webhook at the bridge's current public URL.
#
#   hack/github-app-url.sh [https://<host>]   (default: the URL in .tunnel/github-url)
#
# Signs a short-lived App JWT with the App's private key and calls
# PATCH /app/hook/config, setting the webhook URL to <host>/github/webhook,
# the content type to json and, when GITHUB_WEBHOOK_SECRET is set, the secret,
# so the App and the bridge always agree. Then, for each repository in
# GITHUB_BRIDGE_URL_REPOS, sets the Actions variable AGENT_BRIDGE_URL to <host>
# with the gh CLI (which needs to be signed in with access to those repos).
#
# Needs in .env: GITHUB_APP_ID (the App ID, or its Client ID) and
# GITHUB_APP_PRIVATE_KEY_FILE (path to the .pem from the App's settings, kept
# outside the repository). The key is only read by openssl, never printed.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need curl openssl jq

api="${GITHUB_API_URL:-https://api.github.com}"
url="${1:-}"
if [[ -z "${url}" ]]; then
  [[ -s "${ROOT}/.tunnel/github-url" ]] ||
    die "no tunnel URL: start the github-tunnel resource in Tilt (or 'make github-tunnel'), or pass a URL"
  url="$(<"${ROOT}/.tunnel/github-url")"
fi
url="${url%/}"
[[ "${url}" =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ ]] || die "expected https://<host>, got '${url}'"

[[ -n "${GITHUB_APP_ID:-}" ]] || die "set GITHUB_APP_ID in .env (the App's settings page shows it)"
key="${GITHUB_APP_PRIVATE_KEY_FILE:-}"
[[ -n "${key}" && -r "${key}" ]] || die "set GITHUB_APP_PRIVATE_KEY_FILE in .env to the App's private key (.pem)"

b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }

# App JWT: RS256, issued a minute in the past for clock drift, valid 9 minutes.
now="$(date +%s)"
header="$(printf '{"alg":"RS256","typ":"JWT"}' | b64url)"
payload="$(jq -cn --arg iss "${GITHUB_APP_ID}" --argjson now "${now}" \
  '{iat: ($now - 60), exp: ($now + 540), iss: $iss}' | b64url)"
signature="$(printf '%s.%s' "${header}" "${payload}" | openssl dgst -sha256 -sign "${key}" -binary | b64url)"
jwt="${header}.${payload}.${signature}"

body="$(jq -cn --arg url "${url}/github/webhook" --arg secret "${GITHUB_WEBHOOK_SECRET:-}" \
  '{url: $url, content_type: "json", insecure_ssl: "0"} + (if $secret != "" then {secret: $secret} else {} end)')"

resp="$(curl -sS --fail-with-body -X PATCH "${api}/app/hook/config" \
  -H "Authorization: Bearer ${jwt}" \
  -H "Accept: application/vnd.github+json" \
  -H "X-GitHub-Api-Version: 2022-11-28" \
  --data-binary @- <<<"${body}")" || die "GitHub refused the update: ${resp:-no response}"
log "GitHub App webhook URL is now $(jq -r .url <<<"${resp}")"
[[ -n "${GITHUB_WEBHOOK_SECRET:-}" ]] && log "GitHub App webhook secret set from GITHUB_WEBHOOK_SECRET"

if [[ -n "${GITHUB_BRIDGE_URL_REPOS:-}" ]]; then
  need gh
  for repo in ${GITHUB_BRIDGE_URL_REPOS//,/ }; do
    gh variable set AGENT_BRIDGE_URL --repo "${repo}" --body "${url}"
    log "${repo}: AGENT_BRIDGE_URL=${url}"
  done
fi
