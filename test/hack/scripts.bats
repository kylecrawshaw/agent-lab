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
# Keep what the install would read: the config file and, in order, each
# values file it lists for kagent (as "== <name>" and the file's content).
while [[ \$# -gt 0 ]]; do
  if [[ "\$1" == --config ]]; then
    cp "\$2" "${TMP}/kagent.config"
    sed -n "/^  kagent:/,/^  [a-z]*:\$/s/^ *valuesFiles: \[\(.*\)\]/\1/p" "\$2" | tr -d "'" | tr ',' '\n' |
      while read -r f; do
        [[ "\$f" == /* ]] || f="\$(dirname "\$2")/\$f"
        echo "== \$(basename "\$f")"
        cat "\$f"
      done > "${TMP}/kagent.values"
  fi
  shift
done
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
    -u LAB_IDENTITY -u KEYCLOAK_PORT -u KAGENT_UI_PORT -u MODEL_PROVIDER -u OPENROUTER_API_KEY \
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

# The kagent values the install used, as names in order.
values_order() {
  sed -n 's/^== //p' "${TMP}/kagent.values" | paste -sd' ' -
}

# Identity dry runs read platform/kagent, so the copy needs it.
copy_kagent_platform() {
  mkdir -p "${TMP}/platform"
  cp -r "${BATS_TEST_DIRNAME}/../../platform/kagent" "${TMP}/platform/kagent"
}

@test "kagent-install.sh without LAB_IDENTITY uses the repo's config and values.yaml alone" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  copy_kagent_platform
  run_kagent_install KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan"
  [ "$status" -eq 0 ]
  [[ "$(cat "${TMP}/kagent.calls")" == *"--config ${TMP}/platform/kagent/kagent-config.yaml "* ]]
  [ "$(values_order)" = "values.yaml" ]
}

@test "kagent-install.sh --dry-run with LAB_IDENTITY=demo lists values-identity.yaml after values.yaml" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  copy_kagent_platform
  run_kagent_install LAB_IDENTITY=demo KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan"
  [ "$status" -eq 0 ]
  [ "$(values_order)" = "values.yaml values-identity.yaml" ]
  grep -q '^ *authority: agent-lab$' "${TMP}/kagent.values"
  # The atelet values still resolve from the copied config.
  grep -qF "valuesFiles: ['${TMP}/platform/kagent/atelet-values.yaml']" "${TMP}/kagent.config"
}

@test "kagent-install.sh with OpenRouter and LAB_IDENTITY layers both files in order" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  copy_kagent_platform
  run_kagent_install MODEL_PROVIDER=OpenRouter OPENROUTER_API_KEY=or-key LAB_IDENTITY=demo \
    KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan"
  [ "$status" -eq 0 ]
  [ "$(values_order)" = "values.yaml openrouter-values.yaml values-identity.yaml" ]
  [[ "$(cat "${TMP}/kagent.calls")" == *"install --provider OpenAI"* ]]
}

@test "kagent-install.sh puts oauth2-proxy in the values only with LAB_IDENTITY" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  copy_kagent_platform
  run_kagent_install KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan"
  [ "$status" -eq 0 ]
  ! grep -q 'oauth2-proxy' "${TMP}/kagent.values"
  run_kagent_install LAB_IDENTITY=demo KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan2"
  [ "$status" -eq 0 ]
  # oauth2-proxy.enabled: true, with the Secret keycloak-seed writes.
  awk '/^oauth2-proxy:/ { o = 1 } o && /^  enabled: true$/ { e = 1 } o && /existingSecret: kagent-oidc/ { s = 1 } END { exit !(e && s) }' \
    "${TMP}/kagent.values"
  grep -qF 'upstream: "http://kagent-ui:8080/,http://kagent-controller:8083/agents/"' "${TMP}/kagent.values"
}

@test "kagent-install.sh moves the identity URLs to KEYCLOAK_PORT and KAGENT_UI_PORT" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  copy_kagent_platform
  run_kagent_install LAB_IDENTITY=demo KEYCLOAK_PORT=9094 KAGENT_UI_PORT=9082 \
    KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan"
  [ "$status" -eq 0 ]
  grep -qF 'oidc-issuer-url: http://localhost:9094/realms/acme' "${TMP}/kagent.values"
  grep -qF 'login-url: http://localhost:9094/realms/acme/protocol/openid-connect/auth' "${TMP}/kagent.values"
  grep -qF 'redirect-url: http://localhost:9082/oauth2/callback' "${TMP}/kagent.values"
  ! grep -q 'localhost:8094\|localhost:8082' "${TMP}/kagent.values"
  # The file in the repository is untouched.
  grep -qF 'localhost:8094' "${TMP}/platform/kagent/values-identity.yaml"
}

@test "kagent-install.sh rejects an unknown LAB_IDENTITY before installing" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  copy_kagent_platform
  run_kagent_install LAB_IDENTITY=on KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan"
  [ "$status" -ne 0 ]
  [[ "$output" == *"LAB_IDENTITY must be empty, demo or locked"* ]]
  [ ! -e "${TMP}/kagent.calls" ]
}

@test "kagent-install.sh with LAB_IDENTITY=locked adds values-locked.yaml last" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  copy_kagent_platform
  run_kagent_install LAB_IDENTITY=locked KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan"
  [ "$status" -eq 0 ]
  [ "$(values_order)" = "values.yaml values-identity.yaml values-locked.yaml" ]
  grep -q '^ *mode: trusted-proxy$' "${TMP}/kagent.values"
  grep -q '^ *userIdClaim: email$' "${TMP}/kagent.values"
}

@test "kagent-install.sh in demo mode leaves kagent insecure" {
  command -v jq >/dev/null || skip "needs jq"
  stub_install_tools
  copy_kagent_platform
  run_kagent_install LAB_IDENTITY=demo KAGENT_INSTALL_ARGS="--dry-run --output-dir ${TMP}/plan"
  [ "$status" -eq 0 ]
  ! grep -q 'trusted-proxy' "${TMP}/kagent.values"
}
