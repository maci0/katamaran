#!/usr/bin/env bash
# test.sh: Smoke tests for the katamaran project.
#
# Validates:
#   1. Go source compiles cleanly (go vet + gofmt + go build)
#   2. Binary prints usage and exits non-zero when invoked without flags
#   3. Binary rejects source mode when required flags are missing (with specific error)
#   4. Binary rejects dest mode with nonexistent QMP socket (with socket path in error)
#   5. Binary validates --shared-storage flag combinations
#   6. Binary rejects unexpected positional arguments
#   7. Binary rejects invalid --mode values with specific error message
#   8. Empty mode prints "Usage" message
#   9. --help flag exits 0 and prints flag descriptions for all flags
#  10. Binary rejects invalid IP addresses for --dest-ip and --vm-ip
#  11. Binary rejects single-missing-flag combinations (--dest-ip only, --vm-ip only)
#  12. Binary validates IPv6 addresses (valid and invalid)
#  13. Binary validates --tunnel-mode flag (valid values and rejection of invalid)
#  14. Binary validates --downtime bounds (rejects negative and zero values)
#  15. Binary rejects cross-family IP combinations (IPv4 dest + IPv6 vm and vice versa)
#  16. Binary normalizes IPv4-mapped IPv6 addresses (::ffff:10.0.0.1 treated as IPv4)
#  17. migrate.sh --help exits successfully
#  18. migrate.sh rejects missing required arguments
#  19. migrate.sh rejects invalid --tunnel-mode values
#  20. migrate.sh validates --tap format (rejects spaces)
#  21. migrate.sh fails when the destination job wait fails
#  22. migrate.sh waits for each job's full activeDeadlineSeconds
#  23. Shell scripts have valid syntax (bash -n)
#  24. e2e.sh TCG QEMU wrappers are POSIX sh (node-side, busybox) and rewrite args
#  25. e2e.sh gates --storage nfs on amd64 (pinned NFS image is amd64-only)
#  26. Required project files exist
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
readonly PROJECT_ROOT
cd "${SCRIPT_DIR}"

if [[ "$(uname -s)" != Linux ]]; then
    echo "Error: smoke tests require Linux. On macOS, run them inside a Linux VM."
    exit 1
fi

if command -v go &>/dev/null; then
    GO_CMD="go"
else
    echo "Error: Go not found. Install the version pinned by GO_PIN in the Makefile (see docs/TESTING.md)."
    exit 1
fi
readonly GO_CMD

# Mirror `make check-go`: the gate pins one exact compiler (GO_PIN in the
# Makefile, also the Dockerfile golang: tags) because go.mod's `go` is only
# a floor and two hosts satisfying it produce different binaries. Smoke
# runs the same vet/build as `make check`, so it must fail loud on a
# version mismatch too instead of passing on a compiler `make check`
# rejects -- that divergence is exactly how a contributor ends up with a
# green smoke run and a red gate.
GO_PIN="$(sed -n 's/^GO_PIN[[:space:]]*[:?]*=[[:space:]]*//p' "${PROJECT_ROOT}/Makefile" | head -n 1)"
GO_VERSION="$("${GO_CMD}" env GOVERSION 2>/dev/null | sed 's/^go//')"
if [[ -z "${GO_PIN}" ]]; then
    echo "Error: could not read GO_PIN from ${PROJECT_ROOT}/Makefile." >&2
    exit 1
fi
if [[ "${GO_VERSION}" != "${GO_PIN}" ]]; then
    echo "Error: go version mismatch: PATH has go${GO_VERSION:-unknown}, the build pins go${GO_PIN} (GO_PIN in the Makefile; golang:${GO_PIN} in the Dockerfiles)." >&2
    echo "  install go${GO_PIN} exactly, or run \`make doctor\` for every pinned tool at once (see docs/TESTING.md)." >&2
    exit 1
fi

PASS=0
FAIL=0
# Skipped checks print in the summary, never silent: a check that did not
# run must say so or a green smoke run certifies work nobody did. Today
# every branch fails loud instead of skipping, so this prints 0; a future
# conditional check must increment it (and print a SKIP line with its
# reason) rather than letting a missing prerequisite pass invisibly.
SKIP=0
TEST_DIR="$(mktemp -d "${TMPDIR:-/tmp}/katamaran-smoke.XXXXXX")"
readonly TEST_DIR
trap 'rm -rf "${TEST_DIR}"' EXIT
readonly BINARY="${TEST_DIR}/katamaran"

