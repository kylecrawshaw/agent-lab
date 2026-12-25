#!/usr/bin/env bats
# The network lock (LAB_IDENTITY=locked, PR 2e) without a cluster:
# hack/cluster-up.sh picks an enforcing CNI, hack/netpol-check.sh tells an
# enforcing cluster from one that is not, and platform/kagent-policy lets in
# only the callers it names.

setup() {
  TMP="$(mktemp -d)"
  cp -r "${BATS_TEST_DIRNAME}/../../hack" "${TMP}/hack"
  mkdir -p "${TMP}/bin"
  : >"${TMP}/.env"
}

teardown() {
  rm -rf "${TMP}"
}

# A minikube that records its arguments. The profile is running when
# ${TMP}/running exists.
stub_minikube() {
  cat >"${TMP}/bin/minikube" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
echo "$*" >>"${dir}/minikube.calls"
case " $* " in
  *" version --short "*) echo v1.39.0 ;;
  *" status "*) [[ -e "${dir}/running" ]] && echo Running || { echo Stopped; exit 7; } ;;
  *" addons list "*) echo '{"registry":{"Status":"enabled"}}' ;;
  *) ;;
esac
STUB
  chmod +x "${TMP}/bin/minikube"
}

# A kubectl for cluster-up.sh: serves the two certificate APIs.
stub_kubectl_cluster() {
  cat >"${TMP}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
case " $* " in
  *" api-resources "*) printf '%s\n' podcertificaterequests.certificates.k8s.io clustertrustbundles.certificates.k8s.io ;;
  *) echo "unexpected kubectl call: $*" >&2; exit 1 ;;
esac
STUB
  chmod +x "${TMP}/bin/kubectl"
}

# Replaces hack/netpol-check.sh with a stub that records it ran and exits $1.
stub_netpol_check() {
  cat >"${TMP}/hack/netpol-check.sh" <<STUB
#!/usr/bin/env bash
echo ran >"${TMP}/netpol-check.ran"
exit $1
STUB
  chmod +x "${TMP}/hack/netpol-check.sh"
}

start_line() {
  grep '^start ' "${TMP}/minikube.calls"
}

@test "cluster-up.sh with LAB_IDENTITY=locked starts minikube with --cni cilium" {
  stub_minikube
  stub_kubectl_cluster
  echo 'LAB_IDENTITY=locked' >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run env -u LAB_CNI "${TMP}/hack/cluster-up.sh"
  [ "$status" -eq 0 ]
  [[ "$(start_line)" == *" --cni cilium"* ]]
  [ "$(start_line | grep -o -- '--cni' | wc -l)" -eq 1 ]
}

@test "cluster-up.sh with LAB_IDENTITY=locked and LAB_CNI=calico uses calico" {
  stub_minikube
  stub_kubectl_cluster
  printf '%s\n' LAB_IDENTITY=locked LAB_CNI=calico >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/cluster-up.sh"
  [ "$status" -eq 0 ]
  [[ "$(start_line)" == *" --cni calico"* ]]
  [[ "$(start_line)" != *"cilium"* ]]
}

@test "cluster-up.sh without LAB_IDENTITY starts minikube with the same arguments as before" {
  stub_minikube
  stub_kubectl_cluster
  PATH="${TMP}/bin:${PATH}" run env -u LAB_IDENTITY -u LAB_CNI "${TMP}/hack/cluster-up.sh"
  [ "$status" -eq 0 ]
  [ "$(start_line)" = "start --profile agent-lab --driver docker --kubernetes-version v1.37.0 --container-runtime containerd --cpus 6 --memory 12g --disk-size 60g" ]
}

@test "cluster-up.sh in demo mode does not add a CNI" {
  stub_minikube
  stub_kubectl_cluster
  echo 'LAB_IDENTITY=demo' >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run env -u LAB_CNI "${TMP}/hack/cluster-up.sh"
  [ "$status" -eq 0 ]
  [[ "$(start_line)" != *"--cni"* ]]
}

