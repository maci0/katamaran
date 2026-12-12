# Usage Guide

This guide shows how to run `katamaran` in both direct CLI mode and Kubernetes Job mode.

## Command Overview

`katamaran` has two modes:

- `dest`: destination-side listener and packet buffering setup
- `source`: source-side migration orchestrator

Build the tool:

```bash
make
```

General form:

```bash
katamaran --mode <source|dest> [flags]
```

The word `migrate` is accepted as a no-op prefix: `katamaran migrate --mode source ...` runs the same command, and `katamaran migrate --help` prints the same help. `--output`/`-o` and `schema` still go before it, as with the bare form.

## Flags

### Common flags

| Flag | Required | Default | Description |
|------|----------|---------|-------------|
| `--mode` | yes | `""` | Migration role: `source` or `dest` |
| `--qmp` | no | `/run/vc/vm/extra-monitor.sock` | QEMU QMP socket path |
| `--drive-id` | no | `drive-virtio-disk0` | QEMU block device ID(s), comma-separated for multi-disk migrations |
| `--shared-storage` | no | `false` | Skip NBD storage mirroring |
| `--multifd-channels` | no | `4` | Parallel TCP channels for RAM migration (0 to disable, max 255) |
| `--log-format` | no | `text` | Log output format: `text` or `json` |
| `--log-level` | no | `info` | Log level: `debug`, `info`, `warn`/`warning`, or `error` |
| `--version`, `-v` | no | n/a | Show version and exit |
| `--output`, `-o` | no | `auto` | `auto`, `text`, or `json`. `auto` stays text on a pipe. Place it before the command. `-oFMT` and `--output=FMT` are accepted |
| `schema` | no | n/a | Print the CLI spec. `katamaran schema` needs no cluster and no config |

### Source mode flags

| Flag | Required | Default | Description |
|------|----------|---------|-------------|
| `--dest-ip` | yes | `""` | Destination node IP |
| `--vm-ip` | when not in pod mode | `""` | VM pod IP used for route/tunnel cutover |
| `--pod-name` | alt to --vm-ip+--qmp | `""` | Source pod name; resolver finds sandbox + VM IP at runtime |
| `--pod-namespace` | with --pod-name | `""` | Source pod namespace |
| `--emit-cmdline-to` | no | `""` | Capture source QEMU `/proc/<pid>/cmdline` to this path before migration; used by replay-cmdline orchestration. The file is removed when the source run ends so the shared hostPath dir does not accumulate one file per migration |
| `--tunnel-mode` | no | `ipip` | `ipip`, `gre`, or `none` |
| `--downtime` | no | `25` | Maximum allowed downtime during VM pause, 1-60000 (ms) |
| `--auto-downtime` | no | `false` | Auto-calculate downtime based on RTT (overrides `--downtime`) |
| `--auto-downtime-floor-ms` | no | `0` | Lower bound + overhead for auto downtime, 0-60000; 0 uses the built-in 25 ms floor |
| `--cni-convergence-delay` | no | `0s` | Keep the source-to-dest tunnel alive after cutover; 0 uses the built-in 5s delay, 0-600s |

### Destination mode flags

| Flag | Required | Default | Description |
|------|----------|---------|-------------|
| `--tap` | recommended | `""` | Destination tap interface for `tc sch_plug` buffering |
| `--tap-netns` | no | `""` | Network namespace path for tap interface (for example `/proc/PID/ns/net`) |
| `--dest-pod-name` | alt to --qmp | `""` | Destination pod name; resolver finds sandbox QMP socket at runtime |
| `--dest-pod-namespace` | with --dest-pod-name | `""` | Destination pod namespace |
| `--replay-cmdline` | no | `""` | Path to a captured source QEMU cmdline file. When set, dest spawns its own QEMU with the replayed cmdline + `-incoming defer` (no kata sandbox needed on dest). |
| `--replay-cmdline-from-pod` | no | `""` | Source pod reference (`<namespace>/<name>`) whose logs contain the captured cmdline marker for in-cluster replay |

### Output streams

Source mode splits its two audiences across two streams, so a script can
redirect one without losing the other:

- **stdout** carries only the `KATAMARAN_*` marker lines that the
  orchestrator and `deploy/migrate.sh` scrape out of the pod log:
  `KATAMARAN_DOWNTIME_LIMIT`, `KATAMARAN_PHASE`, `KATAMARAN_PROGRESS`,
  `KATAMARAN_RESULT`, `KATAMARAN_CMDLINE_AT`, `KATAMARAN_CMDLINE_B64`,
  `KATAMARAN_VMCONFIG_B64`, and `KATAMARAN_AGENTCONFIG_B64`. They are plain
  text, not slog output, so they survive `--log-format json`.
