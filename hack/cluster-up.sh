#!/usr/bin/env bash
# Create (or start) the minikube cluster that kagent and Agent Substrate run on.
#
# Agent Substrate needs Kubernetes 1.37: it issues workload identities with the
# PodCertificateRequest and ClusterTrustBundle APIs, which are served at
# certificates.k8s.io/v1 from 1.37 on.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
need minikube kubectl jq

if [[ "$(uname -s)" == "Linux" ]]; then
  # Substrate's own kind setup raises these; small defaults break kubelet and
  # sandbox file watches once a few agents are running.
  instances="$(sysctl -n fs.inotify.max_user_instances 2>/dev/null || echo 0)"
  if ((instances < 512)); then
    warn "fs.inotify.max_user_instances is ${instances}. If pods fail with 'too many open files', run:"
    warn "  sudo sysctl -w fs.inotify.max_user_instances=8192 fs.inotify.max_user_watches=1048576"
  fi
fi

# minikube before 1.39 can't run Kubernetes 1.37: its node image ships a
# containerd without the CRI RuntimeConfig call, and kubeadm init fails with
# "connection refused" on :8443.
mk_version="$(minikube version --short 2>/dev/null | sed 's/^v//')"
IFS=. read -r mk_major mk_minor _ <<<"${mk_version:-0.0.0}"
if ((mk_major < 1 || (mk_major == 1 && mk_minor < 39))); then
  die "minikube ${mk_version:-unknown} is too old for Kubernetes ${K8S_VERSION}; install 1.39 or newer (brew upgrade minikube), then run: minikube delete -p ${MINIKUBE_PROFILE}"
fi

# LAB_IDENTITY=locked adds a NetworkPolicy around the kagent controller
# (platform/kagent-policy), which only a CNI that enforces NetworkPolicy
# applies; minikube's default does not. LAB_CNI picks it: cilium (default) or
# calico. Setting LAB_CNI yourself uses it in any mode, for example to try a
# CNI with Agent Substrate before moving to locked.
identity_on || true  # stops on a misspelt LAB_IDENTITY
cni="${LAB_CNI:-}"
if [[ -z "${cni}" && "${LAB_IDENTITY}" == locked ]]; then
  cni=cilium
fi
case "${cni}" in
  "" | cilium | calico) ;;
  *) die "LAB_CNI must be cilium or calico (got '${cni}'): the lock needs a CNI that enforces NetworkPolicy" ;;
esac

status="$(minikube status -p "${MINIKUBE_PROFILE}" --format '{{.APIServer}}' 2>/dev/null || true)"
if [[ "${status}" == *Running* ]]; then
  log "minikube profile '${MINIKUBE_PROFILE}' is already running"
  if [[ "${LAB_IDENTITY}" == locked ]]; then
    # A cluster made before the switch to locked runs the default CNI. Check
    # enforcement instead of trusting how the cluster was started.
    log "LAB_IDENTITY=locked: checking that the cluster enforces NetworkPolicy"
    "$(dirname "$0")/netpol-check.sh" ||
      die "LAB_IDENTITY=locked needs a cluster whose CNI enforces NetworkPolicy, and this one does not (or the check could not run). Run: make nuke && make up (this deletes the cluster and its state: Sessions, Keycloak users and generated Secrets; see docs/identity.md, Moving from demo to locked)"
  fi
else
  log "starting minikube profile '${MINIKUBE_PROFILE}' (Kubernetes ${K8S_VERSION}, ${MINIKUBE_CPUS} CPUs, ${MINIKUBE_MEMORY})"
  args=(
    --profile "${MINIKUBE_PROFILE}"
    --driver "${MINIKUBE_DRIVER}"
    --kubernetes-version "${K8S_VERSION}"
    --container-runtime containerd
    --cpus "${MINIKUBE_CPUS}"
    --memory "${MINIKUBE_MEMORY}"
    --disk-size "${MINIKUBE_DISK}"
    # No kubelet --extra-config here: minikube passes them as command-line
    # flags, and kubelet 1.37 no longer accepts flags such as
    # --max-parallel-image-pulls (they are kubelet config fields only), so the
    # kubelet exits and kubeadm init fails with "connection refused" on :8443.
  )
  if [[ -n "${cni}" ]]; then
    log "CNI ${cni} (enforces NetworkPolicy)"
    args+=(--cni "${cni}")
  fi
  # MINIKUBE_START_ARGS adds flags, for example "--gpus all" or "--driver=qemu".
  read -r -a extra <<<"${MINIKUBE_START_ARGS:-}"
  minikube start "${args[@]}" ${extra[@]+"${extra[@]}"}
fi

# gVisor sandboxes reach each other through the node with proxy ARP/NDP.
# Substrate's kind script sets the same sysctls; they reset when the node
# restarts, so set them on every run.
log "enabling proxy ARP/NDP on the minikube node"
minikube -p "${MINIKUBE_PROFILE}" ssh -- sudo sysctl -q -w net.ipv4.conf.all.proxy_arp=1
minikube -p "${MINIKUBE_PROFILE}" ssh -- sudo sysctl -q -e -w net.ipv6.conf.all.proxy_ndp=1 || true

# An in-cluster registry for skill libraries (skills/, tools/skillpack). Agent
# Substrate pulls skill images itself; platform/kagent/atelet-values.yaml points
# its localhost:5000 references at this registry.
registry_status="$(minikube -p "${MINIKUBE_PROFILE}" addons list -o json 2>/dev/null | jq -r '.registry.Status // empty' || true)"
if [[ "${registry_status}" != "enabled" ]]; then
  log "enabling the minikube registry addon (skill images)"
  minikube -p "${MINIKUBE_PROFILE}" addons enable registry
fi

log "checking the certificate APIs Agent Substrate needs"
apis="$(kc api-resources --api-group=certificates.k8s.io -o name)"
for want in podcertificaterequests.certificates.k8s.io clustertrustbundles.certificates.k8s.io; do
  grep -qx "${want}" <<<"${apis}" || die "${want} is not served. Agent Substrate needs Kubernetes 1.37+ (K8S_VERSION=${K8S_VERSION})."
done

log "cluster ready: kubectl context '${KUBE_CONTEXT}'"
