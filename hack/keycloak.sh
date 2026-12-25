#!/usr/bin/env bash
# Seed the lab Keycloak (platform/keycloak) for per-person identity. Safe to
# re-run: it changes nothing that is already as it should be, and never
# rotates a client secret.
#
#   hack/keycloak.sh                    # users, groups, client secrets
#   hack/keycloak.sh --access-ttl 120   # 2-minute access tokens (offboarding test);
#                                       # a plain re-run restores realm.json's 900
#
# It needs LAB_ALICE_EMAIL, LAB_BOB_EMAIL and LAB_USER_PASSWORD in .env and
# does this through kcadm.sh inside the Keycloak pod:
#   - realm settings and token lifetimes from platform/keycloak/realm.json,
#     plus any group, client scope or client the file has and the realm lacks
#   - redirect URIs for ACCESS_BROKER_PORT and KAGENT_UI_PORT
#   - users alice (LAB_ALICE_EMAIL, people-ops) and bob (LAB_BOB_EMAIL, finance)
#   - the slack-bot and kagent client secrets, generated once and kept in
#     Secrets access-broker/access-broker (OIDC_CLIENT_SECRET) and
#     kagent/kagent-oidc (client-id, client-secret, cookie-secret)
# Passwords and secrets reach kcadm and kubectl on stdin, never as arguments.
set -euo pipefail

usage() {
  echo "usage: hack/keycloak.sh [--access-ttl <seconds>]" >&2
  exit 2
}

access_ttl=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --access-ttl)
      [[ $# -ge 2 && "$2" =~ ^[1-9][0-9]*$ ]] || usage
      access_ttl="$2"
      shift 2
      ;;
    -h | --help) usage ;;
    *) usage ;;
  esac
done

source "$(dirname "$0")/lib.sh"

[[ -n "${LAB_ALICE_EMAIL:-}" ]] || die "LAB_ALICE_EMAIL is not set in .env: the email of Alice's Slack account (docs/identity.md)"
[[ -n "${LAB_BOB_EMAIL:-}" ]] || die "LAB_BOB_EMAIL is not set in .env: the email of Bob's Slack account (docs/identity.md)"
[[ -n "${LAB_USER_PASSWORD:-}" ]] || die "LAB_USER_PASSWORD is not set in .env: the Keycloak password for alice and bob"
[[ "${LAB_ALICE_EMAIL,,}" != "${LAB_BOB_EMAIL,,}" ]] || die "LAB_ALICE_EMAIL and LAB_BOB_EMAIL must differ"

need kubectl jq
current="$(kubectl config current-context 2>/dev/null || true)"
[[ "${current}" == "${KUBE_CONTEXT}" ]] ||
  die "current kubectl context is '${current}', expected '${KUBE_CONTEXT}'"

REALM_FILE="${ROOT}/platform/keycloak/realm.json"
KCADM_CONFIG=/tmp/kcadm.config
REALM="${KEYCLOAK_REALM}"

# kcadm runs kcadm.sh in the Keycloak pod; kcadm_in also passes stdin, which
# is how JSON bodies (and every secret) get there. Updates use -m: kcadm reads
# the object, merges the JSON into it and writes it back whole.
kcadm() { kc -n keycloak exec deploy/keycloak -- /opt/keycloak/bin/kcadm.sh "$@" --config "${KCADM_CONFIG}"; }
kcadm_in() { kc -n keycloak exec -i deploy/keycloak -- /opt/keycloak/bin/kcadm.sh "$@" --config "${KCADM_CONFIG}"; }

