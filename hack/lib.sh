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
BRIDGE_GITHUB_PORT="${BRIDGE_GITHUB_PORT:-8093}"
REGISTRY_PORT="${REGISTRY_PORT:-5000}"

log()  { printf '\033[1;34m==>\033[0m %s\n' "$*" >&2; }
warn() { printf '\033[1;33mwarning:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31merror:\033[0m %s\n' "$*" >&2; exit 1; }

kc() { kubectl --context "${KUBE_CONTEXT}" "$@"; }

need() {
  local missing=()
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
