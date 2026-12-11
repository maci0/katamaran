# Katamaran Dashboard

A web UI for orchestrating katamaran live migrations, visualizing ping latency (zero-drop proof), and running load generators during cutover.

![Dashboard initial view](../../docs/screenshots/01-dashboard-initial.png)

## Features

- **Pod-picker UX**: pick a kata-qemu source pod and destination node from dropdowns; backend resolves sandbox UUID, QEMU PID, pod IP, and node IP automatically. Optional dest-pod picker for symmetric resolution.
- **Cmdline replay (zero-config dest)**: when `replay_cmdline=true` is set, the dashboard captures the source QEMU command line and replays it on the destination node with `-incoming defer`. The dest sandbox is spawned by katamaran itself.
- **Advanced override pane**: every auto-derived value (QMP socket paths, tap interface, netns, dest IP, VM IP) is editable. Leave blank for auto, fill in to override.
- **Migration orchestration**: fill in source/destination details (or pick from dropdowns) and submit. The dashboard runs migrations through the in-cluster Native orchestrator (client-go); it no longer shells out to `deploy/migrate.sh`.
- **RAM transfer progress bar**: live `submitted → dest-starting → src-starting → transferring → cutover → succeeded` widget driven by `KATAMARAN_PROGRESS` markers tailed from the source pod. Shows percent, transferred/total bytes, then collapses to a green "done" bar with the actual VM downtime once the dest job completes.
- **Auto-downtime**: checkbox in the migration form. When set, the source binary measures network RTT to the destination via ICMP echo and programs the QEMU downtime limit as `rtt × 2 + 25ms`. The chosen limit is logged before the cutover (`>>> transferring: downtime limit 25ms (auto from 0ms RTT)`) and recapped on the success line.
- **Ping latency chart**: real-time Chart.js graph showing per-packet latency; buffered packets during cutover appear as RTT spikes.
- **HTTP load generator**: continuous HTTP GET requests to a target, graphed alongside ping data.
- **Live stats**: packets transmitted, dropped, average latency, max latency (computed from ping data).
- **Color-coded log viewer**: red for errors, amber for warnings, green for success, blue for `>>>` markers; auto-scrolls with new entries. Final succeeded line includes wall-clock + setup/xfer breakdown, for example `>>> succeeded: 2.25 GB transferred, 27ms downtime, 30s wall (2s setup + 28s xfer)`.
- **Status badges**: idle (gray), migration running (blue pulse), loadgen active (green pulse).
- **Dark theme**: navy/slate backgrounds with SVG katamaran boat + animated wave header.

## Screenshots

| Initial view | Pod picker filled | Migration completed | Advanced overrides |
|--------------|-------------------|---------------------|---------------------|
| ![](../../docs/screenshots/01-dashboard-initial.png) | ![](../../docs/screenshots/02-dashboard-form-filled.png) | ![](../../docs/screenshots/03-dashboard-completed.png) | ![](../../docs/screenshots/04-dashboard-advanced.png) |

| RAM transfer in flight | Migration completed (progress widget) |
|------------------------|---------------------------------------|
| ![](../../docs/screenshots/05-dashboard-progress-bar.png) | ![](../../docs/screenshots/06-dashboard-progress-done.png) |

