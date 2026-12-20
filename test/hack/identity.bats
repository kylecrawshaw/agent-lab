#!/usr/bin/env bats
# Per-person identity scripts (LAB_IDENTITY, docs/identity.md), without a
# cluster: kubectl is a stub that records its arguments and what it was sent
# on stdin, so tests can check that secrets travel on stdin only.

setup() {
  TMP="$(mktemp -d)"
  cp -r "${BATS_TEST_DIRNAME}/../../hack" "${TMP}/hack"
  mkdir -p "${TMP}/bin" "${TMP}/platform/keycloak"
  cp "${BATS_TEST_DIRNAME}/../../platform/keycloak/realm.json" "${TMP}/platform/keycloak/"
  REALM_JSON="${BATS_TEST_DIRNAME}/../../platform/keycloak/realm.json"
}

teardown() {
  rm -rf "${TMP}"
}

# A kubectl that answers just enough for keycloak.sh and secrets.sh. Every
# call's arguments go to kubectl.calls and its stdin (if any) to kubectl.stdin.
# Secrets listed in ${TMP}/secrets (one "ns/name" per line) exist, each with
# the JSON in ${TMP}/secret.data if that file exists, else with no keys.
stub_kubectl() {
  cat >"${TMP}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
echo "$*" >>"${dir}/kubectl.calls"
args=" $* "
read_stdin() { cat >>"${dir}/kubectl.stdin"; echo >>"${dir}/kubectl.stdin"; }
case "${args}" in
  *" config current-context "*) echo agent-lab ;;
  *" rollout status "*) ;;
  *" bash -c "*) ;;  # kcadm login inside the pod
  *" exec -i "*)
    read_stdin
    if [[ "${args}" == *" create users "* ]]; then echo "uid-new"; fi
    ;;
  *"kcadm.sh get realms/"*) echo acme ;;
  *"kcadm.sh get groups "*"--fields id,name "*) printf 'gid-people-ops,people-ops\ngid-finance,finance\n' ;;
  *"kcadm.sh get groups "*) printf 'people-ops\nfinance\n' ;;
  *"kcadm.sh get client-scopes "*) printf 'basic\nprofile\nemail\ngroups\nagents-audience\n' ;;
  *"kcadm.sh get clients "*) sed -E 's/.*clientId=([^ ]+).*/id-\1/' <<<"${args}" ;;
  *"kcadm.sh get clients/id-kagent "*"--fields redirectUris "*)
    printf '{"redirectUris":["%s"]}\n' "${KAGENT_REDIRECT_STUB:-http://localhost:8082/oauth2/callback}" ;;
  *"kcadm.sh get users/"*"/groups "*) ;;
  *"kcadm.sh get users "*) ;;  # no such user yet
  *"kcadm.sh "*) ;;
  *" get secret "*)
    ns="$(sed -E 's/.* -n ([^ ]+) .*/\1/' <<<"${args}")"
    name="$(sed -E 's/.* get secret ([^ ]+) .*/\1/' <<<"${args}")"
    grep -qxF "${ns}/${name}" "${dir}/secrets" 2>/dev/null || exit 1
    cat "${dir}/secret.data" 2>/dev/null || echo '{"data":{}}'
    ;;
  *" delete secret "*) ;;
  *" create namespace "*) echo "kind: Namespace" ;;
  *" create secret "*) read_stdin; echo "kind: Secret" ;;
  *" apply -f - "*) cat >/dev/null ;;
  *) echo "unexpected kubectl call: $*" >&2; exit 1 ;;
esac
STUB
  chmod +x "${TMP}/bin/kubectl"
}

identity_env() {
  cat >"${TMP}/.env" <<'ENV'
LAB_IDENTITY=demo
LAB_ALICE_EMAIL=alice@example.com
LAB_BOB_EMAIL=bob@example.com
LAB_USER_PASSWORD='pa ss"word$1'
ENV
}

@test "realm.json is valid JSON with no secrets, credentials or users" {
  run jq -e '[paths | .[-1] | strings | select(. == "secret" or . == "credentials" or . == "users")] | length == 0' "${REALM_JSON}"
  [ "$status" -eq 0 ]
}

