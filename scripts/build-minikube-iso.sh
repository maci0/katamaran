#!/usr/bin/env bash
# build-minikube-iso.sh: Build a custom minikube ISO with sch_plug kernel module.
#
# Clones the minikube repo, patches the kernel defconfig to enable
# CONFIG_NET_SCH_PLUG=m, and builds the ISO inside Docker.
#
# Usage:
#   ./scripts/build-minikube-iso.sh
#
# Output:
#   out/minikube-amd64.iso
#
# Then use it:
#   minikube start --iso-url=file://$(pwd)/out/minikube-amd64.iso --driver=kvm2
#
# Prerequisites: docker, git, ~10 GB disk, ~30 min build time (first run)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
MINIKUBE_DIR="${PROJECT_ROOT}/.minikube-build"
MINIKUBE_BRANCH="v1.38.1"
# Peeled commit for v1.38.1^{} (tag object 72fe4e95...): a moved tag must
# fail here rather than build a different ISO. Bump with MINIKUBE_BRANCH.
MINIKUBE_COMMIT="c93a4cb9311efc66b90d33ea03f75f2c4120e9b0"
ISO_OUTPUT="${PROJECT_ROOT}/out/minikube-amd64.iso"

CE="${CE:-$(command -v podman 2>/dev/null || command -v docker || true)}"
# Fail loud here: an empty CE would surface 30 minutes later as a bare
# `make` error inside the minikube tree. Mirrors e2e.sh's probe.
if [[ -z "${CE}" ]]; then
    echo "ERROR: neither podman nor docker found on PATH; one is required to build the ISO." >&2
    exit 1
fi
export CE

# The minikube board, auto-pause binary and ISO target used below are all
# x86_64-only upstream, so the artifact is amd64-only by construction.
# Building it on another host yields an ISO that minikube refuses to boot.
if [[ "$(uname -m)" != "x86_64" && "$(uname -m)" != "amd64" ]]; then
    echo "ERROR: this script builds an amd64-only minikube ISO; host is $(uname -m)." >&2
    echo "       e2e.sh already skips a custom ISO on non-amd64 hosts." >&2
    exit 1
fi

echo ">>> Preparing minikube source (${MINIKUBE_BRANCH})..."
if [[ -d "${MINIKUBE_DIR}/.git" ]]; then
    echo "    Using existing checkout at ${MINIKUBE_DIR}"
    cd "${MINIKUBE_DIR}"
    git checkout -f "${MINIKUBE_BRANCH}" 2>/dev/null || true
else
    git clone --depth=1 --branch="${MINIKUBE_BRANCH}" \
        https://github.com/kubernetes/minikube.git "${MINIKUBE_DIR}"
    cd "${MINIKUBE_DIR}"
fi
# Fail loud if upstream moved the tag: HEAD must be the pinned commit.
minikube_head=$(git -C "${MINIKUBE_DIR}" rev-parse HEAD)
if [[ "${minikube_head}" != "${MINIKUBE_COMMIT}" ]]; then
    echo "ERROR: minikube ${MINIKUBE_BRANCH} resolved to ${minikube_head}, expected ${MINIKUBE_COMMIT}; update MINIKUBE_COMMIT after review." >&2
    exit 1
fi

DEFCONFIG="deploy/iso/minikube-iso/board/minikube/x86_64/linux_x86_64_defconfig"

echo ">>> Patching kernel defconfig to enable sch_plug and nf_tables..."
if ! grep -q 'CONFIG_NET_SCH_PLUG' "${DEFCONFIG}"; then
    cat >> "${DEFCONFIG}" <<'EOF'

# Katamaran: enable sch_plug for zero-drop packet buffering during live migration
CONFIG_NET_SCH_PLUG=m
EOF
    echo "    Added CONFIG_NET_SCH_PLUG=m"
else
    echo "    CONFIG_NET_SCH_PLUG already present"
fi

if ! grep -q 'CONFIG_NF_TABLES=m' "${DEFCONFIG}"; then
    cat >> "${DEFCONFIG}" <<'EOF'

# Katamaran: enable nf_tables for CNI compatibility
CONFIG_NF_TABLES=m
CONFIG_NFT_COMPAT=m
CONFIG_NFT_NAT=m
CONFIG_NFT_CHAIN_NAT=m
EOF
    echo "    Added CONFIG_NF_TABLES=m (+ compat, nat)"
else
    echo "    CONFIG_NF_TABLES already present"
fi

echo ">>> Building ISO build Docker image..."
make -C "${MINIKUBE_DIR}" buildroot-image

echo ">>> Building auto-pause binary..."
make -C "${MINIKUBE_DIR}" out/auto-pause-amd64

echo ">>> Building custom minikube ISO (this takes ~30 min on first run)..."
echo "    Output: ${ISO_OUTPUT}"
make -C "${MINIKUBE_DIR}" out/minikube-amd64.iso

if [[ -f "${MINIKUBE_DIR}/out/minikube-amd64.iso" ]]; then
    mkdir -p "${PROJECT_ROOT}/out"
    cp "${MINIKUBE_DIR}/out/minikube-amd64.iso" "${ISO_OUTPUT}"
    echo ""
    echo ">>> Custom ISO built successfully!"
    echo "    ${ISO_OUTPUT} ($(du -h "${ISO_OUTPUT}" | cut -f1))"
    echo ""
    echo "    Use it with:"
    echo "    minikube start --iso-url=file://${ISO_OUTPUT} --driver=kvm2"
else
    echo "ERROR: ISO build failed. Check output above." >&2
    exit 1
fi
