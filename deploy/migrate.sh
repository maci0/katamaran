#!/usr/bin/env bash
# deploy/migrate.sh: Orchestration wrapper for katamaran Job-based migration.
#
# Usage:
#   ./deploy/migrate.sh \
#     --source-node <name> \
#     --dest-node <name> \
#     --dest-ip <ip> \
#     --image <image:tag> \
#     [--tap <iface>] \
#     [--tap-netns <path>] \
#     [--qmp-source <path> --qmp-dest <path> --vm-ip <ip>] \
#     [--pod-name <name> --pod-namespace <ns>] \
#     [--dest-pod-name <name> --dest-pod-namespace <ns>] \
#     [--replay-cmdline] \
#     [--shared-storage] \
#     [--tunnel-mode ipip|gre|none] \
#     [--downtime <ms>] \
#     [--auto-downtime] \
#     [--auto-downtime-floor-ms <ms>] \
#     [--multifd-channels <n>] \
#     [--cni-convergence-delay <seconds>] \
#     [--log-level debug|info|warn|warning|error] \
#     [--log-format text|json] \
#     [--context <kubectl-context>] \
#     [--help]
#
# Exit codes: 0 migration completed, 1 runtime error, 2 argument error.
# Run with --help for the full flag list.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Default values
SHARED_STORAGE=false
TUNNEL_MODE="ipip"
DOWNTIME="25"
AUTO_DOWNTIME=false
AUTO_DOWNTIME_FLOOR_MS=""
MULTIFD_CHANNELS="4"
CNI_CONVERGENCE_DELAY=""
DOWNTIME_SET=false
KUBECTL_CONTEXT=""
LOG_LEVEL=""
LOG_FORMAT=""
MIG_SUCCESS=false
SOURCE_NODE=""
DEST_NODE=""
TAP_IFACE=""
TAP_NETNS=""
QMP_SOURCE=""
QMP_DEST=""
DEST_IP=""
VM_IP=""
IMAGE_REF=""
POD_NAME=""
POD_NAMESPACE=""
DEST_POD_NAME=""
DEST_POD_NAMESPACE=""
REPLAY_CMDLINE=false
# Shared per-migration filename for the captured source QEMU cmdline. Both
# the source and dest jobs mount /tmp/katamaran-cmdlines as a hostPath; the
# orchestrator (this script) shuttles the file between the source and dest
# nodes via kubectl cp.
CMDLINE_HOST_DIR="/tmp/katamaran-cmdlines"
CMDLINE_FILENAME=""
export KATAMARAN_MIGRATION_ID="${KATAMARAN_MIGRATION_ID:-}"
# JOB_SUFFIX disambiguates Job names so multiple concurrent migrations
# don't collide. The Native orchestrator uses the migration ID itself;
# this shell harness only ever runs one migration at a time so a stable
# "default" suffix keeps the job names predictable for the kubectl wait /
# logs / delete invocations below.
export JOB_SUFFIX="${JOB_SUFFIX:-default}"
SOURCE_JOB_NAME="katamaran-source-${JOB_SUFFIX}"
DEST_JOB_NAME="katamaran-dest-${JOB_SUFFIX}"
# Wait budget for the kubectl waits below. The Jobs' activeDeadlineSeconds is
# the ceiling Kubernetes itself enforces, so waiting longer than that only
# delays reporting a Job Kubernetes has already killed. Read it from the
# shared template rather than repeating the number here: the previous
# hard-coded 600s undercut a budget the templates set to 4h (2h storage
# sync + 1h RAM migration + CNI convergence), so any migration slower than
# ten minutes was declared failed while its Job was still running, and the
# EXIT trap then tore the migration down.
JOB_TEMPLATE_DIR="${SCRIPT_DIR}/../internal/orchestrator/templates"
read_active_deadline() {
    sed -n 's/^[[:space:]]*activeDeadlineSeconds:[[:space:]]*\([0-9][0-9]*\).*/\1/p' "$1"
}
JOB_ACTIVE_DEADLINE_SECONDS="$(read_active_deadline "${JOB_TEMPLATE_DIR}/job-source.yaml")"
DEST_ACTIVE_DEADLINE_SECONDS="$(read_active_deadline "${JOB_TEMPLATE_DIR}/job-dest.yaml")"
if [[ -z "${JOB_ACTIVE_DEADLINE_SECONDS}" || "${JOB_ACTIVE_DEADLINE_SECONDS}" != "${DEST_ACTIVE_DEADLINE_SECONDS}" ]]; then
    echo "Error: source and dest Job templates must declare the same activeDeadlineSeconds (got '${JOB_ACTIVE_DEADLINE_SECONDS}' and '${DEST_ACTIVE_DEADLINE_SECONDS}')" >&2
    exit 1
fi
# Track --replay-cmdline staging resources so the EXIT trap can clean them
# up even on early-exit error paths (kubectl wait/cp failures otherwise leak
# a privileged stager pod into kube-system).
STAGER_POD=""
LOCAL_CMDLINE_TMP=""