@test "realm.json matches the plan's realm spec" {
  run jq -e '
    .realm == "acme" and .sslRequired == "none" and .registrationAllowed == false
    and .loginWithEmailAllowed == true and .duplicateEmailsAllowed == false
    and .verifyEmail == false and .bruteForceProtected == true
    and .accessTokenLifespan == 900 and .ssoSessionIdleTimeout == 2592000
    and .ssoSessionMaxLifespan == 2592000 and .revokeRefreshToken == false
    and ([.groups[].name] | sort) == ["finance", "people-ops"]
    and ([.clients[].clientId] | sort) == ["kagent", "lab-cli", "slack-bot"]' "${REALM_JSON}"
  [ "$status" -eq 0 ]
}

@test "realm.json: groups claim and the three audiences" {
  run jq -e '
    (.clientScopes[] | select(.name == "groups") | .protocolMappers[0]
      | .protocolMapper == "oidc-group-membership-mapper" and .config["claim.name"] == "groups"
        and .config["full.path"] == "false" and .config["access.token.claim"] == "true"
        and .config["id.token.claim"] == "true" and .config["userinfo.token.claim"] == "true")
    and ([.clientScopes[] | select(.name == "agents-audience") | .protocolMappers[].config
          | .["included.client.audience"] // .["included.custom.audience"]] | sort)
        == ["access-broker", "company-kb", "kagent"]' "${REALM_JSON}"
  [ "$status" -eq 0 ]
}

@test "realm.json: a UI login's ID token carries the company-kb and access-broker audiences" {
  # oauth2-proxy forwards the ID token for a cookie session, so the gateway
  # and company-kb must find their audience there too.
  run jq -e '
    [.clientScopes[] | select(.name == "agents-audience") | .protocolMappers[].config
      | select(.["included.custom.audience"] == "company-kb" or .["included.custom.audience"] == "access-broker")
      | .["id.token.claim"] == "true" and .["access.token.claim"] == "true"]
    | length == 2 and all' "${REALM_JSON}"
  [ "$status" -eq 0 ]
}

@test "realm.json: clients have the flows, redirects and scopes the plan names" {
  run jq -e '
    def c($id): .clients[] | select(.clientId == $id);
    (c("slack-bot") | .publicClient == false and .standardFlowEnabled and (.directAccessGrantsEnabled | not)
      and .attributes["pkce.code.challenge.method"] == "S256"
      and .redirectUris == ["http://localhost:8093/signin/callback"] and .webOrigins == [] and .consentRequired == false)
    and (c("kagent") | .publicClient == false and .standardFlowEnabled and (.directAccessGrantsEnabled | not)
      and .redirectUris == ["http://localhost:8082/oauth2/callback"])
    and (c("lab-cli") | .publicClient and .directAccessGrantsEnabled and (.standardFlowEnabled | not)
      and .redirectUris == [] and (.description | test("LAB ONLY")))
    and ([.clients[].defaultClientScopes | sort] | unique)
        == [["agents-audience", "basic", "email", "groups", "profile"]]
    and ([.clients[].defaultClientScopes[]] | unique) - [.clientScopes[].name] == []' "${REALM_JSON}"
  [ "$status" -eq 0 ]
}

@test "keycloak.sh refuses to run without LAB_ALICE_EMAIL" {
  stub_kubectl
  PATH="${TMP}/bin:${PATH}" run env -u LAB_ALICE_EMAIL LAB_BOB_EMAIL=bob@example.com LAB_USER_PASSWORD=x \
    "${TMP}/hack/keycloak.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"LAB_ALICE_EMAIL is not set"* ]]
  [ ! -e "${TMP}/kubectl.calls" ]
}

@test "keycloak.sh refuses to run without LAB_BOB_EMAIL" {
  stub_kubectl
  PATH="${TMP}/bin:${PATH}" run env -u LAB_BOB_EMAIL LAB_ALICE_EMAIL=alice@example.com LAB_USER_PASSWORD=x \
    "${TMP}/hack/keycloak.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"LAB_BOB_EMAIL is not set"* ]]
  [ ! -e "${TMP}/kubectl.calls" ]
}

@test "keycloak.sh refuses the same email for alice and bob" {
  PATH="${TMP}/bin:${PATH}" run env LAB_ALICE_EMAIL=Same@example.com LAB_BOB_EMAIL=same@example.com LAB_USER_PASSWORD=x \
    "${TMP}/hack/keycloak.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"must differ"* ]]
}

@test "keycloak.sh rejects a bad --access-ttl" {
  run "${TMP}/hack/keycloak.sh" --access-ttl soon
  [ "$status" -eq 2 ]
  [[ "$output" == *"usage: hack/keycloak.sh"* ]]
}

@test "keycloak.sh seeds both people and puts secrets on stdin only" {
  stub_kubectl
  identity_env
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/keycloak.sh" --access-ttl 120
  [ "$status" -eq 0 ]
  [[ "$output" == *"user alice <alice@example.com> in people-ops"* ]]
  [[ "$output" == *"user bob <bob@example.com> in finance"* ]]
  # The password reached kcadm as JSON on stdin, escaped, and never as an argument.
  grep -qF '"value":"pa ss\"word$1"' "${TMP}/kubectl.stdin"
  ! grep -qF 'ss"word' "${TMP}/kubectl.calls"
  # Each client secret written to a Secret was also set on its client, on stdin.
  broker="$(sed -nE 's/^OIDC_CLIENT_SECRET=(.+)$/\1/p' "${TMP}/kubectl.stdin")"
  kagent="$(sed -nE 's/^client-secret=(.+)$/\1/p' "${TMP}/kubectl.stdin")"
  [ -n "${broker}" ] && [ -n "${kagent}" ] && [ "${broker}" != "${kagent}" ]
  grep -qF "{\"secret\":\"${broker}\"}" "${TMP}/kubectl.stdin"
  grep -qF "{\"secret\":\"${kagent}\"}" "${TMP}/kubectl.stdin"
  ! grep -qF "${broker}" "${TMP}/kubectl.calls"
  ! grep -qF "${kagent}" "${TMP}/kubectl.calls"
  grep -qx 'cookie-secret=.\{43\}' "${TMP}/kubectl.stdin"
  # Shorter access tokens, as asked.
  grep -qF '"accessTokenLifespan": 120' "${TMP}/kubectl.stdin"
}

@test "keycloak.sh checks the kagent client's redirect against KAGENT_UI_PORT" {
  stub_kubectl
  identity_env
  PATH="${TMP}/bin:${PATH}" KAGENT_UI_PORT=9082 run "${TMP}/hack/keycloak.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"client kagent in realm acme does not allow the redirect http://localhost:9082/oauth2/callback"* ]]
  # It stopped before writing any client secret.
  ! grep -q 'client-secret=' "${TMP}/kubectl.stdin" 2>/dev/null
}

@test "keycloak.sh passes the redirect check when the client lists the UI port" {
  stub_kubectl
  identity_env
  PATH="${TMP}/bin:${PATH}" KAGENT_UI_PORT=9082 KAGENT_REDIRECT_STUB=http://localhost:9082/oauth2/callback \
    run "${TMP}/hack/keycloak.sh"
  [ "$status" -eq 0 ]
  grep -qF 'http://localhost:9082/oauth2/callback' "${TMP}/kubectl.stdin"
}

@test "token.sh without a user prints usage and calls nothing" {
  cat >"${TMP}/bin/curl" <<STUB
#!/usr/bin/env bash
echo called >"${TMP}/curl.calls"
STUB
  chmod +x "${TMP}/bin/curl"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/token.sh"
  [ "$status" -eq 2 ]
  [[ "$output" == *"usage: hack/token.sh alice|bob"* ]]
  [ ! -e "${TMP}/curl.calls" ]
}

@test "token.sh sends the password on stdin and prints the token" {
  identity_env
  cat >"${TMP}/bin/curl" <<STUB
#!/usr/bin/env bash
echo "\$*" >"${TMP}/curl.calls"
cat >"${TMP}/curl.stdin"
echo '{"access_token":"tok.en.value","token_type":"Bearer"}'
STUB
  chmod +x "${TMP}/bin/curl"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/token.sh" bob
  [ "$status" -eq 0 ]
  [ "$output" = "tok.en.value" ]
  [[ "$(cat "${TMP}/curl.calls")" == *"username=bob"* ]]
  [[ "$(cat "${TMP}/curl.calls")" == *"localhost:8094/realms/acme/protocol/openid-connect/token"* ]]
  [ "$(cat "${TMP}/curl.stdin")" = 'pa ss"word$1' ]
  ! grep -qF 'ss"word' "${TMP}/curl.calls"
}

@test "secrets.sh generates the identity Secrets once, on stdin" {
  stub_kubectl
  identity_env
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  [[ "$output" == *"secret keycloak/keycloak-admin updated"* ]]
  [[ "$output" == *"secret access-broker/access-broker updated"* ]]
  [[ "$output" == *"secret kagent-triggers/slack-bot-broker updated"* ]]
  grep -qx 'STATE_KEY=.\{43\}=' "${TMP}/kubectl.stdin"
  grep -qx 'VAULT_KEY=.\{43\}=' "${TMP}/kubectl.stdin"
  [ "$(grep -c '^BROKER_BOT_TOKEN=' "${TMP}/kubectl.stdin")" -eq 2 ]
  [ "$(grep '^BROKER_BOT_TOKEN=' "${TMP}/kubectl.stdin" | sort -u | wc -l)" -eq 1 ]
  ! grep -qE 'STATE_KEY|VAULT_KEY|BROKER_BOT_TOKEN=' "${TMP}/kubectl.calls"
}

@test "secrets.sh gives the broker and the bot one SLACK_BOT_EVENTS_TOKEN, generated once" {
  stub_kubectl
  identity_env
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  [ "$(grep -c '^SLACK_BOT_EVENTS_TOKEN=.\{20,\}' "${TMP}/kubectl.stdin")" -eq 2 ]
  [ "$(grep '^SLACK_BOT_EVENTS_TOKEN=' "${TMP}/kubectl.stdin" | sort -u | wc -l)" -eq 1 ]
  ! grep -q 'SLACK_BOT_EVENTS_TOKEN=' "${TMP}/kubectl.calls"

  # A second run keeps the value the broker's Secret already holds.
  printf '%s\n' keycloak/keycloak-admin access-broker/access-broker kagent-triggers/slack-bot-broker >"${TMP}/secrets"
  printf '{"data":{"SLACK_BOT_EVENTS_TOKEN":"%s"}}\n' "$(printf 'kept-events-token' | base64)" >"${TMP}/secret.data"
  : >"${TMP}/kubectl.stdin"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  [ "$(grep '^SLACK_BOT_EVENTS_TOKEN=' "${TMP}/kubectl.stdin" | sort -u)" = 'SLACK_BOT_EVENTS_TOKEN=kept-events-token' ]
}

@test "secrets.sh removes the identity Secrets when LAB_IDENTITY is unset" {
  stub_kubectl
  printf '%s\n' keycloak/keycloak-admin access-broker/access-broker kagent-triggers/slack-bot-broker >"${TMP}/secrets"
  PATH="${TMP}/bin:${PATH}" LAB_IDENTITY=demo run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  grep -qx -- '--context agent-lab -n keycloak delete secret keycloak-admin' "${TMP}/kubectl.calls"
  grep -qx -- '--context agent-lab -n access-broker delete secret access-broker' "${TMP}/kubectl.calls"
  grep -qx -- '--context agent-lab -n kagent-triggers delete secret slack-bot-broker' "${TMP}/kubectl.calls"
}

@test "identity_on rejects an unknown LAB_IDENTITY" {
  run bash -c 'source "$1/hack/lib.sh"; LAB_IDENTITY=yes; identity_on' _ "${TMP}"
  [ "$status" -eq 1 ]
  [[ "$output" == *"LAB_IDENTITY must be empty, demo or locked"* ]]
}

# A curl that plays Keycloak (token requests) and kagent (A2A requests). The
# A2A answer depends on the X-User-Id header, which invoke.sh sends on stdin.
# BOB_TEXT overrides what bob is told.
stub_lab_curl() {
  cat >"${TMP}/bin/curl" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
echo "$*" >>"${dir}/curl.calls"
if [[ "$*" == *"openid-connect/token"* ]]; then
  cat >/dev/null
  user="$(sed -E 's/.*username=([a-z]+).*/\1/' <<<"$*")"
  group=finance; [[ "${user}" == alice ]] && group=people-ops
  payload="$(printf '{"email":"%s@example.com","groups":["%s"]}' "${user}" "${group}" | base64 | tr -d '=\n' | tr '/+' '_-')"
  printf '{"access_token":"hdr.%s.sig-%s"}\n' "${payload}" "${user}"
  exit 0
fi
headers="$(cat)"
printf '%s\n--\n' "${headers}" >>"${dir}/curl.headers"
case "${headers}" in
  *"X-User-Id: alice@example.com"*) text='Senior Engineer (E3): $171,500 to $214,500. Source: compensation-bands.md' ;;
  *"X-User-Id: bob@example.com"*) text="${BOB_TEXT:-The handbook pages I can read do not list salary bands. Ask People Ops.}" ;;
  *) text='I could not reach the handbook, so I cannot answer from policy.' ;;
