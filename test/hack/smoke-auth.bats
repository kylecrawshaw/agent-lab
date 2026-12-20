#!/usr/bin/env bats
# hack/smoke-auth.sh against stand-ins: curl plays Keycloak and oauth2-proxy
# (it lets a request through only with a lab token that has not expired),
# kubectl answers the apply, wait and log calls. No cluster, no network.

setup() {
  TMP="$(mktemp -d)"
  cp -r "${BATS_TEST_DIRNAME}/../../hack" "${TMP}/hack"
  mkdir -p "${TMP}/bin"
  cat >"${TMP}/.env" <<'ENV'
LAB_IDENTITY=demo
LAB_ALICE_EMAIL=alice@example.com
LAB_BOB_EMAIL=bob@example.com
LAB_USER_PASSWORD=pw
ENV
  stub_curl
  stub_kubectl
  stub_netpol_check
}

teardown() {
  rm -rf "${TMP}"
}

# Tokens are "hdr.<payload>.sig-<user>". The proxy accepts a bearer whose
# signature is sig-alice or sig-bob and whose exp has not passed; with
# STUB_OPEN=1 it lets everything through. Each request's headers go to
# curl.headers. The caller is X-User-Id's name when the request has one;
# otherwise the token's person in locked mode and "admin" in demo mode, as in
# kagent. STUB_OWNER (default: admin in demo mode, alice in locked) owns
# every task: a GetTask by anyone else is answered with an error.
stub_curl() {
  cat >"${TMP}/bin/curl" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
out="" body="" url="" stream=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -o) out="$2"; shift ;;
    -d) body="$2"; shift ;;
    -N) stream=1 ;;
    -w | -H | --max-time | --data-urlencode) [[ "$1" == --data-urlencode ]] && url+=" $2"; shift ;;
    http*) url="$1${url}" ;;
  esac
  shift
done
if [[ "${url}" == *openid-connect/token* ]]; then
  cat >/dev/null
  user="$(sed -E 's/.*username=([a-z]+).*/\1/' <<<"${url}")"
  payload="$(jq -nc --arg u "${user}" --argjson exp "$(($(date +%s) + ${STUB_TTL:-900}))" \
    '{email: "\($u)@example.com", sub: "sub-\($u)", exp: $exp}' | base64 | tr -d '=\n' | tr '/+' '_-')"
  printf '{"access_token":"hdr.%s.sig-%s"}\n' "${payload}" "${user}"
  exit 0
fi
echo "${url}" >>"${dir}/curl.urls"
if [[ "${url}" == *"/webhooks/ask"* ]]; then
  echo '{"state":"TASK_STATE_COMPLETED","text":"ok"}' >"${out}"
  printf '%s' "${STUB_WEBHOOK_STATUS:-200}"
  exit 0