- **stderr** carries the human-readable log in `--log-format`, plus every
  error and warning.

Dest mode writes nothing to stdout. Both modes write `--help` and
`--version` to stdout and every error to stderr, and exit 2 on an argument
or validation error, 1 on a runtime failure, 130 on SIGINT/SIGTERM.

## Direct CLI Usage

### 1) Destination node (run first)

```bash
sudo /usr/local/bin/katamaran \
  --mode dest \
  --qmp /run/vc/vm/<sandbox-id>/extra-monitor.sock \
  --tap tap0_kata
```

### 2) Source node

```bash
sudo /usr/local/bin/katamaran \
  --mode source \
  --qmp /run/vc/vm/<sandbox-id>/extra-monitor.sock \
  --dest-ip <destination-node-ip> \
  --vm-ip <vm-pod-ip> \
  --tunnel-mode ipip
```

### Shared storage mode (Ceph/NFS)

```bash
# destination
sudo /usr/local/bin/katamaran --mode dest --qmp /run/vc/vm/<id>/extra-monitor.sock --tap tap0_kata --shared-storage

# source
sudo /usr/local/bin/katamaran --mode source --qmp /run/vc/vm/<id>/extra-monitor.sock \
  --dest-ip <destination-node-ip> --vm-ip <vm-pod-ip> --shared-storage
```

### GRE mode (cloud VPC networks)

```bash
sudo /usr/local/bin/katamaran --mode source --qmp /run/vc/vm/<id>/extra-monitor.sock \
  --dest-ip <destination-node-ip> --vm-ip <vm-pod-ip> --tunnel-mode gre
```

### Tap in a different network namespace

```bash
sudo /usr/local/bin/katamaran --mode dest --qmp /run/vc/vm/<id>/extra-monitor.sock \
  --tap tap0_kata --tap-netns /proc/12345/ns/net
```

### Auto-downtime calculation

```bash
sudo /usr/local/bin/katamaran --mode source --qmp /run/vc/vm/<id>/extra-monitor.sock \
  --dest-ip <destination-node-ip> --vm-ip <vm-pod-ip> --auto-downtime
```

When `--auto-downtime` is set, the source binary measures network RTT to
the destination node by sending three ICMP echo requests (the source
pod runs privileged, so it can open a raw socket). The downtime limit
programmed into QEMU is then `rtt × 2 + floor`, where the floor defaults
to 25 ms so an idle kata-qemu VM still converges. Override that floor with
`--auto-downtime-floor-ms` when you need a larger minimum budget. The sum
is capped at 60000 ms, the same ceiling `--downtime` enforces, so a slow
link cannot program a pause longer than the fixed-downtime path allows.
Both the chosen limit and the measured RTT are surfaced:

- in the source pod log via the structured marker
  `KATAMARAN_DOWNTIME_LIMIT applied_ms=N rtt_ms=R auto=true`,
- on the dashboard log line as
  `>>> transferring: downtime limit Nms (auto from Rms RTT)` plus a
  recap on the final succeeded line, and
- on the Migration CR as `.status.appliedDowntimeMS`,
  `.status.rttMS`, and `.status.autoDowntime`.

## Kubernetes Job-Based Usage

The repository includes:

- `internal/orchestrator/templates/job-dest.yaml` (canonical destination Job template, embedded into the binaries)
- `internal/orchestrator/templates/job-source.yaml` (canonical source Job template, embedded into the binaries)
- `deploy/migrate.sh` (shell wrapper that renders the templates above)

`deploy/migrate.sh` renders the canonical templates with `envsubst`, starts destination job first, waits for readiness, starts source job, then collects logs. It waits for each Job to complete for the `activeDeadlineSeconds` declared in the template it just applied, so a multi-hour storage sync or RAM migration is never reported as a failure while its Job is still running. Exit codes: 0 on a completed migration, 1 on a runtime error, 2 on an argument or configuration error.

### Required inputs

All modes require:

- source node name
- destination node name
- destination node IP
- image reference

Legacy explicit-fields mode also requires:

- destination tap interface name
- source and destination QMP socket paths
- VM pod IP

Pod-picker mode requires source pod name + namespace instead of source QMP, VM IP, and tap values; the resolver derives those at runtime. Use `--replay-cmdline` unless you also provide an existing destination pod or QMP socket.

### Example (legacy explicit-fields mode)