usage() {
    local code="${1:-1}"
    local fd=2
    [[ "$code" -eq 0 ]] && fd=1
    {
        echo "Usage: $0 [options]"
        echo ""
        echo "Required flags (all modes):"
        echo "  --source-node <name>    Name of the source K8s node"
        echo "  --dest-node <name>      Name of the destination K8s node"
        echo "  --dest-ip <ip>          IP address of the destination (must be reachable from source QEMU)"
        echo "  --image <image>         Katamaran container image to use"
        echo ""
        echo "Required flags (explicit source mode; omit when using --pod-name/--pod-namespace):"
        echo "  --tap <iface>           Destination tap interface for zero-drop buffering (use 'none' to skip)"
        echo "  --qmp-source <path>     Path to QMP socket on source node"
        echo "  --qmp-dest <path>       Path to QMP socket on destination node"
        echo "  --vm-ip <ip>            IP address of the VM (pod IP)"
        echo ""
        echo "Optional flags:"
        echo "  --tap-netns <path>      Network namespace path for tap interface (e.g. /proc/PID/ns/net)"
        echo "  --pod-name <name>       Source pod name (alternative to explicit qmp/vm-ip/tap)"
        echo "  --pod-namespace <ns>    Source pod namespace"
        echo "  --dest-pod-name <name>  Destination pod name (resolves dest sandbox QMP socket)"
        echo "  --dest-pod-namespace <ns>  Destination pod namespace"
        echo "  --replay-cmdline        Capture source QEMU cmdline and replay it on dest with -incoming defer"
        echo "                          (required when dest pod is an empty pause container with no live VM)"
        echo "  --shared-storage        Enable shared storage mode"
        echo "  --tunnel-mode <mode>    Tunnel encapsulation: ipip, gre, or none (default: ipip)"
        echo "  --downtime <ms>         Max allowed downtime in milliseconds, 1-60000 (default: 25)"
        echo "  --auto-downtime         Auto-calculate downtime based on RTT (overrides --downtime)"
        echo "  --auto-downtime-floor-ms <ms>"
        echo "                          Lower bound + overhead for auto-downtime in ms (default: 25)"
        echo "  --multifd-channels <n>  Parallel TCP channels for RAM migration (default: 4, 0 to disable, max 255)"
        echo "  --cni-convergence-delay <s>  Post-cutover CNI convergence wait in seconds, 0-600 (default: built-in 5s)"
        echo "  --log-level <level>     Log level for katamaran: debug, info, warn, warning, error"
        echo "  --log-format <fmt>      Log output format for katamaran: text or json"
        echo "  --context <context>     Kubectl context to use"
        echo ""
        echo "Other:"
        echo "  --help, -h              Show this help message"
        echo ""
        echo "Exit codes:"
        echo "  0   Migration completed successfully"
        echo "  1   Runtime error (kubectl or envsubst missing, job did not become ready, a job wait failed)"
        echo "  2   Argument or configuration error"
        echo ""
        echo "Environment variables:"
        echo "  KATAMARAN_KEEP_JOBS=true   Keep migration jobs after completion (skip cleanup)"
        echo ""
        echo "Example:"
        echo "  $0 \\"
        echo "    --source-node node1 --dest-node node2 \\"
        echo "    --tap tap0_kata --qmp-source /run/vc/vm/ID/extra-monitor.sock \\"
        echo "    --qmp-dest /run/vc/vm/ID/extra-monitor.sock \\"
        echo "    --dest-ip 10.0.0.2 --vm-ip 10.244.1.5 \\"
        echo "    --image localhost/katamaran:dev"
    } >&"$fd"
    exit "$code"
}

