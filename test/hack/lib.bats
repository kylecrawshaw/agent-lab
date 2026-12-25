#!/usr/bin/env bats
# Tests for hack/lib.sh helpers. Run on a copy of hack/ so a real .env is never read.

setup() {
  TMP="$(mktemp -d)"
  cp -r "${BATS_TEST_DIRNAME}/../../hack" "${TMP}/hack"
}

teardown() {
  rm -rf "${TMP}"
}

@test "need passes for tools that exist" {
  run bash -c 'source "$1/hack/lib.sh"; need bash' _ "${TMP}"
  [ "$status" -eq 0 ]
}

@test "need names every missing tool and fails" {
  run bash -c 'source "$1/hack/lib.sh"; need bash no-such-tool-a no-such-tool-b' _ "${TMP}"
  [ "$status" -eq 1 ]
  [[ "$output" == *"missing tools: no-such-tool-a no-such-tool-b"* ]]
}

@test "provider_key_var maps providers to their key variable" {
  run bash -c 'source "$1/hack/lib.sh"; provider_key_var OpenAI; provider_key_var Anthropic; provider_key_var Gemini; provider_key_var OpenRouter' _ "${TMP}"
  [ "$status" -eq 0 ]
  [ "${lines[0]}" = "OPENAI_API_KEY" ]
  [ "${lines[1]}" = "ANTHROPIC_API_KEY" ]
  [ "${lines[2]}" = "GOOGLE_API_KEY" ]
  [ "${lines[3]}" = "OPENROUTER_API_KEY" ]
}

@test "provider_key_var returns nothing for Ollama" {
  run bash -c 'source "$1/hack/lib.sh"; provider_key_var Ollama' _ "${TMP}"
  [ "$status" -eq 0 ]
  [ -z "$output" ]
}

@test "provider_key_var rejects an unknown provider" {
  run bash -c 'source "$1/hack/lib.sh"; provider_key_var Nope' _ "${TMP}"
  [ "$status" -eq 1 ]
  [[ "$output" == *"unsupported MODEL_PROVIDER 'Nope'"* ]]
}

@test "lib.sh defaults the minikube profile to agent-lab" {
  run env -u MINIKUBE_PROFILE bash -c 'source "$1/hack/lib.sh"; echo "$MINIKUBE_PROFILE"' _ "${TMP}"
  [ "$status" -eq 0 ]
  [ "$output" = "agent-lab" ]
}

@test "LAB_TARGET=gitops points the scripts at the GitOps profile" {
  run bash -c 'export LAB_TARGET=gitops; source "$1/hack/lib.sh"; echo "${MINIKUBE_PROFILE} ${KUBE_CONTEXT} ${MINIKUBE_MEMORY}"' _ "${TMP}"
  [ "$status" -eq 0 ]
  [ "$output" = "agent-lab-gitops agent-lab-gitops 14g" ]
}

@test "the dev profile is unchanged without LAB_TARGET" {
  run bash -c 'unset LAB_TARGET; source "$1/hack/lib.sh"; echo "${MINIKUBE_PROFILE} ${KUBE_CONTEXT}"' _ "${TMP}"
  [ "$status" -eq 0 ]
  [ "$output" = "agent-lab agent-lab" ]
}

@test "the GitOps cluster gets its own registry port" {
  run bash -c 'export LAB_TARGET=gitops; unset REGISTRY_PORT; source "$1/hack/lib.sh"; echo "${REGISTRY_PORT}"' _ "${TMP}"
  [ "$status" -eq 0 ]
  [ "$output" = "5002" ]
}