## API Endpoints

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/healthz` | GET | Kubernetes liveness probe (lightweight, always returns 200 OK) |
| `/readyz` | GET | Kubernetes readiness probe (returns 200 once a Native orchestrator is wired; otherwise 503 with the `{"error":"..."}` JSON envelope, like the mgr debug listener) |
| `/` | GET | Dashboard frontend |
| `/api/pods` | GET | List of `kata-qemu` pods: `[{namespace, name, node, pod_ip}]`, narrowed to `KATAMARAN_ALLOWED_NAMESPACES` when that variable is set. Backs the Source Pod and Dest Pod dropdowns. |
| `/api/nodes` | GET | List of nodes labeled `katacontainers.io/kata-runtime=true`: `[{name, internal_ip}]`. Backs the Dest Node dropdown. |
| `/api/migrate` | POST | Start migration. See the form-field table below. Answers `202 Accepted` with `{"message","migration_id"}`. |
| `/api/migrate/stop` | POST | Cancel running migration. Always `200 OK` with `{"message","stopped","migration_id"}`; `stopped` is false when nothing was running, so the call is safe to repeat. |
| `/api/status` | GET | JSON status for the UI, including migration state, counters, `history`, `logs`, `logs_next`, `logs_reset`, `pings`, `pings_next`, and `pings_reset`. Accepts `logs_after` and `pings_after` cursors for incremental polling; a cursor that is not a non-negative integer, either cursor repeated, or any other query parameter answers `400` naming the field, so a client bug is visible instead of being answered with a silently stale view. `migration_progress` is `{phase, ram_transferred, ram_total, downtime_ms}` while a migration is running and after it completes (until the next run starts). |
| `/api/history` | GET | Completed migrations, newest first |
| `/api/ping` | POST | Start continuous ping (1/sec) to target. Accepts `target=<host-or-ip>` via form body or query string. |
| `/api/ping/stop` | POST | Stop active ping/loadgen. Same handler and response as `/api/httpgen/stop`; either path stops whichever generator is running. Answers `200 OK` with `{"message","stopped","loadgen_type"}`; `stopped` is false when nothing was running, so the call is safe to repeat. |
| `/api/httpgen` | POST | Start HTTP load generator (5 req/sec, one request every 200ms) to target. Accepts `target=<host-or-ip[:port]>` via form body or query string. |
| `/api/httpgen/stop` | POST | Stop active ping/loadgen. Same handler and response as `/api/ping/stop`; either path stops whichever generator is running. |
| `/metrics` | GET | Prometheus text-format operational metrics |
| `/debug/pprof/` | GET | Runtime profiling (requires `--enable-debug`) |
| `/debug/vars` | GET | Runtime metrics via expvar (requires `--enable-debug`) |

### `POST /api/migrate` form fields

Every value is read from the form body. The request is in pod-picker mode when
`source_pod_name` or `source_pod_namespace` is set; otherwise it is in legacy
explicit mode, which requires the source-side fields.

| Field | Pod-picker mode | Legacy mode | Notes |
|-------|-----------------|-------------|-------|
| `image` | required | required | Must equal `KATAMARAN_MIGRATION_IMAGE`, else `403`. |
| `dest_node` | required | required | Resolved to an internal IP via `/api/nodes` in pod-picker mode. |
| `source_pod_namespace`, `source_pod_name` | required | ignored | Both required together; the pod is resolved to its node. |
| `dest_pod_namespace`, `dest_pod_name` | optional pair | ignored | Both or neither; both must be in `KATAMARAN_ALLOWED_NAMESPACES`. |
| `source_node`, `qmp_source`, `qmp_dest`, `tap`, `dest_ip`, `vm_ip` | ignored | required | Legacy explicit source/dest addressing. |
| `tap_netns` | optional | optional | Network namespace of the source tap device. |
| `downtime` | optional | optional | Integer milliseconds, 1 to 60000. Defaults to the orchestrator value when omitted. |
| `auto_downtime` | optional | optional | Literal `true` or `false`; anything else is `400`. |
| `shared_storage` | optional | optional | Literal `true` or `false`; anything else is `400`. |
| `replay_cmdline` | optional | rejected | Literal `true` or `false`; anything else is `400`. Requires pod-picker mode: the source QEMU PID the cmdline is read from is resolved from `source_pod_*`, so a legacy explicit-source request answers `400`. |
| `tunnel_mode` | optional | optional | One of `ipip`, `gre`, `none`; anything else is `400`. |

Non-2xx responses:

| Status | Meaning |
|--------|---------|
| `400` | Missing, unknown, or invalid form field |
| `403` | Image is not the allowed migration image, or a pod namespace is outside `KATAMARAN_ALLOWED_NAMESPACES` |
| `409` | A migration is already running; the body carries its `migration_id` |
| `422` | An `Idempotency-Key` was reused for a different request (a different migration, or a different load-generator type/target) |
| `413` | Body larger than 1 MB |
| `415` | Body sent with a content type other than `application/x-www-form-urlencoded` |
| `404` | Source pod or destination node named in the form does not exist |
| `502` | Upstream Kubernetes lookup failed (apiserver unreachable, list/read error) |
| `503` | No Kubernetes client is wired |

API conventions:

- State-changing `/api/*` endpoints accept `application/x-www-form-urlencoded` request bodies, capped at 1 MB (`413` above that). Empty-body calls may pass parameters in the query string only where the endpoint description says so.
- JSON responses set `Cache-Control: no-store`; errors use `{"error":"..."}` and may include endpoint-specific fields such as `migration_id`, `loadgen_type`, or `allow`.
- Unknown form fields are rejected with `400 Bad Request` so typos do not silently run a migration with defaulted values. `/api/ping` and `/api/httpgen` take `target` from the body or the query string and apply the same one-field allowlist to both. `/api/migrate` takes every field from the body only: a query parameter on it answers `400` naming the field, rather than being merged into (and shadowing) the body value of the same name. This also covers a missing `image`, which answers `400` (missing required field), not `403`; `403` is reserved for a supplied image that differs from the pinned one. `/api/pods`, `/api/nodes`, and `/api/history` take no parameters; a query parameter on any of them answers `400` naming the field.
- List endpoints (`/api/pods`, `/api/nodes`, `/api/history`, and the `logs`, `pings`, and `history` arrays in `/api/status`) answer `[]` on an empty result, never `null`, so clients can iterate them without a nil check.
- A wrong method on a known `/api/*` path answers `405` with an `Allow` header and the same `{"error":...}` envelope; an unknown `/api/*` path answers `404`.

## Pod-picker workflow (recommended)

1. Open the dashboard. The two `<select>` dropdowns auto-populate from `GET /api/pods` (filtered to `runtimeClassName=kata-qemu`) and `GET /api/nodes` (filtered to label `katacontainers.io/kata-runtime=true`).
2. Pick **Source Pod**: `<namespace>/<name> @ <node> (<pod-ip>)`. The hidden `vm_ip` field auto-fills with the pod IP.
3. Pick **Dest Node**: `<name> (<internal-ip>)`. The hidden `dest_ip` field auto-fills. The source's own node is hidden from the dest list.
4. Optional: pick **Dest Pod** when you want the destination job to connect to an existing kata sandbox. With `replay_cmdline=true`, leave it blank and katamaran spawns the destination QEMU itself.
5. Set **Image** (for example `localhost/katamaran:dev`) and click **Start Migration**.

The source job's resolver finds the QEMU PID and sandbox UUID at runtime (via the in-cluster apiserver) and assembles the rest of the migration arguments. Logs stream live into the Migration Log panel.

## Scripted invocation (curl)

```bash
curl -sS -X POST http://127.0.0.1:8080/api/migrate \
  -d "source_pod_namespace=default" \
  -d "source_pod_name=kata-demo" \
  -d "dest_node=worker-b" \
  -d "image=localhost/katamaran:dev" \
  -d "downtime=25" \
  -d "shared_storage=true" \
  -d "replay_cmdline=true"
```

## Building the Container

From the repository root:

```bash
make dashboard
```

The Dockerfile supports multi-arch builds via `TARGETARCH` (defaults to `amd64`). To build for `arm64`:

```bash
podman build --platform linux/arm64 -t localhost/katamaran-dashboard:dev -f Dockerfile.dashboard .
```

## Running Locally (Docker/Podman)

```bash
podman run -d --rm -p 8080:8080 \
  -e KUBECONFIG=/home/dashboard/.kube/config \
  -v $HOME/.kube/config:/home/dashboard/.kube/config:ro \
  --network host \
  localhost/katamaran-dashboard:dev
```

Then visit http://localhost:8080

> **Note:** `--network host` is required so the dashboard can reach the Kubernetes API and migration targets. The kubeconfig mount is needed for the Native orchestrator's client-go calls when running outside the cluster; in-cluster pods use the mounted ServiceAccount instead.

## Running In-Cluster

```bash
kubectl apply -f deploy/dashboard.yaml
```

This creates:
- A `ServiceAccount` with RBAC permissions to manage Jobs and read pod logs
- A `Deployment` running the dashboard container

`deploy/dashboard.yaml` defines no Service, so applying it alone does not
publish the UI. The separate opt-in `deploy/metrics-services.yaml` (also
applied by `deploy/monitoring.yaml`'s recipe) creates a `ClusterIP`
Service on port **8080** in front of these same pods. That Service fronts
the whole unauthenticated listener, not only `/metrics`, so once applied
every pod that can reach the cluster-wide ClusterIP can use the full
dashboard API; the dashboard's ServiceAccount can list, patch, and delete
pods in every namespace and creates hostPID migration Jobs. Only apply
that file if that exposure is intended. Otherwise reach the pod through
the apiserver with a port-forward to the pod, which needs RBAC on
`pods/portforward` in `kube-system`, or do not publish the Service at all:

```bash
kubectl port-forward -n kube-system svc/katamaran-dashboard-metrics 8080:8080
```

(The command above needs the metrics Service applied; without it, target
the dashboard pod directly.) Then open `http://localhost:8080`. See
`docs/THREAT_MODEL.md` B1 (T1) for the exposure when the Service is applied.

### Limiting the dashboard to specific namespaces

`KATAMARAN_ALLOWED_NAMESPACES` is a comma-separated allowlist of namespaces the dashboard may list pods from and migrate pods in:

```yaml
env:
- name: KATAMARAN_ALLOWED_NAMESPACES
  value: team-a,team-b
```

`/api/pods` omits pods outside the list and `POST /api/migrate` answers `403` for a `source_pod_namespace` or `dest_pod_namespace` outside it. This is the same namespace pin the `Migration` CRD applies to `spec.sourcePod` and `spec.destPod`. Unset means every namespace. Setting this alone does not make a ClusterIP-published deployment admin-only, so combine it with not applying `deploy/metrics-services.yaml` (or otherwise narrowing who can reach port 8080) if only cluster admins should reach the UI.

## Architecture

```text
┌─────────────────────────────────────────────┐
│  Browser (index.html + Chart.js)            │
│  Polls /api/status every 1s                 │
└──────────────┬──────────────────────────────┘
               │ HTTP
┌──────────────▼──────────────────────────────┐
│  Go HTTP server (internal/dashboard)        │
│  - /api/migrate → Native orchestrator       │
│       └─ client-go: submit src + dest Jobs  │
│       └─ tail src pod log for KATAMARAN_*   │
│  - /api/ping    → exec ping subprocess      │
│  - /api/httpgen → HTTP GET loop             │
│  - /api/status  → JSON {logs, pings,        │
│                          progress, state}   │
└─────────────────────────────────────────────┘
```

The HTTP layer uses the Go standard library; Kubernetes orchestration and discovery are handled through client-go. The server uses graceful shutdown via `signal.NotifyContext`, HTTP server timeouts, and context-based cancellation for child processes.
