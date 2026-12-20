#!/usr/bin/env bats
# Argument handling of the hack/ scripts, without a cluster or the network.

setup() {
  TMP="$(mktemp -d)"
  cp -r "${BATS_TEST_DIRNAME}/../../hack" "${TMP}/hack"
  mkdir "${TMP}/bin"
}

teardown() {
  rm -rf "${TMP}"
}

# A stand-in for minikube that records its arguments.
stub_minikube() {
  cat >"${TMP}/bin/minikube" <<STUB
#!/usr/bin/env bash
echo "\$*" >> "${TMP}/minikube.calls"
STUB
  chmod +x "${TMP}/bin/minikube"
}

@test "cluster-down.sh stops the profile by default" {
  stub_minikube
  PATH="${TMP}/bin:${PATH}" run env -u MINIKUBE_PROFILE "${TMP}/hack/cluster-down.sh"
  [ "$status" -eq 0 ]
  [ "$(cat "${TMP}/minikube.calls")" = "stop -p agent-lab" ]
}

@test "cluster-down.sh --delete deletes the profile" {
  stub_minikube
  PATH="${TMP}/bin:${PATH}" run env -u MINIKUBE_PROFILE "${TMP}/hack/cluster-down.sh" --delete
  [ "$status" -eq 0 ]
  [ "$(cat "${TMP}/minikube.calls")" = "delete -p agent-lab" ]
}

@test "cluster-down.sh honours MINIKUBE_PROFILE" {
  stub_minikube
  PATH="${TMP}/bin:${PATH}" MINIKUBE_PROFILE=other run "${TMP}/hack/cluster-down.sh"
  [ "$status" -eq 0 ]
  [ "$(cat "${TMP}/minikube.calls")" = "stop -p other" ]
}

@test "invoke.sh without an agent prints usage" {
  command -v curl >/dev/null && command -v jq >/dev/null || skip "needs curl and jq"
  run "${TMP}/hack/invoke.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"usage: hack/invoke.sh"* ]]
}

@test "invoke.sh refuses an empty prompt before calling anything" {
  command -v curl >/dev/null && command -v jq >/dev/null || skip "needs curl and jq"
  run "${TMP}/hack/invoke.sh" hello
  [ "$status" -ne 0 ]
  [[ "$output" == *"empty prompt"* ]]
}

@test "openrouter.sh explains a missing key without calling the API" {
  command -v curl >/dev/null && command -v jq >/dev/null || skip "needs curl and jq"
  run env -u OPENROUTER_API_KEY "${TMP}/hack/openrouter.sh" "hello"
  [ "$status" -ne 0 ]
  [[ "$output" == *"OPENROUTER_API_KEY is not set"* ]]
}
