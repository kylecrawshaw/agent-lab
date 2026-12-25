#!/usr/bin/env bash
# Does this cluster enforce NetworkPolicy? LAB_IDENTITY=locked relies on it
# (platform/kagent-policy), and minikube's default CNI does not.
#
#   hack/netpol-check.sh          the CNI check: exit 0 when enforced, 1 when not
#   hack/netpol-check.sh --lab    the lab's own policy: a pod that is not on
#                                 the list cannot reach the kagent controller
#                                 (8083, 8444) or the UI (8080), and can reach
#                                 kagent-oauth2-proxy (4180); and every pod
#                                 selector in the lab's policies matches at
#                                 least one pod
#
# --lab tries the proxy first: if the probe cannot reach it either, a refusal
# would prove nothing (DNS, or a pod that is down), so it exits 2. A selector
# with a wrong label selects nothing and fails closed, which looks just like a
# working lock from outside, so --lab names each one that matches no pod.
#
# The CNI check makes a throwaway namespace with a target pod and a probe pod,
# checks the probe can connect, adds a deny-all ingress policy and checks the
# probe no longer can. Exit 2 means the check itself could not run (pods never
# started, or the probe could not connect even before the policy). The
# namespace is deleted on the way out.
#
# Uses only networking.k8s.io/v1 NetworkPolicy, so it works the same on any
# cluster; NETPOL_CHECK_IMAGE (default busybox) is the one image it pulls.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need kubectl

usage() {
  echo "usage: hack/netpol-check.sh [--lab]" >&2
  exit 2
}

mode=cni
case "${1:-}" in
  "") ;;
  --lab) mode=lab ;;
  *) usage ;;
esac
(($# <= 1)) || usage

IMAGE="${NETPOL_CHECK_IMAGE:-busybox:1.37}"
# How long a new policy may take to be enforced, in seconds.
SETTLE="${NETPOL_CHECK_SETTLE:-20}"
NS="netpol-check-$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')"

cleanup() {
  kc delete namespace "${NS}" --wait=false --ignore-not-found >/dev/null 2>&1 || true
}
trap cleanup EXIT

# pod <name> <command...>: a busybox pod in the throwaway namespace.
pod() {
  local name="$1"
  shift
  local args="" a
  for a in "$@"; do args+="\"${a}\", "; done
  kc apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: ${name}
  namespace: ${NS}
  labels:
    app.kubernetes.io/name: ${name}
spec:
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 0
  restartPolicy: Never
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: main
      image: ${IMAGE}
      command: [${args%, }]
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
YAML
}

# connects <host> <port>: true when the probe pod opens a TCP connection.
connects() {
  kc -n "${NS}" exec probe -- nc -z -w 3 "$1" "$2" >/dev/null 2>&1
}

# blocked_within <host> <port>: true once the probe can no longer connect,
# giving a new policy up to SETTLE seconds to take effect.
blocked_within() {
  local waited=0
  while connects "$1" "$2"; do
    ((waited < SETTLE)) || return 1
    sleep 2
    waited=$((waited + 2))
  done
}

log "netpol-check: namespace ${NS}"
kc create namespace "${NS}" >/dev/null
pod probe sleep 600
if [[ "${mode}" == cni ]]; then
  pod target httpd -f -p 8080 -h /tmp
fi
kc -n "${NS}" wait --for=condition=Ready pod --all --timeout=180s >/dev/null ||
  { warn "netpol-check: the check pods did not start (image ${IMAGE})"; exit 2; }

if [[ "${mode}" == lab ]]; then
  failed=0
  host="kagent-oauth2-proxy.${KAGENT_NAMESPACE}.svc.cluster.local"
  if connects "${host}" 4180; then
    log "ok   ${host}:4180 answers the probe"
  else
    warn "netpol-check: the probe cannot reach ${host}:4180 either, so a refusal below would prove nothing (DNS, or the proxy is down); the front door must stay open"
    exit 2
  fi
  for target in kagent-controller:8083 kagent-controller:8444 kagent-ui:8080; do
    host="${target%%:*}.${KAGENT_NAMESPACE}.svc.cluster.local" port="${target#*:}"
    if connects "${host}" "${port}"; then
      warn "FAIL ${host}:${port} accepts a connection from a pod that is not on the list"
      failed=1
    else
      log "ok   ${host}:${port} refuses the probe"
    fi
  done

  # Each policy's own pods and each caller it lets in, as
  # "<namespace>|<label selector>|<what>": namespace * when a caller's
  # namespaceSelector does not name one namespace, and an empty selector for
  # a whole namespace. ipBlock callers have no pods to look for.
  need jq
  policies="$(kc get networkpolicy -A -l app.kubernetes.io/part-of=agent-lab -o json)" ||
    { warn "netpol-check: cannot list the lab's NetworkPolicies"; exit 2; }
  count="$(jq '.items | length' <<<"${policies}")"
  if ((count < 3)); then
    warn "FAIL found ${count} of the lab's 3 NetworkPolicies (is Tilt's kagent-policy resource applied?)"
    failed=1
  fi
  selectors="$(jq -r '
    def sel: [(.matchLabels // {} | to_entries[] | "\(.key)=\(.value)"),
              ((.matchExpressions // [])[]
                | if .operator == "In" then "\(.key) in (\(.values | join(",")))"
                  elif .operator == "NotIn" then "\(.key) notin (\(.values | join(",")))"
                  elif .operator == "Exists" then .key
                  else "!\(.key)" end)] | join(",");
    .items[] | .metadata.namespace as $ns | .metadata.name as $p
    | ([$ns, (.spec.podSelector | sel), "\($p): the pods it protects"] | join("|")),
      (.spec.ingress[]?.from[]? | select(.podSelector or .namespaceSelector)
        | [(if .namespaceSelector then (.namespaceSelector.matchLabels["kubernetes.io/metadata.name"] // "*") else $ns end),
           ((.podSelector // {}) | sel), "\($p): a caller"] | join("|"))' <<<"${policies}")"
  while IFS='|' read -r ns sel what; do
    [[ -n "${what}" ]] || continue
    args=(get pods -o name)
    if [[ "${ns}" == "*" ]]; then args+=(-A); else args+=(-n "${ns}"); fi
    [[ -z "${sel}" ]] || args+=(-l "${sel}")
    if [[ -n "$(kc "${args[@]}" 2>/dev/null)" ]]; then
      log "ok   ${what} (${sel:-any pod} in ${ns}) matches a pod"
    else
      warn "FAIL ${what}: no pod in ${ns} matches ${sel:-anything}; a wrong label selects nothing"
      failed=1
    fi
  done <<<"${selectors}"
  exit "${failed}"
fi

target_ip="$(kc -n "${NS}" get pod target -o jsonpath='{.status.podIP}')"
[[ -n "${target_ip}" ]] || { warn "netpol-check: the target pod has no IP"; exit 2; }
connects "${target_ip}" 8080 ||
  { warn "netpol-check: the probe cannot reach the target even without a policy"; exit 2; }

kc apply -f - >/dev/null <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: deny-all-ingress
  namespace: ${NS}
spec:
  podSelector: {}
  policyTypes: [Ingress]
YAML

if blocked_within "${target_ip}" 8080; then
  log "netpol-check: NetworkPolicy is enforced"
else
  warn "netpol-check: a deny-all ingress policy did not stop the probe after ${SETTLE}s; this cluster's CNI does not enforce NetworkPolicy"
  exit 1
fi
