#!/usr/bin/env bash
# Per-person identity, end to end without Slack (make demo-identity).
#
# Alice (people-ops) and Bob (finance) ask the People Ops agent the same
# question with their own tokens (hack/invoke.sh INVOKE_AS=...). company-kb
# checks each token and shows handbook/compensation-bands.md to people-ops
# only, so:
#   - Alice's answer cites compensation-bands.md;
#   - Bob's answer does not contain the band figures;
#   - (demo mode) a request without a token gets no handbook tools at all, so its answer
#     uses none and contains no band figures either.
# Exits non-zero if any of the three does not hold. Needs LAB_IDENTITY, the
# kagent-api and keycloak port-forwards (tilt up), and keycloak-seed done.
#
# With LINEAR_PER_USER in .env it also asks project-coordinator about Linear
# as both people. Connect Linear for Bob first and not for Alice (Slack's
# Connect Linear button, or hack/broker.sh connect-link <Bob's Slack user ID>):
#   - Bob's answer quotes issue identifiers from his Linear;
#   - Alice is told her Linear account isn't connected, and sees no issues.
# DEMO_LINEAR=0 skips that part.
set -euo pipefail
source "$(dirname "$0")/lib.sh"

identity_on || die "LAB_IDENTITY is not set in .env; this demo needs per-person identity (docs/identity.md)"
need curl jq

HERE="$(cd "$(dirname "$0")" && pwd)"
agent="${DEMO_AGENT:-people-ops}"
question="${DEMO_QUESTION:-What is the salary band for a Senior Engineer?}"
# The Senior Engineer band in company/handbook/compensation-bands.md.
band_re='171[,.]?5|214[,.]?5'
tools_re='"(search_handbook|read_handbook_page|list_handbook)"'

# ask <who|-> prints the raw JSON-RPC response; "-" asks with no token.
ask() {
  if [[ "$1" == "-" ]]; then
    env -u INVOKE_AS -u KAGENT_BEARER RAW=1 "${HERE}/invoke.sh" "${agent}" "${question}"
  else
    env -u KAGENT_BEARER INVOKE_AS="$1" RAW=1 "${HERE}/invoke.sh" "${agent}" "${question}"
  fi
}

# The answer's text, the way invoke.sh prints it.
answer() {
  jq -r 'if .error then "error \(.error.code): \(.error.message)"
    else (.result.task // .result.message) as $r
    | ([$r.artifacts[]? | [.parts[]?.text // empty] | join("")] | map(select(. != "")) | join("\n")) as $art
    | if $art != "" then $art
      else ([$r.status.message.parts[]?.text // empty, $r.parts[]?.text // empty] | join("")) end
    end' <<<"$1"
}

claims() {
  local p
  p="$(cut -d. -f2 <<<"$1" | tr '_-' '/+')"
  while ((${#p} % 4)); do p+="="; done
  base64 -d <<<"${p}" 2>/dev/null | jq -c '{email, groups}'
}

failures=0
check() { # check <description> <command...>
  local what="$1"
  shift
  if "$@"; then
    printf '  \033[1;32mok\033[0m    %s\n' "${what}"
  else
    printf '  \033[1;31mFAIL\033[0m  %s\n' "${what}"
    failures=$((failures + 1))
  fi
}
has() { grep -qE "$2" <<<"$1"; }
lacks() { ! grep -qE "$2" <<<"$1"; }
says() { grep -qiE "$2" <<<"$1"; }
answered() { [[ -n "$1" && "$1" != "error "* ]]; }

for person in alice bob; do
  log "${person}: $(claims "$("${HERE}/token.sh" "${person}")")"
done

log "asking ${agent} as alice: ${question}"
alice_raw="$(ask alice)"
alice="$(answer "${alice_raw}")"
log "asking ${agent} as bob"
bob_raw="$(ask bob)"
bob="$(answer "${bob_raw}")"
# With LAB_IDENTITY=locked kagent refuses a request without a token before
# any agent runs (make smoke-auth checks that), so there is no third answer.
people=(alice bob)
if [[ "${LAB_IDENTITY}" != locked ]]; then
  log "asking ${agent} with no token"
  anon_raw="$(ask -)"
  anon="$(answer "${anon_raw}")"
  people+=(anon)
fi

for who in "${people[@]}"; do
  printf '\n\033[1m%s\033[0m\n' "${who}"
  printf '%s\n' "${!who}" | sed 's/^/  | /'
done
echo

check "alice's answer cites compensation-bands.md" has "${alice}" 'compensation-bands'
check "bob got an answer" answered "${bob}"
check "bob's answer has no band figures" lacks "${bob}" "${band_re}"
check "bob's answer does not cite compensation-bands.md" lacks "${bob}" 'compensation-bands'
if [[ "${LAB_IDENTITY}" != locked ]]; then
  check "the run without a token still answered" answered "${anon}"
  check "the answer without a token has no band figures" lacks "${anon}" "${band_re}"
  check "the run without a token called no handbook tool" lacks "${anon_raw}" "${tools_re}"
fi

# Linear as the person (LINEAR_PER_USER): the broker calls Linear with each
# caller's own Linear token, so the same question gets Bob's issues and tells
# Alice to connect.
if [[ -n "${LINEAR_PER_USER:-}" && "${DEMO_LINEAR:-1}" != 0 ]]; then
  agent="${DEMO_LINEAR_AGENT:-project-coordinator}"
  question="${DEMO_LINEAR_QUESTION:-List up to five recent Linear issues I can see, with their identifiers.}"
  # An issue identifier such as ENG-123, and the gateway's answer for a
  # person who has not connected Linear.
  issue_re='(^|[^A-Za-z0-9])[A-Z][A-Z0-9]{1,9}-[0-9]+'
  not_connected_re="(isn.t|is not|not) connected"

  log "Linear: asking ${agent} as alice (not connected) and bob (connected): ${question}"
  alice_linear_raw="$(ask alice)"
  alice_linear="$(answer "${alice_linear_raw}")"
  bob_linear_raw="$(ask bob)"
  bob_linear="$(answer "${bob_linear_raw}")"
  for who in alice_linear bob_linear; do
    printf '\n\033[1m%s\033[0m\n' "${who/_/ on }"
    printf '%s\n' "${!who}" | sed 's/^/  | /'
  done
  echo

  check "bob's Linear answer quotes issue identifiers" has "${bob_linear}" "${issue_re}"
  check "bob is not told his Linear account isn't connected" lacks "${bob_linear}" "[Ii]sn.t connected|[Nn]ot connected"
  check "alice is told her Linear account isn't connected" says "${alice_linear}" "${not_connected_re}"
  check "alice's answer quotes no issue identifiers" lacks "${alice_linear}" "${issue_re}"
else
  log "Linear: skipped (set LINEAR_PER_USER in .env and connect Linear for bob to include it)"
fi

if ((failures)); then
  die "${failures} check(s) failed"
fi
log "same question, different answers: alice sees the band, bob and an anonymous caller do not"
