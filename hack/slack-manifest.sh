#!/usr/bin/env bash
# Print the Slack app manifest (triggers/slack/manifest.yaml) as JSON.
#
# The Slack CLI calls this as its get-manifest hook (triggers/slack/.slack/
# hooks.json) and wants JSON on stdout. It passes its own arguments, which are
# ignored. manifest.yaml stays the one copy to edit; `make slack-app` pushes it.
set -euo pipefail
source "$(dirname "$0")/lib.sh"

manifest="${ROOT}/triggers/slack/manifest.yaml"
[[ -f "${manifest}" ]] || die "missing ${manifest}"

# Any one of these converts YAML to JSON. macOS ships ruby.
if command -v ruby >/dev/null 2>&1; then
  ruby --disable-gems -ryaml -rjson -e 'puts JSON.pretty_generate(YAML.load_file(ARGV[0]))' "${manifest}"
elif command -v yq >/dev/null 2>&1 && yq --version 2>&1 | grep -q mikefarah; then
  yq -o=json '.' "${manifest}"
elif command -v yq >/dev/null 2>&1; then
  yq '.' "${manifest}"
elif python3 -c 'import yaml' >/dev/null 2>&1; then
  python3 -c 'import json, sys, yaml; json.dump(yaml.safe_load(open(sys.argv[1])), sys.stdout, indent=2)' "${manifest}"
else
  die "need ruby, yq, or python3 with PyYAML to read ${manifest}"
fi
