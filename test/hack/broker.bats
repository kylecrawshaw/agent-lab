#!/usr/bin/env bats
# The lab's access broker helpers (LAB_IDENTITY, step 3) without a cluster:
# hack/secrets.sh copies an optional Linear OAuth app into the broker's
# Secret, and hack/broker.sh calls the broker's bot API with the bot token on
# stdin only. kubectl and curl are stubs that record arguments and stdin.

setup() {
  TMP="$(mktemp -d)"
  cp -r "${BATS_TEST_DIRNAME}/../../hack" "${TMP}/hack"
  mkdir -p "${TMP}/bin"
  printf '%s\n' LAB_IDENTITY=demo >"${TMP}/.env"
  BOT_TOKEN='bot-token-Zq9'
}

teardown() {
  rm -rf "${TMP}"
}

# A kubectl for secrets.sh and broker.sh. Secret access-broker/access-broker
# holds BROKER_BOT_TOKEN and, when ${TMP}/linear-keys exists, the two Linear
# OAuth keys (and LINEAR_OAUTH_TOKEN_URL too when ${TMP}/linear-url exists).
# Arguments go to kubectl.calls, stdin to kubectl.stdin.
stub_kubectl() {
  cat >"${TMP}/bin/kubectl" <<STUB
#!/usr/bin/env bash
dir="\$(dirname "\$0")/.."
echo "\$*" >>"\${dir}/kubectl.calls"
b64() { printf '%s' "\$1" | base64 | tr -d '\n'; }
case " \$* " in
  *" config current-context "*) echo agent-lab ;;
  *" -n access-broker get secret access-broker "*)
    if [[ -e "\${dir}/linear-url" ]]; then
      printf '{"data":{"BROKER_BOT_TOKEN":"%s","LINEAR_OAUTH_CLIENT_ID":"%s","LINEAR_OAUTH_CLIENT_SECRET":"%s","LINEAR_OAUTH_TOKEN_URL":"%s"}}\n' \
        "\$(b64 ${BOT_TOKEN})" "\$(b64 old-id)" "\$(b64 old-secret)" "\$(b64 https://old.example/token)"
    elif [[ -e "\${dir}/linear-keys" ]]; then
      printf '{"data":{"BROKER_BOT_TOKEN":"%s","LINEAR_OAUTH_CLIENT_ID":"%s","LINEAR_OAUTH_CLIENT_SECRET":"%s"}}\n' \
        "\$(b64 ${BOT_TOKEN})" "\$(b64 old-id)" "\$(b64 old-secret)"
    else
      printf '{"data":{"BROKER_BOT_TOKEN":"%s"}}\n' "\$(b64 ${BOT_TOKEN})"
    fi
    ;;
  *" get secret "*) exit 1 ;;
  *" patch secret "*) ;;
  *" delete secret "*) ;;
  *" create namespace "*) echo "kind: Namespace" ;;
  *" create secret "*) cat >>"\${dir}/kubectl.stdin"; echo "kind: Secret" ;;
  *" apply -f - "*) cat >/dev/null ;;
  *) echo "unexpected kubectl call: \$*" >&2; exit 1 ;;
esac
STUB
  chmod +x "${TMP}/bin/kubectl"
}

# A curl that plays the broker (and Slack's auth.test). It answers with
# ${TMP}/answer (default: an empty JSON object) and the status in
# ${TMP}/status (default 200), the way `curl -w '\n%{http_code}'` prints them.
stub_curl() {
  cat >"${TMP}/bin/curl" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
echo "$*" >>"${dir}/curl.calls"
cat >>"${dir}/curl.stdin"
if [[ "$*" == *"slack.com/api/auth.test"* ]]; then
  echo '{"ok":true,"team_id":"TSLACK1"}'
  exit 0
fi
cat "${dir}/answer" 2>/dev/null || echo '{}'
printf '\n%s' "$(cat "${dir}/status" 2>/dev/null || echo 200)"
STUB
  chmod +x "${TMP}/bin/curl"
}

