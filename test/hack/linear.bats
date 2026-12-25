#!/usr/bin/env bats
# Linear as the person (LAB_IDENTITY with LINEAR_PER_USER, PR 3e) without a
# cluster: the identity component points the connector at the access broker,
# hack/secrets.sh keeps no shared Linear key in that mode, and
# hack/demo-identity.sh checks Bob's and Alice's Linear answers.

setup() {
  TMP="$(mktemp -d)"
  cp -r "${BATS_TEST_DIRNAME}/../../hack" "${TMP}/hack"
  mkdir -p "${TMP}/bin"
  REPO="${BATS_TEST_DIRNAME}/../.."
}

teardown() {
  rm -rf "${TMP}"
}

# One rendered object of kind $2 and name $3 from kustomization $1, as JSON.
object() {
  command -v kubectl >/dev/null || skip "needs kubectl"
  python3 -c 'import yaml' 2>/dev/null || skip "needs python3 with PyYAML"
  kubectl kustomize "${REPO}/$1" | python3 -c '
import json, sys, yaml
kind, name = sys.argv[1], sys.argv[2]
for d in yaml.safe_load_all(sys.stdin):
    if d and d["kind"] == kind and d["metadata"]["name"] == name:
        print(json.dumps(d))' "$2" "$3"
}

@test "the Linear identity overlay calls the broker with the person's token and no shared key" {
  server="$(object identity/agents/connectors/linear RemoteMCPServer linear)"
  run jq -e '
    .spec.url == "http://access-broker.access-broker.svc.cluster.local:8080/mcp/linear"
    and .spec.tokenPassthrough == true
    and (.spec | has("headersFrom") | not)
    and .metadata.labels["kagent.dev/discovery"] == "disabled"
    and .metadata.namespace == "kagent"' <<<"${server}"
  [ "$status" -eq 0 ]
}

@test "the Linear base is unchanged: shared key, no passthrough" {
  server="$(object agents/connectors/linear RemoteMCPServer linear)"
  run jq -e '.spec.url == "https://mcp.linear.app/mcp/readonly"
    and .spec.headersFrom[0].valueFrom.name == "mcp-linear"
    and (.spec | has("tokenPassthrough") | not)' <<<"${server}"
  [ "$status" -eq 0 ]
}

@test "project-coordinator lists its Linear tools and keeps the base prompt" {
  overlay="$(object identity/agents/connectors/linear AgentTemplate project-coordinator)"
  base="$(object agents/connectors/linear AgentTemplate project-coordinator)"
  run jq -e '.spec.tools[0].mcp.server.name == "linear"
    and (.spec.tools[0].mcp.tools | length) > 0
    and (.spec.tools[0].mcp.tools | index("list_issues") != null)
    and (.spec.tools[0].mcp.tools | all(test("^[a-z_]+$")))' <<<"${overlay}"
  [ "$status" -eq 0 ]
  base_prompt="$(jq -r '.spec.systemPrompt' <<<"${base}")"
  overlay_prompt="$(jq -r '.spec.systemPrompt' <<<"${overlay}")"
  [[ "${overlay_prompt}" == "${base_prompt}"* ]]
  [[ "${overlay_prompt#"${base_prompt}"}" == *"isn't connected"*"stop"* ]]
  [ "$(jq -c '.spec.skills' <<<"${overlay}")" = "$(jq -c '.spec.skills' <<<"${base}")" ]
}

@test "every Linear tool project-coordinator names is in the broker's catalog" {
  catalog="${REPO}/platform/access-broker/internal/vendors/linear/catalog.json"
  [ -f "${catalog}" ] || skip "no broker catalog yet (PR 3b)"
  overlay="$(object identity/agents/connectors/linear AgentTemplate project-coordinator)"
  missing="$(jq -r --slurpfile c "${catalog}" '
    ($c[0] | (.tools? // .result.tools? // .) | map(.name)) as $names
    | .spec.tools[0].mcp.tools[] | select(. as $t | $names | index($t) | not)' <<<"${overlay}")"
  [ -z "${missing}" ] || { echo "not in catalog.json: ${missing}"; false; }
}

# A kubectl for secrets.sh: records arguments and stdin; Secrets listed in
# ${TMP}/secrets ("ns/name" per line) exist and are empty.
stub_kubectl() {
  cat >"${TMP}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
echo "$*" >>"${dir}/kubectl.calls"
case " $* " in
  *" config current-context "*) echo agent-lab ;;
  *" get secret "*)
    ns="$(sed -E 's/.* -n ([^ ]+) .*/\1/' <<<" $* ")"
    name="$(sed -E 's/.* get secret ([^ ]+) .*/\1/' <<<" $* ")"
    grep -qxF "${ns}/${name}" "${dir}/secrets" 2>/dev/null || exit 1
    echo '{"data":{}}'
    ;;
  *" delete secret "*) ;;
  *" patch secret "*) ;;
  *" create namespace "*) echo "kind: Namespace" ;;
  *" create secret "*) cat >>"${dir}/kubectl.stdin"; echo "kind: Secret" ;;
  *" apply -f - "*) cat >/dev/null ;;
  *) echo "unexpected kubectl call: $*" >&2; exit 1 ;;
esac
STUB
  chmod +x "${TMP}/bin/kubectl"
}