need_arg() {
    if [[ $# -lt 2 || -z "$2" || "$2" == --* ]]; then
        echo "Error: $1 requires a value" >&2
        usage 2
    fi
}

# int_in_range reports whether $1 (decimal digits only; callers regex-check
# first) is <= $2, without bash arithmetic: [[ -gt ]] parses operands as
# int64 and wraps past 2^63, so 9223372036854775808 compared "not greater"
# than 60000 and slipped past the bound, and a leading zero parses as
# octal. Strip leading zeros, then compare by length, then lexicographically
# (equal-length digit strings order numerically). Keep in sync with
# scripts/lib.sh.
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

while [[ $# -gt 0 ]]; do
    case "$1" in
        --source-node) need_arg "$1" "${2:-}"; SOURCE_NODE="$2"; shift 2 ;;
        --dest-node) need_arg "$1" "${2:-}"; DEST_NODE="$2"; shift 2 ;;
        --tap) need_arg "$1" "${2:-}"; TAP_IFACE="$2"; shift 2 ;;
        --tap-netns) need_arg "$1" "${2:-}"; TAP_NETNS="$2"; shift 2 ;;
        --qmp-source) need_arg "$1" "${2:-}"; QMP_SOURCE="$2"; shift 2 ;;
        --qmp-dest) need_arg "$1" "${2:-}"; QMP_DEST="$2"; shift 2 ;;
        --dest-ip) need_arg "$1" "${2:-}"; DEST_IP="$2"; shift 2 ;;
        --vm-ip) need_arg "$1" "${2:-}"; VM_IP="$2"; shift 2 ;;
        --image) need_arg "$1" "${2:-}"; IMAGE_REF="$2"; shift 2 ;;
        --pod-name) need_arg "$1" "${2:-}"; POD_NAME="$2"; shift 2 ;;
        --pod-namespace) need_arg "$1" "${2:-}"; POD_NAMESPACE="$2"; shift 2 ;;
        --dest-pod-name) need_arg "$1" "${2:-}"; DEST_POD_NAME="$2"; shift 2 ;;
        --dest-pod-namespace) need_arg "$1" "${2:-}"; DEST_POD_NAMESPACE="$2"; shift 2 ;;
        --replay-cmdline) REPLAY_CMDLINE=true; shift ;;
        --shared-storage) SHARED_STORAGE=true; shift ;;
        --auto-downtime) AUTO_DOWNTIME=true; shift ;;
        --auto-downtime-floor-ms) need_arg "$1" "${2:-}"; AUTO_DOWNTIME_FLOOR_MS="$2"; shift 2 ;;
        --tunnel-mode) need_arg "$1" "${2:-}"; TUNNEL_MODE="$2"; shift 2 ;;
        --downtime) need_arg "$1" "${2:-}"; DOWNTIME="$2"; DOWNTIME_SET=true; shift 2 ;;
        --multifd-channels) need_arg "$1" "${2:-}"; MULTIFD_CHANNELS="$2"; shift 2 ;;
        --cni-convergence-delay) need_arg "$1" "${2:-}"; CNI_CONVERGENCE_DELAY="$2"; shift 2 ;;
        --log-level) need_arg "$1" "${2:-}"; LOG_LEVEL="$2"; shift 2 ;;
        --log-format) need_arg "$1" "${2:-}"; LOG_FORMAT="$2"; shift 2 ;;
        --context) need_arg "$1" "${2:-}"; KUBECTL_CONTEXT="$2"; shift 2 ;;
        --help|-h|help) usage 0 ;;
        *) echo "Error: unknown option: $1" >&2; usage 2 ;;
    esac
done

# In pod mode, default --qmp-dest to a well-known path on the destination node;
# the dest container will create the parent directory for the QEMU socket.
if [[ -z "$QMP_DEST" && -n "$POD_NAME" ]]; then
    QMP_DEST="/run/vc/vm/katamaran-dest/qmp.sock"
fi

if [[ -n "$POD_NAME" && -z "$POD_NAMESPACE" || -z "$POD_NAME" && -n "$POD_NAMESPACE" ]]; then
    echo "Error: --pod-name and --pod-namespace must be supplied together" >&2
    usage 2
fi

if [[ -n "$DEST_POD_NAME" && -z "$DEST_POD_NAMESPACE" || -z "$DEST_POD_NAME" && -n "$DEST_POD_NAMESPACE" ]]; then
    echo "Error: --dest-pod-name and --dest-pod-namespace must be supplied together" >&2
    usage 2
fi

missing_args=()
[[ -z "$SOURCE_NODE" ]] && missing_args+=(--source-node)
[[ -z "$DEST_NODE" ]] && missing_args+=(--dest-node)
[[ -z "$QMP_DEST" ]] && missing_args+=(--qmp-dest)
[[ -z "$DEST_IP" ]] && missing_args+=(--dest-ip)
[[ -z "$IMAGE_REF" ]] && missing_args+=(--image)
if [[ -z "$POD_NAME" ]]; then
    # Legacy mode: explicit source values are required.
    [[ -z "$TAP_IFACE" ]] && missing_args+=(--tap)
    [[ -z "$QMP_SOURCE" ]] && missing_args+=(--qmp-source)
    [[ -z "$VM_IP" ]] && missing_args+=(--vm-ip)
