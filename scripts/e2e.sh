#!/usr/bin/env bash
# e2e.sh: Unified E2E test harness for Katamaran live migration.
#
# Usage: ./scripts/e2e.sh [options]
#
# --provider <name>  Cluster provider: 'minikube' (default) or 'kind'.
# --cni <name>       CNI plugin: 'auto' (default), 'calico', 'cilium', 'flannel',
#                    'ovn', or 'kindnet'.
# --storage <mode>   Storage mode: 'none' (default, skip NBD), 'local' (NBD drive-mirror),
#                    or 'nfs' (NFS shared storage). 'local' exercises the full 3-phase
#                    migration including storage mirroring. 'nfs' deploys an NFS server
#                    pod and uses it as shared storage.
# --kata-version <v> Kata Containers chart version (default: '3.27.0').
# --method <name>    Orchestration method: 'job' (default) or 'crd'. 'direct' is
#                    accepted for compatibility but exits as not implemented.
# --tcg              Experimental: use QEMU TCG (software emulation) instead of
#                    KVM. Enables running on macOS Apple Silicon without nested
#                    virtualisation. Implies --provider kind. Use --method job.
# --ping-proof       Verify zero-drop sch_plug buffering from migration logs.
# --env-only         Provision the cluster and install Kata, then stop (no migration).
# --teardown         Tear down the cluster and exit.
# --help, -h         Show this help text.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
readonly PROJECT_ROOT
BIN_DIR="${PROJECT_ROOT}/bin"
readonly BIN_DIR
export PATH="${PROJECT_ROOT}/bin:${PATH}"
# shellcheck source=scripts/lib.sh
source "${SCRIPT_DIR}/lib.sh"
readonly KATA_CHART="oci://ghcr.io/kata-containers/kata-deploy-charts/kata-deploy"

PROVIDER="minikube"
KATA_VERSION="3.27.0"
FLANNEL_VERSION="${FLANNEL_VERSION:-v0.28.4}"
# sha256 of the upstream kube-flannel.yml release asset for
# FLANNEL_VERSION (v0.28.4 asset, 4476 bytes). Verified after download
# below so a republished asset cannot change what the test cluster runs.
# Bump with FLANNEL_VERSION. (Not vendored under scripts/manifests: that
# tree is held to first-party hardening/probe/image-pin floors the
# upstream asset does not meet.)
FLANNEL_MANIFEST_SHA256="d078019743c5e0194ce965125fc80ef00af0c1661ec9e12396311f1cfec860a2"
# Pin third-party CNI sources so test runs are reproducible and never pick up
# upstream changes without review. Override via env when a newer pin is vetted.
CILIUM_CHART_VERSION="${CILIUM_CHART_VERSION:-1.20.1}"
OVN_KUBERNETES_VERSION="${OVN_KUBERNETES_VERSION:-v1.3.0}"
# Peeled commit for ovn-kubernetes v1.3.0: a moved tag must fail the clone
# check below rather than deploy different CNI code. Bump with the version.
OVN_KUBERNETES_COMMIT="${OVN_KUBERNETES_COMMIT:-251895cd534fcdc797a9fdbb7f289a95b63ea4af}"
# Pin the cluster node image so a kind/minikube tool upgrade cannot silently
# change the Kubernetes version (and node image bytes) the harness runs.
# Matches the client-go line in go.mod (k8s.io/* v0.37.x); bump together.
# Override via env when a newer pin is vetted.
KUBERNETES_VERSION="${KUBERNETES_VERSION:-v1.37.0}"
# Pin the host minikube binary too: it bundles the node ISO and the
# Calico manifests `minikube start --cni=calico` (the minikube default
# CNI below) applies, so a host upgrade otherwise changes what the
# cluster runs with no commit saying so. Matches MINIKUBE_BRANCH in
# build-minikube-iso.sh, whose source pin builds the custom ISO this
# harness loads when present; bump together. Override via env when a
# newer pin is vetted. Checked after the presence loop below.
MINIKUBE_VERSION="${MINIKUBE_VERSION:-v1.38.1}"
# Index digest for kindest/node:v1.37.0 (multi-arch manifest list, kind
# v0.33.0 release notes): the tag alone resolves whatever bytes upstream
# last pushed under it, so the kind path pins tag@digest like every other
# fetch in this harness. Bump with KUBERNETES_VERSION. Override only
# together with a matching KUBERNETES_VERSION override.
KIND_NODE_IMAGE_DIGEST="${KIND_NODE_IMAGE_DIGEST:-sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5}"
# Pin the host kind binary too, for the same reason as minikube above:
# kind generates the cluster config and pulls kindest/node, so a host
# upgrade changes what the cluster runs with no commit saying so. This
# is the release whose notes source KIND_NODE_IMAGE_DIGEST above; bump
# together. Override via env when a newer pin is vetted. Checked after
# the presence loop below, on the kind provider path only.
KIND_VERSION="${KIND_VERSION:-v0.33.0}"
# Pin the host helm and kubectl binaries too, for the same reason as
# minikube/kind above: helm renders the Kata/Cilium/OVN charts and
# kubectl drives every apply/wait, so a host upgrade changes CLI flags,
# chart rendering, or API skew with no commit saying so. Helm is pinned
# to the current 3.x line (v3.22.2, the last 3.x security patch before
# the 3.x EOL; v4 changes defaults this harness does not vet). kubectl
# tracks KUBERNETES_VERSION: official skew policy is ±1 minor, and this
# harness pins the exact server minor so a drifted client is caught
# here, not at a failed apply. Override via env when a newer pin is
# vetted. Checked after the presence loop below.
HELM_VERSION="${HELM_VERSION:-v3.22.2}"
KUBECTL_VERSION="${KUBECTL_VERSION:-v1.37.0}"
CNI="auto"
STORAGE="none"
METHOD="job"
SUDO="sudo"
TCG=false
PING_PROOF=false
ENV_ONLY=false
TEARDOWN=false

while [[ $# -gt 0 ]]; do
    case "$1" in
        --teardown) TEARDOWN=true; shift ;;
        --provider) need_arg "$1" "${2:-}"; PROVIDER="$2"; shift 2 ;;
        --cni) need_arg "$1" "${2:-}"; CNI="$2"; shift 2 ;;
        --storage) need_arg "$1" "${2:-}"; STORAGE="$2"; shift 2 ;;
        --kata-version) need_arg "$1" "${2:-}"; KATA_VERSION="$2"; shift 2 ;;
        --method) need_arg "$1" "${2:-}"; METHOD="$2"; shift 2 ;;
        --tcg) TCG=true; shift ;;
        --ping-proof) PING_PROOF=true; shift ;;
        --env-only) ENV_ONLY=true; shift ;;
        --help|-h) awk 'NR==1{next} /^#/{sub(/^# ?/,""); print; next} {exit}' "$0"; exit 0 ;;
        *) error "Unknown option: $1"; exit 2 ;;
    esac
done

if [[ "${STORAGE}" != "none" && "${STORAGE}" != "local" && "${STORAGE}" != "nfs" ]]; then
    error "--storage must be 'none', 'local', or 'nfs' (got '${STORAGE}')"
    exit 2
fi

if [[ "${PROVIDER}" != "minikube" && "${PROVIDER}" != "kind" ]]; then
    error "--provider must be 'minikube' or 'kind' (got '${PROVIDER}')"
    exit 2
fi

if [[ "${TCG}" == "true" ]]; then
    if [[ "${PROVIDER}" == "minikube" ]]; then
        PROVIDER="kind"
        log "TCG mode: switching provider to 'kind' (minikube kvm2 driver requires KVM)."
    fi
fi

if [[ "${METHOD}" != "job" && "${METHOD}" != "crd" && "${METHOD}" != "direct" ]]; then
    error "--method must be 'job', 'crd', or 'direct' (got '${METHOD}')"
    exit 2
