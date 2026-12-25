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

@test "install-kagent-cli.sh refuses a version without pinned checksums" {
  command -v curl >/dev/null || skip "needs curl"
  KAGENT_VERSION=1.0.2 run "${TMP}/hack/install-kagent-cli.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"no pinned checksums for kagent 1.0.2"* ]]
}

# Stand-ins for kagent-install.sh: a kagent CLI that reports KAGENT_STUB_VERSION
# and records install calls, a helm that lists one kagent release with chart
# HELM_STUB_CHART (none when empty), and a kubectl on the lab context.
stub_install_tools() {
  cat >"${TMP}/bin/kagent" <<STUB
#!/usr/bin/env bash
if [[ " \$* " == *" version "* ]]; then
  printf '{"kagent_version":"%s"}\n' "\${KAGENT_STUB_VERSION:-1.1.0}"
  exit 0
fi
echo "\$*" >> "${TMP}/kagent.calls"
STUB
  cat >"${TMP}/bin/helm" <<STUB
#!/usr/bin/env bash
echo "\$*" >> "${TMP}/helm.calls"
if [[ -n "\${HELM_STUB_CHART:-}" ]]; then
  printf '[{"name":"kagent-crds","chart":"kagent-crds-1.1.0"},{"name":"kagent","chart":"%s"}]\n' "\${HELM_STUB_CHART}"
else
  echo '[]'
fi
STUB
  cat >"${TMP}/bin/kubectl" <<STUB
#!/usr/bin/env bash
if [[ "\$*" == "config current-context" ]]; then echo agent-lab; fi
exit 0
STUB
  chmod +x "${TMP}/bin/kagent" "${TMP}/bin/helm" "${TMP}/bin/kubectl"
}

# Runs hack/kagent-install.sh with the stubs first on PATH and the lab defaults.
run_kagent_install() {
  PATH="${TMP}/bin:${PATH}" run env -u KAGENT_VERSION -u KUBE_CONTEXT -u MINIKUBE_PROFILE \
    -u KAGENT_NAMESPACE -u KAGENT_UPGRADE_IN_PLACE -u KAGENT_INSTALL_ARGS \
    MODEL_PROVIDER=OpenAI OPENAI_API_KEY=test-key "$@" "${TMP}/hack/kagent-install.sh"
}

@test "kagent-install.sh refuses a kagent CLI other than the pinned one" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  run_kagent_install KAGENT_STUB_VERSION=1.0.2
  [ "$status" -ne 0 ]
  [[ "$output" == *"kagent CLI is '1.0.2', this repo pins 1.1.0"* ]]
  [[ "$output" == *"make kagent-cli"* ]]
  [ ! -e "${TMP}/kagent.calls" ]
}

@test "kagent-install.sh stops on a cluster that runs an older kagent minor" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  run_kagent_install HELM_STUB_CHART=kagent-1.0.2
  [ "$status" -ne 0 ]
  [[ "$output" == *"this cluster runs kagent 1.0.2"* ]]
  [[ "$output" == *"make nuke && make up"* ]]
  [[ "$output" == *"KAGENT_UPGRADE_IN_PLACE=1"* ]]
  [[ "$(cat "${TMP}/helm.calls")" == *"--kube-context agent-lab -n kagent list -o json"* ]]
  [ ! -e "${TMP}/kagent.calls" ]
}

@test "kagent-install.sh upgrades an older kagent in place with KAGENT_UPGRADE_IN_PLACE=1" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  run_kagent_install HELM_STUB_CHART=kagent-1.0.2 KAGENT_UPGRADE_IN_PLACE=1
  [ "$status" -eq 0 ]
  [[ "$output" == *"upgrading kagent 1.0.2 to 1.1.0 in place"* ]]
  [[ "$(cat "${TMP}/kagent.calls")" == *"install --provider OpenAI"* ]]
}

@test "kagent-install.sh installs over a release of the same minor" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  run_kagent_install HELM_STUB_CHART=kagent-1.1.0
  [ "$status" -eq 0 ]
  [[ "$output" != *"in place"* ]]
  [[ "$(cat "${TMP}/kagent.calls")" == *"install --provider OpenAI"* ]]
}

@test "kagent-install.sh installs on a cluster without kagent" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  run_kagent_install
  [ "$status" -eq 0 ]
  [[ "$(cat "${TMP}/kagent.calls")" == *"install --provider OpenAI"* ]]
}

@test "kagent-install.sh skips the release check on a dry run" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  run_kagent_install HELM_STUB_CHART=kagent-1.0.2 \
    KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan"
  [ "$status" -eq 0 ]
  [ ! -e "${TMP}/helm.calls" ]
  [[ "$(cat "${TMP}/kagent.calls")" == *"install --provider OpenAI --dry-run --output-dir ${TMP}/plan"* ]]
}

@test "github-app-url.sh rejects an address that is not https://host" {
  command -v curl >/dev/null && command -v jq >/dev/null && command -v openssl >/dev/null || skip "needs curl, jq and openssl"
  run "${TMP}/hack/github-app-url.sh" "https://example.com/some/path"
  [ "$status" -ne 0 ]
  [[ "$output" == *"expected https://<host>"* ]]
}

@test "github-app-url.sh explains a missing App ID without calling GitHub" {
  command -v curl >/dev/null && command -v jq >/dev/null && command -v openssl >/dev/null || skip "needs curl, jq and openssl"
  run env -u GITHUB_APP_ID "${TMP}/hack/github-app-url.sh" "https://quiet-river-1234.trycloudflare.com"
  [ "$status" -ne 0 ]
  [[ "$output" == *"set GITHUB_APP_ID"* ]]
}

@test "github-app-url.sh needs a tunnel URL when none is given" {
  command -v curl >/dev/null && command -v jq >/dev/null && command -v openssl >/dev/null || skip "needs curl, jq and openssl"
  run "${TMP}/hack/github-app-url.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"no tunnel URL"* ]]
}
