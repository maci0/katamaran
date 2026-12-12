#!/usr/bin/env bash
# minikube-test.sh: Smoke tests for katamaran on a minikube cluster with Kata Containers.
#
# Validates:
#   1. katamaran binary runs correctly inside a Kubernetes node with Kata
#   2. Can locate and connect to a real Kata Containers QMP socket
#   3. QMP handshake succeeds with a live Kata VM
#   4. Basic CLI behavior works inside the minikube node
#
# Prerequisites:
#   - Linux host with KVM and nested virtualization enabled
#   - minikube, kubectl, helm installed
#   - ~20 GB free disk space, ~16 GB free RAM (nested Kata VMs need headroom)
#
# Usage:
#   ./scripts/minikube-test.sh [--keep] [--env-only] [--help]
#
#   --keep      Don't delete the minikube cluster on exit (for debugging)
#   --env-only  Stop after environment setup (don't run tests)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
readonly PROJECT_ROOT
readonly BINARY="${PROJECT_ROOT}/bin/katamaran"
readonly PROFILE="katamaran-test"
readonly KATA_CHART="oci://ghcr.io/kata-containers/kata-deploy-charts/kata-deploy"
readonly KATA_CHART_VERSION="3.27.0"
# Pin the cluster Kubernetes version (matches scripts/e2e.sh and the
# client-go line in go.mod, k8s.io/* v0.37.x) so a minikube upgrade cannot
# silently change the version under test. Override via env when vetted.
KUBERNETES_VERSION="${KUBERNETES_VERSION:-v1.37.0}"
readonly KUBERNETES_VERSION
# Pin the host minikube binary too: it bundles the node ISO this
# harness boots, so a host upgrade otherwise changes the cluster with
# no commit saying so. Matches MINIKUBE_BRANCH in
# build-minikube-iso.sh and MINIKUBE_VERSION in scripts/e2e.sh; bump
# together. Override via env when a newer pin is vetted.
MINIKUBE_VERSION="${MINIKUBE_VERSION:-v1.38.1}"
readonly MINIKUBE_VERSION
# Pin helm/kubectl to match scripts/e2e.sh: helm renders the Kata
# chart and kubectl drives every apply/wait, so a host upgrade changes
# rendering or API skew with no commit saying so. kubectl tracks
# KUBERNETES_VERSION above (the official skew policy is ±1 minor; this
# harness pins the exact server minor). Bump together with e2e.sh.
HELM_VERSION="${HELM_VERSION:-v3.22.2}"
readonly HELM_VERSION
KUBECTL_VERSION="${KUBECTL_VERSION:-v1.37.0}"
readonly KUBECTL_VERSION

cd "${SCRIPT_DIR}"

PASS=0
FAIL=0
KEEP=false
ENV_ONLY=false

for arg in "$@"; do
    case "${arg}" in
        --keep) KEEP=true ;;
        --env-only) ENV_ONLY=true ;;
        --help|-h)
            echo "Usage: ./scripts/minikube-test.sh [--keep] [--env-only] [--help]"
            echo ""
            echo "Options:"
            echo "  --keep      Don't delete the minikube cluster on exit (for debugging)"
            echo "  --env-only  Stop after environment setup (don't run tests)"
            echo "  --help, -h  Show this help message"
            exit 0
            ;;
        *) echo "Error: unknown option: ${arg}" >&2; exit 2 ;;
    esac
done
readonly KEEP

pass() {
    echo "  PASS: $1"
    PASS=$((PASS + 1))
}

fail() {
    echo "  FAIL: $1"
    FAIL=$((FAIL + 1))
}

# Invoked via `trap cleanup EXIT` below; shellcheck -x misses that linkage.
# SC2317 is the same finding on older shellcheck, which flags the body
# rather than the function.
# shellcheck disable=SC2329,SC2317
cleanup() {
    if [[ "${ENV_ONLY}" == "true" ]]; then
        echo ">>> --env-only specified, leaving minikube profile '${PROFILE}' intact"
        return
    fi
    if [[ "${KEEP}" == "true" ]]; then
        echo ">>> --keep specified, leaving minikube profile '${PROFILE}' intact"
        return
    fi
    echo ">>> Uninstalling kata-deploy Helm release..."
    helm uninstall kata-deploy --kube-context "${PROFILE}" -n kube-system 2>/dev/null || true
    echo ">>> Cleaning up minikube profile '${PROFILE}'..."
    minikube delete -p "${PROFILE}" 2>/dev/null || true
}