fi

if [[ "${METHOD}" == "direct" ]]; then
    error "--method direct is accepted for compatibility but is not implemented."
    exit 1
fi

case "${CNI}" in
    auto|calico|cilium|flannel|ovn|kindnet) ;;
    *) error "--cni must be 'auto', 'calico', 'cilium', 'flannel', 'ovn', or 'kindnet' (got '${CNI}')"; exit 2 ;;
esac

readonly KATA_CHART_VERSION="${KATA_VERSION}"

if [[ "${PROVIDER}" == "kind" ]]; then SUDO=""; fi
export SUDO

# Auto-detect container engine (podman preferred, docker fallback).
# Check if the engine's daemon is actually reachable, not just installed.
if command -v podman >/dev/null 2>&1 && podman info >/dev/null 2>&1; then
    CE="podman"
elif command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    CE="docker"
else
    error "Neither podman nor docker found (or daemon not running). One is required."
    exit 1
fi

if [[ "${CNI}" == "auto" ]]; then
    if [[ "${PROVIDER}" == "minikube" ]]; then
        CNI="calico"
        log "Minikube detected: defaulting to Calico."
    else
        CNI="kindnet"
    fi
fi

PROFILE="katamaran-e2e-${PROVIDER}-${CNI}-${STORAGE}-${METHOD}"

# node_exec and node_cp_to are provided by lib.sh.

# qmp_hotplug_disk attaches a virtio-blk data disk to a running QEMU via QMP.
# The QMP conversation lives in cmd/qmp-hotplug-disk, which is copied to the
# node and run there, so the node needs no QEMU tooling beyond the socket.
#
# Usage: qmp_hotplug_disk <node> <qmp_socket> <disk_image_path>
qmp_hotplug_disk() {
    local node="$1" sock="$2" disk="$3"
    (cd "${PROJECT_ROOT}" && make build-qmp-hotplug-disk) >/dev/null
    node_cp_to "${node}" "${BIN_DIR}/qmp-hotplug-disk" "/tmp/qmp-hotplug-disk"
    node_exec "${node}" "${SUDO} /tmp/qmp-hotplug-disk '${sock}' '${disk}'"
}

cleanup() {
    if [[ -n "${PING_PID:-}" ]] && kill -0 "${PING_PID}" 2>/dev/null; then
        kill "${PING_PID}" 2>/dev/null || true
        wait "${PING_PID}" 2>/dev/null || true
    fi
    if [[ "${ENV_ONLY}" == "true" ]]; then
        log "--env-only set, keeping cluster '${PROFILE}'"
        return
    fi
    if [[ "${E2E_NO_CLEANUP:-}" == "true" ]]; then
        log "E2E_NO_CLEANUP set, skipping cluster deletion for '${PROFILE}'"
        return
    fi
    # Unmount NFS if mounted.
    if [[ "${STORAGE}" == "nfs" ]]; then
        for node in "${NODE1:-}" "${NODE2:-}"; do
            if [[ -n "${node}" ]]; then
                node_exec "${node}" "${SUDO} umount /mnt/nfs-katamaran 2>/dev/null" || true
            fi
        done
    fi
    log "Cleaning up cluster '${PROFILE}'..."
    if [[ "${PROVIDER}" == "minikube" ]]; then
        minikube delete -p "${PROFILE}" 2>/dev/null || true
    else
        if [[ "${CE}" == "podman" ]]; then
            KIND_EXPERIMENTAL_PROVIDER=podman kind delete cluster --name "${PROFILE}" 2>/dev/null || true
        else
            kind delete cluster --name "${PROFILE}" 2>/dev/null || true
        fi
    fi
}

if [[ "${TEARDOWN}" == "true" ]]; then
    cleanup
    exit 0
fi

trap cleanup EXIT

log "Checking prerequisites..."
REQS="kubectl helm"
if [[ "${PROVIDER}" == "minikube" ]]; then REQS="${REQS} minikube"; else REQS="${REQS} kind"; fi
if [[ "${CNI}" == "ovn" ]]; then REQS="${REQS} git"; fi

for cmd in $REQS; do
    if ! command -v "$cmd" >/dev/null; then
        error "$cmd is required."
        exit 1
    fi
done

# The presence loop above proves a minikube binary exists, not which
# bundled ISO/Calico bytes it carries; fail loud on a version drift
# instead of starting a different cluster than the pins above name.
if [[ "${PROVIDER}" == "minikube" ]]; then
    minikube_actual="$(minikube version | sed -n 's/^minikube version: //p')"
    if [[ "${minikube_actual}" != "${MINIKUBE_VERSION}" ]]; then
        error "minikube version mismatch: PATH has ${minikube_actual:-unknown}, this harness pins ${MINIKUBE_VERSION} (matches build-minikube-iso.sh MINIKUBE_BRANCH): install ${MINIKUBE_VERSION} or override MINIKUBE_VERSION when a newer pin is vetted."
        exit 1
    fi
fi

# Same pin discipline for kind: kind version prints the release as
# its second field, so extract that field rather than matching the
# whole line (the go/arch suffix changes with every rebuild).
if [[ "${PROVIDER}" == "kind" ]]; then
    kind_actual="$(kind version | awk '{print $2}')"
    if [[ "${kind_actual}" != "${KIND_VERSION}" ]]; then
        error "kind version mismatch: PATH has ${kind_actual:-unknown}, this harness pins ${KIND_VERSION} (matches KIND_NODE_IMAGE_DIGEST above): install ${KIND_VERSION} or override KIND_VERSION when a newer pin is vetted."
        exit 1
    fi
fi

