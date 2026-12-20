#!/usr/bin/env bash
# Shared settings for the hack/ scripts. Override any of these in .env.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# Tools installed by the repo (make kagent-cli) come first.
PATH="${ROOT}/bin:${PATH}"

# Load .env (gitignored) so model keys and overrides never live in tracked files.
if [[ -f "${ROOT}/.env" ]]; then
  set -a
  # shellcheck disable=SC1091
  source "${ROOT}/.env"
  set +a
fi

MINIKUBE_PROFILE="${MINIKUBE_PROFILE:-agent-lab}"
KUBE_CONTEXT="${KUBE_CONTEXT:-${MINIKUBE_PROFILE}}"
K8S_VERSION="${K8S_VERSION:-v1.37.0}"
MINIKUBE_DRIVER="${MINIKUBE_DRIVER:-docker}"
MINIKUBE_CPUS="${MINIKUBE_CPUS:-6}"
MINIKUBE_MEMORY="${MINIKUBE_MEMORY:-12g}"
MINIKUBE_DISK="${MINIKUBE_DISK:-60g}"

KAGENT_VERSION="${KAGENT_VERSION:-1.1.0}"
KAGENT_NAMESPACE="${KAGENT_NAMESPACE:-kagent}"
MODEL_PROVIDER="${MODEL_PROVIDER:-OpenAI}"

# Local ports Tilt forwards to (see Tiltfile).
KAGENT_UI_PORT="${KAGENT_UI_PORT:-8082}"
KAGENT_API_PORT="${KAGENT_API_PORT:-8083}"
GRAFANA_PORT="${GRAFANA_PORT:-3000}"
BRIDGE_PORT="${BRIDGE_PORT:-8090}"
REGISTRY_PORT="${REGISTRY_PORT:-5000}"

# Per-person identity (docs/identity.md): off unless LAB_IDENTITY is set in
# .env. The two ports are part of the token issuer and the sign-in redirect,
# so changing one means re-running hack/keycloak.sh.
LAB_IDENTITY="${LAB_IDENTITY:-}"
KEYCLOAK_PORT="${KEYCLOAK_PORT:-8094}"
ACCESS_BROKER_PORT="${ACCESS_BROKER_PORT:-8093}"
KEYCLOAK_REALM="${KEYCLOAK_REALM:-acme}"

log()  { printf '\033[1;34m==>\033[0m %s\n' "$*" >&2; }
warn() { printf '\033[1;33mwarning:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31merror:\033[0m %s\n' "$*" >&2; exit 1; }

kc() { kubectl --context "${KUBE_CONTEXT}" "$@"; }

need() {
  local missing=() cmd
  for cmd in "$@"; do
    command -v "${cmd}" >/dev/null 2>&1 || missing+=("${cmd}")
  done
  if ((${#missing[@]})); then
    die "missing tools: ${missing[*]} (see README.md, Prerequisites)"
  fi
}

# Environment variable that holds the API key for a kagent provider name.
provider_key_var() {
  case "$1" in
    OpenAI) echo OPENAI_API_KEY ;;
    Anthropic) echo ANTHROPIC_API_KEY ;;
    AzureOpenAI) echo AZURE_OPENAI_API_KEY ;;
    Gemini) echo GOOGLE_API_KEY ;;
    Ollama) echo "" ;;
    OpenRouter) echo OPENROUTER_API_KEY ;;
    *) die "unsupported MODEL_PROVIDER '$1' for this repo (OpenAI, Anthropic, AzureOpenAI, Gemini, Ollama, OpenRouter)" ;;
  esac
}

# identity_on: true when LAB_IDENTITY is demo or locked, false when it is
# empty; any other value is a typo worth stopping for.
identity_on() {
  case "${LAB_IDENTITY}" in
    "") return 1 ;;
    demo | locked) return 0 ;;
    *) die "LAB_IDENTITY must be empty, demo or locked (got '${LAB_IDENTITY}')" ;;
  esac
}

# random_secret: 32 random bytes, base64url without padding. Safe in env
# files, URLs and JSON strings.
random_secret() {
  head -c 32 /dev/urandom | base64 | tr -d '\n=' | tr '+/' '-_'
}

# random_key: 32 random bytes in standard base64 (with padding), for keys a
# service decodes, such as the access broker's STATE_KEY and VAULT_KEY.
random_key() {
  head -c 32 /dev/urandom | base64 | tr -d '\n'
}

# secret_value <namespace> <name> <key>: the decoded value, or nothing when the
# Secret or the key does not exist.
secret_value() {
  local ns="$1" name="$2" key="$3"
  kc -n "${ns}" get secret "${name}" -o json 2>/dev/null |
    jq -r --arg k "${key}" '.data[$k] // empty | @base64d' 2>/dev/null || true
}

# merge_secret <namespace> <name> <key>=<value>...: sets those keys and keeps
# every other key already in the Secret, so several scripts can each own part
# of one Secret. Values go through stdin, never a command line.
merge_secret() {
  local ns="$1" name="$2"
  shift 2
  local existing pair key lines=()
  existing="$(kc -n "${ns}" get secret "${name}" -o json 2>/dev/null |
    jq -r '.data // {} | to_entries[] | "\(.key)=\(.value | @base64d)"' 2>/dev/null || true)"
  while IFS= read -r pair; do
    [[ -n "${pair}" ]] || continue
    key="${pair%%=*}"
    [[ " ${*%%=*} " == *" ${key} "* ]] || lines+=("${pair}")
  done <<<"${existing}"
  lines+=("$@")
  kc create namespace "${ns}" --dry-run=client -o yaml | kc apply -f - >/dev/null
  printf '%s\n' "${lines[@]}" |
    kc -n "${ns}" create secret generic "${name}" --from-env-file=/dev/stdin --dry-run=client -o yaml |
    kc apply -f - >/dev/null
  log "secret ${ns}/${name} updated"
}
