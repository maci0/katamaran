#!/usr/bin/env bash
# scripts/lib.sh: Shared utility functions for katamaran scripts.
#
# Source this file after setting SCRIPT_DIR and PROJECT_ROOT.
# Functions that access cluster nodes (node_exec, node_cp_to) require:
#   PROVIDER: 'minikube' or 'kind'
#   PROFILE:  minikube profile name or kind cluster name
#   SUDO:     'sudo' or '' (empty for kind)
#   CE:       container engine, 'podman' or 'docker'

# --- Argument helpers ---

# need_arg checks that a flag has a non-empty value following it.
# Usage: need_arg "$1" "${2:-}"
need_arg() {
    if [[ $# -lt 2 || -z "$2" || "$2" == --* ]]; then
        echo "Error: $1 requires a value" >&2
        exit 2
    fi
}

# int_in_range reports whether $1 (decimal digits only; callers regex-check
# first) is <= $2, without bash arithmetic: [[ -gt ]] parses operands as
# int64 and wraps past 2^63, so 9223372036854775808 compared "not greater"
# than 60000 and slipped past the bound, and a leading zero parses as
# octal. Strip leading zeros, then compare by length, then lexicographically
# (equal-length digit strings order numerically).
# Usage: int_in_range "$value" "$max"
int_in_range() {
    local v="$1" max="$2"
    while [[ "$v" == 0?* ]]; do v="${v#0}"; done
    if [[ ${#v} -gt ${#max} ]]; then
        return 1
    fi
    if [[ ${#v} -eq ${#max} && "$v" > "$max" ]]; then
        return 1
    fi
    return 0
}

# --- Output helpers ---

if [[ -z "${NO_COLOR:-}" && -t 1 ]]; then
    stdout_blue=$'\033[1;34m'
    stdout_green=$'\033[1;32m'
    stdout_yellow=$'\033[1;33m'
    stdout_reset=$'\033[0m'
else
    stdout_blue=""
    stdout_green=""
    stdout_yellow=""
    stdout_reset=""
fi

if [[ -z "${NO_COLOR:-}" && -t 2 ]]; then
    stderr_red=$'\033[1;31m'
    stderr_reset=$'\033[0m'
else
    stderr_red=""
    stderr_reset=""
fi

log()     { printf "\n%s>>> %s%s\n" "$stdout_blue" "$1" "$stdout_reset"; }
success() { printf "%s  PASS: %s%s\n" "$stdout_green" "$1" "$stdout_reset"; }
warn()    { printf "%s  WARN: %s%s\n" "$stdout_yellow" "$1" "$stdout_reset"; }
error()   { printf "%s  ERROR: %s%s\n" "$stderr_red" "$1" "$stderr_reset" >&2; }

# sha256_file prints the bare lowercase hex sha256 of a file, portable
# across GNU (sha256sum) and BSD/macOS (shasum -a 256) hosts: the e2e
# host may be macOS while the code it hashes is verified before apply.
sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | cut -d' ' -f1
    else
        shasum -a 256 "$1" | cut -d' ' -f1
    fi
}

# is_arm64 reports whether a `uname -m` string names the arm64 target the
# release images ship. Linux prints "aarch64"; Darwin and some kind node
# images print "arm64". Callers that compared only "aarch64" silently took
# the x86_64 path on the other spelling.
is_arm64() {
    [[ "$1" == "aarch64" || "$1" == "arm64" ]]
}

# is_amd64 reports whether a `uname -m` string names the amd64 target.
# Linux prints "x86_64"; some node/toolchain spellings print "amd64".
# Callers that assigned the amd64 ISO/qemu only on "x86_64" silently
# skipped it (or errored unsupported) on the other spelling.
is_amd64() {
    [[ "$1" == "x86_64" || "$1" == "amd64" ]]
}

# make_sparse_file <node> <path> creates/truncates <path> to 64MiB on
# <node> via node_exec, sizing it sparsely. `truncate` is
# util-linux/coreutils and absent from busybox (kind nodes are
# Alpine/busybox), so fall back to POSIX `dd`: seek to the last byte
# and write one byte (seek=67108863, bs=1, count=1 yields a 64MiB
# sparse file with one byte of zeros at the end). Prefers truncate
# when present so minikube hosts keep their current behavior. The
# sudo prefix is ${SUDO} in scope at the call site; pass it through
# node_exec's command string like every other call.
make_sparse_file() {
    local node="$1" path="$2"
    if node_exec "${node}" "command -v truncate >/dev/null 2>&1"; then
        node_exec "${node}" "${SUDO} truncate -s 64M ${path}"
    else
        node_exec "${node}" "${SUDO} dd if=/dev/zero of=${path} bs=1 count=1 seek=67108863 2>/dev/null"
    fi
}

# node_nohup_bg starts a background daemon on a node detached from the
# exec/ssh session, via the node's POSIX sh. Callers must not use
# `bash -c` here: kindest/node is Alpine (busybox sh, no bash unless
# kata-deploy adds it) and node_exec for kind already runs `sh -c`.
# The command string is POSIX (nohup + redirects + & only).
# Usage: node_nohup_bg <node> <command-with-redirects>
node_nohup_bg() {
    local node="$1"
    local cmd="$2"
    node_exec "${node}" "${SUDO} sh -c \"nohup ${cmd} &\""
}

# --- Provider-aware remote execution ---

# node_exec runs a command on a cluster node.
# Minikube: uses 'minikube ssh' with profile and strips carriage returns.
# Kind: uses container exec (podman/docker).
node_exec() {
    local node="$1"
    shift
    if [[ "${PROVIDER}" == "minikube" ]]; then
        # Pipe through tr to strip carriage returns added by minikube's PTY.
        minikube -p "${PROFILE}" ssh -n "$node" -- "$*" | tr -d '\r'
    else
        # sh, not bash: kindest/node is Alpine (musl + busybox sh, no bash
        # unless kata-deploy adds it). Every command node_exec is handed
        # is POSIX sh or a single simple command, so sh -c is sufficient
        # and works on both GNU/Linux and Alpine kind nodes.
        "${CE}" exec "$node" sh -c "$*"
    fi
}

# node_cp_to copies a local file to a cluster node.
node_cp_to() {
    local node="$1"
    local src="$2"
    local dst="$3"
    if [[ "${PROVIDER}" == "minikube" ]]; then
        minikube -p "${PROFILE}" cp "${src}" "${node}:${dst}"
    else
        "${CE}" cp "${src}" "${node}:${dst}"
    fi
}