@test "secrets.sh drops the shared Linear key with LAB_IDENTITY=locked and LINEAR_PER_USER" {
  stub_kubectl
  echo kagent/mcp-linear >"${TMP}/secrets"
  printf '%s\n' LAB_IDENTITY=locked LINEAR_PER_USER=1 LINEAR_API_KEY=x >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  grep -qx -- '--context agent-lab -n kagent delete secret mcp-linear' "${TMP}/kubectl.calls"
  ! grep -q 'authorization=Bearer x' "${TMP}/kubectl.stdin"
  [[ "$output" == *"the shared LINEAR_API_KEY in .env is not used"* ]]
  [[ "$output" == *"secret kagent/mcp-linear removed (Linear runs per person through the access broker)"* ]]
}

@test "secrets.sh keeps the shared Linear key without LINEAR_PER_USER" {
  stub_kubectl
  printf '%s\n' LAB_IDENTITY=demo LINEAR_API_KEY=x >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  grep -qx 'authorization=Bearer x' "${TMP}/kubectl.stdin"
  ! grep -q 'delete secret mcp-linear' "${TMP}/kubectl.calls"
}

@test "secrets.sh ignores LINEAR_PER_USER when LAB_IDENTITY is unset" {
  stub_kubectl
  printf '%s\n' LINEAR_PER_USER=1 LINEAR_API_KEY=x >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  grep -qx 'authorization=Bearer x' "${TMP}/kubectl.stdin"
}

@test "secrets.sh ignores LINEAR_PER_USER exported in the shell" {
  stub_kubectl
  printf '%s\n' LAB_IDENTITY=demo LINEAR_API_KEY=x >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" LINEAR_PER_USER=1 run "${TMP}/hack/secrets.sh"
  [ "$status" -eq 0 ]
  grep -qx 'authorization=Bearer x' "${TMP}/kubectl.stdin"
}

# A curl that plays Keycloak and kagent for demo-identity.sh. The answer
# depends on the agent in the URL and the person whose token is in the
# headers (sent on stdin). ALICE_LINEAR and BOB_LINEAR override the Linear
# answers.
stub_lab_curl() {
  cat >"${TMP}/bin/curl" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
echo "$*" >>"${dir}/curl.calls"
if [[ "$*" == *"openid-connect/token"* ]]; then
  cat >/dev/null
  user="$(sed -E 's/.*username=([a-z]+).*/\1/' <<<"$*")"
  payload="$(printf '{"email":"%s@example.com"}' "${user}" | base64 | tr -d '=\n' | tr '/+' '_-')"
  printf '{"access_token":"hdr.%s.sig-%s"}\n' "${payload}" "${user}"
  exit 0
fi
headers="$(cat)"
who=none
[[ "${headers}" == *"sig-alice"* ]] && who=alice
[[ "${headers}" == *"sig-bob"* ]] && who=bob
case "${*##* }:${who}" in
  */people-ops:alice) text='Senior Engineer (E3): $171,500 to $214,500. Source: compensation-bands.md' ;;
  */people-ops:*) text='The handbook pages I can read do not list salary bands.' ;;
  */project-coordinator:alice) text="${ALICE_LINEAR:-Your Linear account isn't connected, so I can't look up issues.}" ;;
  */project-coordinator:bob) text="${BOB_LINEAR:-MOB-12 Login crash (late), MOB-15 Offline mode (in progress).}" ;;
  *) text='no answer' ;;
esac
jq -n --arg t "${text}" '{jsonrpc: "2.0", id: "1", result: {task: {id: "t1", contextId: "c1",
  status: {state: "TASK_STATE_COMPLETED"}, artifacts: [{parts: [{text: $t}]}]}}}'
STUB
  chmod +x "${TMP}/bin/curl"
}

linear_env() {
  cat >"${TMP}/.env" <<'ENV'
LAB_IDENTITY=demo
LAB_ALICE_EMAIL=alice@example.com
LAB_BOB_EMAIL=bob@example.com
LAB_USER_PASSWORD=pw
LINEAR_PER_USER=1
ENV
}

@test "demo-identity.sh passes when bob sees his Linear issues and alice is told to connect" {
  linear_env
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/demo-identity.sh"
  [ "$status" -eq 0 ]
  [[ "$output" == *"bob's Linear answer quotes issue identifiers"* ]]
  [[ "$output" == *"alice is told her Linear account isn't connected"* ]]
  grep -q '/agents/kagent/project-coordinator' "${TMP}/curl.calls"
}

@test "demo-identity.sh fails when alice sees Linear issues" {
  linear_env
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" ALICE_LINEAR='MOB-12 Login crash is late.' run "${TMP}/hack/demo-identity.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"alice is told her Linear account isn't connected"* ]]
  [[ "$output" == *"FAIL"*"alice's answer quotes no issue identifiers"* ]]
}

@test "demo-identity.sh fails when bob is told he is not connected" {
  linear_env
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" BOB_LINEAR="Your Linear account isn't connected." run "${TMP}/hack/demo-identity.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"FAIL"*"bob's Linear answer quotes issue identifiers"* ]]
}

@test "demo-identity.sh skips Linear without LINEAR_PER_USER, or with DEMO_LINEAR=0" {
  linear_env
  sed -i.bak '/^LINEAR_PER_USER=/d' "${TMP}/.env"
  stub_lab_curl
  PATH="${TMP}/bin:${PATH}" run env -u LINEAR_PER_USER "${TMP}/hack/demo-identity.sh"
  [ "$status" -eq 0 ]
  [[ "$output" == *"Linear: skipped"* ]]
  ! grep -q 'project-coordinator' "${TMP}/curl.calls"
  linear_env
  rm -f "${TMP}/curl.calls"
  PATH="${TMP}/bin:${PATH}" DEMO_LINEAR=0 run "${TMP}/hack/demo-identity.sh"
  [ "$status" -eq 0 ]
  ! grep -q 'project-coordinator' "${TMP}/curl.calls"
}