fi
if [[ ${#missing_args[@]} -gt 0 ]]; then
    echo "Error: missing required flag(s): ${missing_args[*]}" >&2
    usage 2
fi

if [[ "$TAP_IFACE" == "none" ]]; then
    TAP_IFACE=""
fi

# Normalize enum flags for case-insensitive matching (aligned with katamaran binary).
# LC_ALL=C pins tr to byte folding: under a non-C locale [:upper:] may map
# non-ASCII letters (e.g. Turkish İ), diverging from the Go AsciiLower fold.
TUNNEL_MODE=$(echo "${TUNNEL_MODE}" | LC_ALL=C tr '[:upper:]' '[:lower:]')
LOG_LEVEL=$(echo "${LOG_LEVEL}" | LC_ALL=C tr '[:upper:]' '[:lower:]')
LOG_FORMAT=$(echo "${LOG_FORMAT}" | LC_ALL=C tr '[:upper:]' '[:lower:]')

if [[ "$TUNNEL_MODE" != "ipip" && "$TUNNEL_MODE" != "gre" && "$TUNNEL_MODE" != "none" ]]; then
    echo "Error: invalid --tunnel-mode '$TUNNEL_MODE' (valid: ipip, gre, none)" >&2
    exit 2
fi

if [[ "$TAP_IFACE" == *[[:space:]]* ]]; then
    echo "Error: --tap must be a single interface name without spaces" >&2
    exit 2
fi

if [[ ! "$DOWNTIME" =~ ^[1-9][0-9]*$ ]]; then
    echo "Error: --downtime must be a positive integer, got '$DOWNTIME'" >&2
    exit 2
fi

if ! int_in_range "$DOWNTIME" 60000; then
    echo "Error: --downtime must be between 1 and 60000, got '$DOWNTIME'" >&2
    exit 2
fi

if [[ -n "$AUTO_DOWNTIME_FLOOR_MS" && ! "$AUTO_DOWNTIME_FLOOR_MS" =~ ^[0-9]+$ ]]; then
    echo "Error: --auto-downtime-floor-ms must be a non-negative integer, got '$AUTO_DOWNTIME_FLOOR_MS'" >&2
    exit 2
fi

if [[ -n "$AUTO_DOWNTIME_FLOOR_MS" ]] && ! int_in_range "$AUTO_DOWNTIME_FLOOR_MS" 60000; then
    echo "Error: --auto-downtime-floor-ms must be between 0 and 60000, got '$AUTO_DOWNTIME_FLOOR_MS'" >&2
    exit 2
fi

if [[ ! "$MULTIFD_CHANNELS" =~ ^[0-9]+$ ]]; then
    echo "Error: --multifd-channels must be a non-negative integer, got '$MULTIFD_CHANNELS'" >&2
    exit 2
fi

if ! int_in_range "$MULTIFD_CHANNELS" 255; then
    echo "Error: --multifd-channels must be between 0 and 255, got '$MULTIFD_CHANNELS'" >&2
    exit 2
fi

if [[ -n "$CNI_CONVERGENCE_DELAY" && ! "$CNI_CONVERGENCE_DELAY" =~ ^[0-9]+$ ]]; then
    echo "Error: --cni-convergence-delay must be a non-negative integer (seconds), got '$CNI_CONVERGENCE_DELAY'" >&2
    exit 2
fi

if [[ -n "$CNI_CONVERGENCE_DELAY" ]] && ! int_in_range "$CNI_CONVERGENCE_DELAY" 600; then
    echo "Error: --cni-convergence-delay must be between 0 and 600, got '$CNI_CONVERGENCE_DELAY'" >&2
    exit 2
fi

if [[ -n "$LOG_LEVEL" && "$LOG_LEVEL" != "debug" && "$LOG_LEVEL" != "info" && "$LOG_LEVEL" != "warn" && "$LOG_LEVEL" != "warning" && "$LOG_LEVEL" != "error" ]]; then
    echo "Error: invalid --log-level '$LOG_LEVEL' (valid: debug, info, warn, warning, error)" >&2
    exit 2
fi

if [[ -n "$LOG_FORMAT" && "$LOG_FORMAT" != "text" && "$LOG_FORMAT" != "json" ]]; then
    echo "Error: invalid --log-format '$LOG_FORMAT' (valid: text, json)" >&2
    exit 2
fi

# Reject shell metacharacters in values that will be interpolated into
# job YAML via envsubst → /bin/sh -c.  Defence-in-depth: the dashboard
# already validates these, but migrate.sh can also be called directly.
shell_safe_re='^[a-zA-Z0-9_./:@=-]+$'
arg_label() {
    case "$1" in
        IMAGE_REF) echo "--image" ;;
        TAP_IFACE) echo "--tap" ;;
        KUBECTL_CONTEXT) echo "--context" ;;
        KATAMARAN_MIGRATION_ID|JOB_SUFFIX) echo "$1" ;;
        *) local flag_name; flag_name=$(echo "$1" | LC_ALL=C tr '[:upper:]' '[:lower:]'); echo "--${flag_name//_/-}" ;;
    esac
}
for var_name in SOURCE_NODE DEST_NODE TAP_IFACE TAP_NETNS QMP_SOURCE QMP_DEST DEST_IP VM_IP IMAGE_REF KUBECTL_CONTEXT POD_NAME POD_NAMESPACE DEST_POD_NAME DEST_POD_NAMESPACE KATAMARAN_MIGRATION_ID JOB_SUFFIX; do
    val="${!var_name}"
    if [[ -n "$val" && ! "$val" =~ $shell_safe_re ]]; then
        echo "Error: $(arg_label "$var_name") contains invalid characters" >&2
        exit 2
    fi
    # A leading '-' is shell-safe but flag-shaped: in ${EXTRA_ARGS}
    # expansion it becomes a new katamaran flag (e.g. --tap -evil or
    # --tap --qmp=/etc/x), the same injection ValidateSafeArgValue
    # rejects in the orchestrator.
    if [[ -n "$val" && "$val" == -* ]]; then
        echo "Error: $(arg_label "$var_name") must not start with '-'" >&2
        exit 2
    fi
