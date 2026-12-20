#!/usr/bin/env bash
# Turn optional credentials in .env into Kubernetes Secrets. Keys are read
# from stdin, never put on a command line, and never written to the repo.
#
#   SLACK_BOT_TOKEN + SLACK_APP_TOKEN -> kagent-triggers/slack-bot
#   STRIPE_API_KEY                    -> kagent/mcp-stripe   (Authorization: Bearer ...)
#   LINEAR_API_KEY                    -> kagent/mcp-linear (not with LAB_IDENTITY and LINEAR_PER_USER)
#   GITHUB_TOKEN                      -> kagent/mcp-github
#   OPENROUTER_API_KEY                -> company/design-studio (image generation)
#   LAB_IDENTITY (demo or locked)     -> keycloak/keycloak-admin, access-broker/access-broker
#                                        and kagent-triggers/slack-bot-broker, generated here
#   LINEAR_OAUTH_CLIENT_ID + _SECRET  -> access-broker/access-broker (optional, identity mode),
#     with LINEAR_OAUTH_AUTHORIZE_URL, _TOKEN_URL and _REVOKE_URL when set
#
# A Secret whose key was removed from .env is deleted, so the matching
# connector stops working instead of silently using an old key.
set -euo pipefail
# Only .env counts: a GITHUB_TOKEN or Slack token that happens to be exported
# in your shell should not end up in the cluster.
unset LINEAR_OAUTH_AUTHORIZE_URL LINEAR_OAUTH_TOKEN_URL LINEAR_OAUTH_REVOKE_URL
unset SLACK_BOT_TOKEN SLACK_APP_TOKEN STRIPE_API_KEY LINEAR_API_KEY GITHUB_TOKEN LAB_IDENTITY
unset LINEAR_OAUTH_CLIENT_ID LINEAR_OAUTH_CLIENT_SECRET LINEAR_PER_USER
source "$(dirname "$0")/lib.sh"
need kubectl jq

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

# drop_secret <namespace> <name> [why]
drop_secret() {
  local ns="$1" name="$2" why="${3:-its key is no longer in .env}"
  if kc -n "${ns}" get secret "${name}" >/dev/null 2>&1; then
    kc -n "${ns}" delete secret "${name}" >/dev/null
    log "secret ${ns}/${name} removed (${why})"
  fi
}

# drop_secret_keys <namespace> <name> <key>...: removes those keys from a
# Secret that other keys keep alive (merge_secret writes the rest).
drop_secret_keys() {
  local ns="$1" name="$2" key
  shift 2
  for key in "$@"; do
    [[ -n "$(secret_value "${ns}" "${name}" "${key}")" ]] || continue
    kc -n "${ns}" patch secret "${name}" --type=json \
      -p "[{\"op\":\"remove\",\"path\":\"/data/${key}\"}]" >/dev/null
    log "secret ${ns}/${name}: ${key} removed (it is no longer in .env)"
  done
}

if [[ -n "${SLACK_BOT_TOKEN:-}" && -n "${SLACK_APP_TOKEN:-}" ]]; then
  apply_secret kagent-triggers slack-bot "SLACK_BOT_TOKEN=${SLACK_BOT_TOKEN}" "SLACK_APP_TOKEN=${SLACK_APP_TOKEN}"
else
  drop_secret kagent-triggers slack-bot
fi

# Linear as the person (LAB_IDENTITY and LINEAR_PER_USER): the connector
# calls the access broker with each caller's token, so no shared Linear key
# may stay in the cluster, even if LINEAR_API_KEY is still in .env.
linear_per_user=false
if identity_on && [[ -n "${LINEAR_PER_USER:-}" ]]; then
  linear_per_user=true
fi

for pair in stripe:STRIPE_API_KEY linear:LINEAR_API_KEY github:GITHUB_TOKEN; do
  name="${pair%%:*}" var="${pair#*:}"
  if [[ "${name}" == linear && "${linear_per_user}" == true ]]; then
    [[ -z "${LINEAR_API_KEY:-}" ]] ||
      log "LINEAR_PER_USER is set: the shared LINEAR_API_KEY in .env is not used"
    drop_secret "${KAGENT_NAMESPACE}" mcp-linear "Linear runs per person through the access broker"
  elif [[ -n "${!var:-}" ]]; then
    apply_secret "${KAGENT_NAMESPACE}" "mcp-${name}" "authorization=Bearer ${!var}"
  else
    drop_secret "${KAGENT_NAMESPACE}" "mcp-${name}"
  fi
done