# Same pin discipline for helm/kubectl (see HELM_VERSION/KUBECTL_VERSION
# at the pins): helm version prints e.g.
# `version.BuildInfo{Version:"v3.22.2", ...}` and kubectl version
# --client prints a gitVersion line, so extract the version field
# rather than matching the whole output.
helm_actual="$(helm version 2>/dev/null | sed -n 's/.*Version:"\(v[^"]*\)".*/\1/p' | head -n 1)"
if [[ "${helm_actual}" != "${HELM_VERSION}" ]]; then
    error "helm version mismatch: PATH has ${helm_actual:-unknown}, this harness pins ${HELM_VERSION}: install ${HELM_VERSION} or override HELM_VERSION when a newer pin is vetted."
    exit 1
fi
kubectl_actual="$(kubectl version --client -o yaml 2>/dev/null | sed -n 's/^  gitVersion: //p' | head -n 1)"
if [[ "${kubectl_actual}" != "${KUBECTL_VERSION}" ]]; then
    error "kubectl version mismatch: PATH has ${kubectl_actual:-unknown}, this harness pins ${KUBECTL_VERSION} (matches KUBERNETES_VERSION above): install ${KUBECTL_VERSION} or override KUBECTL_VERSION when a newer pin is vetted."
    exit 1
fi

log "Starting 2-node ${PROVIDER} cluster (CNI: ${CNI})..."

if [[ "${PROVIDER}" == "minikube" ]]; then
    MINIKUBE_ARGS=("--nodes" "2" "--driver=kvm2" "--memory=12288" "--cpus=6" "--container-runtime=containerd" "--kubernetes-version=${KUBERNETES_VERSION}" "--extra-config=kubelet.runtime-request-timeout=10m")
    # Use custom ISO with sch_plug if available. The build scripts only
    # produce an amd64 ISO (build-minikube-iso.sh pins the x86_64 defconfig),
    # so only offer it on an x86_64 host: minikube with a foreign-arch ISO
    # fails at cluster start.
    CUSTOM_ISO="${PROJECT_ROOT}/out/minikube-amd64.iso"
    if ! is_amd64 "$(uname -m)"; then
        if [[ -f "${CUSTOM_ISO}" ]]; then
            log "Skipping ${CUSTOM_ISO}: built for amd64, host is $(uname -m)."
        fi
    elif [[ -f "${CUSTOM_ISO}" ]]; then
        log "Using custom minikube ISO with sch_plug: ${CUSTOM_ISO}"
        MINIKUBE_ARGS+=("--iso-url=file://${CUSTOM_ISO}")
    fi
    if [[ "${CNI}" == "ovn" || "${CNI}" == "cilium" || "${CNI}" == "flannel" ]]; then
        MINIKUBE_ARGS+=("--cni=bridge")
    else
        MINIKUBE_ARGS+=("--cni=${CNI}")
    fi
    minikube start -p "${PROFILE}" "${MINIKUBE_ARGS[@]}"

    NODE1="${PROFILE}"
    NODE2="${PROFILE}-m02"
    CTX="${PROFILE}"
else
    if [[ "${CNI}" == "cilium" || "${CNI}" == "flannel" ]]; then
        if [[ "${TCG}" == "true" ]]; then
            KIND_CONFIG="${SCRIPT_DIR}/manifests/kind-config-nocni-tcg.yaml"
        else
            KIND_CONFIG="${SCRIPT_DIR}/manifests/kind-config-nocni.yaml"
        fi
    else
        if [[ "${TCG}" == "true" ]]; then
            KIND_CONFIG="${SCRIPT_DIR}/manifests/kind-config-tcg.yaml"
        else
            KIND_CONFIG="${SCRIPT_DIR}/manifests/kind-config.yaml"
        fi
    fi
    if [[ "${CE}" == "podman" ]]; then
        KIND_EXPERIMENTAL_PROVIDER=podman kind create cluster --name "${PROFILE}" --config "${KIND_CONFIG}" --image "kindest/node:${KUBERNETES_VERSION}@${KIND_NODE_IMAGE_DIGEST}" --wait 120s
    else
        kind create cluster --name "${PROFILE}" --config "${KIND_CONFIG}" --image "kindest/node:${KUBERNETES_VERSION}@${KIND_NODE_IMAGE_DIGEST}" --wait 120s
    fi
    NODE1="${PROFILE}-control-plane"
    NODE2="${PROFILE}-worker"
    CTX="kind-${PROFILE}"

    # Kata QEMU backs VM memory with /dev/shm.  Podman defaults to 63 MB,
    # which is far too small.  Remount with enough room (4 GB).
    for n in "${NODE1}" "${NODE2}"; do
        "${CE}" exec "$n" mount -t tmpfs -o size=4g tmpfs /dev/shm
    done
fi

log "Untainting nodes..."
kubectl --context "${CTX}" taint nodes --all node-role.kubernetes.io/control-plane- || true
log "Waiting for nodes to register..."
for ((i = 0; i < 60; i++)); do
    NODE_COUNT=$(kubectl --context "${CTX}" get nodes --no-headers 2>/dev/null | wc -l || echo 0)
    if [[ "${NODE_COUNT}" -ge 2 ]]; then break; fi
    sleep 5
done

if [[ "${NODE_COUNT}" -lt 2 ]]; then
    error "Nodes failed to register in time."
    exit 1
fi

NODE1_IP=$(kubectl --context "${CTX}" get node "${NODE1}" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')
NODE2_IP=$(kubectl --context "${CTX}" get node "${NODE2}" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')
success "Node 1 (${NODE1}): ${NODE1_IP}"
success "Node 2 (${NODE2}): ${NODE2_IP}"

if [[ "${CNI}" == "ovn" ]]; then
    log "Deploying OVN-Kubernetes..."
    API_SERVER=$(kubectl --context "${CTX}" config view --minify -o jsonpath='{.clusters[0].cluster.server}')
    API_HOST=$(echo "${API_SERVER}" | cut -d/ -f3 | cut -d: -f1)
    API_PORT=$(echo "${API_SERVER}" | cut -d/ -f3 | cut -d: -f2)

    OVN_K_DIR="/tmp/ovn-kubernetes-${PROFILE}"
    rm -rf "${OVN_K_DIR}"
    git clone --depth 1 --branch "${OVN_KUBERNETES_VERSION}" "https://github.com/ovn-org/ovn-kubernetes.git" "${OVN_K_DIR}"
    # Fail loud if upstream moved the tag: HEAD must be the pinned commit.
    ovn_head=$(git -C "${OVN_K_DIR}" rev-parse HEAD)
    if [[ "${ovn_head}" != "${OVN_KUBERNETES_COMMIT}" ]]; then
        error "ovn-kubernetes ${OVN_KUBERNETES_VERSION} resolved to ${ovn_head}, expected ${OVN_KUBERNETES_COMMIT}; update OVN_KUBERNETES_COMMIT after review."
        exit 1
    fi
    # Pre-create namespace to avoid conflict with chart-managed Namespace resource.
    kubectl --context "${CTX}" create namespace ovn-kubernetes 2>/dev/null || true
    helm upgrade --install ovn-kubernetes "${OVN_K_DIR}/helm/ovn-kubernetes" \
        --kube-context "${CTX}" --namespace ovn-kubernetes \
        -f "${OVN_K_DIR}/helm/ovn-kubernetes/values-no-ic.yaml" \
        --set k8sAPIServer="https://${API_HOST}:${API_PORT}" \
        --set global.k8sServiceHost="${API_HOST}" --set global.k8sServicePort="${API_PORT}" \
        --set podNetwork="10.244.0.0/16/24" --set serviceNetwork="10.96.0.0/16" \
        --set tags.ovnkube-db=true --set tags.ovnkube-master=true --set tags.ovnkube-node=true --wait=false

    log "Waiting for OVN-Kubernetes..."
    kubectl --context "${CTX}" -n ovn-kubernetes rollout status daemonset/ovnkube-node --timeout=600s
elif [[ "${CNI}" == "cilium" ]]; then
    log "Deploying Cilium..."
    helm upgrade --install cilium oci://quay.io/cilium/charts/cilium \
        --kube-context "${CTX}" --namespace kube-system \
        --version "${CILIUM_CHART_VERSION}" \
        --set k8sServiceHost="${NODE1_IP}" --set k8sServicePort="6443" \
        --set operator.replicas=1 --wait
elif [[ "${CNI}" == "flannel" ]]; then
    log "Deploying Flannel..."
    # Download the pinned release asset and verify its sha256 before
    # applying: a republished asset with different bytes fails here
    # instead of deploying different CNI code.
    # Explicit template + TMPDIR, like every other mktemp in this script:
    # bare mktemp relies on the tool defaulting to $TMPDIR//tmp, which BSD
    # mktemp without -t does not honor the same way (macOS is the TCG host).
    flannel_tmp=$(mktemp "${TMPDIR:-/tmp}/katamaran-flannel.XXXXXX")
    curl -fsSL -o "${flannel_tmp}" "https://github.com/flannel-io/flannel/releases/download/${FLANNEL_VERSION}/kube-flannel.yml"
    flannel_hash=$(sha256_file "${flannel_tmp}")
    if [[ "${flannel_hash}" != "${FLANNEL_MANIFEST_SHA256}" ]]; then
        error "flannel manifest hash mismatch: got ${flannel_hash}, expected ${FLANNEL_MANIFEST_SHA256}; update FLANNEL_MANIFEST_SHA256 after review."
        rm -f "${flannel_tmp}"
        exit 1
    fi
    kubectl --context "${CTX}" apply -f "${flannel_tmp}"
    rm -f "${flannel_tmp}"
    kubectl --context "${CTX}" -n kube-flannel rollout status daemonset/kube-flannel-ds --timeout=300s
fi

# After deploying a non-default CNI, wait for all nodes to become Ready.
# Without this, kata-deploy pods may fail to start because the CNI hasn't
# finished configuring networking on all nodes.
if [[ "${CNI}" != "kindnet" && "${CNI}" != "calico" ]]; then
    log "Waiting for all nodes to become Ready after CNI deployment..."
    kubectl --context "${CTX}" wait --for=condition=Ready node --all --timeout=300s
fi

log "Installing Kata Containers via Helm (${KATA_CHART_VERSION})..."
# Kata >=3.25.0 requires shims.disableAll to suppress non-qemu shims.
# Kata <=3.24.x only supports per-shim flags.
HELM_SETS=(--set shims.qemu.enabled=true)
if [[ "${KATA_CHART_VERSION}" != "3.24."* ]]; then
    HELM_SETS+=(--set shims.disableAll=true)
fi
helm upgrade --install kata-deploy "${KATA_CHART}" \
    --kube-context "${CTX}" --namespace kube-system \
    --version "${KATA_CHART_VERSION}" \
    "${HELM_SETS[@]}" --wait=false
kubectl --context "${CTX}" -n kube-system rollout status daemonset/kata-deploy --timeout=300s

log "Applying Kata configuration overrides (QMP socket + high timeout)..."
# Kata >=3.25.0 moved configs into runtimes/qemu/ subdir. Auto-detect.
KATA_CFG_CANDIDATES=(
    "/opt/kata/share/defaults/kata-containers/runtimes/qemu/configuration-qemu.toml"
    "/opt/kata/share/defaults/kata-containers/configuration-qemu.toml"
)
KATA_CFG=""
for node in "${NODE1}" "${NODE2}"; do
    log "Waiting for Kata configuration on node ${node}..."
    for ((i = 0; i < 60; i++)); do
        for candidate in "${KATA_CFG_CANDIDATES[@]}"; do
            if node_exec "${node}" "[ -f ${candidate} ]" 2>/dev/null; then
                KATA_CFG="${candidate}"
                break 2
            fi
        done
        sleep 2
    done
    if [[ -n "${KATA_CFG}" ]]; then break; fi
done
if [[ -z "${KATA_CFG}" ]]; then
    error "Kata configuration not found on any node after waiting."
    exit 1
fi
log "Detected Kata config: ${KATA_CFG}"
for node in "${NODE1}" "${NODE2}"; do
    # Ensure config exists on this node (kata-deploy may still be rolling out).
    for ((i = 0; i < 60; i++)); do
        if node_exec "${node}" "[ -f ${KATA_CFG} ]" 2>/dev/null; then break; fi
        sleep 2
    done
    if ! node_exec "${node}" "[ -f ${KATA_CFG} ]" 2>/dev/null; then
        error "Kata configuration not found on ${node} after waiting."
        exit 1
    fi
    node_exec "$node" "${SUDO} sed -i.bak 's|^#*enable_debug = .*|enable_debug = true|' '${KATA_CFG}' && ${SUDO} rm -f '${KATA_CFG}.bak'"
    node_exec "$node" "${SUDO} sed -i.bak 's|^#*extra_monitor_socket = .*|extra_monitor_socket = \"qmp\"|' '${KATA_CFG}' && ${SUDO} rm -f '${KATA_CFG}.bak'"
    node_exec "$node" "${SUDO} sed -i.bak 's|^#*create_container_timeout = .*|create_container_timeout = 600|' '${KATA_CFG}' && ${SUDO} rm -f '${KATA_CFG}.bak'"
done

NODE_ARCH=$(node_exec "${NODE1}" "uname -m")

if [[ "${TCG}" == "true" ]]; then
    log "Applying TCG (no-KVM) patches for software emulation..."
    QEMU_BIN=$(node_exec "${NODE1}" "grep '^path = ' '${KATA_CFG}'" | sed 's|path = "\(.*\)"|\1|')
    # mktemp follows the host: on macOS (the documented TCG path) it yields a
    # file with no extension, which node_cp_to then installs as the QEMU
    # binary inside the node. The node executes it, so force a .sh suffix the
    # copy preserves and strip any CRLF a macOS checkout would otherwise hand
    # the node as its shebang.
    TCG_WRAPPER=$(mktemp "${TMPDIR:-/tmp}/katamaran-tcg.XXXXXX.sh")
    if is_arm64 "${NODE_ARCH}"; then
        # aarch64: rewrite accel, gic-version, and cpu for TCG compatibility.
        # POSIX sh, not bash: the wrapper runs on the node, and kind nodes
        # are Alpine (busybox sh, no bash unless kata-deploy adds it) --
        # see lib.sh node_exec. Rebuild argv with shift/set -- instead of
        # a bash array, and sed instead of ${arg//...} substitution.
        cat > "${TCG_WRAPPER}" <<'EOF'
#!/bin/sh
for arg in "$@"; do
    shift
    case "$arg" in
        *accel=kvm*) arg=$(printf '%s' "$arg" | sed 's/accel=kvm/accel=tcg/g') ;;
    esac
    case "$arg" in
        *gic-version=host*) arg=$(printf '%s' "$arg" | sed 's/gic-version=host/gic-version=max/g') ;;
    esac
    if [ "$arg" = "host," ] || [ "$arg" = "host" ]; then
        arg=$(printf '%s' "$arg" | sed 's/host/max/g')
    fi
    set -- "$@" "$arg"
done
exec "${0}.real" "$@"
EOF
    else
        # x86_64: only swap the accelerator; cpu host and other flags work as-is.
        # POSIX sh for the same node reason as the aarch64 wrapper above.
        cat > "${TCG_WRAPPER}" <<'EOF'
#!/bin/sh
for arg in "$@"; do
    shift
    case "$arg" in
        *accel=kvm*) arg=$(printf '%s' "$arg" | sed 's/accel=kvm/accel=tcg/g') ;;
    esac
    set -- "$@" "$arg"
done
exec "${0}.real" "$@"
EOF
    fi
    # macOS (the documented TCG host) ships BSD sed, whose -i requires a
    # suffix, and a core.autocrlf checkout feeds this heredoc CRLF. The node
    # executes the result, so a CR on the shebang makes the kernel reject it.
    # An explicit suffix keeps -i portable. The substitution only strips a
    # trailing CR, so an LF checkout is left untouched.
    sed -i.bak 's/\r$//' "${TCG_WRAPPER}" && rm -f "${TCG_WRAPPER}.bak"
    for node in "${NODE1}" "${NODE2}"; do
        # Rerun-safe: on a second run QEMU_BIN is already the wrapper script,
        # so backing it up again would save the wrapper as .real and the
        # wrapper would exec itself. Only back up a real ELF binary.
        node_exec "${node}" "${SUDO} sh -c '[ -f \"\${0}.real\" ] || cp \"\$0\" \"\$0.real\"' '${QEMU_BIN}'"
        node_cp_to "${node}" "${TCG_WRAPPER}" "${QEMU_BIN}"
        node_exec "${node}" "${SUDO} chmod +x '${QEMU_BIN}'"
        node_exec "${node}" "${SUDO} sed -i.bak 's|^dial_timeout = 45|dial_timeout = 600|' '${KATA_CFG}' && ${SUDO} rm -f '${KATA_CFG}.bak'"
        # Reduce VM memory to avoid OOM on constrained hosts (two VMs during migration).
        node_exec "${node}" "${SUDO} sed -i.bak 's|^default_memory = 2048|default_memory = 512|' '${KATA_CFG}' && ${SUDO} rm -f '${KATA_CFG}.bak'"
        # Avoid cgroup.subtree_control errors in containerized environments (kind/Docker).
        node_exec "${node}" "${SUDO} sed -i.bak 's|^#*sandbox_cgroup_only.*|sandbox_cgroup_only = true|' '${KATA_CFG}' && ${SUDO} rm -f '${KATA_CFG}.bak'"
        if is_arm64 "${NODE_ARCH}"; then
            # aarch64-only: pmu=off unsupported, nvdimm crashes under TCG.
            node_exec "${node}" "${SUDO} sed -i.bak 's|^cpu_features = \"pmu=off\"|cpu_features = \"\"|' '${KATA_CFG}' && ${SUDO} rm -f '${KATA_CFG}.bak'"
            node_exec "${node}" "${SUDO} sed -i.bak 's|^disable_image_nvdimm = false|disable_image_nvdimm = true|' '${KATA_CFG}' && ${SUDO} rm -f '${KATA_CFG}.bak'"
        fi
    done
    rm -f "${TCG_WRAPPER}"
fi

kubectl --context "${CTX}" label node "${NODE1}" katamaran-role=source --overwrite
kubectl --context "${CTX}" label node "${NODE2}" katamaran-role=dest --overwrite

log "Building and deploying katamaran..."
# Same target the katamaran-mgr path below uses, so both images are built
# with identical flags and land at the same place in the tree.
(cd "${PROJECT_ROOT}" && CE="${CE}" make image) >/dev/null

if [[ "${PROVIDER}" == "minikube" ]]; then
    minikube -p "${PROFILE}" image load "${PROJECT_ROOT}/katamaran.tar"
else
    if [[ "${CE}" == "podman" ]]; then
        KIND_EXPERIMENTAL_PROVIDER=podman kind load image-archive "${PROJECT_ROOT}/katamaran.tar" --name "${PROFILE}"
    else
        kind load image-archive "${PROJECT_ROOT}/katamaran.tar" --name "${PROFILE}"
    fi
fi

kubectl --context "${CTX}" apply -f "${PROJECT_ROOT}/deploy/daemonset.yaml"
kubectl --context "${CTX}" -n kube-system rollout status daemonset/katamaran-deploy --timeout=300s

# RBAC for migration Jobs (ServiceAccount, ClusterRole, ClusterRoleBinding).
kubectl --context "${CTX}" apply -f "${PROJECT_ROOT}/deploy/job-rbac.yaml"
kubectl --context "${CTX}" apply -f "${PROJECT_ROOT}/deploy/dashboard.yaml"

# --- Storage: deploy NFS server for shared storage test ---
NFS_DISK_IMG=""
if [[ "${STORAGE}" == "nfs" ]]; then
    # The pinned NFS server image (scripts/manifests/nfs-server.yaml) is
    # linux/amd64-only, while the runtime claim covers linux/arm64 too
    # (README "Supported platforms"). Gate on the node's arch here so an
    # arm64 run fails fast with the reason instead of surfacing as an
    # ImagePullBackOff / exec-format error at `kubectl wait` below.
    # NODE_ARCH is captured above from Node1; both nodes share its arch
    # in every supported provider (minikube/kind nodes are homogeneous).
    if ! is_amd64 "${NODE_ARCH}"; then
        error "--storage nfs is unsupported on this node architecture ('${NODE_ARCH}'): the pinned NFS server image is linux/amd64-only. Use --storage none or --storage local on arm64."
        exit 1
    fi
    log "Deploying NFS server on Node 1..."
    export NODE_NAME="${NODE1}"
    export NFS_EXPORT_PATH="/exports"
    # Single quotes are intentional: envsubst only substitutes listed vars.
    # shellcheck disable=SC2016
    envsubst '$NODE_NAME $NFS_EXPORT_PATH' < "${SCRIPT_DIR}/manifests/nfs-server.yaml" \
        | kubectl --context "${CTX}" apply -f -

    kubectl --context "${CTX}" wait --for=condition=Ready pod/nfs-server --timeout=120s
    NFS_SERVER_IP=$(kubectl --context "${CTX}" get pod nfs-server -o jsonpath='{.status.podIP}')
    success "NFS server running at ${NFS_SERVER_IP}"

    # Ensure NFS client kernel modules are available.
    if ! node_exec "${NODE1}" "${SUDO} modprobe nfs" 2>/dev/null; then
        if [[ "${PROVIDER}" == "minikube" ]] && [[ -x "${SCRIPT_DIR}/build-minikube-modules.sh" ]]; then
            log "NFS kernel modules not available. Building for minikube..."
            "${SCRIPT_DIR}/build-minikube-modules.sh" "${PROFILE}" nfs || {
                error "Failed to build NFS kernel modules."
                exit 1
            }
            success "NFS kernel modules built and loaded."
        else
            error "NFS kernel modules not available. modprobe nfs failed on ${NODE1}."
            exit 1
        fi
    fi

    # Mount NFS on both nodes and create the shared disk image.
    NFS_MNT="/mnt/nfs-katamaran"
    for node in "${NODE1}" "${NODE2}"; do
        node_exec "${node}" "${SUDO} mkdir -p ${NFS_MNT}"
        # Rerun-safe: an e2e retry after a partial run finds the mountpoint
        # already mounted, where a bare mount fails with "already mounted"
        # (and the vers=4 fallback then fails too). Converges by probing
        # /proc/mounts in POSIX sh (busybox has no `mountpoint` and no
        # standalone test; `[ - ]` against the mounts table is portable).
        if node_exec "${node}" "grep -qs ' ${NFS_MNT} ' /proc/mounts"; then
            success "NFS already mounted on ${node}, skipping mount"
            continue
        fi
        if ! node_exec "${node}" "${SUDO} mount -t nfs -o vers=3,nolock ${NFS_SERVER_IP}:${NFS_EXPORT_PATH} ${NFS_MNT}" 2>/dev/null; then
            # NFSv4 with fsid=0 exports the path as root, so mount via / not the export path.
            if ! node_exec "${node}" "${SUDO} mount -t nfs -o vers=4 ${NFS_SERVER_IP}:/ ${NFS_MNT}" 2>/dev/null; then
                error "NFS mount failed on ${node} (tried v3 and v4)."
                exit 1
            fi
        fi
        success "NFS mounted on ${node} at ${NFS_MNT}"
    done

    # Create the shared data disk on NFS (visible from both nodes).
    NFS_DISK_IMG="${NFS_MNT}/shared-disk.img"
    make_sparse_file "${NODE1}" "${NFS_DISK_IMG}"
    success "Shared disk image created on NFS: ${NFS_DISK_IMG}"
fi

log "Deploying source pod on Node 1..."
kubectl --context "${CTX}" delete pod kata-src --ignore-not-found --force --grace-period=0
# Same hardened manifest scripts/sweep.sh applies; pause ships no USER, so
# an inline copy without the securityContext floor runs it as root.
kubectl --context "${CTX}" apply -f "${SCRIPT_DIR}/manifests/pod-src.yaml"
SRC_POD_TIMEOUT=300s
if [[ "${TCG}" == "true" ]]; then SRC_POD_TIMEOUT=600s; fi
if ! kubectl --context "${CTX}" wait --for=condition=Ready pod/kata-src --timeout="${SRC_POD_TIMEOUT}"; then
    error "Source pod failed to become Ready. Collecting diagnostics..."
    kubectl --context "${CTX}" --request-timeout=20s describe pod kata-src 2>&1 | tail -30
    # journalctl exists only on systemd hosts (minikube); kind nodes are
    # Alpine/busybox with no journal. Probe first so the kind path does
    # not print a spurious "not found" (the || true already swallowed it,
    # but the probe keeps the output honest).
    if node_exec "${NODE1}" "command -v journalctl >/dev/null 2>&1"; then
        node_exec "${NODE1}" "${SUDO} journalctl --no-pager -u containerd --since '5 minutes ago' 2>&1 | grep -iE 'kata|qemu|kvm|error|fail' | tail -n 20" || true
    fi
    exit 1
fi
SRC_POD_IP=$(kubectl --context "${CTX}" get pod kata-src -o jsonpath='{.status.podIP}')
success "Source pod IP: ${SRC_POD_IP}"

log "Finding source QMP socket..."
SRC_SOCK=""
for ((i = 0; i < 30; i++)); do
    SRC_SOCK=$(node_exec "${NODE1}" "${SUDO} find /run/vc 2>/dev/null -name extra-monitor.sock | head -n 1")
    if [[ -n "${SRC_SOCK}" ]]; then break; fi
    sleep 2
done

if [[ -z "${SRC_SOCK}" ]]; then
    error "Source QMP socket not found."
    exit 1
fi

# Extract the source sandbox ID from the QMP socket path.
SRC_SANDBOX_DIR=$(dirname "${SRC_SOCK}")
SRC_SANDBOX_ID=$(basename "${SRC_SANDBOX_DIR}")

# --- Storage: create and attach data disk to source QEMU ---
if [[ "${STORAGE}" == "local" ]]; then
    log "Creating local data disk for source QEMU..."
    SRC_DISK_IMG="/tmp/kata-src-data-$$.img"
    make_sparse_file "${NODE1}" "${SRC_DISK_IMG}"
    qmp_hotplug_disk "${NODE1}" "${SRC_SOCK}" "${SRC_DISK_IMG}"
    success "Source data disk hotplugged: ${SRC_DISK_IMG}"
elif [[ "${STORAGE}" == "nfs" ]]; then
    log "Attaching shared NFS data disk to source QEMU..."
    qmp_hotplug_disk "${NODE1}" "${SRC_SOCK}" "${NFS_DISK_IMG}"
    success "Source data disk hotplugged (NFS): ${NFS_DISK_IMG}"
fi

log "Capturing source QEMU command line for replay..."
SRC_QEMU_PID=$(node_exec "${NODE1}" "${SUDO} cat ${SRC_SANDBOX_DIR}/pid")
SRC_CMDLINE=$(node_exec "${NODE1}" "${SUDO} cat /proc/${SRC_QEMU_PID}/cmdline | tr '\0' '\n'")
# Extract the nvdimm image path from source (needed for writable copy on dest).
SRC_NVDIMM_PATH=$(echo "${SRC_CMDLINE}" | sed -n 's/.*mem-path=\([^,]*\).*/\1/p' | grep -v '/dev/shm' | head -1 || true)
success "Source QEMU PID: ${SRC_QEMU_PID}, cmdline captured ($(echo "${SRC_CMDLINE}" | wc -l) args)"

log "Removing tc mirred redirect on source pod's eth0..."
# Kata installs a tc filter that redirects ALL ingress on eth0 to tap0_kata.
# This prevents the QEMU process from making outbound TCP connections (the
# migration stream). We remove it so QEMU can reach the destination.
node_exec "${NODE1}" "${SUDO} nsenter -n/proc/${SRC_QEMU_PID}/ns/net tc filter del dev eth0 ingress" 2>/dev/null || true
success "Source tc redirect removed."

log "Deploying helper pod on Node 2 for destination network namespace..."
# We cannot start a Kata VM with -incoming defer because Kata's containerd
# shim kills VMs that don't connect via vsock within the dial_timeout.
# Instead, deploy a lightweight non-Kata pod on Node 2 to provide a clean
# network namespace with a routable pod IP, then run the destination QEMU
# inside that namespace.
kubectl --context "${CTX}" delete pod mig-helper --ignore-not-found --force --grace-period=0 2>/dev/null || true
kubectl --context "${CTX}" apply -f "${SCRIPT_DIR}/manifests/pod-dest.yaml"
if ! kubectl --context "${CTX}" wait --for=condition=Ready pod/mig-helper --timeout=120s; then
    error "Helper pod failed to become Ready."
    exit 1
fi
DST_POD_IP=$(kubectl --context "${CTX}" get pod mig-helper -o jsonpath='{.status.podIP}')
success "Helper pod IP: ${DST_POD_IP}"

# Get the helper container's PID for nsenter. Two node_exec calls and no
# xargs: kind nodes are Alpine/busybox, and `xargs -I{}` is a GNU
# replace-string extension busybox does not implement the same way, so
# the pid lookup failed there even though it worked on minikube hosts.
MIG_HELPER_PID=""
for ((i = 0; i < 15; i++)); do
    HELPER_ID=$(node_exec "${NODE2}" "${SUDO} crictl ps -q --label io.kubernetes.pod.name=mig-helper 2>/dev/null | head -n 1" 2>/dev/null || true)
    if [[ -n "${HELPER_ID}" ]]; then
        MIG_HELPER_PID=$(node_exec "${NODE2}" "${SUDO} crictl inspect -o go-template --template '{{.info.pid}}' ${HELPER_ID} 2>/dev/null" 2>/dev/null || true)
    else
        MIG_HELPER_PID=""
    fi
    if [[ -n "${MIG_HELPER_PID}" && "${MIG_HELPER_PID}" =~ ^[0-9]+$ ]]; then break; fi
    sleep 1
done
if [[ -z "${MIG_HELPER_PID}" || ! "${MIG_HELPER_PID}" =~ ^[0-9]+$ ]]; then
    error "Could not determine mig-helper container PID."
    exit 1
fi
success "Helper container PID: ${MIG_HELPER_PID}"

log "Setting up destination QEMU (manual, with -incoming defer)..."
# Replay the source QEMU's command line on Node 2 with path substitutions
# to guarantee identical device topology. This bypasses Kata's sandbox
# lifecycle, which kills VMs that don't connect via vsock within the
# dial_timeout (incompatible with -incoming mode).
#
# Key fixes for live migration:
#   1. nvdimm image is a writable copy (source has readonly=on, but QEMU
#      sends nvdimm pages during migration; writing to readonly mmap = SIGSEGV)
#   2. virtiofsd started with --migration-on-error=guest-error so that
#      inode state mismatches between source/dest don't abort migration
DST_SANDBOX="manual-dst-$$"
DST_VM_DIR="/run/vc/vm/${DST_SANDBOX}"
DST_SOCK="${DST_VM_DIR}/extra-monitor.sock"
node_exec "${NODE2}" "${SUDO} mkdir -p ${DST_VM_DIR}"
node_exec "${NODE2}" "${SUDO} mkdir -p /run/kata-containers/shared/sandboxes/${DST_SANDBOX}/shared"

# Create a writable copy of the nvdimm image (path extracted from source cmdline).
if [[ -n "${SRC_NVDIMM_PATH}" ]]; then
    node_exec "${NODE2}" "${SUDO} cp ${SRC_NVDIMM_PATH} /tmp/kata-dst-nvdimm-$$.img"
fi

# Start virtiofsd for the vhost-user-fs device.
# node_nohup_bg wraps in POSIX sh (kind nodes are Alpine/busybox, no bash)
# so the daemon survives SSH/exec session exit on both providers.
node_nohup_bg "${NODE2}" "/opt/kata/libexec/virtiofsd --socket-path=${DST_VM_DIR}/vhost-fs.sock --shared-dir=/run/kata-containers/shared/sandboxes/${DST_SANDBOX}/shared --cache=auto --thread-pool-size=1 --announce-submounts --sandbox=none --migration-on-error=guest-error >/dev/null 2>&1"
sleep 2
if ! node_exec "${NODE2}" "[ -S ${DST_VM_DIR}/vhost-fs.sock ]" 2>/dev/null; then
    error "virtiofsd socket not found."
    exit 1
fi

# Create tap interface in the helper pod's network namespace.
# Joined short -n<file> form: BusyBox nsenter on kind nodes rejects
# the --net=<file> long form util-linux accepts (see README
# prerequisites), and util-linux treats separated -n <file> as a
# program name; the joined -n<file> parses on both.
node_exec "${NODE2}" "${SUDO} nsenter -n/proc/${MIG_HELPER_PID}/ns/net ip tuntap add dev tap0_kata mode tap" 2>/dev/null || true
node_exec "${NODE2}" "${SUDO} nsenter -n/proc/${MIG_HELPER_PID}/ns/net ip link set tap0_kata up"

# Start destination QEMU by replaying the source's command line with path
# substitutions. This ensures the device topology always matches exactly,
# regardless of which devices Kata added at runtime.
DST_NVDIMM_IMG="/tmp/kata-dst-nvdimm-$$.img"

# Substitute paths: source sandbox → destination sandbox, nvdimm → writable
# copy, and strip readonly from the nvdimm backend (migration writes to it).
# Replace fd-based QMP socket arg with path-based (fd passing is Kata-shim only).
DST_CMDLINE=$(echo "${SRC_CMDLINE}" \
    | sed "s|${SRC_SANDBOX_DIR}|${DST_VM_DIR}|g" \
    | sed "s|sandbox-${SRC_SANDBOX_ID}|sandbox-${DST_SANDBOX}|g" \
    | sed "s|sandboxes/${SRC_SANDBOX_ID}|sandboxes/${DST_SANDBOX}|g" \
    | if [[ "${TCG}" == "true" ]] && is_arm64 "${NODE_ARCH}"; then cat; else sed "s|,readonly=on||g; s|,readonly=true||g"; fi \
    | sed "s|unix:fd=[0-9]*,server=on,wait=off|unix:${DST_VM_DIR}/qmp.sock,server=on,wait=off|g" \
)
[[ -n "${SRC_NVDIMM_PATH}" ]] && \
    DST_CMDLINE="${DST_CMDLINE//${SRC_NVDIMM_PATH}/${DST_NVDIMM_IMG}}"

# Reconstruct the command: skip the QEMU binary (first arg), strip any
# existing -incoming/-daemonize from source, rewrite fd-based args to
# path-based equivalents (fd=N comes from kata-shim and can't be replayed).
# This mirrors the logic in internal/migration/destspawn.go.
DST_QEMU_BIN=$(echo "${SRC_CMDLINE}" | head -1)
DST_QEMU_CMD="nsenter -n/proc/${MIG_HELPER_PID}/ns/net ${DST_QEMU_BIN}"
first=true
skip_next=false
strip_qmp=false
rewrite_netdev=false
rewrite_device=false
while IFS= read -r arg; do
    if $first; then first=false; continue; fi
    if $skip_next; then skip_next=false; continue; fi
    if $strip_qmp; then strip_qmp=false; continue; fi
    if $rewrite_netdev; then
        rewrite_netdev=false
        # Strip fd=/fds=/vhostfd=/vhostfds= keys, add script=no for tap.
        arg=$(echo "$arg" | tr ',' '\n' | grep -v '^\(vhostfds\|vhostfd\|fds\|fd\)=' | paste -sd ',' -)
        if echo "$arg" | grep -q '^tap,'; then
            echo "$arg" | grep -q 'ifname=' || arg="${arg},ifname=tap0_kata"
            echo "$arg" | grep -q 'script=' || arg="${arg},script=no,downscript=no"
        fi
        DST_QEMU_CMD+=" $(printf '%q' "${arg}")"
        continue
    fi
    if $rewrite_device; then
        rewrite_device=false
        # Strip vhostfd=/fds= from device args (e.g. vhost-vsock-pci).
        arg=$(echo "$arg" | tr ',' '\n' | grep -v '^\(vhostfds\|vhostfd\|fds\|fd\)=' | paste -sd ',' -)
        # Assign a new guest-cid for dest vsock (source still holds the original).
        if echo "$arg" | grep -q 'vhost-vsock-pci'; then
            # shellcheck disable=SC2001
            arg=$(echo "$arg" | sed 's/guest-cid=[0-9]*/guest-cid='"$RANDOM"'/')
        fi
        DST_QEMU_CMD+=" $(printf '%q' "${arg}")"
        continue
    fi
    case "${arg}" in
        -daemonize) continue ;;
        -incoming)  skip_next=true; continue ;;
        --no-reboot) [[ "${TCG}" == "true" ]] && is_arm64 "${NODE_ARCH}" && continue ;;
        -qmp)
            # Read the next arg to check if it's fd-based.
            read -r next_arg || true
            if echo "${next_arg}" | grep -q 'fd='; then
                continue  # skip both -qmp and its fd= value
            fi
            DST_QEMU_CMD+=" $(printf '%q' "${arg}") $(printf '%q' "${next_arg}")"
            continue ;;
        -netdev) DST_QEMU_CMD+=" $(printf '%q' "${arg}")"; rewrite_netdev=true; continue ;;
        -device) DST_QEMU_CMD+=" $(printf '%q' "${arg}")"; rewrite_device=true; continue ;;
        # Unrecognized args pass through unchanged, as below the esac.
        *) ;;
    esac
    DST_QEMU_CMD+=" $(printf '%q' "${arg}")"