fi
headers="$(cat)"
printf '%s\n--\n' "${headers}" >>"${dir}/curl.headers"
token="$(sed -nE 's/^Authorization: Bearer (.*)$/\1/p' <<<"${headers}")"
user=""
if [[ "${token}" =~ \.sig-(alice|bob)$ ]]; then
  p="$(cut -d. -f2 <<<"${token}" | tr '_-' '/+')"
  while ((${#p} % 4)); do p+="="; done
  exp="$(base64 -d <<<"${p}" | jq -r .exp)"
  (( exp > $(date +%s) )) && user="${BASH_REMATCH[1]}"
fi
# STUB_SKIP_AUTH=1: a proxy whose skip-auth routes match /login/ and /assets/
# before the path is resolved, so it lets anything down them through.
if [[ -n "${STUB_SKIP_AUTH:-}" && "${url}" =~ ^https?://[^/]+/(login|assets)/ ]]; then
  user=skipped
fi
if [[ -z "${user}" && -z "${STUB_OPEN:-}" ]]; then
  [[ -n "${stream}" ]] && exit 0
  [[ -z "${out}" ]] && { echo 'Unauthorized'; exit 22; }  # invoke.sh: --fail-with-body
  echo 'Unauthorized' >"${out}"
  printf 401
  exit 0
fi
caller="$(sed -nE 's/^X-User-Id: ([^@]*)@.*$/\1/p' <<<"${headers}")"
if [[ -z "${caller}" ]]; then
  caller=admin
  [[ "${LAB_IDENTITY}" != locked ]] || caller="${user}"
fi
owner="${STUB_OWNER:-admin}"
[[ -n "${STUB_OWNER:-}" || "${LAB_IDENTITY}" != locked ]] || owner=alice
method="$(jq -r .method <<<"${body}")"
text="$(jq -r '.params.message.parts[0].text // empty' <<<"${body}")"
if [[ -n "${stream}" ]]; then
  printf 'data: {"result":{"task":{"id":"t-s","status":{"state":"TASK_STATE_SUBMITTED"}}}}\n\n'
  if [[ "${text}" == *smoke-long-done* ]]; then
    printf 'data: {"result":{"artifactUpdate":{"artifact":{"parts":[{"text":"smoke-long-done"}]}}}}\n\n'
  fi
  printf 'data: {"result":{"statusUpdate":{"status":{"state":"TASK_STATE_COMPLETED"},"final":true}}}\n\n'
  exit 0
fi
case "${method}" in
  GetTask)
    if [[ "${caller}" == "${owner}" ]]; then
      resp="$(jq -n '{jsonrpc: "2.0", id: "1", result: {id: "t-1", contextId: "c-1", status: {state: "TASK_STATE_COMPLETED"}}}')"
    else
      resp="$(jq -n '{jsonrpc: "2.0", id: "1", error: {code: -32001, message: "task not found"}}')"
    fi
    ;;
  *)
    answer="answer for ${caller}"
    # The probe running the sandbox's forged-JWT request: STUB_FORGE_RESULT
    # tasks came back (default 0).
    [[ "${text}" != *"forge-result="* ]] || answer="forge-result=${STUB_FORGE_RESULT:-0}"
    if [[ "${text}" == *"salary band"* ]]; then
      answer="The handbook pages I can read do not list salary bands."
      [[ "${caller}" == "${STUB_BAND_READER:-alice}" ]] && answer='Senior Engineer: $171,500 to $214,500. Source: compensation-bands.md'
    fi
    resp="$(jq -n --arg t "${answer}" '{jsonrpc: "2.0", id: "1", result: {task: {id: "t-1", contextId: "c-1",
      status: {state: "TASK_STATE_COMPLETED"}, artifacts: [{parts: [{text: $t}]}],
      history: [{parts: [{data: {response: {structuredContent: {session_id: "child-session-1", task_id: "child-task-1"}}}}]}]}}}')"
    ;;
esac
# With -o (smoke-auth.sh) the body goes to the file and the status to
# stdout; without it (invoke.sh) the body goes to stdout.
if [[ -n "${out}" ]]; then
  printf '%s\n' "${resp}" >"${out}"
  printf 200
else
  printf '%s\n' "${resp}"
fi
STUB
  chmod +x "${TMP}/bin/curl"
}

# company-kb's log names STUB_KB_SUB (default sub-alice) on a tool call.
stub_kubectl() {
  cat >"${TMP}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
echo "$*" >>"${dir}/kubectl.calls"
case " $* " in
  *" apply "*) cat >"${dir}/kubectl.applied" ;;
  *" wait "*) ;;
  *" logs "*) printf '{"msg":"tool call","tool":"search_handbook","sub":"%s"}\n' "${STUB_KB_SUB:-sub-alice}" ;;
  *) ;;
esac
STUB
  chmod +x "${TMP}/bin/kubectl"
}

# hack/netpol-check.sh records its arguments and exits STUB_NETPOL (default 0).
stub_netpol_check() {
  cat >"${TMP}/hack/netpol-check.sh" <<'STUB'
#!/usr/bin/env bash
echo "$*" >>"$(dirname "$0")/../netpol-check.calls"
exit "${STUB_NETPOL:-0}"
STUB
  chmod +x "${TMP}/hack/netpol-check.sh"
}

smoke() {
  PATH="${TMP}/bin:${PATH}" run env -u KAGENT_UI_PORT -u SMOKE_PROXY_URL "$@" "${TMP}/hack/smoke-auth.sh"
}

@test "smoke-auth.sh refuses to run without LAB_IDENTITY" {
  rm "${TMP}/.env"
  smoke -u LAB_IDENTITY
  [ "$status" -ne 0 ]
  [[ "$output" == *"LAB_IDENTITY is not set"* ]]
  [ ! -e "${TMP}/curl.urls" ]
}