# design-studio (company/mcp-studio) makes images through OpenRouter. It reads
# the key from the mounted Secret on each call, so a new key needs no restart.
if [[ -n "${OPENROUTER_API_KEY:-}" ]]; then
  apply_secret company design-studio "OPENROUTER_API_KEY=${OPENROUTER_API_KEY}"
else
  drop_secret company design-studio
fi

# Per-person identity (docs/identity.md). Nothing here comes from .env: each
# value is generated the first time and reused after that, because Keycloak
# keeps its first admin password, and the broker's VAULT_KEY decrypts what it
# has stored. hack/keycloak.sh adds the client secrets to the same Secrets.
if identity_on; then
  # keep_or_new <namespace> <name> <key> <generator>
  keep_or_new() {
    local v
    v="$(secret_value "$1" "$2" "$3")"
    [[ -n "${v}" ]] || v="$("$4")"
    printf '%s' "${v}"
  }
  admin_password="$(keep_or_new keycloak keycloak-admin password random_secret)"
  merge_secret keycloak keycloak-admin "username=admin" "password=${admin_password}"

  # STATE_KEY signs sign-in link states; VAULT_KEY encrypts stored refresh
  # tokens. BROKER_BOT_TOKEN is the bearer the bot shows the broker; only the
  # broker and the bot mount it.
  state_key="$(keep_or_new access-broker access-broker STATE_KEY random_key)"
  vault_key="$(keep_or_new access-broker access-broker VAULT_KEY random_key)"
  bot_token="$(keep_or_new access-broker access-broker BROKER_BOT_TOKEN random_secret)"
  # SLACK_BOT_EVENTS_TOKEN is the bearer the broker shows the bot's
  # POST /identity/events: one value, generated once, in both Secrets.
  events_token="$(keep_or_new access-broker access-broker SLACK_BOT_EVENTS_TOKEN random_secret)"
  merge_secret access-broker access-broker "SLACK_BOT_EVENTS_TOKEN=${events_token}"
  merge_secret kagent-triggers slack-bot-broker "SLACK_BOT_EVENTS_TOKEN=${events_token}"
  merge_secret access-broker access-broker \
    "STATE_KEY=${state_key}" "VAULT_KEY=${vault_key}" "BROKER_BOT_TOKEN=${bot_token}"
  merge_secret kagent-triggers slack-bot-broker "BROKER_BOT_TOKEN=${bot_token}"

  # Linear as the person (step 3): the broker registers its own OAuth client
  # with Linear. A Linear OAuth app made by hand replaces that when both of
  # these are in .env. Such an app uses Linear's own OAuth endpoints; the
  # three LINEAR_OAUTH_*_URL settings override them and are copied only when
  # set. The broker reads them at start: tilt trigger access-broker after a
  # change.
  linear_urls=(LINEAR_OAUTH_AUTHORIZE_URL LINEAR_OAUTH_TOKEN_URL LINEAR_OAUTH_REVOKE_URL)
  if [[ -n "${LINEAR_OAUTH_CLIENT_ID:-}" || -n "${LINEAR_OAUTH_CLIENT_SECRET:-}" ]]; then
    [[ -n "${LINEAR_OAUTH_CLIENT_ID:-}" && -n "${LINEAR_OAUTH_CLIENT_SECRET:-}" ]] ||
      die "set both LINEAR_OAUTH_CLIENT_ID and LINEAR_OAUTH_CLIENT_SECRET in .env, or neither"
    keys=("LINEAR_OAUTH_CLIENT_ID=${LINEAR_OAUTH_CLIENT_ID}" "LINEAR_OAUTH_CLIENT_SECRET=${LINEAR_OAUTH_CLIENT_SECRET}")
    unset_urls=()
    for var in "${linear_urls[@]}"; do
      if [[ -n "${!var:-}" ]]; then keys+=("${var}=${!var}"); else unset_urls+=("${var}"); fi
    done
    merge_secret access-broker access-broker "${keys[@]}"
    ((${#unset_urls[@]} == 0)) || drop_secret_keys access-broker access-broker "${unset_urls[@]}"
  else
    for var in "${linear_urls[@]}"; do
      [[ -z "${!var:-}" ]] || log "${var} is set but not used: it needs LINEAR_OAUTH_CLIENT_ID and LINEAR_OAUTH_CLIENT_SECRET"
    done
    drop_secret_keys access-broker access-broker LINEAR_OAUTH_CLIENT_ID LINEAR_OAUTH_CLIENT_SECRET "${linear_urls[@]}"
  fi
else
  drop_secret keycloak keycloak-admin
  drop_secret access-broker access-broker
  drop_secret kagent-triggers slack-bot-broker
fi