done <<< "${DST_CMDLINE}"
DST_QEMU_CMD+=" -incoming defer"
if [[ "${TCG}" == "true" ]] && is_arm64 "${NODE_ARCH}"; then
    # aarch64 TCG: --no-reboot is stripped so -daemonize would exit on guest
    # crash. Run via nohup instead and log stderr for diagnostics.
    node_nohup_bg "${NODE2}" "${DST_QEMU_CMD} -D /tmp/dest-qemu-debug.log > /tmp/dest-qemu-stdout.log 2>&1"
else
    DST_QEMU_CMD+=" -daemonize"
    node_exec "${NODE2}" "${SUDO} ${DST_QEMU_CMD}"
fi

# Wait for QMP socket to appear
for ((i = 0; i < 15; i++)); do
    if node_exec "${NODE2}" "[ -S ${DST_SOCK} ]" 2>/dev/null; then break; fi
    sleep 1
done
if ! node_exec "${NODE2}" "[ -S ${DST_SOCK} ]" 2>/dev/null; then
    error "Destination QMP socket not found at ${DST_SOCK}"
    exit 1
fi
success "Destination QEMU started. QMP: ${DST_SOCK}"

# --- Storage: create and attach data disk to destination QEMU ---
if [[ "${STORAGE}" == "local" ]]; then
    log "Creating local data disk for destination QEMU..."
    DST_DISK_IMG="/tmp/kata-dst-data-$$.img"
    make_sparse_file "${NODE2}" "${DST_DISK_IMG}"
    qmp_hotplug_disk "${NODE2}" "${DST_SOCK}" "${DST_DISK_IMG}"
    success "Destination data disk hotplugged: ${DST_DISK_IMG}"