```bash
deploy/migrate.sh \
  --source-node <source-node-name> \
  --dest-node <dest-node-name> \
  --tap <dest-tap-iface> \
  --qmp-source /run/vc/vm/<src-id>/extra-monitor.sock \
  --qmp-dest /run/vc/vm/<dst-id>/extra-monitor.sock \
  --dest-ip <destination-node-ip> \
  --vm-ip <vm-pod-ip> \
  --image localhost/katamaran:dev \
  --shared-storage \
  --tunnel-mode ipip \
  --downtime 25 \
  --context <kube-context>
```

### Pod-picker mode (recommended)

Skip the manual sandbox/UUID/PID lookup. Pass a source pod name + namespace; the source job's resolver finds the QEMU PID, sandbox UUID, pod IP, and tap netns at runtime. Add `--replay-cmdline` so the destination job spawns its own QEMU (no kata pod needed on dest).

```bash
deploy/migrate.sh \
  --source-node <source-node-name> \
  --dest-node <dest-node-name> \
  --pod-name kata-demo \
  --pod-namespace default \
  --dest-ip <destination-node-ip> \
  --image localhost/katamaran:dev \
  --shared-storage \
  --replay-cmdline
```

Same flow from the Dashboard:

```bash
curl -sS -X POST http://127.0.0.1:8080/api/migrate \
  -d source_pod_namespace=default \
  -d source_pod_name=kata-demo \
  -d dest_node=<dest-node-name> \
  -d image=localhost/katamaran:dev \
  -d downtime=25 \
  -d shared_storage=true \
  -d replay_cmdline=true
```

See [`cmd/katamaran-dashboard/README.md`](../cmd/katamaran-dashboard/README.md) for the full UI flow + screenshots.

Show orchestrator help:

```bash
deploy/migrate.sh --help
```

## Structured CLI: `katamaran-orchestrator`

`bin/katamaran-orchestrator` is a thin wrapper around the same Go orchestrator package the dashboard uses. It reads a single `orchestrator.Request` JSON object on stdin, submits Jobs through client-go, and emits newline-delimited JSON `StatusUpdate` events on stdout. Exit codes: 0 on success, 1 on migration failure or runtime error, 2 on input error, 130 on signal-induced shutdown.

Useful for CI pipelines and local automation that need structured status instead of parsing `migrate.sh` output.

```bash
echo '{
  "SourceNode":"worker-a",
  "DestNode":"worker-b",
  "DestIP":"10.0.0.20",
  "Image":"localhost/katamaran:dev",
  "SourcePod":{"Namespace":"default","Name":"kata-demo"},
  "DestPod":{"Namespace":"default","Name":"kata-dest-shell"},
  "SharedStorage":true,
  "ReplayCmdline":true
}' | bin/katamaran-orchestrator
```

Sample stdout (one line per `StatusUpdate`; phases run
`submitted → dest-starting → src-starting → transferring → cutover →`
`succeeded` or `failed`, with periodic `transferring` updates in between):

```jsonl
{"id":"a1b2c3...","phase":"submitted","time":"2026-04-27T05:25:32.243Z"}
{"id":"a1b2c3...","phase":"dest-starting","time":"2026-04-27T05:25:33.012Z"}
{"id":"a1b2c3...","phase":"src-starting","time":"2026-04-27T05:25:40.881Z"}
{"id":"a1b2c3...","phase":"transferring","msg":"downtime limit applied: 25ms","applied_downtime_ms":25,"time":"2026-04-27T05:25:47.104Z"}
{"id":"a1b2c3...","phase":"transferring","msg":"status=active","ram_transferred":536870912,"ram_total":2147483648,"time":"2026-04-27T05:25:52.377Z"}
{"id":"a1b2c3...","phase":"cutover","msg":"source reported cutover","time":"2026-04-27T05:25:57.901Z"}
{"id":"a1b2c3...","phase":"succeeded","downtime_ms":14,"ram_transferred":2147483648,"ram_total":2147483648,"applied_downtime_ms":25,"time":"2026-04-27T05:25:58.314Z"}
```

The same Go package (`internal/orchestrator`) backs the dashboard's `POST /api/migrate` handler: anything callable from the dashboard is callable from the CLI and vice versa.

## Environment Variables