@test "cluster-up.sh refuses a CNI that does not enforce NetworkPolicy" {
  stub_minikube
  stub_kubectl_cluster
  printf '%s\n' LAB_IDENTITY=locked LAB_CNI=flannel >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/cluster-up.sh"
  [ "$status" -ne 0 ]
  [[ "$output" == *"LAB_CNI must be cilium or calico"* ]]
  ! grep -q '^start ' "${TMP}/minikube.calls"
}

@test "cluster-up.sh stops a locked lab on a running cluster that does not enforce NetworkPolicy" {
  stub_minikube
  stub_kubectl_cluster
  stub_netpol_check 1
  touch "${TMP}/running"
  echo 'LAB_IDENTITY=locked' >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/cluster-up.sh"
  [ "$status" -ne 0 ]
  [ -e "${TMP}/netpol-check.ran" ]
  [[ "$output" == *"needs a cluster whose CNI enforces NetworkPolicy"* ]]
  [[ "$output" == *"make nuke && make up"* ]]
  [[ "$output" == *"deletes the cluster and its state"* ]]
  ! grep -q '^start ' "${TMP}/minikube.calls"
}

@test "cluster-up.sh goes on when the running cluster enforces NetworkPolicy" {
  stub_minikube
  stub_kubectl_cluster
  stub_netpol_check 0
  touch "${TMP}/running"
  echo 'LAB_IDENTITY=locked' >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/cluster-up.sh"
  [ "$status" -eq 0 ]
  [ -e "${TMP}/netpol-check.ran" ]
  # The proxy ARP sysctls are applied as before.
  grep -q 'net.ipv4.conf.all.proxy_arp=1' "${TMP}/minikube.calls"
}

@test "cluster-up.sh does not check a running cluster outside locked mode" {
  stub_minikube
  stub_kubectl_cluster
  stub_netpol_check 1
  touch "${TMP}/running"
  echo 'LAB_IDENTITY=demo' >"${TMP}/.env"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/cluster-up.sh"
  [ "$status" -eq 0 ]
  [ ! -e "${TMP}/netpol-check.ran" ]
}

# A kubectl for netpol-check.sh. `exec probe -- nc -z -w 3 HOST PORT`
# connects unless HOST:PORT is listed in ${TMP}/closed, or a deny-all policy
# was applied and ENFORCE=1. NO_NETWORK=1 makes every probe fail.
# `get networkpolicy` answers ${TMP}/netpols.json (by default three policies
# shaped like the lab's); `get pods` finds a pod unless a line of
# ${TMP}/nopods occurs in its arguments.
stub_kubectl_netpol() {
  cat >"${TMP}/netpols.json" <<'JSON'
{"items": [
  {"metadata": {"name": "kagent-controller-ingress", "namespace": "kagent"},
   "spec": {"podSelector": {"matchLabels": {"app.kubernetes.io/component": "controller"}},
     "ingress": [
       {"from": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": "oauth2-proxy"}}}]},
       {"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "kagent-triggers"}},
                  "podSelector": {"matchExpressions": [{"key": "app.kubernetes.io/name", "operator": "In",
                                                        "values": ["trigger-bridge", "slack-bot"]}]}}]},
       {"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "ate-system"}}}]}]}},
  {"metadata": {"name": "kagent-ui-ingress", "namespace": "kagent"},
   "spec": {"podSelector": {"matchLabels": {"app.kubernetes.io/component": "ui"}},
     "ingress": [{"from": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": "oauth2-proxy"}}}]}]}},
  {"metadata": {"name": "company-kb-ingress", "namespace": "company"},
   "spec": {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "company-kb"}},
     "ingress": [{"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "ate-system"}}}]}]}}
]}
JSON
  cat >"${TMP}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
echo "$*" >>"${dir}/kubectl.calls"
case " $* " in
  *" apply -f - "*)
    in="$(cat)"
    if [[ "${in}" == *"kind: NetworkPolicy"* ]]; then touch "${dir}/policy"; fi
    ;;
  *" create namespace "*) ;;
  *" wait "*) ;;
  *" get pod target "*) echo 10.0.0.9 ;;
  *" exec probe -- nc -z -w 3 "*)
    [[ "${NO_NETWORK:-}" == 1 ]] && exit 1
    target="$(awk '{print $(NF-1) ":" $NF}' <<<"$*")"
    grep -qxF "${target}" "${dir}/closed" 2>/dev/null && exit 1
    [[ -e "${dir}/policy" && "${ENFORCE:-}" == 1 ]] && exit 1
    exit 0
    ;;
  *" delete namespace "*) echo deleted >"${dir}/namespace.deleted" ;;
  *" get networkpolicy "*) cat "${dir}/netpols.json" ;;
  *" get pods "*)
    if [[ -s "${dir}/nopods" ]] && grep -qF -f "${dir}/nopods" <<<"$*"; then exit 0; fi
    echo pod/found
    ;;
  *) echo "unexpected kubectl call: $*" >&2; exit 1 ;;
esac
STUB
  chmod +x "${TMP}/bin/kubectl"
}

