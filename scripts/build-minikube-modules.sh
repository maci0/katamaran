#!/usr/bin/env bash
# build-minikube-modules.sh: Build missing kernel modules for minikube kvm2 VMs.
#
# Minikube's kvm2 kernel (Buildroot-based) ships without several modules needed
# by katamaran: sch_plug (network buffering) and NFS client (shared storage tests).
# This script reproduces the exact Buildroot 2025.02 cross-compiler toolchain,
# then builds the requested modules and loads them on all minikube nodes.
#
# How it works:
#   1. Extracts /proc/config.gz and kernel version from the running VM
#   2. Builds a Buildroot cross-compiler matching minikube's exact toolchain
#   3. Enables requested CONFIG_* options and builds modules in-tree
#   4. Copies the .ko files to each node and loads them with insmod
#
# Usage:
#   ./scripts/build-minikube-modules.sh <minikube-profile> [module-group...]
#
#   Module groups:
#     sch_plug: tc sch_plug qdisc for zero-drop packet buffering (default)
#     nfs: NFS client (sunrpc, lockd, nfs, nfsv3) for --storage nfs
#
#   If no module groups are specified, only sch_plug is built.
#
# Examples:
#   ./scripts/build-minikube-modules.sh my-profile              # sch_plug only
#   ./scripts/build-minikube-modules.sh my-profile nfs           # nfs only
#   ./scripts/build-minikube-modules.sh my-profile sch_plug nfs  # both
#
# Prerequisites: minikube (running), docker or podman
# First run takes ~15 min (Buildroot toolchain build). Subsequent runs are cached.

set -euo pipefail

usage() {
    cat <<USAGE
Usage: $0 <minikube-profile> [sch_plug|nfs ...]

Module groups:
  sch_plug   tc sch_plug qdisc for zero-drop packet buffering (default)
  nfs        NFS client (sunrpc, lockd, nfs, nfsv3) for --storage nfs

Examples:
  $0 my-profile              # sch_plug only
  $0 my-profile nfs          # nfs only
  $0 my-profile sch_plug nfs # both
USAGE
}

if [[ "${1:-}" == "--help" ]] || [[ "${1:-}" == "-h" ]]; then
    usage
    exit 0
fi

if [[ $# -lt 1 ]]; then
    usage >&2
    exit 2
fi

PROFILE="$1"
shift
BUILD_DIR=$(mktemp -d "${TMPDIR:-/tmp}/katamaran-modules.XXXXXX")
trap 'rm -rf "${BUILD_DIR}"' EXIT

if [[ -z "${CE:-}" ]]; then
    if command -v podman >/dev/null 2>&1; then
        CE="podman"
    elif command -v docker >/dev/null 2>&1; then
        CE="docker"
    else
        echo "ERROR: podman or docker is required" >&2
        exit 1
    fi
fi

# Default to sch_plug if no module groups specified.
MODULE_GROUPS=("${@:-sch_plug}")

echo ">>> Module groups to build: ${MODULE_GROUPS[*]}"

echo ">>> Extracting kernel info from minikube profile '${PROFILE}'..."
KVER=$(minikube -p "${PROFILE}" ssh -- "uname -r" | tr -d '\r')
echo "    Kernel version: ${KVER}"

# The modules are built from the node's /proc/config.gz and loaded on that
# node, so the toolchain follows the node's architecture, not the host's. A
# mismatched toolchain produces a valid-looking .ko that insmod rejects with
# ENOEXEC, which used to surface much later as a "sch_plug is not available"
# tc error. Release images ship linux/amd64 and linux/arm64, so both are
# supported; anything else stops here instead of building a useless module.
KARCH=$(minikube -p "${PROFILE}" ssh -- "uname -m" | tr -d '\r')
case "${KARCH}" in
    x86_64|amd64)  BR2_ARCH=BR2_x86_64;  TUPLE=x86_64-buildroot-linux-gnu;  KERNEL_ARCH=x86_64 ;;
    aarch64|arm64) BR2_ARCH=BR2_aarch64; TUPLE=aarch64-buildroot-linux-gnu; KERNEL_ARCH=arm64 ;;
    *)
        echo "ERROR: unsupported node architecture '${KARCH}'." >&2
        echo "       Supported: x86_64 (amd64), aarch64 (arm64)." >&2
        exit 1
        ;;
esac
echo "    Node architecture: ${KARCH} (kernel ARCH=${KERNEL_ARCH}, tuple=${TUPLE})"

