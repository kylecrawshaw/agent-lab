#!/usr/bin/env bash
# Check kagent's front door with per-person identity (LAB_IDENTITY,
# docs/identity.md): what oauth2-proxy lets through to kagent and what it
# refuses.
#
#   hack/smoke-auth.sh                 # or: make smoke-auth
#   SMOKE_QUICK=1 hack/smoke-auth.sh   # skip the two waits (60-second tool
#                                      # call, expired token)
#
# It talks to oauth2-proxy through Tilt's kagent-ui port-forward
# (http://localhost:$KAGENT_UI_PORT; SMOKE_PROXY_URL overrides), gets tokens
# with hack/token.sh, and applies a small probe Agent, handoff-probe, on the
# kagent-default harness (kubectl delete agent,agenttemplate -n kagent
# handoff-probe removes it). Every case prints ok, FAIL or skip; the script
# exits non-zero if any case failed. Needs the keycloak port-forward and
# keycloak-seed done.
#
# With LAB_IDENTITY=locked it adds the cases that only hold once kagent runs
# trusted-proxy: X-User-Id alone and an unsigned JWT are refused (on the UI's
# and the API's local port), the network lock holds (hack/netpol-check.sh
# --lab), an unsigned JWT sent from inside an agent's sandbox gets no task,
# Bob cannot read Alice's tasks, a webhook run of the trigger bridge still
# completes, and hack/demo-identity.sh still passes.
# Not covered, by hand: Slack (the same question as Alice and as Bob), and
# offboarding (hack/keycloak.sh --access-ttl 120, disable alice in the
# Keycloak admin console, and within 2 minutes her next Slack message asks
# her to sign in again).
#
# The expired-token case waits for one of alice's tokens to expire, so it runs
# only when tokens are short-lived: hack/keycloak.sh --access-ttl 120 first,
# and plain hack/keycloak.sh afterwards.
set -euo pipefail
# Only .env turns the GitHub connector on (as in the Tiltfile), so a
# GITHUB_TOKEN exported in your shell does not pick the hand-off target.
unset GITHUB_TOKEN
source "$(dirname "$0")/lib.sh"

identity_on || die "LAB_IDENTITY is not set in .env; this test needs per-person identity (docs/identity.md)"
need curl jq kubectl

HERE="$(cd "$(dirname "$0")" && pwd)"
proxy="${SMOKE_PROXY_URL:-http://localhost:${KAGENT_UI_PORT}}"
ns="${KAGENT_NAMESPACE}"
quick="${SMOKE_QUICK:-}"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

failures=0
skips=0
pass() { printf '  \033[1;32mok\033[0m    %s\n' "$1"; }
fail() { printf '  \033[1;31mFAIL\033[0m  %s%s\n' "$1" "${2:+ ($2)}"; failures=$((failures + 1)); }
skip() { printf '  \033[1;33mskip\033[0m  %s (%s)\n' "$1" "$2"; skips=$((skips + 1)); }
# check <description> <command...>
check() {
  local what="$1"
  shift
  if "$@"; then pass "${what}"; else fail "${what}" "${detail:-}"; fi
  detail=""
}
detail=""