@test "netpol-check.sh passes when a deny-all policy stops the probe" {
  stub_kubectl_netpol
  PATH="${TMP}/bin:${PATH}" ENFORCE=1 run "${TMP}/hack/netpol-check.sh"
  [ "$status" -eq 0 ]
  [[ "$output" == *"NetworkPolicy is enforced"* ]]
  [ -e "${TMP}/policy" ]
  [ -e "${TMP}/namespace.deleted" ]
  grep -q 'create namespace netpol-check-' "${TMP}/kubectl.calls"
}

@test "netpol-check.sh fails when the probe still connects through a deny-all policy" {
  stub_kubectl_netpol
  PATH="${TMP}/bin:${PATH}" NETPOL_CHECK_SETTLE=0 run "${TMP}/hack/netpol-check.sh"
  [ "$status" -eq 1 ]
  [[ "$output" == *"does not enforce NetworkPolicy"* ]]
  [ -e "${TMP}/namespace.deleted" ]
}

@test "netpol-check.sh reports that it could not check when nothing connects at all" {
  stub_kubectl_netpol
  PATH="${TMP}/bin:${PATH}" NO_NETWORK=1 run "${TMP}/hack/netpol-check.sh"
  [ "$status" -eq 2 ]
  [[ "$output" == *"cannot reach the target even without a policy"* ]]
  [ ! -e "${TMP}/policy" ]
  [ -e "${TMP}/namespace.deleted" ]
}

@test "netpol-check.sh rejects unknown arguments" {
  run "${TMP}/hack/netpol-check.sh" --everything
  [ "$status" -eq 2 ]
  [[ "$output" == *"usage: hack/netpol-check.sh [--lab]"* ]]
}

@test "netpol-check.sh --lab passes when only the proxy answers" {
  stub_kubectl_netpol
  printf '%s\n' kagent-controller.kagent.svc.cluster.local:8083 kagent-controller.kagent.svc.cluster.local:8444 \
    kagent-ui.kagent.svc.cluster.local:8080 >"${TMP}/closed"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/netpol-check.sh" --lab
  [ "$status" -eq 0 ]
  [[ "$output" == *"kagent-controller.kagent.svc.cluster.local:8444 refuses the probe"* ]]
  [[ "$output" == *"kagent-oauth2-proxy.kagent.svc.cluster.local:4180 answers the probe"* ]]
  [ ! -e "${TMP}/policy" ]
}

@test "netpol-check.sh --lab could not check when even the proxy is unreachable" {
  stub_kubectl_netpol
  printf '%s\n' kagent-oauth2-proxy.kagent.svc.cluster.local:4180 >"${TMP}/closed"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/netpol-check.sh" --lab
  [ "$status" -eq 2 ]
  [[ "$output" == *"cannot reach kagent-oauth2-proxy.kagent.svc.cluster.local:4180 either"* ]]
  # It stops before any refusal could read as a pass.
  [[ "$output" != *"refuses the probe"* ]]
}