| Variable | Set by | Description |
|----------|--------|-------------|
| `KATAMARAN_MIGRATION_IMAGE` | operator | **Required** by `katamaran-mgr` and `katamaran-dashboard`; the process refuses to start when it is unset or only whitespace. The only image allowed to run as a privileged migration Job: every `spec.image` and every dashboard migrate request must match it exactly. |
| `KATAMARAN_POD_WAIT_TIMEOUT` | operator | `katamaran-mgr` only. Go duration (`90s`, `5m`) for how long to wait for migration Job pods to appear. Surrounding whitespace is ignored and a whitespace-only value counts as unset. Overrides the `--pod-wait-timeout` default, loses to an explicitly set `--pod-wait-timeout`, and `spec.podWaitTimeoutSeconds` on a Migration CR wins over both. An invalid, non-positive, or over-1h value exits 2 rather than falling back to the 60s default; the 1h cap is the same one the CRD schema and `Validate` apply to `spec.podWaitTimeoutSeconds`, and `--pod-wait-timeout` is capped likewise. |
| `KATAMARAN_IMAGE` | operator | `scripts/sweep.sh` only. Migration Job image passed as `--image` to `e2e.sh`; defaults to `localhost/katamaran:dev`. |
| `KATAMARAN_ALLOWED_NAMESPACES` | operator | `katamaran-dashboard` only. Comma-separated DNS-1123 namespaces the dashboard may list pods from and migrate. Unset means every namespace in the cluster, which is only safe while the UI is reachable exclusively by cluster admins; the dashboard logs a warning at startup when it is unset. An invalid namespace name exits 2, and a value that is set but names no namespace (for example ` , , `) also exits 2 rather than silently widening back to every namespace. |
| `KATAMARAN_KEEP_JOBS` | operator | `deploy/migrate.sh` only. `true` keeps the migration Jobs after completion instead of deleting them, for post-mortem inspection. |
| `KATAMARAN_MIGRATION_ID` | dashboard, controller, or job wrapper | Correlation ID added to all log entries. Not set by hand. |
| `KATAMARAN_SHIM_LISTENER_FD` | shim parent (`runStart`) | `containerd-shim-katamaran-adopted-v2` only. Must be exactly `3` in the daemonized server child (the inherited ttrpc listener fd); any other value means the binary was not exec'd by its parent and the server refuses to start. Not set by hand. |
| `KATAMARAN_SHIM_SOCKET_PATH` | shim parent (`runStart`) | `containerd-shim-katamaran-adopted-v2` only. Absolute path of the ttrpc socket under `/run/containerd/s` the server child unlinks on exit. Empty (older parent) is a no-op; a path outside that directory is refused at startup. Not set by hand. |
| `KUBERNETES_SERVICE_HOST` / `KUBERNETES_SERVICE_PORT` | kubelet (in-cluster pods) | Apiserver host/port the in-pod source/dest binaries use for pod resolution. A missing or non-numeric port fails fast naming the variable; neither is ever a hand-set application knob. |

`KATAMARAN_MIGRATION_IMAGE`, `KATAMARAN_POD_WAIT_TIMEOUT`, and
`KATAMARAN_ALLOWED_NAMESPACES` are listed in the `--help` of the binary that
reads them, and a malformed or missing required value exits 2 with a message
naming the variable. `KATAMARAN_KEEP_JOBS` is documented by
`deploy/migrate.sh --help` and is only honored when it equals `true`.
`KATAMARAN_MIGRATION_ID` is optional and unvalidated: the orchestration paths
set it, and the source and dest binaries only attach it to log entries.

## Validation Rules

- Source mode requires `--dest-ip` plus either `--vm-ip` or `--pod-name` + `--pod-namespace`
- CLI pod mode cannot be combined with explicit `--qmp` or `--vm-ip`; the resolver derives both at runtime
- When `--vm-ip` is supplied explicitly, `--dest-ip` and `--vm-ip` must be the same address family
- `--tunnel-mode` must be `ipip`, `gre`, or `none`
- `--downtime` must be between 1 and 60000
- Source-only flags in dest mode (and vice versa) produce warnings
- `--tap` is optional: with no tap, dest skips `sch_plug` buffering during cutover (packets in flight at STOP can drop). `deploy/migrate.sh` requires `--tap` in explicit mode (use `--tap none` to skip) and the dashboard form requires a value; Job templates only pass `--tap` when one is set

## Operational Notes

- NBD storage mirror port: `10809`
- RAM migration port: `4444`
- `--tap` is critical for `sch_plug` buffering during STOP→RESUME cutover
- On failure, `deploy/migrate.sh` keeps jobs for forensic debugging output

## Troubleshooting

- `invalid --tunnel-mode`
  - use `ipip`, `gre`, or `none`
- `migration did not complete`
  - check logs from source and destination jobs/services

For the full error reference (`dialing QMP socket`, `failed to add plug qdisc`, storage/RAM timeouts, etc.), see the [Troubleshooting](TESTING.md#troubleshooting) table in the Testing Guide.