esac
jq -n --arg t "${text}" '{jsonrpc: "2.0", id: "1", result: {task: {id: "t1", contextId: "c1",
  status: {state: "TASK_STATE_COMPLETED"}, artifacts: [{parts: [{text: $t}]}]}}}'
STUB
  chmod +x "${TMP}/bin/curl"
}

@test "invoke.sh INVOKE_AS sends the person's token and email on stdin" {
  identity_env
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" INVOKE_AS=alice run "${TMP}/hack/invoke.sh" people-ops "hi"
  [ "$status" -eq 0 ]
  [[ "$output" == *"compensation-bands.md"* ]]
  grep -qx 'X-User-Id: alice@example.com' "${TMP}/curl.headers"
  grep -qx 'Authorization: Bearer hdr\..*\.sig-alice' "${TMP}/curl.headers"
  ! grep -q 'sig-alice' "${TMP}/curl.calls"
}

@test "invoke.sh without a token sends only the shared X-User-Id" {
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" run env -u INVOKE_AS -u KAGENT_BEARER "${TMP}/hack/invoke.sh" hello "hi"
  [ "$status" -eq 0 ]
  [ "$(sed '/^--$/d' "${TMP}/curl.headers")" = "X-User-Id: admin@kagent.dev" ]
}

@test "invoke.sh sends a person's token through oauth2-proxy and no token to the controller" {
  identity_env
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" INVOKE_AS=alice run env -u KAGENT_A2A_URL "${TMP}/hack/invoke.sh" people-ops "hi"
  [ "$status" -eq 0 ]
  grep -q ' http://localhost:8082/agents/kagent/people-ops$' "${TMP}/curl.calls"
  PATH="${TMP}/bin:${PATH}" run env -u INVOKE_AS -u KAGENT_BEARER -u KAGENT_A2A_URL "${TMP}/hack/invoke.sh" hello "hi"
  [ "$status" -eq 0 ]
  grep -q ' http://localhost:8083/agents/kagent/hello$' "${TMP}/curl.calls"
}