@test "netpol-check.sh --lab looks for a pod behind every selector of the lab's policies" {
  stub_kubectl_netpol
  printf '%s\n' kagent-controller.kagent.svc.cluster.local:8083 kagent-controller.kagent.svc.cluster.local:8444 \
    kagent-ui.kagent.svc.cluster.local:8080 >"${TMP}/closed"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/netpol-check.sh" --lab
  [ "$status" -eq 0 ]
  grep -qx -- '--context agent-lab get networkpolicy -A -l app.kubernetes.io/part-of=agent-lab -o json' "${TMP}/kubectl.calls"
  grep -qx -- '--context agent-lab get pods -o name -n kagent -l app.kubernetes.io/component=controller' "${TMP}/kubectl.calls"
  grep -qx -- '--context agent-lab get pods -o name -n kagent -l app.kubernetes.io/name=oauth2-proxy' "${TMP}/kubectl.calls"
  grep -qx -- '--context agent-lab get pods -o name -n kagent-triggers -l app.kubernetes.io/name in (trigger-bridge,slack-bot)' "${TMP}/kubectl.calls"
  grep -qx -- '--context agent-lab get pods -o name -n ate-system' "${TMP}/kubectl.calls"
  grep -qx -- '--context agent-lab get pods -o name -n company -l app.kubernetes.io/name=company-kb' "${TMP}/kubectl.calls"
}

@test "netpol-check.sh --lab fails when a selector matches no pod" {
  stub_kubectl_netpol
  printf '%s\n' kagent-controller.kagent.svc.cluster.local:8083 kagent-controller.kagent.svc.cluster.local:8444 \
    kagent-ui.kagent.svc.cluster.local:8080 >"${TMP}/closed"
  echo 'app.kubernetes.io/name=oauth2-proxy' >"${TMP}/nopods"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/netpol-check.sh" --lab
  [ "$status" -eq 1 ]
  [[ "$output" == *"FAIL kagent-controller-ingress: a caller: no pod in kagent matches app.kubernetes.io/name=oauth2-proxy"* ]]
  [[ "$output" == *"FAIL kagent-ui-ingress: a caller: no pod in kagent matches app.kubernetes.io/name=oauth2-proxy"* ]]
}

@test "netpol-check.sh --lab fails when the lab's policies are not applied" {
  stub_kubectl_netpol
  echo '{"items": []}' >"${TMP}/netpols.json"
  printf '%s\n' kagent-controller.kagent.svc.cluster.local:8083 kagent-controller.kagent.svc.cluster.local:8444 \
    kagent-ui.kagent.svc.cluster.local:8080 >"${TMP}/closed"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/netpol-check.sh" --lab
  [ "$status" -eq 1 ]
  [[ "$output" == *"FAIL found 0 of the lab's 3 NetworkPolicies"* ]]
}

@test "netpol-check.sh --lab checks every selector in the repo's own policies" {
  stub_kubectl_netpol
  json="$(policies)"
  jq '{items: .}' <<<"${json}" >"${TMP}/netpols.json"
  printf '%s\n' kagent-controller.kagent.svc.cluster.local:8083 kagent-controller.kagent.svc.cluster.local:8444 \
    kagent-ui.kagent.svc.cluster.local:8080 >"${TMP}/closed"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/netpol-check.sh" --lab
  [ "$status" -eq 0 ]
  # Three policies' own pods, plus 5 callers of the controller, 1 of the UI
  # and 1 of company-kb.
  [ "$(grep -c ' get pods -o name ' "${TMP}/kubectl.calls")" -eq 10 ]
  grep -qx -- '--context agent-lab get pods -o name -n kagent -l app.kubernetes.io/component=controller,app.kubernetes.io/instance=kagent,app.kubernetes.io/name=kagent' "${TMP}/kubectl.calls"
}

@test "netpol-check.sh --lab fails when the controller's TLS port is open" {
  stub_kubectl_netpol
  printf '%s\n' kagent-controller.kagent.svc.cluster.local:8083 kagent-ui.kagent.svc.cluster.local:8080 >"${TMP}/closed"
  PATH="${TMP}/bin:${PATH}" run "${TMP}/hack/netpol-check.sh" --lab
  [ "$status" -eq 1 ]
  [[ "$output" == *"FAIL kagent-controller.kagent.svc.cluster.local:8444"* ]]
}