elif [[ "${STORAGE}" == "nfs" ]]; then
    log "Attaching shared NFS data disk to destination QEMU..."
    qmp_hotplug_disk "${NODE2}" "${DST_SOCK}" "${NFS_DISK_IMG}"
    success "Destination data disk hotplugged (NFS): ${NFS_DISK_IMG}"
fi

# The destination QEMU runs inside the helper pod's network namespace.
# The tap interface (tap0_kata) is in that namespace. Pass the netns path
# so katamaran can run tc commands via nsenter.
# Check if sch_plug is available; if not, try to build it (minikube only).
if node_exec "${NODE2}" "${SUDO} modprobe sch_plug" 2>/dev/null; then
    DST_TAP="tap0_kata"
elif [[ "${PROVIDER}" == "minikube" ]] && [[ -x "${SCRIPT_DIR}/build-minikube-modules.sh" ]]; then
    log "sch_plug not available. Building kernel module for minikube..."
    if "${SCRIPT_DIR}/build-minikube-modules.sh" "${PROFILE}"; then
        DST_TAP="tap0_kata"
        success "sch_plug module built and loaded."
    else
        warn "Module build failed; skipping zero-drop qdisc (tap=none)."
        DST_TAP="none"
    fi
else
    log "sch_plug not available on ${NODE2}; skipping zero-drop qdisc (tap=none)."
    DST_TAP="none"
