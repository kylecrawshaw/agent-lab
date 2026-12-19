#!/usr/bin/env bash
# Download the pinned kagent CLI release binary into ./bin (gitignored) and
# check it against a SHA-256 pinned in this file. No install script is run;
# hack/lib.sh puts ./bin first on PATH for every script and make target.
#
# To move to a new kagent version: change KAGENT_VERSION in hack/lib.sh and the
# checksums below, which come from the release's kagent-<os>-<arch>.sha256 files.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need curl

case "${KAGENT_VERSION}" in
  1.0.2) ;;
  *) die "no pinned checksums for kagent ${KAGENT_VERSION}; add them to $0" ;;
esac

os="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) die "unsupported CPU architecture $(uname -m)" ;;
esac

case "${os}-${arch}" in
  darwin-arm64) want=01fdea62bde489cd36a8d2b100a8ec7361958718be43f9e2773cf6a818fe47d9 ;;
  darwin-amd64) want=5817df641eec5bd4c8792b82fc43bbd30c97c0616e22e1fd793d27cfdefa142a ;;
  linux-amd64) want=48f647fbb50fe478a8eebf8ad3fb8d16af3f432480e08906144e013c24ae8c2b ;;
  linux-arm64) want=22c85a900d37a4bfb9657ac6517a81d8dd157bb4ce5457ce00cf84b605161af4 ;;
  *) die "no kagent CLI release for ${os}-${arch}" ;;
esac

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{print $1}'
}

dest="${ROOT}/bin/kagent"
if [[ -x "${dest}" && "$(sha256 "${dest}")" == "${want}" ]]; then
  log "kagent ${KAGENT_VERSION} is already in bin/"
  exit 0
fi

url="https://github.com/kagent-dev/kagent/releases/download/v${KAGENT_VERSION}/kagent-${os}-${arch}"
mkdir -p "${ROOT}/bin"
tmp="$(mktemp "${ROOT}/bin/.kagent.XXXXXX")"
trap 'rm -f "${tmp}"' EXIT

log "downloading ${url}"
curl -fsSL --retry 3 -o "${tmp}" "${url}"
got="$(sha256 "${tmp}")"
[[ "${got}" == "${want}" ]] ||
  die "checksum mismatch for kagent-${os}-${arch}: got ${got}, want ${want}"

chmod 0755 "${tmp}"
mv "${tmp}" "${dest}"
trap - EXIT
log "installed $("${dest}" version | jq -r .kagent_version 2>/dev/null || echo "${KAGENT_VERSION}") at bin/kagent"
