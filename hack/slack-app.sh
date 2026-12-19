#!/usr/bin/env bash
# Create the Slack app for slack-bot with the Slack CLI, or update it.
#
#   hack/slack-app.sh            # same as: make slack-app
#
# Interactive: it logs you in to Slack if needed, asks which workspace to use,
# creates the app from triggers/slack/manifest.yaml and installs it. Run it
# again after editing manifest.yaml to push the change to the same app, for
# example a new request URL when a tunnel address changes.
#
# The CLI keeps the app's ID in triggers/slack/.slack/ (gitignored). The two
# tokens slack-bot needs still come from the app's settings pages; the last
# step opens them. See triggers/slack/README.md.
#
#   SLACK_CLI=/path/to/slack   use a specific Slack CLI binary
#   SLACK_APP_ENV=local        make a separate "(local)" copy of the app
set -euo pipefail
source "$(dirname "$0")/lib.sh"

install_hint="Install or upgrade it: https://docs.slack.dev/tools/slack-cli/guides/installing-the-slack-cli-for-mac-and-linux"

# The official installer puts the CLI in ~/.slack/bin. A `slack` on PATH can be
# an older copy (Homebrew's cask stopped at 2.x) or another program entirely.
cli="${SLACK_CLI:-}"
if [[ -z "${cli}" ]]; then
  if [[ -x "${HOME}/.slack/bin/slack" ]]; then
    cli="${HOME}/.slack/bin/slack"
  elif command -v slack >/dev/null 2>&1; then
    cli="slack"
  else
    die "the Slack CLI is not installed. ${install_hint}"
  fi
fi
# --manifest-source is what lets a re-run push manifest.yaml to the app.
install_help="$("${cli}" install --help 2>/dev/null || true)"
[[ "${install_help}" == *--manifest-source* ]] ||
  die "'${cli}' ($("${cli}" version 2>/dev/null | tail -n1)) is too old for this, or is not the Slack CLI. ${install_hint}"

project="${ROOT}/triggers/slack"
cd "${project}"

# Tell the CLI that manifest.yaml in this repo, not the app settings page, is
# the source of truth. The CLI adds its own project id to this file.
if [[ ! -f .slack/config.json ]]; then
  printf '{\n  "manifest": {\n    "source": "local"\n  }\n}\n' >.slack/config.json
fi

"${ROOT}/hack/slack-manifest.sh" >/dev/null || die "could not read ${project}/manifest.yaml"

auth="$("${cli}" auth list 2>&1 || true)"
if [[ "${auth}" == *"not logged in"* ]]; then
  log "logging in to Slack"
  "${cli}" login
fi

env_name="${SLACK_APP_ENV:-deployed}"
log "creating or updating the Slack app from triggers/slack/manifest.yaml (${env_name})"
"${cli}" install --environment "${env_name}" --manifest-source local

cat >&2 <<'NEXT'

Next, copy the two tokens into .env. The app settings open in your browser:

  SLACK_APP_TOKEN  Basic Information -> App-Level Tokens -> Generate Token
                   and Scopes, with the connections:write scope (xapp-...)
  SLACK_BOT_TOKEN  Install App -> Bot User OAuth Token (xoxb-...)

Tilt then starts slack-bot on its own. Without Tilt: make secrets.
NEXT
"${cli}" app settings || warn "could not open the app settings; find the app at https://api.slack.com/apps"