@test "smoke-auth.sh passes against a proxy that checks tokens" {
  smoke SMOKE_QUICK=1
  [ "$status" -eq 0 ]
  [[ "$output" == *"ok"*"alice's token reaches /agents/kagent/hello and gets a task"* ]]
  [[ "$output" == *"ok"*"a request with no token is refused"* ]]
  [[ "$output" == *"ok"*"company-kb saw alice's sub"* ]]
  [[ "$output" == *"ok"*"the first event arrives within 2 seconds"* ]]
  [[ "$output" == *"skip"*"60-second tool call"* ]]
  [[ "$output" != *FAIL* ]]
  # Everything went to the proxy on the UI's port, never to the controller.
  ! grep -qv '^http://localhost:8082/' "${TMP}/curl.urls"
  # The probe Agent is applied on the kagent-default harness.
  grep -q 'name: handoff-probe' "${TMP}/kubectl.applied"
  grep -q 'name: kagent-default' "${TMP}/kubectl.applied"
  # Tokens travel in headers on stdin; demo mode adds the email as X-User-Id.
  grep -qx 'X-User-Id: alice@example.com' "${TMP}/curl.headers"
}

@test "smoke-auth.sh refuses a forged signature" {
  command -v openssl >/dev/null || skip "needs openssl"
  smoke SMOKE_QUICK=1
  [ "$status" -eq 0 ]
  [[ "$output" == *"ok"*"signed by a throwaway key are refused"* ]]
}

@test "smoke-auth.sh: an unsigned JWT down the proxy's skip-auth paths gets no task" {
  smoke SMOKE_QUICK=1
  [ "$status" -eq 0 ]
  [[ "$output" == *"ok"*"an unsigned JWT down /login/../agents/kagent/hello gets no task"* ]]
  [[ "$output" == *"ok"*"an unsigned JWT down /assets/..%2fagents/kagent/hello gets no task"* ]]
  grep -qxF 'http://localhost:8082/login/../agents/kagent/hello' "${TMP}/curl.urls"
  grep -qxF 'http://localhost:8082/assets/..%2fagents/kagent/hello' "${TMP}/curl.urls"
}

@test "smoke-auth.sh fails when a skip-auth path lets an unsigned JWT through" {
  smoke SMOKE_QUICK=1 STUB_SKIP_AUTH=1
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"an unsigned JWT down /login/../agents/kagent/hello gets no task (HTTP 200: kagent answered"* ]]
  [[ "$output" == *"FAIL"*"an unsigned JWT down /assets/..%2fagents/kagent/hello gets no task"* ]]
}

@test "smoke-auth.sh fails when the proxy lets a request without a token through" {
  smoke SMOKE_QUICK=1 STUB_OPEN=1
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"a request with no token is refused (HTTP 200)"* ]]
}

@test "smoke-auth.sh fails when company-kb sees another subject" {
  smoke SMOKE_QUICK=1 STUB_KB_SUB=sub-admin
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"company-kb saw alice's sub"*"company-kb saw: sub-admin"* ]]
}

@test "smoke-auth.sh runs the long call and skips the expiry wait for 15-minute tokens" {
  smoke SMOKE_LONG_SECONDS=0
  [ "$status" -eq 0 ]
  [[ "$output" == *"ok"*"a stream survives a 0-second tool call"* ]]
  [[ "$output" == *"ok"*"the long call's output came back"* ]]
  [[ "$output" == *"skip"*"an expired token is refused (tokens last"*"--access-ttl 120"* ]]
}

@test "smoke-auth.sh waits for a short-lived token to expire and sees it refused" {
  smoke SMOKE_QUICK= STUB_TTL=2 SMOKE_LONG_SECONDS=0 SMOKE_EXPIRY_WAIT=5
  [[ "$output" == *"ok"*"an expired token is refused"* ]]
}

@test "smoke-auth.sh hands off to the probe and reads the child as the shared identity in demo mode" {
  smoke SMOKE_QUICK=1
  [ "$status" -eq 0 ]
  [[ "$output" == *"ok"*"invoke_agent started a Session of handoff-probe"* ]]
  [[ "$output" == *"ok"*"the hand-off's task belongs to the shared identity"* ]]
  grep -q '/agents/kagent/concierge$' "${TMP}/curl.urls"
  grep -q '/agents/kagent/handoff-probe$' "${TMP}/curl.urls"
}