@test "invoke.sh in locked mode needs a token and sends it without X-User-Id" {
  identity_env
  sed -i 's/^LAB_IDENTITY=.*/LAB_IDENTITY=locked/' "${TMP}/.env"
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" run env -u INVOKE_AS -u KAGENT_BEARER "${TMP}/hack/invoke.sh" hello "hi"
  [ "$status" -ne 0 ]
  [[ "$output" == *"LAB_IDENTITY=locked: kagent needs a person's token. Set INVOKE_AS=alice"* ]]
  [ ! -e "${TMP}/curl.headers" ]
  PATH="${TMP}/bin:${PATH}" INVOKE_AS=bob run "${TMP}/hack/invoke.sh" hello "hi"
  [ "$status" -eq 0 ]
  grep -qx 'Authorization: Bearer hdr\..*\.sig-bob' "${TMP}/curl.headers"
  ! grep -q '^X-User-Id:' "${TMP}/curl.headers"
}

@test "demo-identity.sh refuses to run when LAB_IDENTITY is unset" {
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" run env -u LAB_IDENTITY "${TMP}/hack/demo-identity.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"LAB_IDENTITY is not set"* ]]
  [ ! -e "${TMP}/curl.calls" ]
}

@test "demo-identity.sh passes when only alice sees the band" {
  identity_env
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/demo-identity.sh"
  [ "$status" -eq 0 ]
  [[ "$output" == *"same question, different answers"* ]]
  [ "$(grep -c '^X-User-Id:' "${TMP}/curl.headers")" -eq 3 ]
  grep -qx 'X-User-Id: admin@kagent.dev' "${TMP}/curl.headers"
}