done

for cmd in kubectl envsubst; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        echo "Error: required command not found: $cmd" >&2
        exit 1
    fi
done

KUBECTL=(kubectl)
if [[ -n "$KUBECTL_CONTEXT" ]]; then
    KUBECTL+=(--context "$KUBECTL_CONTEXT")
fi

DEST_EXTRA_ARGS="--multifd-channels $MULTIFD_CHANNELS"
if [[ "$SHARED_STORAGE" == "true" ]]; then
    DEST_EXTRA_ARGS="$DEST_EXTRA_ARGS --shared-storage"
fi
if [[ -n "$LOG_LEVEL" ]]; then
    DEST_EXTRA_ARGS="$DEST_EXTRA_ARGS --log-level $LOG_LEVEL"
fi
if [[ -n "$LOG_FORMAT" ]]; then
    DEST_EXTRA_ARGS="$DEST_EXTRA_ARGS --log-format $LOG_FORMAT"
fi

SRC_EXTRA_ARGS="$DEST_EXTRA_ARGS --tunnel-mode $TUNNEL_MODE"

# Append dest pod-picker flags after SRC_EXTRA_ARGS is forked off DEST_EXTRA_ARGS,
# so they only land on the dest job (the source job has its own --pod-name flow).
if [[ -n "$DEST_POD_NAME" ]]; then
    DEST_EXTRA_ARGS="$DEST_EXTRA_ARGS --dest-pod-name $DEST_POD_NAME --dest-pod-namespace $DEST_POD_NAMESPACE"
fi

if [[ "$DOWNTIME_SET" == "true" ]]; then
    SRC_EXTRA_ARGS="$SRC_EXTRA_ARGS --downtime $DOWNTIME"
fi
if [[ -n "$CNI_CONVERGENCE_DELAY" ]]; then
    SRC_EXTRA_ARGS="$SRC_EXTRA_ARGS --cni-convergence-delay ${CNI_CONVERGENCE_DELAY}s"
fi
if [[ "$AUTO_DOWNTIME" == "true" ]]; then
    SRC_EXTRA_ARGS="$SRC_EXTRA_ARGS --auto-downtime"
    if [[ -n "$AUTO_DOWNTIME_FLOOR_MS" ]]; then
        SRC_EXTRA_ARGS="$SRC_EXTRA_ARGS --auto-downtime-floor-ms $AUTO_DOWNTIME_FLOOR_MS"
    fi
elif [[ -n "$AUTO_DOWNTIME_FLOOR_MS" ]]; then
    echo "Warning: --auto-downtime-floor-ms is ignored without --auto-downtime" >&2
fi
if [[ -n "$POD_NAME" ]]; then
    # Pod mode: source job's resolver derives qmp/vm-ip/tap from the pod spec.
    SRC_EXTRA_ARGS="$SRC_EXTRA_ARGS --pod-name $POD_NAME --pod-namespace $POD_NAMESPACE"
else
    # Legacy mode: pass explicit qmp/vm-ip/tap through EXTRA_ARGS so the source
    # container command (which no longer hardcodes them) receives them.
    SRC_EXTRA_ARGS="$SRC_EXTRA_ARGS --qmp $QMP_SOURCE --vm-ip $VM_IP"
    if [[ -n "$TAP_IFACE" ]]; then
        SRC_EXTRA_ARGS="$SRC_EXTRA_ARGS --tap $TAP_IFACE"
        if [[ -n "$TAP_NETNS" ]]; then
            SRC_EXTRA_ARGS="$SRC_EXTRA_ARGS --tap-netns $TAP_NETNS"
        fi
    fi
fi

# When --replay-cmdline is set, both jobs need to know where the captured
# cmdline file lives. Source writes it; dest reads it. Both mount the same
# hostPath dir on their respective nodes (declared in
# internal/orchestrator/templates/job-*.yaml); this script kubectl-cps the
# file from source pod to dest pod between the two job startups.
if [[ "$REPLAY_CMDLINE" == "true" ]]; then
    if [[ -z "$POD_NAME" ]]; then
        echo "Error: --replay-cmdline requires --pod-name (the source QEMU PID is resolved from the pod)" >&2
        usage 2
    fi
    if [[ -z "${KATAMARAN_MIGRATION_ID:-}" ]]; then
        # Generate a stable filename per migration so concurrent runs don't
        # clobber each other's cmdline files on the shared hostPath dir.
        KATAMARAN_MIGRATION_ID="m$(date +%s)-$$-$(date +%N 2>/dev/null || echo $$)"
        export KATAMARAN_MIGRATION_ID
    fi
    CMDLINE_FILENAME="cmdline-${KATAMARAN_MIGRATION_ID}.txt"
    CMDLINE_PATH="${CMDLINE_HOST_DIR}/${CMDLINE_FILENAME}"
    SRC_EXTRA_ARGS="$SRC_EXTRA_ARGS --emit-cmdline-to ${CMDLINE_PATH}"
    DEST_EXTRA_ARGS="$DEST_EXTRA_ARGS --replay-cmdline ${CMDLINE_PATH}"