# platform/kagent-policy as JSON (one array of objects).
policies() {
  command -v kubectl >/dev/null || skip "needs kubectl"
  python3 -c 'import yaml' 2>/dev/null || skip "needs python3 with PyYAML"
  kubectl kustomize "${BATS_TEST_DIRNAME}/../../platform/kagent-policy" |
    python3 -c 'import json, sys, yaml; print(json.dumps([d for d in yaml.safe_load_all(sys.stdin) if d]))'
}

@test "kagent-policy uses only standard NetworkPolicy, ingress only" {
  json="$(policies)"
  run jq -e 'length == 3 and all(.[]; .apiVersion == "networking.k8s.io/v1" and .kind == "NetworkPolicy"
    and .spec.policyTypes == ["Ingress"])' <<<"${json}"
  [ "$status" -eq 0 ]
  ! grep -hE '^apiVersion:' "${BATS_TEST_DIRNAME}/../../platform/kagent-policy"/*.yaml | grep -vqxE 'apiVersion: (networking.k8s.io/v1|kustomize.config.k8s.io/v1beta1)'
}

@test "kagent-policy selects the kagent 1.1.0 chart's controller and UI pods" {
  json="$(policies)"
  run jq -e '
    def p($n): .[] | select(.metadata.name == $n);
    (p("kagent-controller-ingress") | .metadata.namespace == "kagent"
      and .spec.podSelector.matchLabels == {"app.kubernetes.io/name": "kagent",
        "app.kubernetes.io/instance": "kagent", "app.kubernetes.io/component": "controller"})
    and (p("kagent-ui-ingress") | .metadata.namespace == "kagent"
      and .spec.podSelector.matchLabels["app.kubernetes.io/component"] == "ui")
    and (p("company-kb-ingress") | .metadata.namespace == "company"
      and .spec.podSelector.matchLabels == {"app.kubernetes.io/name": "company-kb"})' <<<"${json}"
  [ "$status" -eq 0 ]
}

@test "kagent-policy opens only 8083 on the controller, so 8444 is closed to everyone" {
  json="$(policies)"
  run jq -e '[.[] | select(.metadata.name == "kagent-controller-ingress") | .spec.ingress[]
    | (.ports // error("a rule without ports opens every port"))[] | .port] | unique == [8083]' <<<"${json}"
  [ "$status" -eq 0 ]
}

@test "kagent-policy lets the bot and trigger-bridge in from kagent-triggers only" {
  json="$(policies)"
  run jq -e '[.[] | select(.metadata.name == "kagent-controller-ingress") | .spec.ingress[].from[]
    | select(.namespaceSelector.matchLabels["kubernetes.io/metadata.name"] == "kagent-triggers")
    | .podSelector.matchExpressions[0] | .key == "app.kubernetes.io/name" and .operator == "In"
      and (.values | sort) == ["slack-bot", "trigger-bridge"]] == [true]' <<<"${json}"
  [ "$status" -eq 0 ]
}

@test "kagent-policy: the UI accepts 8080 from oauth2-proxy only" {
  json="$(policies)"
  run jq -e '.[] | select(.metadata.name == "kagent-ui-ingress") | .spec.ingress
    == [{"from": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": "oauth2-proxy",
          "app.kubernetes.io/instance": "kagent"}}}], "ports": [{"port": 8080, "protocol": "TCP"}]}]' <<<"${json}"
  [ "$status" -eq 0 ]
}

@test "kagent-policy: controller and company-kb admit agent runtimes from the same source" {
  json="$(policies)"
  run jq -e '
    def runtimes($n): [.[] | select(.metadata.name == $n) | .spec.ingress[]
      | select(any(.from[]; .namespaceSelector.matchLabels["kubernetes.io/metadata.name"] == "ate-system"))];
    (runtimes("kagent-controller-ingress") | length == 1)
    and (runtimes("company-kb-ingress") | length == 1)
    and (runtimes("kagent-controller-ingress")[0].from == runtimes("company-kb-ingress")[0].from)
    and ([.[] | select(.metadata.name == "company-kb-ingress") | .spec.ingress[].ports[].port] == [8080])' <<<"${json}"
  [ "$status" -eq 0 ]
}