@test "demo-identity.sh fails when bob sees the band" {
  identity_env
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" BOB_TEXT='The band is $171,500 to $214,500.' run "${TMP}/hack/demo-identity.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"bob's answer has no band figures"* ]]
}

# The rendered RemoteMCPServer or Deployment named $2 of kind $3 from the
# kustomization $1, one YAML document.
rendered() {
  kubectl kustomize "${BATS_TEST_DIRNAME}/../../$1" |
    awk -v kind="kind: $3" -v name="  name: $2" '
      /^---$/ { if (k && n) print doc; doc = ""; k = n = 0; next }
      { doc = doc $0 "\n" }
      $0 == kind { k = 1 }
      $0 == name { n = 1 }
      END { if (k && n) print doc }'
}

@test "identity/agents/company turns on token passthrough for company-kb and kagent-agents only" {
  command -v kubectl >/dev/null || skip "needs kubectl"
  doc="$(rendered identity/agents/company company-kb RemoteMCPServer)"
  [[ "$doc" == *"tokenPassthrough: true"* ]]
  [[ "$doc" == *"kagent.dev/discovery: disabled"* ]]
  [ "$(kubectl kustomize "${BATS_TEST_DIRNAME}/../../identity/agents/company" | grep -c 'tokenPassthrough: true')" -eq 2 ]
  ! kubectl kustomize "${BATS_TEST_DIRNAME}/../../agents/company" | grep -q 'tokenPassthrough'
}