# The redirect URIs in realm.json name the default ports.
rewrite_ports() {
  jq --arg broker "localhost:${ACCESS_BROKER_PORT}" --arg ui "localhost:${KAGENT_UI_PORT}" '
    def ports: sub("localhost:8093"; $broker) | sub("localhost:8082"; $ui);
    (.redirectUris // empty) |= map(ports)
    | (.attributes["post.logout.redirect.uris"] // empty) |= ports'
}

log "waiting for Keycloak"
kc -n keycloak rollout status deploy/keycloak --timeout=10m >/dev/null

# Log in as the bootstrap admin. The password stays inside the pod: the
# container already has it in its environment from Secret keycloak-admin.
login() {
  # shellcheck disable=SC2016 # expanded inside the pod
  kc -n keycloak exec deploy/keycloak -- bash -c '/opt/keycloak/bin/kcadm.sh config credentials \
    --config "$1" --server http://localhost:8080 --realm master \
    --user "${KC_BOOTSTRAP_ADMIN_USERNAME}" --password "${KC_BOOTSTRAP_ADMIN_PASSWORD}"' _ "${KCADM_CONFIG}" 2>&1
}
for attempt in $(seq 1 30); do
  if out="$(login)"; then
    break
  fi
  if [[ "${out}" == *"nvalid user credentials"* ]]; then
    die "Keycloak refused the admin password in Secret keycloak/keycloak-admin. Its database was made with another one;
       reset both: kubectl --context ${KUBE_CONTEXT} delete namespace keycloak, then make secrets and tilt trigger keycloak (docs/identity.md, Reset)"
  fi
  ((attempt < 30)) || die "could not log in to Keycloak: ${out}"
  sleep 5
done

kcadm get "realms/${REALM}" --fields realm >/dev/null ||
  die "realm ${REALM} does not exist; check the import in: kubectl --context ${KUBE_CONTEXT} -n keycloak logs deploy/keycloak"

# Realm settings and token lifetimes. Keycloak imports realm.json only on a
# fresh database, so later edits to these keys are applied here.
log "realm ${REALM}: settings from realm.json${access_ttl:+, access tokens ${access_ttl}s}"
jq --arg ttl "${access_ttl}" '
  {displayName, enabled, sslRequired, registrationAllowed, loginWithEmailAllowed,
   duplicateEmailsAllowed, verifyEmail, resetPasswordAllowed, rememberMe,
   bruteForceProtected, accessTokenLifespan, ssoSessionIdleTimeout,
   ssoSessionMaxLifespan, revokeRefreshToken}
  | if $ttl != "" then .accessTokenLifespan = ($ttl | tonumber) else . end' "${REALM_FILE}" |
  kcadm_in update "realms/${REALM}" -f - -m >/dev/null

# Groups, client scopes and clients in realm.json that the realm lacks. Ones
# that exist are left alone (clients get their redirect URIs below); to apply
# other changes to them, reset Keycloak (docs/identity.md, Reset).
existing="$(kcadm get groups -r "${REALM}" --fields name --format csv --noquotes)"
for name in $(jq -r '.groups[].name' "${REALM_FILE}"); do
  grep -qxF "${name}" <<<"${existing}" && continue
  jq -c --arg n "${name}" '.groups[] | select(.name == $n) | {name}' "${REALM_FILE}" |
    kcadm_in create groups -r "${REALM}" -f - >/dev/null
  log "group ${name} created"
done

existing="$(kcadm get client-scopes -r "${REALM}" --fields name --format csv --noquotes)"
for name in $(jq -r '.clientScopes[].name' "${REALM_FILE}"); do
  grep -qxF "${name}" <<<"${existing}" && continue
  jq -c --arg n "${name}" '.clientScopes[] | select(.name == $n)' "${REALM_FILE}" |
    kcadm_in create client-scopes -r "${REALM}" -f - >/dev/null
  log "client scope ${name} created"
done

client_id() { kcadm get clients -r "${REALM}" -q clientId="$1" --fields id --format csv --noquotes | head -n1; }

for client in $(jq -r '.clients[].clientId' "${REALM_FILE}"); do
  id="$(client_id "${client}")"
  if [[ -z "${id}" ]]; then
    jq -c --arg c "${client}" '.clients[] | select(.clientId == $c)' "${REALM_FILE}" | rewrite_ports |
      kcadm_in create clients -r "${REALM}" -f - >/dev/null
    log "client ${client} created"
  else
    jq -c --arg c "${client}" '.clients[] | select(.clientId == $c)
      | {clientId, redirectUris, attributes: {"post.logout.redirect.uris": .attributes["post.logout.redirect.uris"]}}
      | if .attributes["post.logout.redirect.uris"] == null then del(.attributes) else . end' "${REALM_FILE}" |
      rewrite_ports | kcadm_in update "clients/${id}" -r "${REALM}" -f - -m >/dev/null
  fi
done

# oauth2-proxy sends people back to the UI's local port after a login
# (redirect-url in platform/kagent/values-identity.yaml, which
# hack/kagent-install.sh rewrites to KAGENT_UI_PORT); Keycloak refuses any
# redirect the client does not list, so check it before anyone tries.
kagent_redirect="http://localhost:${KAGENT_UI_PORT}/oauth2/callback"
kcadm get "clients/$(client_id kagent)" -r "${REALM}" --fields redirectUris |
  jq -e --arg want "${kagent_redirect}" '.redirectUris // [] | index($want) != null' >/dev/null ||
  die "client kagent in realm ${REALM} does not allow the redirect ${kagent_redirect}; the UI login would fail.
       Check KAGENT_UI_PORT in .env and the kagent client's redirectUris in platform/keycloak/realm.json"

# Client secrets: generated once, kept in the Secrets the broker and
# oauth2-proxy read, and set on the Keycloak client on every run so that a
# reset Keycloak picks the same ones up again.
set_client_secret() {
  local client="$1" secret="$2" id
  id="$(client_id "${client}")"
  [[ -n "${id}" ]] || die "client ${client} is missing from realm ${REALM}"
  printf '{"secret":"%s"}' "${secret}" | kcadm_in update "clients/${id}" -r "${REALM}" -f - -m >/dev/null
}

broker_secret="$(secret_value access-broker access-broker OIDC_CLIENT_SECRET)"
[[ -n "${broker_secret}" ]] || broker_secret="$(random_secret)"
set_client_secret slack-bot "${broker_secret}"
merge_secret access-broker access-broker "OIDC_CLIENT_SECRET=${broker_secret}"

kagent_secret="$(secret_value "${KAGENT_NAMESPACE}" kagent-oidc client-secret)"
[[ -n "${kagent_secret}" ]] || kagent_secret="$(random_secret)"
cookie_secret="$(secret_value "${KAGENT_NAMESPACE}" kagent-oidc cookie-secret)"
[[ -n "${cookie_secret}" ]] || cookie_secret="$(random_secret)"
set_client_secret kagent "${kagent_secret}"
merge_secret "${KAGENT_NAMESPACE}" kagent-oidc \
  "client-id=kagent" "client-secret=${kagent_secret}" "cookie-secret=${cookie_secret}"

# Users. First and last names are set because Keycloak's user profile asks
# for them at the first login otherwise, and a password grant then fails.
group_id() {
  kcadm get groups -r "${REALM}" --fields id,name --format csv --noquotes |
    awk -F, -v n="$1" '$2 == n { print $1; exit }'
}

LAB_GROUPS=$(jq -r '.groups[].name' "${REALM_FILE}")

seed_user() {
  local username="$1" email="$2" first="$3" group="$4" id gid g
  id="$(kcadm get users -r "${REALM}" -q username="${username}" -q exact=true --fields id --format csv --noquotes | head -n1)"
  local rep
  rep="$(jq -nc --arg u "${username}" --arg e "${email}" --arg f "${first}" '{
    username: $u, email: $e, firstName: $f, lastName: "Example",
    enabled: true, emailVerified: true, requiredActions: []}')"
  if [[ -z "${id}" ]]; then
    id="$(kcadm_in create users -r "${REALM}" -f - -i <<<"${rep}")"
    log "user ${username} created"
  else
    kcadm_in update "users/${id}" -r "${REALM}" -f - -m <<<"${rep}" >/dev/null
  fi

  printf '%s' "${LAB_USER_PASSWORD}" | jq -Rsc '{type: "password", value: ., temporary: false}' |
    kcadm_in update "users/${id}/reset-password" -r "${REALM}" -f - -n >/dev/null

  gid="$(group_id "${group}")"
  [[ -n "${gid}" ]] || die "group ${group} is missing from realm ${REALM}"
  kcadm update "users/${id}/groups/${gid}" -r "${REALM}" -s realm="${REALM}" -s userId="${id}" -s groupId="${gid}" -n >/dev/null
  # Leave only the intended lab group, in case the emails were swapped.
  for g in ${LAB_GROUPS}; do
    [[ "${g}" == "${group}" ]] && continue
    gid="$(group_id "${g}")"
    [[ -n "${gid}" ]] || continue
    if kcadm get "users/${id}/groups" -r "${REALM}" --fields name --format csv --noquotes | grep -qxF "${g}"; then
      kcadm delete "users/${id}/groups/${gid}" -r "${REALM}" >/dev/null
      log "user ${username} removed from ${g}"
    fi
  done
  log "user ${username} <${email}> in ${group}"
}

seed_user alice "${LAB_ALICE_EMAIL}" Alice people-ops
seed_user bob "${LAB_BOB_EMAIL}" Bob finance

log "done: issuer http://localhost:${KEYCLOAK_PORT}/realms/${REALM}; try hack/token.sh alice"
