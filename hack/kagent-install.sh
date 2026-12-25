#!/usr/bin/env bash
# Install or upgrade kagent and Agent Substrate with the pinned kagent CLI.
#
# `kagent install` is the documented local path for kagent 1.x. It installs six
# Helm releases (kagent-crds, substrate-crds, substrate-podcert,
# substrate-atelet, substrate, kagent), creates Substrate's CA and JWT pools,
# and deploys a development PostgreSQL. Every step is an upgrade-or-install, so
# re-running this script is safe and is how Tilt applies changes to
# platform/kagent/*.yaml.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need kagent helm kubectl jq

got="$(kagent version 2>/dev/null | jq -r '.kagent_version // empty' || true)"
if [[ "${got}" != "${KAGENT_VERSION}" ]]; then
  die "kagent CLI is '${got:-missing}', this repo pins ${KAGENT_VERSION}. Run: make kagent-cli"
fi

# The CLI and Helm act on the current kubectl context, so refuse to touch
# anything but the lab cluster.
current="$(kubectl config current-context 2>/dev/null || true)"
[[ "${current}" == "${KUBE_CONTEXT}" ]] ||
  die "current kubectl context is '${current}', expected '${KUBE_CONTEXT}'. Run: kubectl config use-context ${KUBE_CONTEXT}"

# The lab crosses a kagent minor version on a fresh cluster (see README.md).
# Stop before `kagent install` would upgrade an older release in place, unless
# KAGENT_UPGRADE_IN_PLACE=1 asks for exactly that.
# A dry run changes nothing, so it skips the check.
minor_of() { [[ "${1#v}" =~ ^([0-9]+)\.([0-9]+) ]] && echo "${BASH_REMATCH[1]} ${BASH_REMATCH[2]}"; }
if [[ "${KAGENT_INSTALL_ARGS:-}" != *--dry-run* ]]; then
  releases="$(helm --kube-context "${KUBE_CONTEXT}" -n "${KAGENT_NAMESPACE}" list -o json)" ||
    die "could not list Helm releases in namespace ${KAGENT_NAMESPACE}"
  chart="$(jq -r '.[] | select(.name == "kagent") | .chart' <<<"${releases}")"
  installed="${chart#kagent-}"
  if [[ -n "${installed}" ]] && read -r have_major have_minor < <(minor_of "${installed}") &&
    read -r want_major want_minor < <(minor_of "${KAGENT_VERSION}") &&
    ((have_major < want_major || (have_major == want_major && have_minor < want_minor))); then
    if [[ "${KAGENT_UPGRADE_IN_PLACE:-}" == 1 ]]; then
      warn "upgrading kagent ${installed} to ${KAGENT_VERSION} in place (KAGENT_UPGRADE_IN_PLACE=1); this path is untested, see docs/troubleshooting.md"
    else
      die "this cluster runs kagent ${installed}; the lab crosses a kagent minor version on a fresh cluster. Run: make nuke && make up (or set KAGENT_UPGRADE_IN_PLACE=1 to try a Helm upgrade in place)"
    fi
  fi
fi

key_var="$(provider_key_var "${MODEL_PROVIDER}")"
if [[ -n "${key_var}" && -z "${!key_var:-}" ]]; then
  die "MODEL_PROVIDER=${MODEL_PROVIDER} needs ${key_var}. Put it in .env (copy .env.example); .env is gitignored."
fi

config="${ROOT}/platform/kagent/kagent-config.yaml"
cli_provider="${MODEL_PROVIDER}"
cli_env=()
if [[ "${MODEL_PROVIDER}" == "OpenRouter" ]]; then
  # kagent has no OpenRouter provider. OpenRouter speaks the OpenAI API, so
  # install with the OpenAI provider and add values that point the default
  # ModelConfig at OpenRouter and keep its key in its own Secret. The CLI reads
  # the key from OPENAI_API_KEY, set here for that one command only.
  model="${OPENROUTER_MODEL:-anthropic/claude-sonnet-5.5}"
  [[ "${model}" =~ ^[A-Za-z0-9._:/~-]+$ ]] ||
    die "OPENROUTER_MODEL '${model}' is not a model slug (see https://openrouter.ai/models)"
  gen="$(mktemp -d)"
  trap 'rm -rf "${gen}"' EXIT
  cat >"${gen}/openrouter-values.yaml" <<VALUES
providers:
  openAI:
    model: "${model}"
    apiKeySecretRef: kagent-openrouter
    apiKeySecretKey: OPENROUTER_API_KEY
    config:
      baseUrl: https://openrouter.ai/api/v1