@test "smoke-auth.sh hands off to coder when the GitHub connector is on" {
  echo 'GITHUB_TOKEN=ghp_test' >>"${TMP}/.env"
  smoke SMOKE_QUICK=1
  [ "$status" -eq 0 ]
  [[ "$output" == *"ok"*"invoke_agent started a Session of coder"* ]]
  grep -q '/agents/kagent/coder$' "${TMP}/curl.urls"
}

@test "smoke-auth.sh fails when the hand-off belongs to someone else" {
  smoke SMOKE_QUICK=1 STUB_OWNER=bob
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"the hand-off's task belongs to the shared identity"* ]]
}

locked_env() {
  sed -i 's/^LAB_IDENTITY=.*/LAB_IDENTITY=locked/' "${TMP}/.env"
}

@test "smoke-auth.sh in locked mode passes when only checked tokens get through" {
  locked_env
  smoke SMOKE_QUICK=1
  [ "$status" -eq 0 ]
  [[ "$output" == *"ok"*"X-User-Id alone is refused on http://localhost:8082"* ]]
  [[ "$output" == *"ok"*"X-User-Id alone is refused on http://localhost:8083"* ]]
  [[ "$output" == *"ok"*"an unsigned JWT with alice's claims is refused"* ]]
  [[ "$output" == *"ok"*"alice can read her own task"* ]]
  [[ "$output" == *"ok"*"bob cannot read alice's task"* ]]
  [[ "$output" == *"ok"*"alice can read the hand-off's task: the child Session is hers"* ]]
  [[ "$output" == *"ok"*"bob cannot read alice's hand-off"* ]]
  [[ "$output" == *"ok"*"a trigger-bridge webhook run (ask) still completes"* ]]
  [[ "$output" == *"ok"*"alice and bob still get different answers"* ]]
  [[ "$output" == *"ok"*"pods off the list cannot reach the controller or UI"* ]]
  [ "$(cat "${TMP}/netpol-check.calls")" = "--lab" ]
  [[ "$output" == *"ok"*"an agent sandbox's unsigned JWT with alice's claims gets no task from the controller"* ]]
  grep -q '/agents/kagent/handoff-probe$' "${TMP}/curl.urls"
  # Locked mode sends no X-User-Id beside a token.
  # (Each request's headers end with a "--" line.)
  [ "$(awk '/^--$/ { if (a && u) n++; a = u = 0; next } /^Authorization:/ { a = 1 } /^X-User-Id:/ { u = 1 } END { print n + 0 }' "${TMP}/curl.headers")" -eq 0 ]
  grep -q '^X-User-Id: alice@example.com$' "${TMP}/curl.headers"  # the X-User-Id-alone cases
}

@test "smoke-auth.sh does not run the network check in demo mode" {
  smoke SMOKE_QUICK=1
  [ "$status" -eq 0 ]
  [ ! -e "${TMP}/netpol-check.calls" ]
  [[ "$output" != *"agent sandbox"* ]]
}

@test "smoke-auth.sh in locked mode fails when the network lock does not hold or a sandbox's JWT gets a task" {
  locked_env
  smoke SMOKE_QUICK=1 STUB_NETPOL=1 STUB_FORGE_RESULT=1
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"pods off the list cannot reach the controller or UI"* ]]
  [[ "$output" == *"FAIL"*"an agent sandbox's unsigned JWT with alice's claims gets no task from the controller (the controller answered it with a task)"* ]]
}

@test "smoke-auth.sh in locked mode fails when the probe does not report the sandbox's result" {
  locked_env
  smoke SMOKE_QUICK=1 STUB_FORGE_RESULT=none
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"gets no task from the controller (the probe did not report a result"* ]]
}

@test "smoke-auth.sh in locked mode fails when bob can read alice's task" {
  locked_env
  smoke SMOKE_QUICK=1 STUB_OPEN=1 STUB_OWNER=bob
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"X-User-Id alone is refused"* ]]
  [[ "$output" == *"FAIL"*"an unsigned JWT with alice's claims is refused"* ]]
}

@test "smoke-auth.sh in locked mode fails when the webhook run fails or bob sees the band" {
  locked_env
  smoke SMOKE_QUICK=1 STUB_WEBHOOK_STATUS=401 STUB_BAND_READER=bob
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"a trigger-bridge webhook run (ask) still completes (HTTP 401"* ]]
  [[ "$output" == *"FAIL"*"alice and bob still get different answers"* ]]
}