fi

# Cleanup trap
cleanup() {
    # Always tear down the cmdline-staging sandbox + tmp file regardless of
    # KATAMARAN_KEEP_JOBS; they are scaffolding, not part of the migration
    # debug surface.
    if [[ -n "$STAGER_POD" ]]; then
        "${KUBECTL[@]}" -n kube-system delete pod "$STAGER_POD" --ignore-not-found --force --grace-period=0 >/dev/null 2>&1 || true
    fi
    if [[ -n "$LOCAL_CMDLINE_TMP" ]]; then
        rm -f "$LOCAL_CMDLINE_TMP"
    fi
    if [[ "${KATAMARAN_KEEP_JOBS:-}" == "true" ]]; then
        echo ">>> KATAMARAN_KEEP_JOBS set, keeping migration jobs."
        return
    fi
    if [[ "$MIG_SUCCESS" == "true" ]]; then
        echo ">>> Cleaning up migration jobs..."
        "${KUBECTL[@]}" -n kube-system delete job "${DEST_JOB_NAME}" "${SOURCE_JOB_NAME}" --ignore-not-found 2>/dev/null || true
    else
        echo ">>> Migration failed; keeping jobs for forensic debugging."
    fi
}
trap cleanup EXIT

# reap_finished_jobs removes leftover Jobs for this JOB_SUFFIX so the apply
# below can submit fresh ones: a Job's pod template is immutable, so kubectl
# apply cannot replace a Job that already exists. Only Jobs that have reached
# a terminal condition are removed. A Job that is still running belongs to a
# migration in progress, and deleting it would abort that migration, so a
# re-run that collides with a live one stops here instead. Re-running after a
# finished migration converges: its Jobs are terminal, so they are reaped and
# the new migration starts.
reap_finished_jobs() {
    local job existing terminal
    for job in "${DEST_JOB_NAME}" "${SOURCE_JOB_NAME}"; do
        existing="$("${KUBECTL[@]}" -n kube-system get job "$job" --ignore-not-found -o name 2>/dev/null || true)"
        if [[ -z "$existing" ]]; then
            continue
        fi
        # Mirrors orchestrator.TerminalJobCondition: a Complete or Failed
        # condition whose status is True. A condition present but not True
        # means the Job is still running.
        terminal="$("${KUBECTL[@]}" -n kube-system get job "$job" \
            -o jsonpath='{.status.conditions[?(@.type=="Failed" && @.status=="True")].status}{.status.conditions[?(@.type=="Succeeded" && @.status=="True")].status}' \
            2>/dev/null || true)"
        if [[ -z "$terminal" ]]; then
            echo "Error: job ${job} exists and has not finished." >&2
            echo "A migration using JOB_SUFFIX=${JOB_SUFFIX} is still running; deleting it would abort that migration." >&2
            echo "Wait for it to finish, or re-run with a distinct JOB_SUFFIX." >&2
            exit 1
        fi
        echo ">>> Removing finished job ${job} left by a previous run..."
        "${KUBECTL[@]}" -n kube-system delete job "$job" --ignore-not-found
    done
}

dump_debug() {
    echo ""
    echo "=== DESTINATION LOGS ==="
    "${KUBECTL[@]}" -n kube-system logs "job/${DEST_JOB_NAME}" || true
    echo ""
    echo "=== SOURCE LOGS ==="
    "${KUBECTL[@]}" -n kube-system logs "job/${SOURCE_JOB_NAME}" || true
    echo ""
    echo "=== DESTINATION DESCRIBE ==="
    "${KUBECTL[@]}" -n kube-system describe "job/${DEST_JOB_NAME}" || true
    echo ""
    echo "=== SOURCE DESCRIBE ==="
    "${KUBECTL[@]}" -n kube-system describe "job/${SOURCE_JOB_NAME}" || true
}

echo ">>> Preparing migration..."
reap_finished_jobs

# Build dest-job EXTRA_ARGS once. In replay-cmdline mode we still set --tap
# below so the dest can install the sch_plug qdisc on its own tap0_kata
# (created by the spawned QEMU); the dest binary tolerates a missing iface.
if [[ -n "${TAP_IFACE}" ]]; then
    DEST_EXTRA_ARGS_FULL="${DEST_EXTRA_ARGS} --tap ${TAP_IFACE}"
    if [[ -n "${TAP_NETNS}" ]]; then
        DEST_EXTRA_ARGS_FULL="${DEST_EXTRA_ARGS_FULL} --tap-netns ${TAP_NETNS}"
    fi