@test "secrets.sh copies a hand-made Linear OAuth app into the broker's Secret, on stdin" {
  stub_kubectl
  printf '%s\n' LINEAR_OAUTH_CLIENT_ID=lin-client-1 LINEAR_OAUTH_CLIENT_SECRET=lin-secret-2 >>"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  grep -qx 'LINEAR_OAUTH_CLIENT_ID=lin-client-1' "${TMP}/kubectl.stdin"
  grep -qx 'LINEAR_OAUTH_CLIENT_SECRET=lin-secret-2' "${TMP}/kubectl.stdin"
  ! grep -q 'lin-secret-2' "${TMP}/kubectl.calls"
  ! grep -q 'patch secret' "${TMP}/kubectl.calls"
}

@test "secrets.sh copies the Linear OAuth endpoint overrides only when they are set" {
  stub_kubectl
  printf '%s\n' LINEAR_OAUTH_CLIENT_ID=lin-client-1 LINEAR_OAUTH_CLIENT_SECRET=lin-secret-2 \
    LINEAR_OAUTH_TOKEN_URL=https://linear.example/oauth/token >>"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  grep -qx 'LINEAR_OAUTH_TOKEN_URL=https://linear.example/oauth/token' "${TMP}/kubectl.stdin"
  ! grep -q 'LINEAR_OAUTH_AUTHORIZE_URL\|LINEAR_OAUTH_REVOKE_URL' "${TMP}/kubectl.stdin"
}

@test "secrets.sh drops a Linear OAuth endpoint override that left .env" {
  stub_kubectl
  touch "${TMP}/linear-url"
  printf '%s\n' LINEAR_OAUTH_CLIENT_ID=lin-client-1 LINEAR_OAUTH_CLIENT_SECRET=lin-secret-2 >>"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  grep -qF -- '-n access-broker patch secret access-broker --type=json -p [{"op":"remove","path":"/data/LINEAR_OAUTH_TOKEN_URL"}]' "${TMP}/kubectl.calls"
  ! grep -q '/data/LINEAR_OAUTH_CLIENT_ID' "${TMP}/kubectl.calls"
}

@test "secrets.sh ignores the Linear OAuth endpoint overrides without a hand-made app" {
  stub_kubectl
  echo 'LINEAR_OAUTH_AUTHORIZE_URL=https://linear.example/oauth/authorize' >>"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  [[ "$output" == *"LINEAR_OAUTH_AUTHORIZE_URL is set but not used"* ]]
  ! grep -q 'linear.example' "${TMP}/kubectl.stdin"
}

@test "secrets.sh refuses only one of the two Linear OAuth settings" {
  stub_kubectl
  echo 'LINEAR_OAUTH_CLIENT_ID=lin-client-1' >>"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"set both LINEAR_OAUTH_CLIENT_ID and LINEAR_OAUTH_CLIENT_SECRET"* ]]
}

@test "secrets.sh removes the Linear OAuth keys once they leave .env, and keeps the rest" {
  stub_kubectl
  touch "${TMP}/linear-keys"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  grep -qF -- '-n access-broker patch secret access-broker --type=json -p [{"op":"remove","path":"/data/LINEAR_OAUTH_CLIENT_ID"}]' "${TMP}/kubectl.calls"
  grep -qF -- '-n access-broker patch secret access-broker --type=json -p [{"op":"remove","path":"/data/LINEAR_OAUTH_CLIENT_SECRET"}]' "${TMP}/kubectl.calls"
  ! grep -q 'delete secret access-broker' "${TMP}/kubectl.calls"
}

@test "secrets.sh ignores Linear OAuth settings exported in the shell" {
  stub_kubectl
  PATH="${TMP}/bin:${PATH}" LINEAR_OAUTH_CLIENT_ID=shell-id LINEAR_OAUTH_CLIENT_SECRET=shell-secret \
    run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  ! grep -q 'shell-' "${TMP}/kubectl.stdin"
}

@test "broker.sh prints usage for a missing or unknown command" {
  run "${TMP}/hack/broker.sh"
  [ "$status" -eq 2 ]
  [[ "$output" == *"usage: hack/broker.sh connect-link|connections|token"* ]]
  run "${TMP}/hack/broker.sh" token
  [ "$status" -eq 2 ]
  run "${TMP}/hack/broker.sh" revoke U123
  [ "$status" -eq 2 ]
  run "${TMP}/hack/broker.sh" token 'U1; rm -rf /'
  [ "$status" -eq 2 ]
}

