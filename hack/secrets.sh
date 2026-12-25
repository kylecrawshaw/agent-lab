#!/usr/bin/env bash
# Turn optional credentials in .env into Kubernetes Secrets. Keys are read
# from stdin, never put on a command line, and never written to the repo.
#
#   SLACK_BOT_TOKEN + SLACK_APP_TOKEN -> kagent-triggers/slack-bot
#   GITHUB_WEBHOOK_SECRET (+ _PREVIOUS) -> kagent-triggers/github-webhook (GitHub App webhooks)
#   STRIPE_API_KEY                    -> kagent/mcp-stripe   (Authorization: Bearer ...)
#   LINEAR_API_KEY                    -> kagent/mcp-linear
#   GITHUB_TOKEN                      -> kagent/mcp-github
#   GITHUB_APPROVER_TOKEN             -> kagent/mcp-github-approver (pr-approver; falls back to GITHUB_TOKEN)
#   OPENROUTER_API_KEY                -> company/design-studio (image generation)
#
# A Secret whose key was removed from .env is deleted, so the matching
# connector stops working instead of silently using an old key.
set -euo pipefail
# Only .env counts: a GITHUB_TOKEN or Slack token that happens to be exported
# in your shell should not end up in the cluster.
unset SLACK_BOT_TOKEN SLACK_APP_TOKEN STRIPE_API_KEY LINEAR_API_KEY GITHUB_TOKEN GITHUB_APPROVER_TOKEN \
  GITHUB_WEBHOOK_SECRET GITHUB_WEBHOOK_SECRET_PREVIOUS
source "$(dirname "$0")/lib.sh"
need kubectl

current="$(kubectl config current-context 2>/dev/null || true)"
[[ "${current}" == "${KUBE_CONTEXT}" ]] ||
  die "current kubectl context is '${current}', expected '${KUBE_CONTEXT}'"

# apply_secret <namespace> <name> <key>=<value>...
apply_secret() {
  local ns="$1" name="$2"
  shift 2
  local env_file
  env_file="$(printf '%s\n' "$@")"
  kc create namespace "${ns}" --dry-run=client -o yaml | kc apply -f - >/dev/null
  kc -n "${ns}" create secret generic "${name}" --from-env-file=/dev/stdin \
    --dry-run=client -o yaml <<<"${env_file}" | kc apply -f - >/dev/null
  log "secret ${ns}/${name} updated"
}

drop_secret() {
  local ns="$1" name="$2"
  if kc -n "${ns}" get secret "${name}" >/dev/null 2>&1; then
    kc -n "${ns}" delete secret "${name}" >/dev/null
    log "secret ${ns}/${name} removed (its key is no longer in .env)"
  fi
}

if [[ -n "${SLACK_BOT_TOKEN:-}" && -n "${SLACK_APP_TOKEN:-}" ]]; then
  apply_secret kagent-triggers slack-bot "SLACK_BOT_TOKEN=${SLACK_BOT_TOKEN}" "SLACK_APP_TOKEN=${SLACK_APP_TOKEN}"
else
  drop_secret kagent-triggers slack-bot
fi

# trigger-bridge verifies GitHub App webhook signatures with this. It reads the
# mounted files on each delivery, so a new secret needs no restart; keep the
# old one in GITHUB_WEBHOOK_SECRET_PREVIOUS while GitHub switches over.
if [[ -n "${GITHUB_WEBHOOK_SECRET:-}" ]]; then
  github_webhook=("GITHUB_WEBHOOK_SECRET=${GITHUB_WEBHOOK_SECRET}")
  if [[ -n "${GITHUB_WEBHOOK_SECRET_PREVIOUS:-}" ]]; then
    github_webhook+=("GITHUB_WEBHOOK_SECRET_PREVIOUS=${GITHUB_WEBHOOK_SECRET_PREVIOUS}")
  fi
  apply_secret kagent-triggers github-webhook "${github_webhook[@]}"
else
  drop_secret kagent-triggers github-webhook
fi

for pair in stripe:STRIPE_API_KEY linear:LINEAR_API_KEY github:GITHUB_TOKEN; do
  name="${pair%%:*}" var="${pair#*:}"
  if [[ -n "${!var:-}" ]]; then
    apply_secret "${KAGENT_NAMESPACE}" "mcp-${name}" "authorization=Bearer ${!var}"
  else
    drop_secret "${KAGENT_NAMESPACE}" "mcp-${name}"
  fi
done

# The pr-approver agent approves pull requests with its own credential, so the
# reviewer's token never needs to be able to. Use a token from a different
# account (GitHub will not let you approve your own pull request). Without
# GITHUB_APPROVER_TOKEN it uses GITHUB_TOKEN, which works for others' pull requests.
if [[ -n "${GITHUB_APPROVER_TOKEN:-${GITHUB_TOKEN:-}}" ]]; then
  apply_secret "${KAGENT_NAMESPACE}" mcp-github-approver "authorization=Bearer ${GITHUB_APPROVER_TOKEN:-${GITHUB_TOKEN}}"
else
  drop_secret "${KAGENT_NAMESPACE}" mcp-github-approver
fi

# design-studio (company/mcp-studio) makes images through OpenRouter. It reads
# the key from the mounted Secret on each call, so a new key needs no restart.
if [[ -n "${OPENROUTER_API_KEY:-}" ]]; then
  apply_secret company design-studio "OPENROUTER_API_KEY=${OPENROUTER_API_KEY}"
else
  drop_secret company design-studio
fi