else
    DEST_EXTRA_ARGS_FULL="${DEST_EXTRA_ARGS}"
fi

deploy_dest_job() {
    echo ">>> Deploying destination job on $DEST_NODE..."
    export NODE_NAME="$DEST_NODE"
    export QMP_SOCKET="$QMP_DEST"
    export IMAGE="$IMAGE_REF"
    export EXTRA_ARGS="$DEST_EXTRA_ARGS_FULL"
    # Single quotes are intentional: envsubst only substitutes listed vars.
    # shellcheck disable=SC2016
    envsubst '$NODE_NAME $QMP_SOCKET $IMAGE $EXTRA_ARGS $KATAMARAN_MIGRATION_ID $JOB_SUFFIX' < "${SCRIPT_DIR}/../internal/orchestrator/templates/job-dest.yaml" | "${KUBECTL[@]}" apply -f -

    echo ">>> Waiting for destination pod to appear..."
    for ((i = 0; i < 30; i++)); do
        if "${KUBECTL[@]}" -n kube-system get pod -l "job-name=${DEST_JOB_NAME}" --no-headers 2>/dev/null | grep -q .; then
            break
        fi
        sleep 2
    done
    echo ">>> Waiting for destination pod to be ready..."
    "${KUBECTL[@]}" -n kube-system wait --for=condition=Ready pod -l "job-name=${DEST_JOB_NAME}" --timeout=120s

    echo ">>> Waiting for destination service loop to become ready..."
    ready=0
    for ((i = 0; i < 60; i++)); do
        if "${KUBECTL[@]}" -n kube-system logs "job/${DEST_JOB_NAME}" 2>/dev/null | grep -q "Waiting for QEMU RESUME"; then
            ready=1
            break
        fi
        sleep 2
    done
    if [[ "$ready" -ne 1 ]]; then
        echo "Error: destination did not reach ready state in time." >&2
        dump_debug
        exit 1
    fi
}

deploy_source_job() {
    echo ">>> Deploying source job on $SOURCE_NODE..."
    export NODE_NAME="$SOURCE_NODE"
    export QMP_SOCKET="$QMP_SOURCE"
    export IMAGE="$IMAGE_REF"
    export DEST_IP="$DEST_IP"
    export VM_IP="$VM_IP"
    export EXTRA_ARGS="$SRC_EXTRA_ARGS"
    # Single quotes are intentional: envsubst only substitutes listed vars.
    # shellcheck disable=SC2016
    envsubst '$NODE_NAME $QMP_SOCKET $IMAGE $DEST_IP $VM_IP $EXTRA_ARGS $KATAMARAN_MIGRATION_ID $JOB_SUFFIX' < "${SCRIPT_DIR}/../internal/orchestrator/templates/job-source.yaml" | "${KUBECTL[@]}" apply -f -
}