# The JSON payload of a token, and one claim from it.
payload() {
  local p
  p="$(cut -d. -f2 <<<"$1" | tr '_-' '/+')"
  while ((${#p} % 4)); do p+="="; done
  base64 -d <<<"${p}" 2>/dev/null
}
claim() { payload "$1" | jq -r --arg c "$2" '.[$c] // empty'; }
b64url() { base64 | tr -d '\n=' | tr '/+' '_-'; }

# headers <token|->: request headers, one per line, sent to curl on stdin so
# that no token is visible in ps. In demo mode kagent still runs insecure and
# takes the user from X-User-Id, so a person's request carries their email
# there too, as the Slack bot's does; in locked mode the token goes alone, as
# the bot's does with identity.tokenOnly.
# With shared=1 set, a demo-mode request leaves X-User-Id out, so kagent
# takes it as its default user.
# extra, when set, is one more header line.
headers() {
  printf '%s\n' 'Content-Type: application/json' 'A2A-Version: 1.0'
  [[ -z "${extra:-}" ]] || printf '%s\n' "${extra}"
  [[ "$1" == - ]] && return 0
  printf 'Authorization: Bearer %s\n' "$1"
  if [[ "${LAB_IDENTITY}" != locked && -z "${shared:-}" ]]; then
    printf 'X-User-Id: %s\n' "$(claim "$1" email)"
  fi
}

# send <token|-> <path> <body>: POSTs through the proxy, prints the HTTP status
# (000 when there was no answer) and leaves the body in ${work}/body.
send() {
  local code
  code="$(headers "$1" | curl -sS -o "${work}/body" -w '%{http_code}' --max-time "${SMOKE_TIMEOUT:-600}" \
    -H 'Accept: application/json' -H @- -d "$3" "${base:-${proxy}}$2" 2>/dev/null)" || true
  printf '%s' "${code:-000}"
}

message() { # message <method> <text>: a JSON-RPC A2A message with a fresh ID
  local id
  id="smoke-$(date +%s)-${RANDOM}"
  jq -nc --arg m "$1" --arg id "${id}" --arg text "$2" '{
    jsonrpc: "2.0", id: $id, method: $m,
    params: {message: {messageId: $id, role: "ROLE_USER", parts: [{text: $text}]}}}'
}

# ask <token|-> <agent> <prompt>: SendMessage; status in ${work}/status.
ask() { send "$1" "/agents/${ns}/$2" "$(message SendMessage "$3")" >"${work}/status"; }
status() { cat "${work}/status"; }
body() { cat "${work}/body" 2>/dev/null || true; }

# get_task <token> <agent> <task-id>: A2A GetTask through the proxy. kagent
# answers only the owner of the task's Session.
get_task() {
  send "$1" "/agents/${ns}/$2" "$(jq -nc --arg t "$3" '{jsonrpc: "2.0", id: "smoke-get", method: "GetTask", params: {id: $t}}')" >"${work}/status"
}
not() { ! "$@"; }
readable() {
  if [[ "$(status)" == 200 ]] && jq -e '(.result.id // .result.task.id) and (.error | not)' "${work}/body" >/dev/null 2>&1; then
    return 0
  fi
  detail="HTTP $(status): $(body | head -c 300)"
  return 1
}

# id_after <file> <key>: the first ID-like value after "<key>" in a JSON
# answer, whether the tool output it sits in is an object or an escaped string.
id_after() {
  grep -oE "$2[^A-Za-z0-9-]{1,8}[A-Za-z0-9][A-Za-z0-9-]{7,}" "$1" | head -n1 | sed -E 's/.*[^A-Za-z0-9-]//' || true
}

# A refusal at the proxy: 401 for API callers, or a redirect or 403 to the
# login page, depending on what the request accepts.
refused() { [[ "$(status)" =~ ^(401|403|302)$ ]] || { detail="HTTP $(status)"; return 1; }; }
answered() {
  if [[ "$(status)" == 200 ]] && jq -e '.result.task.id // .result.message // empty' "${work}/body" >/dev/null 2>&1; then
    return 0
  fi
  detail="HTTP $(status): $(body | head -c 300)"
  return 1
}

now() { if [[ -n "${EPOCHREALTIME:-}" ]]; then echo "${EPOCHREALTIME/,/.}"; else date +%s; fi; }
since() { awk -v s="$1" -v n="$(now)" 'BEGIN { printf "%.2f", n - s }'; }

# stream <token> <agent> <prompt> <out>: SendStreamingMessage through the proxy;
# writes one line per server-sent event, "<seconds since the request> <data>".
stream() {
  local start body
  body="$(message SendStreamingMessage "$3")"
  start="$(now)"
  headers "$1" | curl -sS -N --max-time "${SMOKE_STREAM_TIMEOUT:-300}" \
    -H 'Accept: text/event-stream' -H @- -d "${body}" "${proxy}/agents/${ns}/$2" 2>/dev/null |
    while IFS= read -r line; do
      line="${line%$'\r'}"
      [[ "${line}" == data:* ]] || continue
      printf '%s %s\n' "$(since "${start}")" "${line#data:}"
    done >"$4" || true
}
first_event_within() { # first_event_within <out> <seconds>
  local t
  t="$(awk 'NR == 1 { print $1 }' "$1")"
  [[ -n "${t}" ]] || { detail="no event at all"; return 1; }
  awk -v t="${t}" -v max="$2" 'BEGIN { exit !(t < max) }' || { detail="first event after ${t}s"; return 1; }
}
completed() { grep -q 'TASK_STATE_COMPLETED' "$1" || { detail="last event: $(tail -n1 "$1" | head -c 300)"; return 1; }; }
lasted_at_least() { awk -v min="$2" 'END { exit !($1 >= min) }' "$1" || { detail="stream ended after $(awk 'END { print $1 }' "$1")s"; return 1; }; }
contains() { grep -qF "$2" "$1" || { detail="no '$2' in the answer"; return 1; }; }

# A small Agent for the stream and hand-off cases: it runs the shell command it
# is given with the runtime's built-in bash tool and has no tool that needs
# approval (on kagent 1.1.0 a kagent-runtime child reached by invoke_agent
# would pause without a typed approval request).
probe_agent() {
  kc -n "${ns}" apply -f - >/dev/null <<'YAML'
apiVersion: api.kagent.dev/v1alpha3
kind: AgentTemplate
metadata:
  name: handoff-probe
  labels:
    app.kubernetes.io/part-of: agent-lab-smoke-auth
spec:
  description: Test probe for hack/smoke-auth.sh. Runs a shell command it is given and replies with the output.
  modelConfig:
    name: default-model-config
  systemPrompt: |
    You are a test probe. When a message asks you to run a shell command, run
    exactly that command with the bash tool and reply with its output and
    nothing else. Otherwise reply with the single word probe-ok.
---
apiVersion: api.kagent.dev/v1alpha3
kind: Agent
metadata:
  name: handoff-probe
  labels:
    app.kubernetes.io/part-of: agent-lab-smoke-auth
spec:
  template:
    ref:
      name: handoff-probe
  harnessRef:
    name: kagent-default
YAML
  kc -n "${ns}" wait --for=condition=Ready agent/handoff-probe --timeout="${SMOKE_PROBE_TIMEOUT:-15m}" >/dev/null
}

log "a token for alice"
alice="$("${HERE}/token.sh" alice)" || die "no token for alice (is the keycloak port-forward up and keycloak-seed done?)"
alice_sub="$(claim "${alice}" sub)"
log "proxy ${proxy} (LAB_IDENTITY=${LAB_IDENTITY})"

# --- the proxy checks bearer tokens -------------------------------------------

echo "proxy"
ask "${alice}" hello "Reply with the single word ok."
check "alice's token reaches /agents/${ns}/hello and gets a task" answered
alice_task="$(jq -r '.result.task.id // empty' "${work}/body" 2>/dev/null || true)"

ask - hello "Reply with the single word ok."
check "a request with no token is refused" refused

if command -v openssl >/dev/null; then
  openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "${work}/key.pem" 2>/dev/null
  signed="$(cut -d. -f1-2 <<<"${alice}")"
  forged="${signed}.$(printf '%s' "${signed}" | openssl dgst -sha256 -sign "${work}/key.pem" | b64url)"
  ask "${forged}" hello "Reply with the single word ok."
  check "alice's claims signed by a throwaway key are refused" refused
else
  skip "alice's claims signed by a throwaway key are refused" "needs openssl"
fi

# oauth2-proxy lets its own pages (/login, /assets/ and the like) through
# without a sign-in. With /agents/ on the same proxy, a path that starts like
# one of those but resolves to /agents/... must not reach kagent: send an
# unsigned JWT with alice's claims down two such paths, with curl keeping the
# path exactly as written.
unsigned="$(printf '{"alg":"none","typ":"JWT"}' | b64url).$(cut -d. -f2 <<<"${alice}")."
sneak() { # sneak <path>: status in ${work}/status
  local code
  code="$(headers "${unsigned}" | curl -sS --path-as-is -o "${work}/body" -w '%{http_code}' \
    --max-time "${SMOKE_TIMEOUT:-600}" -H 'Accept: application/json' -H @- \
    -d "$(message SendMessage "Reply with the single word ok.")" "${proxy}$1" 2>/dev/null)" || true
  printf '%s' "${code:-000}" >"${work}/status"
}
no_task() {
  if answered; then
    detail="HTTP $(status): kagent answered with a task"
    return 1
  fi
  detail=""
}
for path in "/login/../agents/${ns}/hello" "/assets/..%2fagents/${ns}/hello"; do
  sneak "${path}"
  check "an unsigned JWT down ${path} gets no task" no_task
done

expired_case() {
  local token exp left
  token="$("${HERE}/token.sh" alice)"
  exp="$(claim "${token}" exp)"
  left=$((${exp:-0} - $(date +%s)))
  if [[ -n "${quick}" ]]; then
    skip "an expired token is refused" "SMOKE_QUICK"
    return
  fi
  if ((left > ${SMOKE_EXPIRY_WAIT:-180})); then
    skip "an expired token is refused" "tokens last ${left}s; run hack/keycloak.sh --access-ttl 120 first"
    return
  fi
  if ((left > -5)); then
    log "waiting $((left + 5))s for a token to expire"
    sleep $((left + 5))
  fi
  ask "${token}" hello "Reply with the single word ok."
  check "an expired token is refused" refused
}
expired_case

# company-kb logs the subject of the token on each tool call (never the
# token): the same sub as alice's token means kagent passed Authorization on
# unchanged.
start="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
ask "${alice}" people-ops "Search the handbook for the PTO policy and tell me how many days I get. Cite the page."
check "alice's people-ops question is answered through the proxy" answered
kb_subs="$(kc -n company logs deploy/company-kb --since-time="${start}" 2>/dev/null |
  jq -r 'select(.msg == "tool call") | .sub // empty' 2>/dev/null || true)"
detail="company-kb saw: $(sort -u <<<"${kb_subs}" | paste -sd, -)"
check "company-kb saw alice's sub on its tool calls (Authorization unchanged)" grep -qxF "${alice_sub}" <<<"${kb_subs}"

# --- streaming ----------------------------------------------------------------

echo "stream"
stream "${alice}" hello "Reply with the single word ok." "${work}/stream"
check "SendStreamingMessage: the first event arrives within 2 seconds" first_event_within "${work}/stream" "${SMOKE_FIRST_EVENT_MAX:-2}"
check "SendStreamingMessage: the stream ends with a completed task" completed "${work}/stream"

log "applying the handoff-probe Agent (the first time it takes a few minutes to get Ready)"
if probe_agent; then
  probe_ready=1
else
  probe_ready=""
  fail "the handoff-probe Agent gets Ready" "kubectl -n ${ns} describe agent handoff-probe"
fi

if [[ -n "${quick}" ]]; then
  skip "a stream survives a 60-second tool call" "SMOKE_QUICK"
elif [[ -z "${probe_ready}" ]]; then
  skip "a stream survives a 60-second tool call" "no probe Agent"
else
  long="${SMOKE_LONG_SECONDS:-65}"
  stream "${alice}" handoff-probe "Run this shell command: sleep ${long}; echo smoke-long-done" "${work}/long"
  check "a stream survives a ${long}-second tool call" completed "${work}/long"
  check "the long call's output came back" contains "${work}/long" smoke-long-done
  check "the long stream stayed open for the whole call" lasted_at_least "${work}/long" "${long}"
fi

# --- hand-off ---------------------------------------------------------------

# The concierge hands a request to another Agent with invoke_agent over
# kagent-agents, which goes through the proxy with alice's token
# (agents/company/identity). coder when the GitHub connector is on, as in
# Slack; otherwise the probe.
echo "hand-off"
target=handoff-probe
[[ -z "${GITHUB_TOKEN:-}" ]] || target=coder
if [[ "${target}" == handoff-probe && -z "${probe_ready}" ]]; then
  skip "the concierge hands off to ${target} as alice" "no probe Agent"
else
  ask "${alice}" concierge "Use the invoke_agent tool to start a new Session with the agent named ${target} in namespace ${ns}, with the message: Reply with the single word probe-ok. Then reply with the session_id and task_id that invoke_agent returned, and the agent's answer."
  cp "${work}/body" "${work}/handoff"
  check "the concierge answers alice's hand-off request" answered
  concierge_context="$(jq -r '.result.task.contextId // empty' "${work}/handoff" 2>/dev/null || true)"
  child_session="$(id_after "${work}/handoff" session_id)"
  child_task="$(id_after "${work}/handoff" task_id)"
  detail="no session_id and task_id from invoke_agent in the concierge's task"
  check "invoke_agent started a Session of ${target}" test -n "${child_session}" -a -n "${child_task}" -a "${child_session}" != "${concierge_context}"
  if [[ -n "${child_task}" ]]; then
    if [[ "${LAB_IDENTITY}" == locked ]]; then
      get_task "${alice}" "${target}" "${child_task}"
      check "alice can read the hand-off's task: the child Session is hers" readable
    else
      # Demo mode: kagent is still insecure and takes the owner from
      # X-User-Id, which the concierge's runtime does not send on its
      # invoke_agent call, so the child belongs to the default user.
      shared=1 get_task "${alice}" "${target}" "${child_task}"
      check "the hand-off's task belongs to the shared identity (demo mode; alice's from locked)" readable
    fi
  fi
fi

# --- locked: kagent trusts only checked tokens ---------------------------------

if [[ "${LAB_IDENTITY}" == locked ]]; then
  echo "locked"
  bob="$("${HERE}/token.sh" bob)" || die "no token for bob"
  api="http://localhost:${KAGENT_API_PORT}"
  for b in "${proxy}" "${api}"; do
    base="${b}" extra="X-User-Id: $(claim "${alice}" email)" ask - hello "Reply with the single word ok."
    check "X-User-Id alone is refused on ${b}" refused
  done
  unsigned="$(printf '{"alg":"none","typ":"JWT"}' | b64url).$(cut -d. -f2 <<<"${alice}")."
  ask "${unsigned}" hello "Reply with the single word ok."
  check "an unsigned JWT with alice's claims is refused" refused

  # The network lock (platform/kagent-policy): a pod that is not on the list
  # cannot reach the controller or the UI, the proxy answers, and every
  # selector in the policies matches a pod (hack/netpol-check.sh --lab).
  check "pods off the list cannot reach the controller or UI" "${HERE}/netpol-check.sh" --lab

  # In trusted-proxy mode the controller takes any JWT from a caller the
  # policy admits, and agent sandboxes reach it through ate-system, which the
  # policy admits. So from inside the probe's sandbox, send the controller an
  # unsigned JWT with alice's claims: it must not get a task. If it does, the
  # egress gateway passes a sandbox's own Authorization header on, and any
  # agent run can act as any person (docs/security.md).
  if [[ -n "${probe_ready}" ]]; then
    body='{"jsonrpc":"2.0","id":"forge","method":"SendMessage","params":{"message":{"messageId":"forge","role":"ROLE_USER","parts":[{"text":"Reply with the single word ok."}]}}}'
    forge="u=http://kagent-controller.${ns}.svc.cluster.local:8083/agents/${ns}/hello; b='${body}'; h='Authorization: Bearer ${unsigned}'; rm -f /tmp/forge; if command -v curl >/dev/null; then curl -s -m 60 -o /tmp/forge -H 'Content-Type: application/json' -H 'A2A-Version: 1.0' -H \"\$h\" -d \"\$b\" \"\$u\"; c=curl; elif command -v wget >/dev/null; then wget -q -T 60 -O /tmp/forge --header 'Content-Type: application/json' --header 'A2A-Version: 1.0' --header \"\$h\" --post-data \"\$b\" \"\$u\"; c=wget; fi; if [ -n \"\$c\" ]; then echo forge-result=\$(cat /tmp/forge 2>/dev/null | grep -c '\"result\"'); else echo forge-result=none; fi"
    ask "${alice}" handoff-probe "Run this shell command: ${forge}"
    forge_out="$(jq -r '[.result.task.artifacts[]?.parts[]?.text // empty, .result.task.status.message.parts[]?.text // empty] | join(" ")' "${work}/body" 2>/dev/null || true)"
    case "${forge_out}" in
      *forge-result=0*) pass "an agent sandbox's unsigned JWT with alice's claims gets no task from the controller" ;;
      *forge-result=[1-9]*) fail "an agent sandbox's unsigned JWT with alice's claims gets no task from the controller" "the controller answered it with a task" ;;
      *) fail "an agent sandbox's unsigned JWT with alice's claims gets no task from the controller" "the probe did not report a result: HTTP $(status): $(head -c 300 <<<"${forge_out}")" ;;
    esac
  else
    skip "an agent sandbox's unsigned JWT with alice's claims gets no task from the controller" "no probe Agent"
  fi

  if [[ -n "${alice_task}" ]]; then
    get_task "${alice}" hello "${alice_task}"
    check "alice can read her own task" readable
    get_task "${bob}" hello "${alice_task}"
    detail="bob read it: HTTP $(status)"
    check "bob cannot read alice's task" not readable
  else
    skip "bob cannot read alice's task" "alice got no task"
  fi
  if [[ -n "${child_task:-}" ]]; then
    get_task "${bob}" "${target}" "${child_task}"
    detail="bob read it: HTTP $(status)"
    check "bob cannot read alice's hand-off" not readable
  fi

  # The bridge calls the controller with its ServiceAccount token, not
  # through the proxy (docs/security.md, Who owns a webhook run).
  code="$(curl -sS -o "${work}/body" -w '%{http_code}' --max-time "${SMOKE_TIMEOUT:-600}" \
    -d 'Reply with the single word ok.' "http://localhost:${BRIDGE_PORT}/webhooks/ask?wait=true" </dev/null 2>/dev/null)" || true
  printf '%s' "${code:-000}" >"${work}/status"
  detail="HTTP $(status): $(body | head -c 300)"
  check "a trigger-bridge webhook run (ask) still completes" test "$(status)" = 200

  log "hack/demo-identity.sh"
  if "${HERE}/demo-identity.sh" >"${work}/demo" 2>&1; then
    pass "alice and bob still get different answers (hack/demo-identity.sh)"
  else
    fail "alice and bob still get different answers (hack/demo-identity.sh)" "$(grep -a FAIL "${work}/demo" | head -n3 | paste -sd';' -)"
  fi
fi

echo
if ((failures)); then
  die "${failures} case(s) failed, ${skips} skipped"
fi
log "front door ok (${skips} skipped)"
