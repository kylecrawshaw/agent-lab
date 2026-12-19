#!/usr/bin/env bash
# Send one prompt to a model through OpenRouter and print the answer.
#
#   hack/openrouter.sh <prompt...>
#   hack/openrouter.sh "Explain a Kubernetes Event in one sentence."
#   echo "summarize this" | hack/openrouter.sh -
#   OPENROUTER_MODEL=anthropic/claude-opus-5.5 hack/openrouter.sh "hello"
#
# This calls OpenRouter directly (the Responses API, as in
# https://openrouter.ai/docs/quickstart) and needs no cluster. To run a kagent
# Agent on an OpenRouter model, see agents/models/openrouter.yaml.
#
# The key comes from OPENROUTER_API_KEY, exported in your shell or set in .env.
# Models are picked by slug; https://openrouter.ai/models lists them.
# RAW=1 prints the full JSON response.
set -euo pipefail
# lib.sh loads .env, where an empty OPENROUTER_API_KEY= line would replace a
# key exported in the shell. Keep the shell's value as the fallback.
shell_key="${OPENROUTER_API_KEY:-}"
source "$(dirname "$0")/lib.sh"
need curl jq

key="${OPENROUTER_API_KEY:-${shell_key}}"
[[ -n "${key}" ]] ||
  die "OPENROUTER_API_KEY is not set. Create a key at https://openrouter.ai/keys, then export it or put it in .env (gitignored)."

prompt="$*"
[[ "${prompt}" == "-" ]] && prompt="$(cat)"
[[ -n "${prompt}" ]] || die "usage: hack/openrouter.sh <prompt...>"

model="${OPENROUTER_MODEL:-anthropic/claude-sonnet-5.5}"
url="${OPENROUTER_BASE_URL:-https://openrouter.ai/api/v1}/responses"
body="$(jq -n --arg model "${model}" --arg input "${prompt}" '{model: $model, input: $input}')"

out="$(mktemp)"
trap 'rm -f "${out}"' EXIT

log "POST ${url} (model ${model})"
# The key goes to curl on stdin, so it never shows up in the process list.
code="$(curl -sS --max-time "${OPENROUTER_TIMEOUT:-120}" \
  --config /dev/stdin -o "${out}" -w '%{http_code}' \
  -H 'Content-Type: application/json' \
  -d "${body}" "${url}" <<<"header = \"Authorization: Bearer ${key}\"")" ||
  die "request to ${url} failed (network error or timeout, see curl's message above)"

# OpenRouter reports errors as {"error": {"code": ..., "message": ...}}.
if [[ "${code}" != 2* ]]; then
  msg="$(jq -r '.error.message // empty' "${out}" 2>/dev/null || true)"
  case "${code}" in
    401) hint=" Check OPENROUTER_API_KEY; keys are managed at https://openrouter.ai/keys." ;;
    402) hint=" The account is out of credits: https://openrouter.ai/credits." ;;
    404) hint=" Is '${model}' a slug from https://openrouter.ai/models?" ;;
    429) hint=" Rate limited; wait and retry." ;;
    *) hint="" ;;
  esac
  msg="${msg:-$(head -c 500 "${out}")}"
  die "OpenRouter returned HTTP ${code}: ${msg%.}.${hint}"
fi

jq -e . "${out}" >/dev/null 2>&1 || die "OpenRouter returned HTTP ${code} with a body that is not JSON: $(head -c 500 "${out}")"

if [[ -n "${RAW:-}" ]]; then
  jq . "${out}"
  exit 0
fi

# A 200 can still carry a failed or cut-off response.
status="$(jq -r '.status // "unknown"' "${out}")"
if [[ "${status}" != "completed" ]]; then
  why="$(jq -r '.error.message // .incomplete_details.reason // "no reason given"' "${out}")"
  die "response status is '${status}': ${why}"
fi

text="$(jq -r '[.output[]? | select(.type == "message") | .content[]? | select(.type == "output_text") | .text] | join("\n")' "${out}")"
[[ -n "${text}" ]] || die "the response completed but has no text (RAW=1 shows all of it)"

log "answered by $(jq -r '.model // "-"' "${out}")"
printf '%s\n' "${text}"