fi
DST_TAP_NETNS="/proc/${MIG_HELPER_PID}/ns/net"

PING_PID=""
if [[ "${PING_PROOF}" == "true" ]]; then
    log "Will verify sch_plug zero-drop buffering from migration logs."
fi

if [[ "${ENV_ONLY}" == "true" ]]; then
    log "Environment ready. Skipping migration."
    exit 0
fi

if [[ "${METHOD}" == "job" ]]; then
    # Both 'none' and 'nfs' skip NBD drive-mirror; only 'local' uses it.
    # Unset, not empty, so ${STORAGE_FLAGS+...} stays safe under set -u on
    # bash 3.2 (macOS), where an empty array expansion is an unbound variable.
    unset STORAGE_FLAGS
    if [[ "${STORAGE}" != "local" ]]; then
        STORAGE_FLAGS="--shared-storage"
    fi
    log "Executing Live Migration (job mode, storage=${STORAGE})..."
    MIG_LOG=$(mktemp "${TMPDIR:-/tmp}/katamaran-mig.XXXXXX")
    "${PROJECT_ROOT}/deploy/migrate.sh" \
        --context "${CTX}" --source-node "${NODE1}" --dest-node "${NODE2}" \
        --tap "${DST_TAP}" --tap-netns "${DST_TAP_NETNS}" \
        --qmp-source "${SRC_SOCK}" --qmp-dest "${DST_SOCK}" \
        --dest-ip "${DST_POD_IP}" --vm-ip "${SRC_POD_IP}" \
        --image "localhost/katamaran:dev" ${STORAGE_FLAGS+"${STORAGE_FLAGS}"} --downtime 25 2>&1 | tee "${MIG_LOG}" || {
            error "Migration failed!"
            exit 1
        }