trap cleanup EXIT

# ---------------------------------------------------------------------------
# 1. Prerequisites check
# ---------------------------------------------------------------------------
echo "=== Step 1: Prerequisites check ==="

if command -v minikube &>/dev/null; then
    pass "minikube is installed"
else
    fail "minikube is not installed"
    echo "FATAL: minikube is required. Aborting."
    exit 1
fi

# Presence is not the pin: the binary bundles the ISO this harness
# boots, so a drifted host version must fail here, not start a
# different cluster than the pin above names (mirrors e2e.sh).
minikube_actual="$(minikube version | sed -n 's/^minikube version: //p')"
if [[ "${minikube_actual}" != "${MINIKUBE_VERSION}" ]]; then
    fail "minikube version mismatch: PATH has ${minikube_actual:-unknown}, this harness pins ${MINIKUBE_VERSION} (matches build-minikube-iso.sh MINIKUBE_BRANCH)"
    echo "FATAL: install minikube ${MINIKUBE_VERSION} or override MINIKUBE_VERSION when a newer pin is vetted. Aborting."
    exit 1
fi
pass "minikube ${MINIKUBE_VERSION} is installed"

if command -v kubectl &>/dev/null; then
    pass "kubectl is installed"
else
    fail "kubectl is not installed"
    echo "FATAL: kubectl is required. Aborting."
    exit 1
fi

# Presence is not the pin (mirrors e2e.sh): a drifted kubectl client
# skews against the pinned server minor and fails at apply time.
kubectl_actual="$(kubectl version --client -o yaml 2>/dev/null | sed -n 's/^  gitVersion: //p' | head -n 1)"
if [[ "${kubectl_actual}" != "${KUBECTL_VERSION}" ]]; then
    fail "kubectl version mismatch: PATH has ${kubectl_actual:-unknown}, this harness pins ${KUBECTL_VERSION} (matches KUBERNETES_VERSION above)"
    echo "FATAL: install kubectl ${KUBECTL_VERSION} or override KUBECTL_VERSION when a newer pin is vetted. Aborting."
    exit 1
fi
pass "kubectl ${KUBECTL_VERSION} is installed"

if command -v helm &>/dev/null; then
    pass "helm is installed"
else
    fail "helm is not installed"
    echo "FATAL: helm is required (kata-deploy is distributed as a Helm chart). Aborting."
    exit 1
fi