@test "broker.sh refuses to run without LAB_IDENTITY" {
  : >"${TMP}/.env"
  stub_curl
  PATH="${TMP}/bin:${PATH}" run env -u LAB_IDENTITY "${TMP}/hack/broker.sh" connections T1/U1
  [ "$status" -ne 0 ]
  [[ "$output" == *"LAB_IDENTITY is not set"* ]]
  [ ! -e "${TMP}/curl.calls" ]
}

@test "broker.sh connect-link sends the bot token on stdin and asks for linear" {
  stub_kubectl
  stub_curl
  echo '{"url":"http://localhost:8093/connect/linear/start?state=abc","expiresAt":"2026-12-20T10:00:00Z"}' >"${TMP}/answer"
  echo 201 >"${TMP}/status"
  PATH="${TMP}/bin:${PATH}" SLACK_TEAM_ID=TTEAM9 run "${TMP}/hack/broker.sh" connect-link UBOB2
  [ "$status" -eq 0 ]
  [[ "$output" == *"/connect/linear/start?state=abc"* ]]
  grep -qF 'http://localhost:8093/v1/connect-links' "${TMP}/curl.calls"
  grep -qF '{"slackTeam":"TTEAM9","slackUser":"UBOB2","vendor":"linear"}' "${TMP}/curl.calls"
  grep -qx "Authorization: Bearer ${BOT_TOKEN}" "${TMP}/curl.stdin"
  ! grep -qF "${BOT_TOKEN}" "${TMP}/curl.calls"
}

@test "broker.sh connections takes a T.../U... person and calls the GET API" {
  stub_kubectl
  stub_curl
  echo '{"signedIn":true,"email":"bob@example.com","vendors":[]}' >"${TMP}/answer"
  PATH="${TMP}/bin:${PATH}" run env -u SLACK_TEAM_ID "${TMP}/hack/broker.sh" connections T1/UBOB2
  [ "$status" -eq 0 ]
  [[ "$output" == *'"signedIn": true'* ]]
  [[ "$(cat "${TMP}/curl.calls")" == *"-X GET"*"http://localhost:8093/v1/users/T1/UBOB2/connections"* ]]
}

@test "broker.sh finds the team with Slack's auth.test, token on stdin" {
  stub_kubectl
  stub_curl
  echo 'SLACK_BOT_TOKEN=xoxb-secret-bot' >>"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run env -u SLACK_TEAM_ID "${TMP}/hack/broker.sh" connections UBOB2
  [ "$status" -eq 0 ]
  grep -qF '/v1/users/TSLACK1/UBOB2/connections' "${TMP}/curl.calls"
  grep -qx 'Authorization: Bearer xoxb-secret-bot' "${TMP}/curl.stdin"
  ! grep -qF 'xoxb-secret-bot' "${TMP}/curl.calls"
}

@test "broker.sh token prints the claims and never the token" {
  stub_kubectl
  stub_curl
  payload="$(printf '{"sub":"sub-bob","email":"bob@example.com","aud":["kagent","access-broker"]}' |
    base64 | tr -d '=\n' | tr '/+' '_-')"
  jq -nc --arg t "hdr.${payload}.SIGNATURE-SECRET" '{accessToken: $t, expiresAt: "2026-12-20T10:15:00Z",
    subject: "sub-bob", email: "bob@example.com", groups: ["finance"]}' >"${TMP}/answer"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/broker.sh" token T1/UBOB2
  [ "$status" -eq 0 ]
  [[ "$output" == *'"email": "bob@example.com"'* ]]
  [[ "$output" == *'"access-broker"'* ]]
  [[ "$output" != *"SIGNATURE-SECRET"* ]]
  [[ "$output" != *"${payload}"* ]]
}

@test "broker.sh reports a broker error and exits non-zero" {
  stub_kubectl
  stub_curl
  echo '{"error":"not_signed_in","reason":"none"}' >"${TMP}/answer"
  echo 404 >"${TMP}/status"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/broker.sh" token T1/UALICE1
  [ "$status" -ne 0 ]
  [[ "$output" == *"not_signed_in"* ]]
  [[ "$output" == *"HTTP 404"* ]]
}