# ship_cmdline_to_dest copies the captured QEMU cmdline file from the source
# pod's hostPath mount to the dest node's hostPath mount via a temporary
# sandbox pod on the dest node. Required only in --replay-cmdline mode; the
# dest job itself can't be used as the kubectl-cp target because it hasn't
# been deployed yet (the dest job needs the cmdline file to start QEMU).
ship_cmdline_to_dest() {
    local src_pod
    LOCAL_CMDLINE_TMP="$(mktemp "${TMPDIR:-/tmp}/katamaran-cmdline.XXXXXX")"

    echo ">>> Waiting for source job to capture QEMU cmdline..."
    src_pod=""
    for ((i = 0; i < 60; i++)); do
        src_pod="$("${KUBECTL[@]}" -n kube-system get pod -l "job-name=${SOURCE_JOB_NAME}" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
        if [[ -n "$src_pod" ]] && "${KUBECTL[@]}" -n kube-system logs "$src_pod" 2>/dev/null | grep -q "KATAMARAN_CMDLINE_AT="; then
            break
        fi
        sleep 2
    done
    if [[ -z "$src_pod" ]] || ! "${KUBECTL[@]}" -n kube-system logs "$src_pod" 2>/dev/null | grep -q "KATAMARAN_CMDLINE_AT="; then
        echo "Error: source job never emitted KATAMARAN_CMDLINE_AT marker." >&2
        dump_debug
        exit 1
    fi

    echo ">>> Copying cmdline file from source pod $src_pod to local tmp..."
    "${KUBECTL[@]}" -n kube-system cp "$src_pod:${CMDLINE_PATH}" "$LOCAL_CMDLINE_TMP"
    if [[ ! -s "$LOCAL_CMDLINE_TMP" ]]; then
        echo "Error: cmdline file from source pod is empty." >&2
        exit 1
    fi

    echo ">>> Pre-staging cmdline file on dest node $DEST_NODE..."
    # Use a one-shot sandbox pod on the dest node to drop the file into the
    # dest hostPath dir before we start the dest katamaran job. Tracked in
    # STAGER_POD so the EXIT trap can reap it even if the apply/wait/cp
    # below fails partway through.
    STAGER_POD="katamaran-cmdline-stager-${KATAMARAN_MIGRATION_ID}"
    "${KUBECTL[@]}" -n kube-system delete pod "$STAGER_POD" --ignore-not-found --force --grace-period=0 2>/dev/null || true
    cat <<EOF | "${KUBECTL[@]}" apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: ${STAGER_POD}
  namespace: kube-system
  labels:
    app: katamaran-cmdline-stager
    app.kubernetes.io/name: katamaran
    app.kubernetes.io/version: v0.9.0
    app.kubernetes.io/component: cmdline-stager
    app.kubernetes.io/part-of: katamaran
    app.kubernetes.io/managed-by: kubectl
spec:
  nodeName: ${DEST_NODE}
  restartPolicy: Never
  automountServiceAccountToken: false
  # Image ships no USER (root by design); pin the floor so kubelet runs
  # it non-root. The stager only writes the cmdline hostPath dir.
  securityContext:
    runAsNonRoot: true
    runAsUser: 1000
    runAsGroup: 1000
    seccompProfile:
      type: RuntimeDefault
  containers:
  - name: stager
    image: ${IMAGE_REF}
    imagePullPolicy: IfNotPresent
    command: ["/bin/sh", "-c", "sleep 60"]
    resources:
      requests:
        cpu: 1m
        memory: 8Mi
      limits:
        cpu: 50m
        memory: 32Mi
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      runAsNonRoot: true
      runAsUser: 1000
      runAsGroup: 1000
      capabilities:
        drop: ["ALL"]
      seccompProfile:
        type: RuntimeDefault
    volumeMounts:
    - name: cmdline-dir
      mountPath: ${CMDLINE_HOST_DIR}
  volumes:
  - name: cmdline-dir
    hostPath:
      path: ${CMDLINE_HOST_DIR}
      type: DirectoryOrCreate
EOF
    "${KUBECTL[@]}" -n kube-system wait --for=condition=Ready "pod/${STAGER_POD}" --timeout=120s
    "${KUBECTL[@]}" -n kube-system cp "$LOCAL_CMDLINE_TMP" "${STAGER_POD}:${CMDLINE_PATH}"
    # Best-effort early teardown; the EXIT trap will reap on failure.
    "${KUBECTL[@]}" -n kube-system delete pod "$STAGER_POD" --ignore-not-found --force --grace-period=0 2>/dev/null || true
    STAGER_POD=""
    rm -f "$LOCAL_CMDLINE_TMP"
    LOCAL_CMDLINE_TMP=""
    echo ">>> Cmdline file staged at ${DEST_NODE}:${CMDLINE_PATH}"
}

if [[ "$REPLAY_CMDLINE" == "true" ]]; then
    # Source-first ordering: source captures and emits cmdline, then waits a
    # fixed replay window. We ship the file and start dest so QEMU's incoming
    # listener is ready before the source issues the real migrate command.
    deploy_source_job
    ship_cmdline_to_dest
    deploy_dest_job
else
    # Default ordering: dest first (its migrate-incoming listener must be up
    # before source connects), source second.
    deploy_dest_job
    deploy_source_job
fi

echo ">>> Waiting for migration to complete (budget ${JOB_ACTIVE_DEADLINE_SECONDS}s)..."
set +e
"${KUBECTL[@]}" -n kube-system wait --for=condition=complete "job/${SOURCE_JOB_NAME}" --timeout="${JOB_ACTIVE_DEADLINE_SECONDS}s"
wait_rc=$?
set -e

# The dest job runs on the same deadline and normally reaches Complete
# before the source does (the source waits out the CNI-convergence delay
# after RESUME), so this normally returns within seconds. It carries the
# same budget because a dest that has not completed by the time the source
# Job's own deadline expires is a stuck Job, not a slow one.
dest_rc=0
if [[ "$wait_rc" -eq 0 ]]; then
    "${KUBECTL[@]}" -n kube-system wait --for=condition=complete "job/${DEST_JOB_NAME}" --timeout="${JOB_ACTIVE_DEADLINE_SECONDS}s" || dest_rc=$?
fi

dump_debug

if [[ "$wait_rc" -ne 0 ]]; then
    echo "Error: source migration job did not complete successfully." >&2
    exit "$wait_rc"
fi
if [[ "$dest_rc" -ne 0 ]]; then
    echo "Error: destination migration job did not complete successfully." >&2
    exit "$dest_rc"
fi

MIG_SUCCESS=true

echo ""
echo ">>> Migration completed successfully!"