elif [[ "${METHOD}" == "crd" ]]; then
    # CRD path: install CRD + katamaran-mgr controller, submit a Migration CR,
    # wait for status.phase to reach a terminal value, fail if it isn't succeeded.
    STORAGE_BOOL="true"
    [[ "${STORAGE}" == "local" ]] && STORAGE_BOOL="false"
    log "Building + loading katamaran-mgr image..."
    (cd "${PROJECT_ROOT}" && CE="${CE}" make mgr) >/dev/null
    if [[ "${PROVIDER}" == "minikube" ]]; then
        minikube --profile "${PROFILE}" image load "${PROJECT_ROOT}/mgr.tar" >/dev/null
    else
        if [[ "${CE}" == "podman" ]]; then
            KIND_EXPERIMENTAL_PROVIDER=podman kind load image-archive "${PROJECT_ROOT}/mgr.tar" --name "${PROFILE}" >/dev/null
        else
            kind load image-archive "${PROJECT_ROOT}/mgr.tar" --name "${PROFILE}" >/dev/null
        fi
    fi
    log "Installing Migration CRD + katamaran-mgr controller..."
    kubectl --context "${CTX}" apply -f "${PROJECT_ROOT}/config/crd/migration.yaml" >/dev/null
    kubectl --context "${CTX}" apply -f "${PROJECT_ROOT}/deploy/manager.yaml" >/dev/null
    kubectl --context "${CTX}" -n kube-system rollout status deploy/katamaran-mgr --timeout=60s
    # Second-resolution epoch alone collides for parallel runs in the same
    # second (and a backward clock step reissues a live name); pid plus a
    # nanosecond/random suffix keeps the CR name unique per submission.
    MIG_NAME="e2e-$(date +%s)-$$-$(date +%N 2>/dev/null || echo $$)"
    log "Submitting Migration CR ${MIG_NAME}..."
    cat <<EOF | kubectl --context "${CTX}" apply -f - >/dev/null