@test "identity/agents/company sends the concierge's hand-offs through oauth2-proxy as the person" {
  command -v kubectl >/dev/null || skip "needs kubectl"
  doc="$(rendered identity/agents/company kagent-agents RemoteMCPServer)"
  [[ "$doc" == *"url: http://kagent-oauth2-proxy.kagent.svc.cluster.local:4180/mcp"* ]]
  [[ "$doc" == *"tokenPassthrough: true"* ]]
  [[ "$doc" == *"kagent.dev/discovery: disabled"* ]]
  # The rest of the server is as in the base: the 15-minute timeouts stay.
  [[ "$doc" == *"timeout: 15m"* ]]
  base="$(rendered agents/company kagent-agents RemoteMCPServer)"
  [[ "$base" == *"url: http://kagent-controller.kagent.svc.cluster.local:8083/mcp"* ]]
  [[ "$base" != *"kagent.dev/discovery"* ]]
}

@test "identity/company gives company-kb the issuer, JWKS URL and audience" {
  command -v kubectl >/dev/null || skip "needs kubectl"
  doc="$(rendered identity/company company-kb Deployment)"
  [[ "$doc" == *"--oidc-issuer=http://localhost:8094/realms/acme"* ]]
  [[ "$doc" == *"--oidc-jwks-url=http://keycloak.keycloak.svc.cluster.local:8080/realms/acme/protocol/openid-connect/certs"* ]]
  [[ "$doc" == *"--oidc-audience=company-kb"* ]]
  ! kubectl kustomize "${BATS_TEST_DIRNAME}/../../company" | grep -q -- '--oidc-'
}

# The YAML files the slack-bot ConfigMap carries (slack.yaml and the overlays
# laid over it) when kustomization $1 is rendered, one after the other,
# without the ConfigMap's indentation.
slack_overlay() {
  kubectl kustomize "${BATS_TEST_DIRNAME}/../../$1" |
    awk '/^  [A-Za-z0-9_.-]+\.yaml: \|/ { on = 1; next }
         on && /^    / { print substr($0, 5); next }
         on && !/^$/ { on = 0 }'
}

@test "the Slack bot's identity overlay sends a person's calls through oauth2-proxy" {
  command -v kubectl >/dev/null || skip "needs kubectl"
  overlay="$(slack_overlay triggers/slack/deploy/identity)"
  # identity.gatewayURL: a key under identity:, not a top-level gatewayURL.
  awk '/^[^ #]/ { in_id = ($0 == "identity:") }
       in_id && $0 == "  gatewayURL: http://kagent-oauth2-proxy.kagent.svc.cluster.local:4180" { found = 1 }
       END { exit !found }' <<<"${overlay}"
  # The base still sends the bot's own calls to the controller.
  ! kubectl kustomize "${BATS_TEST_DIRNAME}/../../triggers/slack/deploy" | grep -q 'kagent-oauth2-proxy'
}

@test "identity/triggers/slack-locked sets identity.tokenOnly; the demo overlay does not" {
  command -v kubectl >/dev/null || skip "needs kubectl"
  in_identity() { # in_identity <line>: a key under identity: in the overlay on stdin
    awk -v want="$1" '/^[^ #]/ { in_id = ($0 == "identity:") } in_id && $0 == want { found = 1 } END { exit !found }'
  }
  slack_overlay identity/triggers/slack-locked | in_identity '  tokenOnly: true'
  # Locked keeps everything the demo overlay sets.
  slack_overlay identity/triggers/slack-locked | in_identity '  gatewayURL: http://kagent-oauth2-proxy.kagent.svc.cluster.local:4180'
  ! slack_overlay triggers/slack/deploy/identity | grep -q 'tokenOnly'
}
