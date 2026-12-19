#!/usr/bin/env bash
# Send one message to a kagent Agent over A2A (JSON-RPC) and print the answer.
#
#   hack/invoke.sh <agent> <prompt...>
#   hack/invoke.sh hello "Where are you running?"
#   echo "check the demo namespace" | hack/invoke.sh k8s-triage -
#
# This is the same call any webhook or service can make; see triggers/ for one
# that does it for you. RAW=1 prints the full JSON-RPC response.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need curl jq

agent="${1:?usage: hack/invoke.sh <agent> <prompt...>}"
shift
prompt="$*"
[[ "${prompt}" == "-" ]] && prompt="$(cat)"
[[ -n "${prompt}" ]] || die "empty prompt"

url="${KAGENT_A2A_URL:-http://localhost:${KAGENT_API_PORT}}/agents/${KAGENT_NAMESPACE}/${agent}"
id="cli-$(date +%s)-${RANDOM}"
body="$(jq -n --arg id "${id}" --arg text "${prompt}" '{
  jsonrpc: "2.0", id: $id, method: "SendMessage",
  params: {message: {messageId: $id, role: "ROLE_USER", parts: [{text: $text}]}}
}')"

log "POST ${url}"
resp="$(curl -sS --fail-with-body --max-time "${INVOKE_TIMEOUT:-600}" \
  -H 'Content-Type: application/json' \
  -H 'A2A-Version: 1.0' \
  -H "X-User-Id: ${KAGENT_USER_ID:-admin@kagent.dev}" \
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
