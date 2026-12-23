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
  1.1.0) ;;
  *) die "no pinned checksums for kagent ${KAGENT_VERSION}; add them to $0" ;;
esac

os="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) die "unsupported CPU architecture $(uname -m)" ;;
esac

case "${os}-${arch}" in
  darwin-arm64) want=9339f2aee352d68462b5dd8f249502281e01039ccdddf511472aade802d12314 ;;
  darwin-amd64) want=1dc755eaf99338bb4512708da2da273522b8de653a6573eaeeab0c16c92b52cb ;;
  linux-amd64) want=72f0a3554eab349298ea7214b6910767fcc9f94fcf9450168bd02697cf7ec036 ;;
  linux-arm64) want=a509191fa43f3ddf7f3174829f4af7be2206685bb1594e20267e3b4f5f5dcec6 ;;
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
