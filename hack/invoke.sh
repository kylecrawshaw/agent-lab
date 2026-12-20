#!/usr/bin/env bash
# Send one message to a kagent Agent over A2A (JSON-RPC) and print the answer.
#
#   hack/invoke.sh <agent> <prompt...>
#   hack/invoke.sh hello "Where are you running?"
#   echo "check the demo namespace" | hack/invoke.sh k8s-triage -
#
# This is the same call any webhook or service can make; see triggers/ for one
# that does it for you. RAW=1 prints the full JSON-RPC response.
#
# With per-person identity (LAB_IDENTITY, docs/identity.md), send a person's
# token so MCP servers such as company-kb answer as them:
#   INVOKE_AS=alice hack/invoke.sh people-ops "What is the salary band for a Senior Engineer?"
#   KAGENT_BEARER="$(hack/token.sh bob)" hack/invoke.sh people-ops "..."
# Either sends Authorization: Bearer <token> and X-User-Id: <the token's email>,
# by default through oauth2-proxy on the UI's port (localhost:$KAGENT_UI_PORT),
# which checks the token before kagent sees it. KAGENT_A2A_URL overrides the
# address. With LAB_IDENTITY=locked kagent takes the user from the token
# alone, so a token is required and X-User-Id is not sent.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need curl jq

agent="${1:?usage: hack/invoke.sh <agent> <prompt...>}"
shift
prompt="$*"
[[ "${prompt}" == "-" ]] && prompt="$(cat)"
[[ -n "${prompt}" ]] || die "empty prompt"

bearer="${KAGENT_BEARER:-}"
if [[ -z "${bearer}" && -n "${INVOKE_AS:-}" ]]; then
  bearer="$("$(dirname "$0")/token.sh" "${INVOKE_AS}")" || die "no token for INVOKE_AS=${INVOKE_AS}"
fi
if [[ "${LAB_IDENTITY:-}" == locked && -z "${bearer}" ]]; then
  die "LAB_IDENTITY=locked: kagent needs a person's token. Set INVOKE_AS=alice (or bob), or KAGENT_BEARER (docs/identity.md)"
fi
# A person's token goes through oauth2-proxy (Tilt's kagent-ui port-forward
# with LAB_IDENTITY); without one, straight to the controller as before.
default_url="http://localhost:${KAGENT_API_PORT}"
[[ -z "${bearer}" ]] || default_url="http://localhost:${KAGENT_UI_PORT}"
url="${KAGENT_A2A_URL:-${default_url}}/agents/${KAGENT_NAMESPACE}/${agent}"
user_id="${KAGENT_USER_ID:-admin@kagent.dev}"
if [[ -n "${bearer}" ]]; then
  # The email claim from the token's payload; the token itself never goes on
  # a command line.
  payload="$(cut -d. -f2 <<<"${bearer}" | tr '_-' '/+')"
  while ((${#payload} % 4)); do payload+="="; done
  user_id="$(base64 -d <<<"${payload}" 2>/dev/null | jq -r '.email // empty' 2>/dev/null || true)"
  [[ -n "${user_id}" ]] || die "the token has no email claim"
fi
# Headers go to curl on stdin (-H @-), so a bearer is not visible in ps.
# In locked mode kagent ignores X-User-Id, so a token goes alone.
headers="X-User-Id: ${user_id}"
[[ -z "${bearer}" ]] || headers+=$'\n'"Authorization: Bearer ${bearer}"
[[ "${LAB_IDENTITY:-}" != locked ]] || headers="Authorization: Bearer ${bearer}"
id="cli-$(date +%s)-${RANDOM}"
body="$(jq -n --arg id "${id}" --arg text "${prompt}" '{
  jsonrpc: "2.0", id: $id, method: "SendMessage",
  params: {message: {messageId: $id, role: "ROLE_USER", parts: [{text: $text}]}}
}')"

log "POST ${url}${bearer:+ as ${user_id}}"
resp="$(printf '%s\n' "${headers}" | curl -sS --fail-with-body --max-time "${INVOKE_TIMEOUT:-600}" \
  -H 'Content-Type: application/json' \
  -H 'A2A-Version: 1.0' \
  -H @- \
  -d "${body}" "${url}")" || die "request failed: ${resp:-no response} (is the API port-forward up? 'tilt up' runs it)"

if [[ -n "${RAW:-}" ]]; then
  jq . <<<"${resp}"
  exit 0
fi
jq -r '
  if .error then "error \(.error.code): \(.error.message)"
  else (.result.task // .result.message) as $r
    | [ "session (contextId): \($r.contextId // "-")",
        "task: \($r.id // $r.taskId // "-")  state: \($r.status.state // "-")",
        "",
        # One artifact can arrive as many streamed parts: join them as they are.
        ( ([$r.artifacts[]? | [.parts[]?.text // empty] | join("") | select(. != "")] | join("\n")) as $art
          | if $art != "" then $art
            else ([$r.status.message.parts[]?.text // empty, $r.parts[]?.text // empty] | join("")) end )
      ] | join("\n")
  end' <<<"${resp}"