VALUES
  # valuesFiles are relative to the config file, so the copy uses full paths.
  # The OpenRouter values go after values.yaml so that they win.
  sed -e "s|valuesFiles: \[values.yaml\]|valuesFiles: ['${ROOT}/platform/kagent/values.yaml', '${gen}/openrouter-values.yaml']|" \
    -e "s|valuesFiles: \[atelet-values.yaml\]|valuesFiles: ['${ROOT}/platform/kagent/atelet-values.yaml']|" \
    "${config}" >"${gen}/kagent-config.yaml"
  grep -q openrouter-values.yaml "${gen}/kagent-config.yaml" ||
    die "could not add the OpenRouter values to ${config}; has its valuesFiles line changed?"
  config="${gen}/kagent-config.yaml"
  cli_provider=OpenAI
  cli_env=("OPENAI_API_KEY=${OPENROUTER_API_KEY}")
  # In this mode the chart owns the kagent-openrouter Secret. Helm refuses to
  # adopt one that this script made while another provider was the default.
  if [[ "${KAGENT_INSTALL_ARGS:-}" != *--dry-run* ]] &&
    [[ -n "$(kc -n "${KAGENT_NAMESPACE}" get secret kagent-openrouter --ignore-not-found -o name -l 'app.kubernetes.io/managed-by!=Helm' 2>/dev/null)" ]]; then
    kc -n "${KAGENT_NAMESPACE}" delete secret kagent-openrouter >/dev/null
  fi
fi

# The shared GitOps cluster (deploy/gitops) layers platform/kagent/
# gitops-values.yaml last: no prompts on traces, since teammates can read
# Grafana. The dev cluster is unchanged.
if [[ "${LAB_TARGET:-dev}" == "gitops" ]]; then
  if [[ -z "${gen:-}" ]]; then
    gen="$(mktemp -d)"
    trap 'rm -rf "${gen}"' EXIT
    sed -e "s|valuesFiles: \[values.yaml\]|valuesFiles: ['${ROOT}/platform/kagent/values.yaml']|" \
      -e "s|valuesFiles: \[atelet-values.yaml\]|valuesFiles: ['${ROOT}/platform/kagent/atelet-values.yaml']|" \
      "${config}" >"${gen}/kagent-config.gitops.yaml"
    config="${gen}/kagent-config.gitops.yaml"
  fi
  sed -i.bak -e "/platform\/kagent\/values.yaml'/ s|\]\$|, '${ROOT}/platform/kagent/gitops-values.yaml']|" "${config}"
  grep -q gitops-values.yaml "${config}" ||
    die "could not add platform/kagent/gitops-values.yaml to the kagent config; has its valuesFiles line changed?"
fi

log "installing kagent ${KAGENT_VERSION} + Agent Substrate (provider ${MODEL_PROVIDER}) into context ${KUBE_CONTEXT}"
# KAGENT_INSTALL_ARGS: extra flags for `kagent install`, such as --dry-run.
# shellcheck disable=SC2086
env ${cli_env[@]+"${cli_env[@]}"} kagent --config "${config}" \
  --namespace "${KAGENT_NAMESPACE}" \
  install --provider "${cli_provider}" ${KAGENT_INSTALL_ARGS:-}
if [[ "${KAGENT_INSTALL_ARGS:-}" == *--dry-run* ]]; then
  exit 0
fi

# Keys for providers other than the default go into the Secrets the kagent
# chart would use for them, so a ModelConfig like agents/models/anthropic.yaml
# works without putting a key in any file. The key is read from stdin, not argv.
store_key() {
  local secret="$1" var="$2" provider="$3"
  [[ "${MODEL_PROVIDER}" == "${provider}" || -z "${!var:-}" ]] && return 0
  log "storing ${var} in secret ${KAGENT_NAMESPACE}/${secret}"
  printf '%s' "${!var}" |
    kc create secret generic "${secret}" -n "${KAGENT_NAMESPACE}" \
      --from-file="${var}=/dev/stdin" --dry-run=client -o yaml |
    kc apply -f - >/dev/null
}
store_key kagent-openai OPENAI_API_KEY OpenAI
store_key kagent-anthropic ANTHROPIC_API_KEY Anthropic
# OpenRouter is never the default provider, so its key is always stored when set.
store_key kagent-openrouter OPENROUTER_API_KEY OpenRouter

log "waiting for kagent deployments"
kc -n "${KAGENT_NAMESPACE}" wait --for=condition=Available deployment --all --timeout=10m

# The example agents assume the install's default object names. Fail loudly
# here, instead of with an unresolved reference later, if a release renames them.
absent=0
for ref in modelconfig/default-model-config harness/kagent-default remotemcpserver/kagent-tool-server; do
  if ! kc -n "${KAGENT_NAMESPACE}" get "${ref}" >/dev/null 2>&1; then
    warn "expected ${ref} in namespace ${KAGENT_NAMESPACE}; the example agents reference it"
    absent=1
  fi
done
if ((absent)); then
  kc -n "${KAGENT_NAMESPACE}" get modelconfigs,harnesses,remotemcpservers >&2 || true
  die "update agents/*/agent.yaml to the names listed above"
fi

log "kagent is installed. UI: http://localhost:${KAGENT_UI_PORT}  API/A2A: http://localhost:${KAGENT_API_PORT}"
