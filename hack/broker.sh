#!/usr/bin/env bash
# Call the access broker's bot API by hand, as the Slack bot would
# (LAB_IDENTITY, docs/identity.md). Needs Tilt's access-broker port-forward.
#
#   hack/broker.sh connect-link <slack-user-id> [vendor]   a Connect link (vendor: linear)
#   hack/broker.sh connections  <slack-user-id>            signed in? which vendors?
#   hack/broker.sh token        <slack-user-id>            the claims of the person's
#                                                         access token, never the token
#
# A person is a Slack team and user ID. Give the user as U... (the team comes
# from SLACK_TEAM_ID, or from Slack's auth.test with SLACK_BOT_TOKEN from
# .env), or as T.../U.... In Slack: open the person's profile, the three dots,
# Copy member ID.
#
# BROKER_BOT_TOKEN is read from the cluster Secret into a variable and given
# to curl on stdin (-H @-), so it never appears on a command line; so is
# SLACK_BOT_TOKEN for auth.test.
set -euo pipefail
source "$(dirname "$0")/lib.sh"

usage() {
  echo "usage: hack/broker.sh connect-link|connections|token <slack-user-id> [vendor]" >&2
  exit 2
}

action="${1:-}"
person="${2:-}"
vendor="${3:-linear}"
case "${action}" in
  connect-link) (($# <= 3)) || usage ;;
  connections | token) (($# == 2)) || usage ;;
  *) usage ;;
esac
[[ "${person}" =~ ^([A-Z0-9]+/)?[A-Z0-9]+$ ]] || usage
[[ "${vendor}" =~ ^[a-z0-9-]+$ ]] || die "vendor must be a lower-case name such as linear (got '${vendor}')"

identity_on || die "LAB_IDENTITY is not set in .env; the access broker runs only with per-person identity (docs/identity.md)"
need kubectl curl jq

BROKER_URL="${ACCESS_BROKER_URL:-http://localhost:${ACCESS_BROKER_PORT}}"

# slack_team: SLACK_TEAM_ID, or the bot's own team from Slack's auth.test.
slack_team() {
  if [[ -n "${SLACK_TEAM_ID:-}" ]]; then
    printf '%s' "${SLACK_TEAM_ID}"
    return
  fi
  [[ -n "${SLACK_BOT_TOKEN:-}" ]] ||
    die "no Slack team: give the person as T.../U..., set SLACK_TEAM_ID, or put SLACK_BOT_TOKEN in .env"
  local resp
  resp="$(printf 'Authorization: Bearer %s\n' "${SLACK_BOT_TOKEN}" |
    curl -sS --max-time 10 -H @- -X POST https://slack.com/api/auth.test)" ||
    die "could not ask Slack for the team ID; set SLACK_TEAM_ID in .env"
  jq -er 'select(.ok) | .team_id' <<<"${resp}" 2>/dev/null ||
    die "Slack's auth.test refused SLACK_BOT_TOKEN ($(jq -r '.error // "no answer"' <<<"${resp}" 2>/dev/null)); set SLACK_TEAM_ID in .env"
}

if [[ "${person}" == */* ]]; then
  team="${person%%/*}" user="${person#*/}"
else
  team="$(slack_team)" user="${person}"
fi

bot_token="$(secret_value access-broker access-broker BROKER_BOT_TOKEN)"
[[ -n "${bot_token}" ]] ||
  die "no BROKER_BOT_TOKEN in Secret access-broker/access-broker; run make secrets (LAB_IDENTITY must be set)"

# call <method> <path> [json-body]: prints the response body, then a line
# with the HTTP status.
call() {
  local args=(-sS --max-time 30 -X "$1" -H @- -w '\n%{http_code}')
  [[ -z "${3:-}" ]] || args+=(-H 'Content-Type: application/json' --data "$3")
  printf 'Authorization: Bearer %s\n' "${bot_token}" | curl "${args[@]}" "${BROKER_URL}$2" ||
    die "the broker did not answer at ${BROKER_URL} (is the access-broker port-forward up? 'tilt up' runs it)"
}

# finish <response>: prints the body as JSON and exits non-zero on an error.
finish() {
  local body="${1%$'\n'*}" code="${1##*$'\n'}"
  if [[ "${code}" != 2* ]]; then
    jq -c . <<<"${body}" 2>/dev/null || printf '%s\n' "${body}"
    die "the broker answered HTTP ${code}"
  fi
  [[ -z "${body}" ]] || jq . <<<"${body}"
}

person_json="$(jq -nc --arg t "${team}" --arg u "${user}" '{slackTeam: $t, slackUser: $u}')"
case "${action}" in
  connect-link)
    resp="$(call POST /v1/connect-links "$(jq -c --arg v "${vendor}" '. + {vendor: $v}' <<<"${person_json}")")" || exit 1
    finish "${resp}"
    ;;
  connections)
    resp="$(call GET "/v1/users/${team}/${user}/connections")" || exit 1
    finish "${resp}"
    ;;
  token)
    resp="$(call POST /v1/token "${person_json}")" || exit 1
    [[ "${resp##*$'\n'}" == 2* ]] || finish "${resp}"
    # Only the claims leave this script: the access token is decoded here and
    # never printed.
    jq '{subject, email, groups, expiresAt,
      claims: (.accessToken | split(".")[1] | gsub("-"; "+") | gsub("_"; "/")
        | . + ("=" * ((4 - length % 4) % 4)) | @base64d | fromjson)}' <<<"${resp%$'\n'*}" ||
      die "the broker's answer held no readable token"
    ;;
esac