# Extract the running kernel's config. Use base64 to avoid PTY binary corruption.
# -d, not --decode: the short flag works on GNU and BSD base64 alike.
minikube -p "${PROFILE}" ssh -- "base64 /proc/config.gz" | tr -d '\r' | base64 -d > "${BUILD_DIR}/config.gz"
gunzip -f "${BUILD_DIR}/config.gz"

# Enable kernel config options for each requested module group.
enable_config() {
    local key="$1" val="$2"
    if grep -q "^${key}=" "${BUILD_DIR}/config" || grep -q "^# ${key} is not set" "${BUILD_DIR}/config"; then
        # -i with an explicit suffix: bare -i is a GNU extension and fails on BSD sed.
        sed -i.bak "s/.*${key}.*/${key}=${val}/" "${BUILD_DIR}/config"
        rm -f "${BUILD_DIR}/config.bak"
    else
        echo "${key}=${val}" >> "${BUILD_DIR}/config"
    fi
}

# Build list of in-tree module directories and .ko files to extract.
MAKE_TARGETS=""
KO_FILES=()
INSMOD_ORDER=()

for group in "${MODULE_GROUPS[@]}"; do
    case "${group}" in
        sch_plug)
            enable_config CONFIG_NET_SCH_PLUG m
            MAKE_TARGETS="${MAKE_TARGETS} net/sched/sch_plug.ko"
            KO_FILES+=("net/sched/sch_plug.ko")
            INSMOD_ORDER+=("sch_plug.ko")
            ;;
        nfs)
            enable_config CONFIG_SUNRPC m
            enable_config CONFIG_SUNRPC_GSS m
            enable_config CONFIG_LOCKD m
            enable_config CONFIG_LOCKD_V4 y
            enable_config CONFIG_NFS_FS m
            enable_config CONFIG_NFS_V3 m
            enable_config CONFIG_NFS_V4 y
            enable_config CONFIG_GRACE_PERIOD m
            MAKE_TARGETS="${MAKE_TARGETS} lib/ net/sunrpc/ fs/lockd/ fs/nfs/"
            KO_FILES+=(
                "net/sunrpc/sunrpc.ko"
                "net/sunrpc/auth_gss/auth_rpcgss.ko"
                "fs/lockd/lockd.ko"
                "fs/nfs/nfs.ko"
                "fs/nfs/nfsv3.ko"
                "lib/grace.ko"
            )
            # Order matters: dependencies must be loaded first.
            INSMOD_ORDER+=("grace.ko" "sunrpc.ko" "auth_rpcgss.ko" "lockd.ko" "nfs.ko" "nfsv3.ko")
            ;;
        *)
            echo "ERROR: Unknown module group '${group}'. Valid: sch_plug, nfs" >&2
            exit 2
            ;;
    esac
done

echo ">>> Building kernel modules (Buildroot toolchain + kernel, first run ~15 min)..."

cat > "${BUILD_DIR}/Dockerfile" <<DOCKERFILE
# Digest-pinned so a retagged ubuntu:24.04 cannot change the toolchain
# this script builds kernel modules with. Bump the digest with the tag.
FROM ubuntu:24.04@sha256:2198e4c65076e9cb0b3d695219df667c0e3b0072da64ca3c2648aca17dcecaf5 AS toolchain
# Normalized layer timestamps (the caller passes SOURCE_DATE_EPOCH), so
# the builder image does not carry the wall clock. The kernel/module
# build itself still stamps from KVER, not the clock.
ARG SOURCE_DATE_EPOCH=0
ENV SOURCE_DATE_EPOCH=\${SOURCE_DATE_EPOCH} TZ=UTC LC_ALL=C
# Package versions below are bounded to the noble (24.04) point releases
# the digest ships, so an archive republish cannot silently move the
# cross-compiler. Bounds (not exacts) because Ubuntu publishes security
# updates per-architecture under different suffixes.

