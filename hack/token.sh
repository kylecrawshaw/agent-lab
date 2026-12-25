#!/usr/bin/env bash
# Print an access token for a lab person (LAB_IDENTITY, docs/identity.md).
#
#   hack/token.sh alice|bob
#   hack/token.sh alice | cut -d. -f2 | base64 -d 2>/dev/null | jq '{iss, aud, email, groups}'
#
# Uses the realm's lab-cli client (password grant) through the Keycloak
# port-forward. Lab only: the password is LAB_USER_PASSWORD from .env, sent to
# curl on stdin. KEYCLOAK_URL overrides the address (default
# http://localhost:$KEYCLOAK_PORT).
set -euo pipefail

usage() { echo "usage: hack/token.sh alice|bob" >&2; exit 2; }
[[ $# -eq 1 ]] || usage
case "$1" in
  alice | bob) person="$1" ;;
  *) usage ;;
esac

source "$(dirname "$0")/lib.sh"
need curl jq
[[ -n "${LAB_USER_PASSWORD:-}" ]] || die "LAB_USER_PASSWORD is not set in .env (docs/identity.md)"

url="${KEYCLOAK_URL:-http://localhost:${KEYCLOAK_PORT}}/realms/${KEYCLOAK_REALM}/protocol/openid-connect/token"
resp="$(printf '%s' "${LAB_USER_PASSWORD}" | curl -sS --max-time 20 \
  --data-urlencode grant_type=password \
  --data-urlencode client_id=lab-cli \
  --data-urlencode scope=openid \
  --data-urlencode "username=${person}" \
  --data-urlencode 'password@-' \
  "${url}")" || die "no answer from ${url} (is the keycloak port-forward up? 'tilt up' runs it)"

token="$(jq -r '.access_token // empty' <<<"${resp}" 2>/dev/null || true)"
if [[ -z "${token}" ]]; then
  die "no token for ${person}: $(jq -r '[.error, .error_description] | map(select(.)) | join(": ")' <<<"${resp}" 2>/dev/null || echo "${resp}")"
fi
printf '%s\n' "${token}"