# Presence is not the pin (mirrors e2e.sh): helm renders the Kata
# chart, so a drifted host helm changes rendering with no commit.
helm_actual="$(helm version 2>/dev/null | sed -n 's/.*Version:"\(v[^"]*\)".*/\1/p' | head -n 1)"
if [[ "${helm_actual}" != "${HELM_VERSION}" ]]; then
    fail "helm version mismatch: PATH has ${helm_actual:-unknown}, this harness pins ${HELM_VERSION} (matches scripts/e2e.sh)"
    echo "FATAL: install helm ${HELM_VERSION} or override HELM_VERSION when a newer pin is vetted. Aborting."
    exit 1
fi
pass "helm ${HELM_VERSION} is installed"

NESTED_VIRT=false
if [[ -f /sys/module/kvm_intel/parameters/nested ]]; then
    if [[ "$(cat /sys/module/kvm_intel/parameters/nested)" == "Y" || "$(cat /sys/module/kvm_intel/parameters/nested)" == "1" ]]; then
        NESTED_VIRT=true
    fi
elif [[ -f /sys/module/kvm_amd/parameters/nested ]]; then
    if [[ "$(cat /sys/module/kvm_amd/parameters/nested)" == "1" ]]; then
        NESTED_VIRT=true
    fi
fi

if [[ "${NESTED_VIRT}" == "true" ]]; then
    pass "nested virtualization is enabled"
else
    fail "nested virtualization is not enabled"
    echo "WARNING: Kata Containers may not work without nested virtualization."
fi

if [[ -x "${BINARY}" ]]; then
    pass "katamaran binary exists at ${BINARY}"
else
    fail "katamaran binary not found at ${BINARY}"
    echo "FATAL: Build katamaran first. Aborting."
    exit 1
fi

# ---------------------------------------------------------------------------
# 2. Start minikube
# ---------------------------------------------------------------------------
echo ""
echo "=== Step 2: Start minikube cluster ==="

echo ">>> Starting minikube profile '${PROFILE}'..."
minikube start \
    -p "${PROFILE}" \
    --driver=kvm2 \
    --memory=16384 \
    --cpus=8 \
    --kubernetes-version="${KUBERNETES_VERSION}" \
    --container-runtime=containerd

if minikube status -p "${PROFILE}" &>/dev/null; then
    pass "minikube cluster started"
else
    fail "minikube cluster failed to start"
    echo "FATAL: Cannot continue without a running cluster. Aborting."
    exit 1
fi

# ---------------------------------------------------------------------------
# 3. Install Kata Containers (via Helm chart)
# ---------------------------------------------------------------------------
echo ""
echo "=== Step 3: Install Kata Containers ==="

echo ">>> Installing kata-deploy Helm chart (version ${KATA_CHART_VERSION})..."
echo "    Only the qemu shim is enabled (others disabled to save time)."
helm upgrade --install kata-deploy "${KATA_CHART}" \
    --version "${KATA_CHART_VERSION}" \
    --kube-context "${PROFILE}" \
    --namespace kube-system \
    --create-namespace \
    --set shims.disableAll=true \
    --set shims.qemu.enabled=true \
    --wait=false

echo ">>> Waiting for kata-deploy pod to be ready (up to 10 minutes)..."
readonly KATA_TIMEOUT=600
KATA_ELAPSED=0
KATA_READY=false
while [[ ${KATA_ELAPSED} -lt ${KATA_TIMEOUT} ]]; do
    if kubectl --context "${PROFILE}" -n kube-system get pods -l name=kata-deploy -o jsonpath='{.items[0].status.phase}' 2>/dev/null | grep -q "Running"; then
        KATA_READY=true
        break
    fi
    sleep 10
    KATA_ELAPSED=$((KATA_ELAPSED + 10))
    echo "    ... waiting (${KATA_ELAPSED}s / ${KATA_TIMEOUT}s)"
done

if [[ "${KATA_READY}" == "true" ]]; then
    pass "kata-deploy pod is running"
else
    fail "kata-deploy pod did not become ready within ${KATA_TIMEOUT}s"
    echo "DEBUG: pod status:"
    kubectl --context "${PROFILE}" -n kube-system get pods -l name=kata-deploy -o wide 2>&1 || true
    kubectl --context "${PROFILE}" -n kube-system logs -l name=kata-deploy --tail=30 2>&1 || true
    echo "FATAL: Kata Containers installation failed. Aborting."
    exit 1
fi

echo ">>> Waiting for kata-qemu RuntimeClass (up to 120s)..."
KATA_RC_ELAPSED=0
KATA_RC_READY=false
while [[ ${KATA_RC_ELAPSED} -lt 120 ]]; do
    if kubectl --context "${PROFILE}" get runtimeclass kata-qemu &>/dev/null; then
        KATA_RC_READY=true
        break
    fi
    sleep 5
    KATA_RC_ELAPSED=$((KATA_RC_ELAPSED + 5))
done

if [[ "${KATA_RC_READY}" == "true" ]]; then
    pass "kata-qemu RuntimeClass exists"
else
    fail "kata-qemu RuntimeClass not found"
    echo "FATAL: Cannot deploy Kata pods without RuntimeClass. Aborting."
    exit 1
fi

# Enable the extra QMP monitor socket so katamaran can connect independently
# of the kata-shim (the primary qmp.sock is 1:1 and already owned by the shim).
# Requires enable_debug=true in the [hypervisor.qemu] section.
echo ">>> Enabling extra QMP monitor socket in Kata config..."
# Kata >=3.25.0 moved configs into runtimes/qemu/ subdir. Auto-detect, the
# same way scripts/e2e.sh and deploy/daemonset.yaml do.
KATA_CFG_CANDIDATES=(
    "/opt/kata/share/defaults/kata-containers/runtimes/qemu/configuration-qemu.toml"
    "/opt/kata/share/defaults/kata-containers/configuration-qemu.toml"
)
KATA_CFG=""
for candidate in "${KATA_CFG_CANDIDATES[@]}"; do
    if minikube -p "${PROFILE}" ssh -- "[ -f ${candidate} ]" 2>/dev/null; then
        KATA_CFG="${candidate}"
        break
    fi
done
if [[ -z "${KATA_CFG}" ]]; then
    fail "Kata configuration not found on the node (looked in ${KATA_CFG_CANDIDATES[*]})"
    echo "WARNING: QMP handshake tests will fail."
elif [[ -n "${KATA_CFG}" ]]; then
minikube -p "${PROFILE}" ssh -- "
    sudo sed -i.bak '/^\[hypervisor\.qemu\]/,/^\[/{
        s/^enable_debug = false/enable_debug = true/
        s/^extra_monitor_socket = \"\"/extra_monitor_socket = \"qmp\"/
    }' '${KATA_CFG}' && sudo rm -f '${KATA_CFG}.bak'
"
# Verify the change took effect.
if minikube -p "${PROFILE}" ssh -- "sudo grep -q 'extra_monitor_socket = \"qmp\"' '${KATA_CFG}'"; then
    pass "extra QMP monitor socket configured"
else
    fail "failed to configure extra QMP monitor socket"
    echo "WARNING: QMP handshake tests may fail."
fi
fi

if [[ "${ENV_ONLY}" == "true" ]]; then
    echo ">>> Environment setup complete (--env-only)."
    exit 0
fi

# ---------------------------------------------------------------------------
# 4. Deploy test pod
# ---------------------------------------------------------------------------
echo ""
echo "=== Step 4: Deploy test pod ==="

echo ">>> Creating kata-test pod..."
# nginx:alpine is a floating tag; pin the index digest fetched from the
# docker-library repo-info for the alpine variant (bump both together).
# Security context mirrors demo/nginx-kata.yaml: nginx writes its pid,
# temp bodies and cache under /var/cache/nginx, so the root filesystem
# stays writable; every unused capability is dropped instead.
kubectl --context "${PROFILE}" apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: kata-test
  namespace: default
  labels:
    app: nginx
    app.kubernetes.io/name: nginx
    app.kubernetes.io/version: v0.12.0
    app.kubernetes.io/component: web
    app.kubernetes.io/part-of: katamaran-demo
    app.kubernetes.io/managed-by: kubectl
spec:
  runtimeClassName: kata-qemu
  terminationGracePeriodSeconds: 30
  # nginx never calls the apiserver; the default SA token is pure exposure.
  automountServiceAccountToken: false
  containers:
  - name: nginx
    image: nginx@sha256:7fc0fb4af7bf006aeb31aea88069976060f8f0a0a86b667126742cc17f4e31ae
    ports:
    - containerPort: 80
    # Mirror demo/nginx-kata.yaml: the script waits on Ready, so a wedged
    # nginx must fail readiness instead of reporting container-started.
    livenessProbe:
      httpGet:
        path: /
        port: 80
      periodSeconds: 10
      timeoutSeconds: 3
      failureThreshold: 3
    readinessProbe:
      httpGet:
        path: /
        port: 80
      periodSeconds: 5
      timeoutSeconds: 3
      failureThreshold: 2
    lifecycle:
      preStop:
        exec:
          command: ["/bin/sleep", "5"]
    resources:
      requests:
        cpu: 10m
        memory: 32Mi
      limits:
        cpu: 200m
        memory: 64Mi
    securityContext:
      allowPrivilegeEscalation: false
      capabilities:
        drop: ["ALL"]
        add: ["CHOWN", "NET_BIND_SERVICE", "SETGID", "SETUID"]
      seccompProfile:
        type: RuntimeDefault
EOF

echo ">>> Waiting for kata-test pod to be ready (up to 300s)..."
if kubectl --context "${PROFILE}" wait --for=condition=Ready pod/kata-test --timeout=300s; then
    pass "kata-test pod is ready"
else
    fail "kata-test pod did not become ready"
    echo "FATAL: Cannot test without a running Kata pod. Aborting."
    exit 1
fi

# ---------------------------------------------------------------------------
# 5. Copy binary + validate QMP
# ---------------------------------------------------------------------------
echo ""
echo "=== Step 5: Copy binary and validate QMP ==="

echo ">>> Copying katamaran binary into minikube node..."
minikube -p "${PROFILE}" cp "${BINARY}" /tmp/katamaran
minikube -p "${PROFILE}" ssh -- sudo chmod +x /tmp/katamaran

echo ">>> Locating extra QMP monitor socket..."
# The primary qmp.sock is owned 1:1 by kata-shim. We use the extra-monitor.sock
# that we configured via extra_monitor_socket = "qmp" in the Kata config.
QMP_SOCK="$(minikube -p "${PROFILE}" ssh -- 'sudo find /run/vc -name "extra-monitor.sock" 2>/dev/null | head -1')"
QMP_SOCK="$(echo "${QMP_SOCK}" | tr -d '[:space:]')"

if [[ -n "${QMP_SOCK}" ]]; then
    pass "found extra QMP socket at ${QMP_SOCK}"
else
    fail "no extra QMP monitor socket found (is extra_monitor_socket configured?)"
    echo "WARNING: Skipping QMP handshake tests."
fi

if [[ -n "${QMP_SOCK}" ]]; then
    echo ">>> Running katamaran in dest mode against extra QMP socket..."
    # Use --shared-storage to skip NBD (single-node smoke test, no real migration target).
    # Run with output to a file inside the node so log lines survive the
    # kill that ends the run (Go's buffers are lost on signal kill).
    # Bound it with node-side POSIX sh (background job + sleep + kill)
    # instead of timeout(1): timeout is coreutils on minikube nodes but
    # absent on BusyBox-only nodes, and busybox timeout without -k sends
    # TERM then waits forever on a TERM-ignoring child. sleep/kill are
    # shell builtins or busybox applets on both.
    minikube -p "${PROFILE}" ssh -- "sudo sh -c '/tmp/katamaran --mode dest --qmp ${QMP_SOCK} --shared-storage >/tmp/katamaran-dest.log 2>&1 & pid=\$!; sleep 10; kill \$pid 2>/dev/null; sleep 1; kill -9 \$pid 2>/dev/null; true'" || true
    DEST_OUTPUT="$(minikube -p "${PROFILE}" ssh -- 'cat /tmp/katamaran-dest.log')"
    echo "${DEST_OUTPUT}"

    if echo "${DEST_OUTPUT}" | grep -q "Setting up destination node"; then
        pass "katamaran dest mode started successfully"
    else
        fail "katamaran dest mode did not produce expected startup message"
    fi

    if echo "${DEST_OUTPUT}" | grep -qiE "Waiting for QEMU RESUME|Shared storage mode"; then
        pass "QMP handshake succeeded (post-handshake output detected)"
    else
        fail "QMP handshake did not produce expected post-handshake output"
    fi
fi

# ---------------------------------------------------------------------------
# 6. In-node CLI tests
# ---------------------------------------------------------------------------
echo ""
echo "=== Step 6: In-node CLI tests ==="

echo ">>> Testing invalid mode..."
INVALID_OUTPUT="$(minikube -p "${PROFILE}" ssh -- '/tmp/katamaran --mode bogus 2>&1 || true')"
if echo "${INVALID_OUTPUT}" | grep -qi "invalid mode"; then
    pass "invalid mode produces error message"
else
    fail "invalid mode did not produce expected error message"
fi

echo ">>> Testing no flags (usage)..."
USAGE_OUTPUT="$(minikube -p "${PROFILE}" ssh -- '/tmp/katamaran 2>&1 || true')"
if echo "${USAGE_OUTPUT}" | grep -qi "Usage"; then
    pass "no flags produces usage message"
else
    fail "no flags did not produce usage message"
fi

# ---------------------------------------------------------------------------
# 7. Summary
# ---------------------------------------------------------------------------
echo ""
echo "=== Results: ${PASS} passed, ${FAIL} failed ==="

if [[ ${FAIL} -gt 0 ]]; then
    exit 1
fi

exit 0