RUN apt-get update && \\
    apt-get install -y --no-install-recommends \\
        'build-essential>=12.10ubuntu1' 'build-essential<13' \\
        'gcc>=4:13.2.0-7ubuntu1' 'gcc<5' \\
        'g++>=4:13.2.0-7ubuntu1' 'g++<5' \\
        'automake>=1:1.16.5-1.3ubuntu1' 'automake<2' \\
        'libtool>=2.4.7-7build1' 'libtool<3' \\
        'git>=1:2.43.0*' 'git<2:2' \\
        'wget>=1.21.4*' 'wget<2' \\
        'rsync>=3.2.7*' 'rsync<4' \\
        'bc>=1.07.1*' 'bc<2' \\
        'flex>=2.6.4*' 'flex<3' \\
        'bison>=2:3.8.2*' 'bison<4' \\
        'libelf-dev>=0.190*' 'libelf-dev<0.191' \\
        'libssl-dev>=3.0.13*' 'libssl-dev<3.0.14' \\
        'unzip>=6.0-*' 'unzip<7' \\
        'cpio>=2.15*' 'cpio<3' \\
        'python3>=3.12.3*' 'python3<3.13' \\
        'file>=1:5.45*' 'file<6' \\
        'ca-certificates>=2023*' 'ca-certificates<2027' \\
        'libncurses-dev>=6.4*' 'libncurses-dev<6.5' \\
        'texinfo>=7.1*' 'texinfo<7.2' && \\
    rm -rf /var/lib/apt/lists/*

# Build Buildroot 2025.02 cross-compiler (matches minikube's toolchain exactly).
ARG BR_VERSION=2025.02
# Peeled commit for v2025.02^{} (tag object af45ad22...): clone the commit
# and fail if HEAD moved, so a retagged upstream tag cannot silently change
# the cross-compiler. Bump version and commit together.
ARG BR_COMMIT=aa2d7ca53f704af901f6c33c13e4bb1591886700
RUN git clone --depth=1 --branch=\${BR_VERSION} \
        https://gitlab.com/buildroot.org/buildroot.git /buildroot && \
    git -C /buildroot rev-parse HEAD | grep -qx \${BR_COMMIT}

WORKDIR /buildroot

# Minimal defconfig: only build the ${KARCH} glibc cross-toolchain.
RUN make defconfig && \\
    ./utils/config --set-str BR2_DEFCONFIG "" && \\
    ./utils/config --enable  ${BR2_ARCH} && \\
    ./utils/config --set-str BR2_TOOLCHAIN_BUILDROOT_CXX "" && \\
    ./utils/config --enable  BR2_TOOLCHAIN_BUILDROOT_LOCALE && \\
    ./utils/config --set-str BR2_TARGET_GENERIC_HOSTNAME "minikube" && \\
    ./utils/config --set-str BR2_TARGET_GENERIC_ISSUE "" && \\
    ./utils/config --set-str BR2_LINUX_KERNEL "" && \\
    ./utils/config --set-str BR2_PACKAGE_BUSYBOX "" && \\
    make olddefconfig

RUN make toolchain -j\$(nproc) > /tmp/toolchain-build.log 2>&1; \\
    rc=\$?; tail -5 /tmp/toolchain-build.log; \\
    test \$rc -eq 0 && \\
    ls output/host/bin/${TUPLE}-gcc && \\
    output/host/bin/${TUPLE}-gcc --version | head -1

# Stage 2: build kernel modules with the Buildroot cross-compiler.
FROM toolchain AS builder

ARG KVER
# Verify the tarball before extracting it: a mirror compromise or a
# truncated download must fail here, not surface later as a wrong-arch
# .ko. Two checks, matching kernel.org's own kernel-src-download.sh:
# (1) sha256sums.asc is itself clearsign-PGP-signed by the kernel.org
# autosigner (autosigner@kernel.org); verify it with gpgv against the
# autosigner key fetched via the Web Key Directory, then check the
# tarball's sha256 against that verified list. Checking the hash alone
# (as before) authenticates nothing: the same CDN serves both files, so
# a compromised mirror could serve a matching pair. (2) The developer
# signature (linux-\${KVER}.tar.sign, over the uncompressed tar) is
# verified with gpgv against the torvalds/gregkh keys, also via WKD.
# WKD is only a transport, never the trust anchor: gpg resolves by the
# email domain, so a key the WKD service (or a MITM of it) publishes
# for the same address would verify a forged signature. Pin each
# primary-key fingerprint and require an exact match before any gpgv
# runs; a key rotation must bump the pin here in review, never silently
# follow the directory. Fingerprints from the live WKD keys, cross-checked
# against kernel.org's published keys:
#   autosigner  B8868C80BA62A1FFFAF5FDA9632D3A06589DA6B1
#   torvalds    ABAF11C65A2970B130ABE3C479BE3E4300411886
#   gregkh      647F28654894E3BD457199BE38DBBDC86092693E
# gpgv ships in the gnupg package; xz-utils provides xz. Versions are
# bounded to the noble (24.04) point releases the digest ships, matching
# the toolchain stage above, so an archive republish cannot silently move
# the verifier this stage trusts. Bounds (not exacts) because Ubuntu
# publishes security updates per-architecture under different suffixes.
# Download to
# files first (same download-then-verify pattern as the ShellCheck pin
# in .github/actions/setup-shellcheck); extracting under the inherited
# WORKDIR (/buildroot) while the next line cd's to /linux-\${KVER} would
# run the build in an empty directory, so extract to / where WORKDIR
# below expects the tree.
RUN apt-get update && \\
    apt-get install -y --no-install-recommends \\
        'gnupg>=2.4.4-2ubuntu17' 'gnupg<2.4.5' \\
        'xz-utils>=5.6.1+really5.4.5-1ubuntu0*' 'xz-utils<5.6.2' && \\
    rm -rf /var/lib/apt/lists/* && \\
    KMAJOR=\$(echo "\${KVER}" | cut -d. -f1) && \\
    wget -q "https://cdn.kernel.org/pub/linux/kernel/v\${KMAJOR}.x/linux-\${KVER}.tar.xz" \\
        -O "/tmp/linux-\${KVER}.tar.xz" && \\
    wget -q "https://www.kernel.org/pub/linux/kernel/v\${KMAJOR}.x/sha256sums.asc" \\
        -O /tmp/sha256sums.asc && \\
    wget -q "https://cdn.kernel.org/pub/linux/kernel/v\${KMAJOR}.x/linux-\${KVER}.tar.sign" \\
        -O "/tmp/linux-\${KVER}.tar.sign" && \\
    export GNUPGHOME="\$(mktemp -d)" && chmod 700 "\${GNUPGHOME}" && \\
    gpg --batch --quiet --auto-key-locate wkd \\
        --locate-keys autosigner@kernel.org torvalds@kernel.org gregkh@kernel.org && \\
    test "$(gpg --batch --with-colons --list-keys autosigner@kernel.org | awk -F: '$1=="fpr"{print $10; exit}')" = "B8868C80BA62A1FFFAF5FDA9632D3A06589DA6B1" && \\
    test "$(gpg --batch --with-colons --list-keys torvalds@kernel.org | awk -F: '$1=="fpr"{print $10; exit}')" = "ABAF11C65A2970B130ABE3C479BE3E4300411886" && \\
    test "$(gpg --batch --with-colons --list-keys gregkh@kernel.org | awk -F: '$1=="fpr"{print $10; exit}')" = "647F28654894E3BD457199BE38DBBDC86092693E" && \\
    gpg --batch --export autosigner@kernel.org > /tmp/shakeyring.gpg && \\
    gpg --batch --export torvalds@kernel.org gregkh@kernel.org > /tmp/devkeyring.gpg && \\
    gpgv --keyring=/tmp/shakeyring.gpg /tmp/sha256sums.asc && \\
    grep " linux-\${KVER}.tar.xz\$" /tmp/sha256sums.asc > /tmp/linux.sha256 && \\
    test -s /tmp/linux.sha256 && \\
    (cd /tmp && sha256sum -c linux.sha256) && \\
    xz -cd "/tmp/linux-\${KVER}.tar.xz" | gpgv --keyring=/tmp/devkeyring.gpg "/tmp/linux-\${KVER}.tar.sign" - && \\
    tar -xJf "/tmp/linux-\${KVER}.tar.xz" -C / && \\
    rm -rf "\${GNUPGHOME}" "/tmp/linux-\${KVER}.tar.xz" "/tmp/linux-\${KVER}.tar.sign" \\
        /tmp/sha256sums.asc /tmp/linux.sha256 /tmp/shakeyring.gpg /tmp/devkeyring.gpg

WORKDIR /linux-\${KVER}
COPY config .config

ENV PATH="/buildroot/output/host/bin:\${PATH}"
ENV CROSS_COMPILE=${TUPLE}-
ENV ARCH=${KERNEL_ARCH}

RUN make ARCH=${KERNEL_ARCH} CROSS_COMPILE=\${CROSS_COMPILE} olddefconfig
RUN make ARCH=${KERNEL_ARCH} CROSS_COMPILE=\${CROSS_COMPILE} -j\$(nproc) modules_prepare

# Build requested modules in-tree. Log to a file and check the exit
# code explicitly: Docker RUN uses /bin/sh without pipefail, so
# piping make into tail would pass on tail's exit status and hide a
# failed module build behind a green layer.
RUN make ARCH=${KERNEL_ARCH} CROSS_COMPILE=\${CROSS_COMPILE} KBUILD_MODPOST_WARN=1 \\
        -j\$(nproc) ${MAKE_TARGETS} > /tmp/modules-build.log 2>&1; \\
    rc=\$?; tail -20 /tmp/modules-build.log; test \$rc -eq 0

# Collect built modules into /out for easy extraction.
RUN mkdir -p /out && \\
    for ko in ${KO_FILES[*]}; do \\
        if [ -f "\${ko}" ]; then \\
            cp "\${ko}" /out/; \\
            echo "  Built: \${ko}"; \\
        else \\
            echo "  WARNING: \${ko} not found (may be built-in or config dependency missing)"; \\
        fi; \\
    done && \\
    ls -la /out/
DOCKERFILE

# Keep the full build log on disk: the filtered view below is a progress
# aid, and piping the engine straight into grep|head loses the real error
# (and fails the script whenever the output matches nothing, because
# `set -o pipefail` sees grep's exit status).
BUILD_LOG="${BUILD_DIR}/build.log"
# --pull + SOURCE_DATE_EPOCH: the base is digest-pinned, but without
# --pull a stale local copy of it (or a cached apt layer) is reused
# silently across runs, and without SDE the builder image's layer
# times follow the wall clock. Same derivation as the Makefile image
# targets (commit time, else epoch 0) so every container build in the
# repo normalizes timestamps one way.
MODULES_SDE="${SOURCE_DATE_EPOCH:-$(git -C "$(dirname "${BASH_SOURCE[0]}")/.." log -1 --format=%ct 2>/dev/null || echo 0)}"
if ! "${CE}" build --pull \
    --build-arg SOURCE_DATE_EPOCH="${MODULES_SDE}" \
    --build-arg "KVER=${KVER}" \
    -t minikube-modules-builder \
    -f "${BUILD_DIR}/Dockerfile" \
    "${BUILD_DIR}" >"${BUILD_LOG}" 2>&1; then
    echo "ERROR: container build failed; full log:" >&2
    tail -40 "${BUILD_LOG}" >&2
    exit 1
fi
grep -E "^(Step|Successfully|  LD |  CC |  Built|  WARNING|---)" "${BUILD_LOG}" | head -40 || true

echo ">>> Extracting built modules..."
CONTAINER_ID=$("${CE}" create minikube-modules-builder)
# Reap the extract container even when cp fails: under set -e the rm below
# never ran, leaking a stopped container per failed extraction.
trap '"${CE}" rm -f "${CONTAINER_ID}" >/dev/null 2>&1 || true' EXIT
"${CE}" cp "${CONTAINER_ID}:/out/." "${BUILD_DIR}/modules/"
"${CE}" rm -f "${CONTAINER_ID}" >/dev/null
trap - EXIT
trap 'rm -rf "${BUILD_DIR}"' EXIT

echo "    Modules extracted:"
ls -la "${BUILD_DIR}/modules/"*.ko 2>/dev/null || { echo "ERROR: No modules built." >&2; exit 1; }

echo ">>> Deploying modules to minikube nodes..."
NODES=$(minikube -p "${PROFILE}" node list 2>/dev/null | awk '{print $1}' | tr -d '\r')

for node in ${NODES}; do
    echo "    Deploying to ${node}..."
    MOD_DIR="/lib/modules/${KVER}/extra"
    minikube -p "${PROFILE}" ssh -n "${node}" -- "sudo mkdir -p ${MOD_DIR}"

    # Copy all built modules to the node.
    for ko_file in "${BUILD_DIR}"/modules/*.ko; do
        ko_name=$(basename "${ko_file}")
        minikube -p "${PROFILE}" cp "${ko_file}" "${node}:${MOD_DIR}/${ko_name}"
    done

    # Load modules in dependency order. Skip already-loaded modules.
    for ko_name in "${INSMOD_ORDER[@]}"; do
        mod_name="${ko_name%.ko}"
        if minikube -p "${PROFILE}" ssh -n "${node}" -- "lsmod | grep -q ^${mod_name}" 2>/dev/null; then
            echo "      ${mod_name} already loaded"
            continue
        fi
        if [[ -f "${BUILD_DIR}/modules/${ko_name}" ]]; then
            if minikube -p "${PROFILE}" ssh -n "${node}" -- "sudo insmod ${MOD_DIR}/${ko_name}" 2>/dev/null; then
                echo "      ${mod_name} loaded"
            else
                # Fatal: e2e.sh treats a zero exit as "module available" and
                # then fails much later with a tc "sch_plug is not available"
                # error. A wrong-arch module lands here (insmod ENOEXEC).
                echo "ERROR: ${mod_name} failed to load on ${node}." >&2
                echo "       Usually unmet dependencies or a module built for" >&2
                echo "       the wrong architecture (${KARCH})." >&2
                exit 1
            fi
        fi
    done
done

echo ">>> Done. Modules available on all minikube nodes: ${MODULE_GROUPS[*]}"