apiVersion: katamaran.io/v1alpha1
kind: Migration
metadata:
  name: ${MIG_NAME}
  namespace: default
spec:
  sourcePod: { namespace: default, name: kata-src }
  destNode: ${NODE2}
  image: localhost/katamaran:dev
  sharedStorage: ${STORAGE_BOOL}
  replayCmdline: true
  tunnelMode: none
EOF
    MIG_LOG=$(mktemp "${TMPDIR:-/tmp}/katamaran-mig.XXXXXX")
    {
        echo ">>> Watching Migration ${MIG_NAME} for terminal phase..."
        # Count elapsed seconds instead of comparing wall-clock epochs: an
        # NTP step or manual clock change between polls would otherwise
        # expire (or extend) the 600s budget instantly.
        elapsed=0
        last=""
        while true; do
            phase=$(kubectl --context "${CTX}" get migration "${MIG_NAME}" -o jsonpath='{.status.phase}' 2>/dev/null || true)
            if [[ -n "${phase}" && "${phase}" != "${last}" ]]; then
                echo ">>> phase=${phase}"
                last="${phase}"
            fi
            if [[ "${phase}" == "succeeded" || "${phase}" == "failed" ]]; then
                break
            fi
            if (( elapsed > 600 )); then
                echo ">>> Migration ${MIG_NAME} did not reach terminal phase within 600s"
                kubectl --context "${CTX}" get migration "${MIG_NAME}" -o yaml | tail -25
                kubectl --context "${CTX}" -n kube-system logs deploy/katamaran-mgr --tail=40
                exit 1
            fi
            sleep 2
            elapsed=$((elapsed + 2))
        done
        echo ">>> Final Migration status:"
        kubectl --context "${CTX}" get migration "${MIG_NAME}" -o yaml | tail -15
        if [[ "${phase}" != "succeeded" ]]; then
            exit 1
        fi
    } 2>&1 | tee "${MIG_LOG}"
    kubectl --context "${CTX}" delete migration "${MIG_NAME}" --ignore-not-found >/dev/null || true
else
    error "Unknown --method '${METHOD}' (expected: job, crd)."
    exit 1
fi

# Post-migration: check dest QEMU status for debugging.
DST_QEMU_ALIVE=$(node_exec "${NODE2}" "${SUDO} test -f ${DST_VM_DIR}/pid && ${SUDO} kill -0 \$(cat ${DST_VM_DIR}/pid) 2>/dev/null && echo alive || echo dead" 2>/dev/null || echo "unknown")
log "Destination QEMU status: ${DST_QEMU_ALIVE}"
if [[ -n "${DST_VM_DIR:-}" ]]; then
    QEMU_LOG=$(node_exec "${NODE2}" "${SUDO} cat ${DST_VM_DIR}/qemu.log 2>/dev/null" 2>/dev/null || true)
    if [[ -n "${QEMU_LOG}" ]]; then
        log "Destination QEMU log:"
        echo "${QEMU_LOG}" | head -20
    fi
    # Check dmesg for crashes.
    node_exec "${NODE2}" "dmesg | grep -iE 'qemu|segfault|killed|oom' | tail -5" 2>/dev/null || true
fi

if [[ "${PING_PROOF}" == "true" ]]; then
    log "Verifying sch_plug zero-drop buffering from migration output..."
    # The dest logs are captured in the migrate.sh debug dump output.
    PASS=true
    for pattern in "Network queue installed" "Network queue plugged" "VM resumed. Flushing" "Zero drops achieved"; do
        if grep -q "${pattern}" "${MIG_LOG}"; then
            success "sch_plug: ${pattern}"
        else
            error "sch_plug: missing '${pattern}' in dest logs"
            PASS=false
        fi
    done
    rm -f "${MIG_LOG}"
    if [[ "${PASS}" != "true" ]]; then
        exit 1
    fi
    success "Zero-drop sch_plug buffering verified!"
fi

success "E2E Test Passed!"