pass() { echo "  PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "  FAIL: $1"; FAIL=$((FAIL + 1)); }

echo "=== katamaran smoke tests ==="
echo ""

# --- 1. Go source quality ---
# Go commands must run from the module root (PROJECT_ROOT).
echo "--- Go source ---"

# Mirror the Makefile vet target exactly (composites whitelist off, and
# the same GOFLAGS=/GOENV=off/GOWORK=off/GOEXPERIMENT=/GOROOT=/GO111MODULE=/
# GOFIPS140= env pins, so a smoke pass cannot certify a tree `make vet`
# rejects -- or one a hostile host env would vet differently -- when the
# two gates disagree).
if (cd "${PROJECT_ROOT}" && GOFLAGS='' GOENV=off GOWORK=off GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local GOEXPERIMENT='' GOROOT='' GO111MODULE='' GOFIPS140='' "${GO_CMD}" vet -composites.whitelist=false -stdversion=true ./...); then
    pass "go vet reports no issues"
else
    fail "go vet found issues"
fi

# gofmt check: all tracked Go source files should already be formatted.
# Use git ls-files (the same file set as the Makefile's vet target) rather
# than a find over cmd/ and internal/, so a Go file added outside those
# trees cannot silently escape this check. An unreadable file list or a
# gofmt that cannot run must fail, not pass on empty output.
GOFMT_CMD="$(dirname "${GO_CMD}")/gofmt"
if [[ ! -x "${GOFMT_CMD}" ]]; then
    GOFMT_CMD="gofmt"
fi
readonly GOFMT_CMD
GO_FILES="$(cd "${PROJECT_ROOT}" && git ls-files '*.go')"
if [[ -z "${GO_FILES}" ]]; then
    fail "gofmt check found no tracked Go files (git ls-files returned empty)"
elif GOFMT_DIFF="$(cd "${PROJECT_ROOT}" && printf '%s\n' "${GO_FILES}" | xargs "${GOFMT_CMD}" -s -l 2>/dev/null)"; then
    if [[ -z "${GOFMT_DIFF}" ]]; then
        pass "gofmt reports no formatting issues"
    else
        fail "gofmt found formatting issues in: ${GOFMT_DIFF}"
    fi
else
    fail "gofmt failed to run over the tracked Go files"
fi

# The Makefile owns the build flags and always writes to bin/, so build
# there and move the result into the scratch dir. Building by hand here
# would let the smoke tests drift from what CI actually compiles.
if make -C "${PROJECT_ROOT}" build && mv "${PROJECT_ROOT}/bin/katamaran" "${BINARY}"; then
    pass "go build succeeds"
else
    fail "go build failed; binary behavior tests cannot run"
    exit 1
fi

# --- 2. Binary behavior ---
echo "--- Binary behavior ---"

if [[ -x "${BINARY}" ]]; then
    # No flags → should print usage and exit 1
    if "${BINARY}" 2>/dev/null; then
        fail "binary should exit non-zero without flags"
    else
        pass "binary exits non-zero without flags"
    fi

    # Source mode without required flags → should exit non-zero
    if "${BINARY}" --mode source 2>/dev/null; then
        fail "source mode should require --dest-ip and --vm-ip"
    else
        pass "source mode rejects missing required flags"
    fi

    # Source mode missing flags → error should mention --dest-ip and --vm-ip
    SOURCE_ERR=$("${BINARY}" --mode source 2>&1 || true)
    if grep -q -- "--dest-ip" <<< "${SOURCE_ERR}" && grep -q -- "--vm-ip" <<< "${SOURCE_ERR}"; then
        pass "source mode error mentions --dest-ip and --vm-ip"
    else
        fail "source mode error should mention --dest-ip and --vm-ip"
    fi

    # Dest mode with bad QMP path → should exit non-zero
    if "${BINARY}" --mode dest --qmp /nonexistent/qmp.sock 2>/dev/null; then
        fail "dest mode should fail with bad QMP socket"
    else
        pass "dest mode fails with nonexistent QMP socket"
    fi

    # Dest mode QMP error → should mention the socket path in stderr
    DEST_ERR=$("${BINARY}" --mode dest --qmp /nonexistent/qmp.sock 2>&1 || true)
    if grep -q "/nonexistent/qmp.sock" <<< "${DEST_ERR}"; then
        pass "dest mode QMP error mentions socket path"
    else
        fail "dest mode QMP error should mention socket path"
    fi

    # Source mode with --shared-storage but missing required flags → should exit non-zero
    if "${BINARY}" --mode source --shared-storage 2>/dev/null; then
        fail "source --shared-storage should still require --dest-ip and --vm-ip"
    else
        pass "source --shared-storage rejects missing required flags"
    fi

    # Dest mode with --shared-storage and bad QMP → should exit non-zero (but not crash)
    if "${BINARY}" --mode dest --shared-storage --qmp /nonexistent/qmp.sock 2>/dev/null; then
        fail "dest --shared-storage should fail with bad QMP socket"
    else
        pass "dest --shared-storage fails with nonexistent QMP socket"
    fi

    # Unexpected positional arguments → should exit non-zero
    if "${BINARY}" --mode dest foo bar 2>/dev/null; then
        fail "binary should reject unexpected positional arguments"
    else
        pass "binary rejects unexpected positional arguments"
    fi

    # Invalid mode value → should exit non-zero
    if "${BINARY}" --mode invalid 2>/dev/null; then
        fail "binary should reject invalid --mode value"
    else
        pass "binary rejects invalid --mode value"
    fi

    # Invalid mode → should mention the invalid value in stderr
    INVALID_ERR=$("${BINARY}" --mode bogus 2>&1 || true)
    if grep -q "invalid --mode" <<< "${INVALID_ERR}"; then
        pass "invalid mode error message includes 'invalid mode'"
    else
        fail "invalid mode error message should include 'invalid mode'"
    fi

    # Empty mode → should print "Usage" in stderr
    EMPTY_ERR=$("${BINARY}" 2>&1 || true)
    if grep -q "Usage" <<< "${EMPTY_ERR}"; then
        pass "empty mode prints Usage message"
    else
        fail "empty mode should print Usage message"
    fi

    # --help flag → should exit 0 and print flag descriptions for all flags
    if "${BINARY}" --help >/dev/null 2>&1; then
        pass "--help exits with code 0"
    else
        fail "--help should exit with code 0"
    fi

    HELP_OUT=$("${BINARY}" --help 2>&1)
    if grep -q -- "--mode" <<< "${HELP_OUT}"; then
        pass "--help output includes --mode flag description"
    else
        fail "--help output should include --mode flag description"
    fi

    for flag_name in dest-ip vm-ip pod-name pod-namespace qmp tap tap-netns dest-pod-name dest-pod-namespace drive-id shared-storage tunnel-mode downtime auto-downtime auto-downtime-floor-ms emit-cmdline-to replay-cmdline multifd-channels log-format log-level; do
        if grep -q -- "--${flag_name}" <<< "${HELP_OUT}"; then
            pass "--help output includes --${flag_name} flag"
        else
            fail "--help output should include --${flag_name} flag"
        fi
    done

    # Invalid --dest-ip → should exit non-zero with specific error
    if "${BINARY}" --mode source --dest-ip "not-an-ip" --vm-ip 10.0.0.1 2>/dev/null; then
        fail "source mode should reject invalid --dest-ip"
    else
        pass "source mode rejects invalid --dest-ip"
    fi

    DESTIP_ERR=$("${BINARY}" --mode source --dest-ip "not-an-ip" --vm-ip 10.0.0.1 2>&1 || true)
    if grep -q "invalid --dest-ip" <<< "${DESTIP_ERR}"; then
        pass "invalid --dest-ip error mentions the flag name"
    else
        fail "invalid --dest-ip error should mention the flag name"
    fi

    # Invalid --vm-ip → should exit non-zero with specific error
    if "${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip "bogus" 2>/dev/null; then
        fail "source mode should reject invalid --vm-ip"
    else
        pass "source mode rejects invalid --vm-ip"
    fi

    VMIP_ERR=$("${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip "bogus" 2>&1 || true)
    if grep -q "invalid --vm-ip" <<< "${VMIP_ERR}"; then
        pass "invalid --vm-ip error mentions the flag name"
    else
        fail "invalid --vm-ip error should mention the flag name"
    fi

    # Valid IPs should pass validation (fail later at QMP connect, not at validation)
    VALID_ERR=$("${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip 10.244.1.15 2>&1 || true)
    if grep -q "invalid" <<< "${VALID_ERR}"; then
        fail "valid IPs should not trigger validation errors"
    else
        pass "valid IPs pass validation (fails at QMP connect as expected)"
    fi

    # Single missing flag: only --dest-ip provided → should exit non-zero
    if "${BINARY}" --mode source --dest-ip 10.0.0.1 2>/dev/null; then
        fail "source mode should reject when only --dest-ip is provided"
    else
        pass "source mode rejects missing --vm-ip when --dest-ip is set"
    fi

    # Single missing flag: only --vm-ip provided → should exit non-zero
    if "${BINARY}" --mode source --vm-ip 10.244.1.15 2>/dev/null; then
        fail "source mode should reject when only --vm-ip is provided"
    else
        pass "source mode rejects missing --dest-ip when --vm-ip is set"
    fi

    # Valid IPv6 addresses should pass validation (fail later at QMP connect)
    VALID6_ERR=$("${BINARY}" --mode source --dest-ip fd00::1 --vm-ip fd00::2 2>&1 || true)
    if grep -q "invalid" <<< "${VALID6_ERR}"; then
        fail "valid IPv6 addresses should not trigger validation errors"
    else
        pass "valid IPv6 addresses pass validation"
    fi

    # Invalid IPv6 --dest-ip → should exit non-zero
    if "${BINARY}" --mode source --dest-ip "::gg" --vm-ip fd00::1 2>/dev/null; then
        fail "source mode should reject invalid IPv6 --dest-ip"
    else
        pass "source mode rejects invalid IPv6 --dest-ip"
    fi

    # Invalid IPv6 --vm-ip → should exit non-zero
    if "${BINARY}" --mode source --dest-ip fd00::1 --vm-ip "::gg" 2>/dev/null; then
        fail "source mode should reject invalid IPv6 --vm-ip"
    else
        pass "source mode rejects invalid IPv6 --vm-ip"
    fi

    # --tunnel-mode ipip → should pass validation (fail later at QMP connect)
    TUNIPIP_ERR=$("${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip 10.244.1.15 --tunnel-mode ipip 2>&1 || true)
    if grep -q "invalid --tunnel-mode" <<< "${TUNIPIP_ERR}"; then
        fail "--tunnel-mode ipip should be accepted"
    else
        pass "--tunnel-mode ipip passes validation"
    fi

    # --tunnel-mode gre → should pass validation (fail later at QMP connect)
    TUNGRE_ERR=$("${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip 10.244.1.15 --tunnel-mode gre 2>&1 || true)
    if grep -q "invalid --tunnel-mode" <<< "${TUNGRE_ERR}"; then
        fail "--tunnel-mode gre should be accepted"
    else
        pass "--tunnel-mode gre passes validation"
    fi

    # Invalid --tunnel-mode → should exit non-zero
    if "${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip 10.244.1.15 --tunnel-mode vxlan 2>/dev/null; then
        fail "source mode should reject invalid --tunnel-mode"
    else
        pass "source mode rejects invalid --tunnel-mode"
    fi

    # Invalid --tunnel-mode → error should mention the flag name
    TUNBAD_ERR=$("${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip 10.244.1.15 --tunnel-mode bogus 2>&1 || true)
    if grep -q "invalid --tunnel-mode" <<< "${TUNBAD_ERR}"; then
        pass "invalid --tunnel-mode error mentions the flag name"
    else
        fail "invalid --tunnel-mode error should mention the flag name"
    fi

    # Invalid --downtime (negative) → should exit non-zero
    if "${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip 10.244.1.15 --downtime -1 2>/dev/null; then
        fail "source mode should reject negative --downtime"
    else
        pass "source mode rejects negative --downtime"
    fi

    # Invalid --downtime (zero) → should exit non-zero
    if "${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip 10.244.1.15 --downtime 0 2>/dev/null; then
        fail "source mode should reject zero --downtime"
    else
        pass "source mode rejects zero --downtime"
    fi

    # Cross-family: IPv4 dest + IPv6 vm → should exit non-zero
    if "${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip fd00::1 2>/dev/null; then
        fail "source mode should reject cross-family IPs (IPv4 dest + IPv6 vm)"
    else
        pass "source mode rejects cross-family IPs (IPv4 dest + IPv6 vm)"
    fi

    # Cross-family: IPv6 dest + IPv4 vm → should exit non-zero
    if "${BINARY}" --mode source --dest-ip fd00::1 --vm-ip 10.0.0.1 2>/dev/null; then
        fail "source mode should reject cross-family IPs (IPv6 dest + IPv4 vm)"
    else
        pass "source mode rejects cross-family IPs (IPv6 dest + IPv4 vm)"
    fi

    # Cross-family error → should mention "address family"
    XFAM_ERR=$("${BINARY}" --mode source --dest-ip 10.0.0.1 --vm-ip fd00::1 2>&1 || true)
    if grep -q "address family" <<< "${XFAM_ERR}"; then
        pass "cross-family error mentions 'address family'"
    else
        fail "cross-family error should mention 'address family'"
    fi

    # IPv4-mapped IPv6 address (::ffff:10.0.0.1) should be treated as IPv4
    # and pass validation when paired with a plain IPv4 address.
    V4MAP_ERR=$("${BINARY}" --mode source --dest-ip "::ffff:10.0.0.1" --vm-ip 10.244.1.15 2>&1 || true)
    if grep -q "address family" <<< "${V4MAP_ERR}"; then
        fail "IPv4-mapped ::ffff:10.0.0.1 should be treated as IPv4 (not rejected as cross-family)"
    else
        pass "IPv4-mapped ::ffff:10.0.0.1 is normalized to IPv4"
    fi
else
    fail "binary not found or not executable"
fi

HOTPLUG_BINARY="${PROJECT_ROOT}/bin/qmp-hotplug-disk"
if (cd "${PROJECT_ROOT}" && make build-qmp-hotplug-disk) >/dev/null 2>&1 && [[ -x "${HOTPLUG_BINARY}" ]]; then
    for help_flag in --help -h; do
        HOTPLUG_RC=0
        "${HOTPLUG_BINARY}" "${help_flag}" \
            >"${TEST_DIR}/hotplug.stdout" 2>"${TEST_DIR}/hotplug.stderr" || HOTPLUG_RC=$?
        if [[ ${HOTPLUG_RC} -eq 0 && ! -s "${TEST_DIR}/hotplug.stderr" ]] && \
            grep -q '<qmp-socket> <disk-image>' "${TEST_DIR}/hotplug.stdout"; then
            pass "qmp-hotplug-disk ${help_flag} prints help on stdout and exits 0"
        else
            fail "qmp-hotplug-disk ${help_flag} should print help on stdout and exit 0"
        fi
    done
    for arg_count in 0 1 3; do
        HOTPLUG_ARGS=()
        for ((i = 0; i < arg_count; i++)); do
            HOTPLUG_ARGS+=(unused)
        done
        HOTPLUG_RC=0
        "${HOTPLUG_BINARY}" "${HOTPLUG_ARGS[@]}" \
            >"${TEST_DIR}/hotplug.stdout" 2>"${TEST_DIR}/hotplug.stderr" || HOTPLUG_RC=$?
        if [[ ${HOTPLUG_RC} -eq 2 && ! -s "${TEST_DIR}/hotplug.stdout" ]] && \
            grep -q '<qmp-socket> <disk-image>' "${TEST_DIR}/hotplug.stderr"; then
            pass "qmp-hotplug-disk rejects ${arg_count} arguments with usage on stderr and exit 2"
        else
            fail "qmp-hotplug-disk should reject ${arg_count} arguments with usage on stderr and exit 2"
        fi
    done
else
    fail "qmp-hotplug-disk binary not built"
fi

MIGRATE_SCRIPT="${PROJECT_ROOT}/deploy/migrate.sh"
if [[ -x "${MIGRATE_SCRIPT}" ]]; then
    if "${MIGRATE_SCRIPT}" --help >/dev/null 2>&1; then
        pass "migrate.sh --help exits successfully"
    else
        fail "migrate.sh --help should exit successfully"
    fi

    MISSING_ERR=$("${MIGRATE_SCRIPT}" 2>&1 || true)
    if grep -q "missing required flag" <<< "${MISSING_ERR}"; then
        pass "migrate.sh rejects missing required arguments"
    else
        fail "migrate.sh should reject missing required arguments"
    fi

    BAD_TUN_ERR=$("${MIGRATE_SCRIPT}" --source-node a --dest-node b --tap tap0 --qmp-source /tmp/sock1 --qmp-dest /tmp/sock2 --dest-ip 10.0.0.2 --vm-ip 10.244.0.9 --image katamaran:dev --tunnel-mode bogus 2>&1 || true)
    if grep -q -- "invalid --tunnel-mode" <<< "${BAD_TUN_ERR}"; then
        pass "migrate.sh rejects invalid --tunnel-mode"
    else
        fail "migrate.sh should reject invalid --tunnel-mode"
    fi

    BAD_TAP_ERR=$("${MIGRATE_SCRIPT}" --source-node a --dest-node b --tap "tap 0" --qmp-source /tmp/sock1 --qmp-dest /tmp/sock2 --dest-ip 10.0.0.2 --vm-ip 10.244.0.9 --image katamaran:dev 2>&1 || true)
    if grep -q -- "--tap must be a single interface name" <<< "${BAD_TAP_ERR}"; then
        pass "migrate.sh validates --tap format"
    else
        fail "migrate.sh should validate --tap format"
    fi

    # Bash [[ -gt ]] wraps past 2^63: 9223372036854775808 compared <= 60000
    # and reached the Go binary, which rejects it late (or wraps elsewhere).
    BAD_DT_ERR=$("${MIGRATE_SCRIPT}" --source-node a --dest-node b --tap tap0 --qmp-source /tmp/sock1 --qmp-dest /tmp/sock2 --dest-ip 10.0.0.2 --vm-ip 10.244.0.9 --image katamaran:dev --downtime 9223372036854775808 2>&1 || true)
    if grep -q -- "--downtime must be between 1 and 60000" <<< "${BAD_DT_ERR}"; then
        pass "migrate.sh rejects overflowing --downtime"
    else
        fail "migrate.sh should reject overflowing --downtime"
    fi

    BAD_MF_ERR=$("${MIGRATE_SCRIPT}" --source-node a --dest-node b --tap tap0 --qmp-source /tmp/sock1 --qmp-dest /tmp/sock2 --dest-ip 10.0.0.2 --vm-ip 10.244.0.9 --image katamaran:dev --multifd-channels 9223372036854775808 2>&1 || true)
    if grep -q -- "--multifd-channels must be between 0 and 255" <<< "${BAD_MF_ERR}"; then
        pass "migrate.sh rejects overflowing --multifd-channels"
    else
        fail "migrate.sh should reject overflowing --multifd-channels"
    fi

    # A failed destination-job wait after a successful source wait must not
    # surface exit 0: scripts consuming migrate.sh would see a broken
    # migration as success and skip their own failure handling.
    SHIM_DIR="$(mktemp -d "${TMPDIR:-/tmp}/migrate-shim.XXXXXX")"
    # The shim records every kubectl invocation, answers the readiness
    # probes deploy_dest_job polls, and drains stdin on `apply -f -`
    # (a kubectl that exits without reading leaves envsubst killed by
    # SIGPIPE, which pipefail turns into a false failure before the waits
    # under test are ever reached).
    cat > "${SHIM_DIR}/kubectl" <<'EOF'
#!/usr/bin/env bash
echo "$*" >> "${SHIM_KUBECTL_LOG}"
case "$*" in
    *"-f -"*)  cat >/dev/null ;;
    *"get pod"*) echo "pod/x Running" ;;
    *"logs job/"*) echo "Waiting for QEMU RESUME" ;;
esac
case "$*" in
    *"--for=condition=complete job/katamaran-dest-"*)
        [[ -n "${SHIM_FAIL_DEST_WAIT:-}" ]] && exit 1 ;;
esac
exit 0
EOF
    cat > "${SHIM_DIR}/envsubst" <<'EOF'
#!/usr/bin/env bash
cat
EOF
    chmod +x "${SHIM_DIR}/kubectl" "${SHIM_DIR}/envsubst"
    SHIM_KUBECTL_LOG="$(mktemp "${TMPDIR:-/tmp}/migrate-shim-log.XXXXXX")"
    export SHIM_KUBECTL_LOG

    # A failed destination-job wait after a successful source wait must not
    # surface exit 0: scripts consuming migrate.sh would see a broken
    # migration as success and skip their own failure handling.
    DEST_FAIL_LOG="$(mktemp "${TMPDIR:-/tmp}/migrate-destfail.XXXXXX")"
    DEST_FAIL_RC=0
    SHIM_FAIL_DEST_WAIT=1 PATH="${SHIM_DIR}:${PATH}" KATAMARAN_KEEP_JOBS=true \
        "${MIGRATE_SCRIPT}" --source-node a --dest-node b --tap tap0 \
        --qmp-source /tmp/sock1 --qmp-dest /tmp/s2 --dest-ip 10.0.0.2 \
        --vm-ip 10.244.0.9 --image katamaran:dev > "${DEST_FAIL_LOG}" 2>&1 || DEST_FAIL_RC=$?
    if [[ ${DEST_FAIL_RC} -ne 0 ]] && ! grep -q "Migration completed successfully" "${DEST_FAIL_LOG}"; then
        pass "migrate.sh fails when destination job wait fails"
    else
        fail "migrate.sh should fail when destination job wait fails"
    fi
    rm -f "${DEST_FAIL_LOG}"

    # The Job waits must not undercut the Job's own activeDeadlineSeconds:
    # a hard-coded short wait made migrate.sh report failure and tear the
    # migration down while a multi-hour storage sync was still running.
    JOB_DEADLINE="$(sed -n 's/^[[:space:]]*activeDeadlineSeconds:[[:space:]]*\([0-9][0-9]*\).*/\1/p' \
        "${PROJECT_ROOT}/internal/orchestrator/templates/job-source.yaml")"
    WAIT_OK=1
    for JOB in source dest; do
        grep -q -- "--for=condition=complete job/katamaran-${JOB}-default --timeout=${JOB_DEADLINE}s" \
            "${SHIM_KUBECTL_LOG}" || WAIT_OK=0
    done
    if [[ ${WAIT_OK} -eq 1 ]]; then
        pass "migrate.sh waits for each job's full activeDeadlineSeconds (${JOB_DEADLINE}s)"
    else
        fail "migrate.sh should wait ${JOB_DEADLINE}s for both jobs, got: $(grep -o -- '--timeout=[0-9]*s' "${SHIM_KUBECTL_LOG}" | tr '\n' ' ')"
    fi
    rm -rf "${SHIM_DIR}" "${SHIM_KUBECTL_LOG}"
    unset SHIM_KUBECTL_LOG
else
    fail "deploy/migrate.sh not found or not executable"
fi

# --- 3. Shell script syntax ---
echo "--- Shell scripts ---"

# Glob rather than a hardcoded list so a script added later is covered
# without editing this loop. The glob is already sorted, so the output
# order does not depend on readdir order.
while IFS= read -r script; do
    name="$(basename "${script}")"
    if bash -n "${script}"; then
        pass "${name} has valid syntax"
    else
        fail "${name} has syntax errors"
    fi
done < <(printf '%s\n' "${SCRIPT_DIR}"/*.sh "${PROJECT_ROOT}/deploy/migrate.sh" | sort)

# The TCG wrappers e2e.sh generates are installed as the QEMU binary on the
# node and executed there. Kind nodes are Alpine (busybox sh, no bash), so
# bash arrays/${arg//...} in the wrapper fail at VM boot, not at authoring
# time -- extract both heredocs and run them under sh against a stub .real.
echo "--- e2e.sh TCG wrapper (POSIX sh) ---"
WRAPPER_DIR="$(mktemp -d "${TMPDIR:-/tmp}/katamaran-wrapper.XXXXXX")"
# shellcheck disable=SC2016
# (stub body is literal text for the wrapper's sh, not this script)
printf '#!/bin/sh\ni=1; for a in "$@"; do echo "arg$i=$a"; i=$((i+1)); done\n' > "${WRAPPER_DIR}/qemu.real"
chmod +x "${WRAPPER_DIR}/qemu.real"
WRAPPER_COUNT=0
while IFS= read -r start; do
    WRAPPER_COUNT=$((WRAPPER_COUNT + 1))
    sed -n "$((start + 1)),/^EOF$/p" "${SCRIPT_DIR}/e2e.sh" | sed '$d' > "${WRAPPER_DIR}/qemu"
    chmod +x "${WRAPPER_DIR}/qemu"
    if sh -n "${WRAPPER_DIR}/qemu" 2>/dev/null \
        && grep -q '^#!/bin/sh' "${WRAPPER_DIR}/qemu" \
        && [[ "$(sh "${WRAPPER_DIR}/qemu" -machine virt,accel=kvm,gic-version=host -cpu host 2>/dev/null)" == *"arg2=virt,accel=tcg"* ]]; then
        pass "e2e.sh TCG wrapper #${WRAPPER_COUNT} runs under sh and rewrites accel=kvm"
    else
        fail "e2e.sh TCG wrapper #${WRAPPER_COUNT} is not POSIX sh or does not rewrite accel=kvm"
    fi
done < <(grep -n 'TCG_WRAPPER}" <<' "${SCRIPT_DIR}/e2e.sh" | cut -d: -f1)
if [[ ${WRAPPER_COUNT} -ne 2 ]]; then
    fail "expected 2 TCG wrappers in e2e.sh (arm64 + x86_64), found ${WRAPPER_COUNT}"
fi
rm -rf "${WRAPPER_DIR}"

# The pinned NFS server image is linux/amd64-only (see the image comment
# in scripts/manifests/nfs-server.yaml), while the runtime claim covers
# arm64 too, so the harness must fail fast on arm64 instead of applying
# it and surfacing an ImagePullBackOff at `kubectl wait`. This pins the
# gate: the predicate is lib.sh's is_amd64 (both uname spellings), and
# the gate sits inside the --storage nfs block before the apply. A live
# arm64 cluster run is the only stronger proof; this runs everywhere.
echo "--- e2e.sh --storage nfs arch gate ---"
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib.sh"
if is_amd64 "x86_64" && is_amd64 "amd64" && ! is_amd64 "aarch64" && ! is_amd64 "arm64"; then
    pass "is_amd64 accepts x86_64/amd64 and rejects aarch64/arm64"
else
    fail "is_amd64 spelling handling regressed (see lib.sh)"
fi
# shellcheck disable=SC2016
NFS_GATE_LINE="$(grep -n 'is_amd64 "${NODE_ARCH}"' "${SCRIPT_DIR}/e2e.sh" | head -n 1 | cut -d: -f1)"
# The storage block after the NODE_ARCH capture (line ~547), not the
# teardown umount check at the top of the file.
NFS_BLOCK_LINE="$(grep -n 'STORAGE}" == "nfs"' "${SCRIPT_DIR}/e2e.sh" | tail -n +2 | head -n 1 | cut -d: -f1)"
# The envsubst apply line, not the gate comment naming the manifest.
NFS_APPLY_LINE="$(grep -n 'envsubst.*nfs-server.yaml' "${SCRIPT_DIR}/e2e.sh" | head -n 1 | cut -d: -f1)"
if [[ -n "${NFS_GATE_LINE}" && -n "${NFS_BLOCK_LINE}" && -n "${NFS_APPLY_LINE}" \
    && "${NFS_BLOCK_LINE}" -lt "${NFS_GATE_LINE}" && "${NFS_GATE_LINE}" -lt "${NFS_APPLY_LINE}" ]] \
    && sed -n "$((NFS_GATE_LINE + 1))p" "${SCRIPT_DIR}/e2e.sh" | grep -q 'linux/amd64-only'; then
    pass "e2e.sh gates --storage nfs on is_amd64 NODE_ARCH before applying the amd64-only NFS image"
else
    fail "e2e.sh --storage nfs arch gate missing or misplaced (block=${NFS_BLOCK_LINE:-?} gate=${NFS_GATE_LINE:-?} apply=${NFS_APPLY_LINE:-?})"
fi

# --- 4. Required files ---
echo "--- Required files ---"

for file in "${PROJECT_ROOT}/go.mod" "${PROJECT_ROOT}/cmd/katamaran/main.go" "${PROJECT_ROOT}/Makefile" "${PROJECT_ROOT}/README.md" "${PROJECT_ROOT}/docs/INSTALL.md" "${PROJECT_ROOT}/docs/USAGE.md" "${PROJECT_ROOT}/docs/TESTING.md" "${PROJECT_ROOT}/docs/STORIES.md" "${PROJECT_ROOT}/Dockerfile" "${PROJECT_ROOT}/deploy/daemonset.yaml" "${PROJECT_ROOT}/internal/orchestrator/templates/job-dest.yaml" "${PROJECT_ROOT}/internal/orchestrator/templates/job-source.yaml" "${PROJECT_ROOT}/deploy/migrate.sh" "${PROJECT_ROOT}/deploy/job-rbac.yaml" "${PROJECT_ROOT}/deploy/metrics-services.yaml" "${PROJECT_ROOT}/scripts/manifests/kind-config-nocni.yaml"; do
    basename="$(basename "${file}")"
    if [[ -f "${file}" ]]; then
        pass "${basename} exists"
    else
        fail "${basename} missing"
    fi
done

# --- Summary ---
echo ""
echo "=== Results: ${PASS} passed, ${FAIL} failed, ${SKIP} skipped ==="

if [[ ${FAIL} -gt 0 ]]; then
    exit 1
fi
exit 0
