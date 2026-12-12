# Threat model

Last reviewed: 2026-12-11 (same-day follow-up pass re-verifying citations after the Always-pull, QMP-terminal-status, webhook-cert, readyz-cache, and new fuzz-target commits; see §7), against the code at `HEAD`.
This pass re-verified every `file:line` citation after the pagination-bound,
QMP fast-path copy, zoned-IP rejection, padded-flag trim/socket rejection,
tunnel-wrapper deletion, BOM/NFD canonicalization, clock-replay, factory
`Quit` context, readyz-envelope, loadgen 422, and watch-subscription-leak
commits, and records the controls those commits added (see §4 rows for
`advanceContinueToken`, `cleanFormValues`/`canonicalNamespace`,
`uint32FromPositive`, zoned-address rejection, and the QMP line copy).
Owner and review cadence: not recorded; both are an organizational decision
and this file does not invent either.

Scope: the katamaran binaries, the dashboard, the manager, the factory, the
orchestrator, the adoption shim, the `qmp-hotplug-disk` E2E tool, and the
manifests and scripts under `deploy/` and `scripts/`. The Kata runtime,
containerd, and the Kubernetes apiserver are trusted components this model
does not review. An attacker who already controls the apiserver, or who
already has root on a node, is outside scope: every control below assumes
those hold. Individual vulnerabilities are recorded here as threats and
handed to sec-review; this file fixes no application code.

## Risk-ranked summary

| ID | Threat | Boundary | Severity | Reachability |
|---|---|---|---|---|
| T1 | The dashboard HTTP API has no authentication. Any caller that reaches it can start a `privileged`, `hostPID` migration Job that runs cluster-wide, and can delete or orphan any pod in the cluster. Applying the opt-in `deploy/metrics-services.yaml` (or `deploy/monitoring.yaml`'s recipe) publishes that API as the cluster-wide ClusterIP `katamaran-dashboard-metrics`; applying `deploy/dashboard.yaml` alone does not | B1, B4 | Critical when the Service is applied; High otherwise (pod-network / port-forward reach) | Trivial from any pod once the Service is applied |
| T2 | A `Migration` CR in any namespace drives the same `privileged`, `hostPID` Job into `kube-system`. This path never touches the dashboard | B9, B4 | Critical | Needs `create` on `katamaran.io/migrations` in one namespace |
| T3 | Load-generator targets are screened only against loopback, link-local, multicast, the CGNAT/NAT64 ranges, and three pinned metadata IPs, so cluster-internal and RFC1918 addresses stay reachable (SSRF) | B1 | High | Trivial |
| T4 | The migration data plane is cleartext: guest RAM on TCP 4444, the NBD disk mirror on TCP 10809, and the IPIP or GRE redirect tunnel all cross the node network unencrypted | B7 | High | Needs a network position between or on the nodes |
| T5 | One unauthenticated HTTP request becomes a `privileged`, `hostNetwork`, `hostPID` Job running the cluster-scoped `katamaran-source` ServiceAccount | B1, B4 | High | Follows directly from T1 |
| T6 | The admission webhook fails open: `failurePolicy: Ignore`, and its self-signed certificate is generated per process (leader and followers alike; only the leader publishes the `caBundle`) | B3 | Medium | Any webhook fault, leader churn, or a port-forwarded spoof |
| T7 | Destination QEMU arguments are scraped from a Kubernetes pod log and replayed. The binary is pinned and host-path-bearing options are sanitized (see B6), but path-free QEMU flags and the guest memory contents are not | B6 | Medium | Needs pod-log write, or a spoofed source pod |
| T8 | `/metrics` is always unauthenticated over cleartext HTTP; `--enable-debug` adds `/debug/vars` on both workloads and `/debug/pprof/` on the dashboard only (the controller has no pprof route) | B1, B8 | Medium | Needs in-cluster reach |
| T9 | The factory gRPC socket on the node has no peer authentication. `Config` discloses the stored VM/agent config, `GetBaseVM` hands over a migrated VM, and `Quit` stops the daemon, for any local caller that can open the socket | B5 | Medium | Needs code execution on the node as the socket-owning UID (mode `0600`) |
| T10 | `KATAMARAN_MIGRATION_IMAGE` is the only gate on which image becomes a privileged Job, and it is deployment configuration, not a policy | B4 | Medium | Needs write access to the deployment or its config |
| T11 | The node DaemonSet's privileged init container copies three binaries onto the host, rewrites the host's containerd and Kata configuration, and restarts containerd. A compromised DaemonSet image is host root | B11 | Medium | Needs control of the image the DaemonSet pulls |
| T12 | Denial of service: one load-generator run at a time can be started by any unauthenticated caller, with no automatic duration bound (it runs until explicitly stopped; any caller can stop it), so it can occupy the generator indefinitely; factory `Quit` is callable by any socket peer | B1, B5 | Low | Trivial, contained to the affected process |

## 1. Attack surface inventory

Network listeners, all cleartext except the webhook:

- Dashboard HTTP on `--addr` (default `:8080`), `ReadHeaderTimeout` 5s
  (`httpReadHeaderTimeout` const, wired at
  `internal/dashboard/server.go:65`, `internal/dashboard/server.go:290`) and
  `MaxHeaderBytes` 64 KiB (`internal/dashboard/server.go:96`, wired at `internal/dashboard/server.go:294`). Bodies are capped separately (`internal/dashboard/server.go:91`); the read itself is capped in `parseFormPOST` (`internal/dashboard/response.go:37`, cap via `http.MaxBytesReader` at `internal/dashboard/response.go:53`).
  `deploy/dashboard.yaml` defines no Service, so applying it alone does
  not publish the port. The separate opt-in `deploy/metrics-services.yaml`
  creates the cluster-wide ClusterIP `katamaran-dashboard-metrics` on
  8080 (`deploy/metrics-services.yaml:43`); the same file also publishes
  `katamaran-mgr-metrics` on 8081
  (`deploy/metrics-services.yaml:22`), so the controller's always-on
  `/metrics` (and `/healthz`/`/readyz`) are cluster-reachable once it is
  applied; `deploy/monitoring.yaml`'s
  recipe applies that file too. Neither `README.md`'s dashboard install
  (`kubectl apply -f deploy/dashboard.yaml`, `README.md:816`) nor
  `scripts/e2e.sh` applies it. Once applied, that port serves the whole
  unauthenticated UI and API, not only `/metrics` — the Deployment's own
  comment now warns of this (`deploy/dashboard.yaml:142`) instead of
  describing port-forward as the only admin path. The ServiceMonitors in
  `deploy/monitoring.yaml` are the objects that need a Prometheus
  Operator; the Services themselves apply on any cluster.
  Routes: the API table is `apiRoutes` (`internal/dashboard/server.go:321`)
  and the mux is `newMux` (`internal/dashboard/server.go:364`):
  `GET /`, four named `/assets/` files, `GET /healthz`, `GET /readyz`,
  `GET /metrics`, `GET /api/pods`, `GET /api/nodes`, `GET /api/history`,
  `GET /api/status`, `POST /api/migrate`, `POST /api/migrate/stop`,
  `POST /api/ping`, `POST /api/ping/stop`, `POST /api/httpgen`,
  `POST /api/httpgen/stop`. Load-generator samples are read back through
  the `pings` field of `GET /api/status`; there are no separate
  `/api/ping/results` or `/api/httpgen/results` endpoints. `/debug/vars`
  and `/debug/pprof/` are added only with `--enable-debug`
  (`internal/dashboard/server.go:405`, dedicated pprof mux mount at `internal/dashboard/server.go:410`, expvar at `internal/dashboard/server.go:411`).
- Controller debug HTTP on `--addr` (default `:8081`): `/healthz`, `/readyz`,
  `/metrics` always; `/debug/vars` only with `--enable-debug`
  (`internal/mgr/debug.go:91`, expvar at `internal/mgr/debug.go:145`). The
  manager has no `/debug/pprof/` route. The route table is `DebugMux`
  (`internal/mgr/debug.go:91`). The apiserver reachability check behind `/readyz` is memoized for `readinessCacheTTL` (`internal/mgr/debug.go:53`) so kubelet probe beats do not each cost an apiserver round-trip.
- Admission webhook HTTPS on `--webhook-addr` (default `:9443`), self-signed,
  `failurePolicy: Ignore` (`deploy/manager.yaml:333`; route at `internal/mgr/webhook.go:222`, handler `HandleAdmit` at `internal/mgr/webhook.go:272`, body cap `maxAdmissionBodyBytes` at `internal/mgr/webhook.go:327`).
- Factory gRPC over a Unix socket, default `/var/run/katamaran/factory.sock`,
  bound under umask `0077` then pinned to mode `0600`
  (`cmd/katamaran-factory/main.go:425`, `cmd/katamaran-factory/main.go:433`).
  The umask closes the pre-`Chmod` window in which the socket would
  otherwise inherit the caller's umask. RPCs: `Config`,
  `GetBaseVM`, `Status`, `Quit` (`internal/factory/server.go:357`,
  `internal/factory/server.go:420`, `internal/factory/server.go:492`,
  `internal/factory/server.go:531`). `RetractVM`
  (`internal/factory/server.go:304`) is in-process watcher invalidation,
  not an RPC. The mode limits peers to the owning
  UID; it does not authenticate a peer. The pending-VM queue is capped
  (`internal/factory/server.go:37`) and offers expire after 5 min
  (`internal/factory/server.go:47`), so a never-drained queue cannot
  accumulate stale (dead/reused-PID) VMs indefinitely.
- Migration data plane, opened on the destination node: QEMU incoming
  migration on TCP 4444 and the NBD server on TCP 10809
  (`internal/migration/config.go:23`, `internal/migration/config.go:20`;
  the destination opens `tcp:[::]:4444` at `internal/migration/dest.go:242`).
- QMP client dials a Unix socket whose path comes from the request or from pod
  discovery (`internal/qmp/client.go:232`). Inbound QMP lines are capped
  at 4 MiB (`internal/qmp/client.go:51`) and buffered async events at
  1000 (`internal/qmp/client.go:45`); an oversized line latches the
  client desynced rather than growing without bound
  (`internal/qmp/client.go:51`, latch in `isDesynced` at `internal/qmp/client.go:218`). The CLI default is
  `/run/vc/vm/extra-monitor.sock` (`internal/nodecli/cli.go:225`,
  `internal/migcontract/migcontract.go:54`). `qmp-hotplug-disk`, the E2E-only tool
  copied to the test node by `scripts/e2e.sh`, takes a QMP socket path and a
  disk image path as positional arguments and hot-plugs the disk
  (`cmd/qmp-hotplug-disk/main.go:15`, `internal/hotplug/hotplug.go:94`).
  It is a local CLI for an operator already on the node, not a listener.
- Adoption shim ttrpc listener, inherited from containerd over an FD named by
  the environment: `KATAMARAN_SHIM_LISTENER_FD`, `KATAMARAN_SHIM_SOCKET_PATH`
  (`cmd/containerd-shim-katamaran-adopted-v2/main.go:356`).
  The parent binds that socket under umask `0077` then pins mode `0600`
  (`cmd/containerd-shim-katamaran-adopted-v2/main.go:245`,
  `cmd/containerd-shim-katamaran-adopted-v2/main.go:253`): the ttrpc
  surface can `Kill`/`Delete` the adopted VM, so no other local UID may
  connect even in the pre-`Chmod` window.
  Experimental, not a user CLI. Its `Create` also reads the pod-controlled
  OCI bundle `config.json` and extracts the `katamaran.io/adopted-sandbox-id`
  annotation from the decoded annotations map — `readAdoptedSandboxID`
  (`cmd/containerd-shim-katamaran-adopted-v2/main.go:1167`) and
  `decodeAdoptedSandboxID`
  (`cmd/containerd-shim-katamaran-adopted-v2/main.go:1195`);
  the value is validated as a single safe path component
  (`internal/adopt/adopt.go:50`, enforced at
  `cmd/containerd-shim-katamaran-adopted-v2/main.go:685`)
  before it is joined into a cgroup path.
  Anyone who can create a pod with `runtimeClassName=katamaran-adopted`
  controls that file, so the shim is a B5-adjacent trust boundary even
  though B3's webhook is meant to keep such pods to migrated VMs only.
- Directory watcher over `/run/vc/vm/` reading `migration-meta.json`
  (`cmd/katamaran-factory/main.go:291`, `internal/factory/watcher.go:98`).
  `Run` polls every 2s (`defaultPollInterval`,
  `internal/factory/watcher.go:24`) and `scan` (panic-recovered) walks sandbox
  subdirectories for a not-yet-processed `migration-meta.json`
  (`internal/factory/watcher.go:152`). Each read is capped at 1 MiB
  (`internal/factory/watcher.go:33`, enforced in `readMigrationMeta`
  at `internal/factory/watcher.go:35`): an oversized/hostile meta is
  rejected, never buffered whole. A malformed entry advances the scan-
  error counter instead of killing the goroutine
  (`internal/factory/watcher.go:98`).
  The file contents become the VM config the factory serves, so anything
  that can write that directory on the node feeds the factory. The
  contract type is
  `internal/migrationmeta` (`internal/migrationmeta/migrationmeta.go:19`).
- Sandbox `persist.json` under the sibling sbs root (`/run/vc/sbs` by
  default, `internal/sandboxpersist/sandboxpersist.go:35`; the factory
  derives it from `--watch-dir` via `sbSiblingDir` at
  `cmd/katamaran-factory/main.go:543`): `FindSandboxPersist` walks
  `sandboxpersist.Root` subdirectories for the first parseable
  `persist.json` (`internal/sandboxpersist/sandboxpersist.go:81`,
  `internal/sandboxpersist/sandboxpersist.go:35`), and three readers
  share the bounded `ReadPersist` (1 MiB,
  `internal/sandboxpersist/sandboxpersist.go:30`): the factory's
  node-config poller (`internal/factory/nodeconfig.go:54`), the
  source's VMConfig emission (`internal/migration/source.go:1058`), and
  the destination's migration-meta enrichment
  (`internal/migration/dest.go:646`), with marshaling via
  `MarshalVMConfig` (`internal/sandboxpersist/sandboxpersist.go:132`):
  an empty or invalid `HypervisorConfig` is an error with no blob,
  never a null-carrying blob, and an oversized entry is skipped with a
  warning, never buffered whole. Anyone who can write a sandbox dir on
  the node feeds all three readers exactly as `migration-meta.json`
  does (B5); the bound limits memory, not authority.

Files and objects the processes read or write:

- `migration-meta.json` plus `VMConfig` payloads, polled from `--watch-dir`
  (default `/run/vc/vm/`) by the factory watcher
  (`cmd/katamaran-factory/main.go:471`); sibling `persist.json` files
  under `/run/vc/sbs` scanned by `sandboxpersist.FindSandboxPersist`
  (`internal/sandboxpersist/sandboxpersist.go:81`).
- The source pod log, scraped for the `KATAMARAN_CMDLINE_B64` marker and
  replayed as QEMU arguments (`internal/migration/cmdlinefetch.go:23`).
- The `Migration` CRD, `migrations.katamaran.io`, namespaced
  (`config/crd/migration.yaml:13`).
- Host paths mounted by the migration Jobs: `/run/vc`, `/sys`,
  `/lib/modules`, `/tmp/katamaran-cmdlines`, and on the destination also
  `/dev/shm`, `/run/kata-containers/shared/sandboxes`, and `/opt/kata`
  (`internal/orchestrator/templates/job-source.yaml:112`,
  `internal/orchestrator/templates/job-dest.yaml:122`).
- Host paths the DaemonSet writes: `/usr/local/bin` for three binaries,
  the Kata `configuration-qemu.toml`, and containerd's `config.toml` plus
  `config.d` (`deploy/daemonset.yaml:64`, `deploy/daemonset.yaml:196`).

Secrets flow (where credentials enter, live, and leave):

- In-cluster pods (dashboard, manager) use their mounted ServiceAccount
  tokens; `--kubeconfig` is only for out-of-cluster runs and in-cluster
  config wins when both are present (in-cluster first at `internal/orchestrator/native.go:147`).
  Neither shipped Deployment sets `automountServiceAccountToken: false`,
  so auto-mount is the Kubernetes default there. The controller-built
  adoption pod is the exception: it suppresses the SA token
  (`internal/controller/reconciler.go:1856`), so the migrated-VM placeholder
  carries no cluster credential.
- Migration Jobs explicitly set `automountServiceAccountToken: true` and
  pin `katamaran-source`, whose ClusterRole can `get` any pod, any pod
  log, and any node (`deploy/job-rbac.yaml:37`), because the dest Job
  tail-reads the source pod log for the cmdline marker. The token is
  therefore present inside a `privileged`, `hostPID`, `hostNetwork` pod
  for the Job's lifetime; nothing in the Job templates mounts it
  read-only separately or rotates it mid-Job.
- The DaemonSet sets `automountServiceAccountToken: false`
  (`deploy/daemonset.yaml:32`): the node-agent holds no cluster
  credential and acts only through host filesystem access.
- The webhook's TLS private key is generated in-process per process
  start — leader and followers alike (`internal/mgr/webhook.go:119`) —
  never persisted, and leaves the leader only as the `caBundle` it
  patches onto the `ValidatingWebhookConfiguration`
  (`internal/mgr/webhook.go:119`, `cmd/katamaran-mgr/main.go:388`).
  There is no rotation except process restart, and a follower's cert is
  never published, so the apiserver does not trust it (T6).
- `qmp-hotplug-disk` and the E2E scripts (`scripts/e2e.sh`,
  `scripts/minikube-test.sh`) run with the operator's node/kubeconfig
  credentials; `scripts/e2e.sh` also fetches third-party Helm charts and
  a Flannel manifest from the network at test time
  (`scripts/e2e.sh:336` for the pinned OVN `git clone`, HEAD-checked against
  `OVN_KUBERNETES_COMMIT` at `scripts/e2e.sh:53`; `scripts/e2e.sh:357` for
  the version-pinned Cilium OCI chart; `scripts/e2e.sh:370` for the
  Flannel manifest URL, SHA-256-checked at `scripts/e2e.sh:373` against
  `FLANNEL_MANIFEST_SHA256` (`scripts/e2e.sh:46`); `scripts/e2e.sh:398` for the Kata chart)
  into a throwaway test cluster. Treat that dev-only fetch path as part
  of the build/test trust boundary, not the shipped runtime.

Configuration and environment:

- Dashboard: `--addr`, `--enable-debug`, `--log-level`, `--log-format`
  (`internal/dashboard/server.go:186`, flags at `internal/dashboard/server.go:190`). There is no `--kubeconfig` flag:
  in-cluster service-account credentials are tried first, then the
  default kubeconfig loading rules / `KUBECONFIG`
  (`internal/dashboard/server.go:190`, `internal/orchestrator/native.go:779`).
  `KATAMARAN_MIGRATION_IMAGE` (required), `KATAMARAN_ALLOWED_NAMESPACES`
  (`internal/dashboard/server.go:233`, `internal/dashboard/server.go:248`).
  The shared `schema` / `-o` output-mode gate (`internal/clispec/clispec.go:281`)
  only shapes CLI help/version output; it adds no listener and grants
  no authority.
- Controller: `--kubeconfig`, `--addr`, `--webhook-addr`, `--enable-debug`,
  `--leader-namespace`, `--leader-name`, `--disable-leader-election`,
  `--pod-wait-timeout`, `--webhook-service`, `--webhook-namespace`,
  `--disable-webhook`, `--log-format`, `--log-level`
  (`cmd/katamaran-mgr/main.go:163`); `KATAMARAN_MIGRATION_IMAGE`
  (required, `cmd/katamaran-mgr/main.go:270`), `KATAMARAN_POD_WAIT_TIMEOUT`
  (`cmd/katamaran-mgr/main.go:173`, precedence resolver `resolvePodWaitTimeout` at `cmd/katamaran-mgr/main.go:430`).
  `--disable-webhook` skips the admission listener entirely (development
  only, `cmd/katamaran-mgr/main.go:173`); with `failurePolicy: Ignore`
  that is indistinguishable at the apiserver from a dead webhook (T6).
  `--webhook-service` / `--webhook-namespace` only name the TLS SANs the
  per-process self-signed cert is minted for (`internal/mgr/webhook.go:93`, `internal/mgr/webhook.go:157`).
- `katamaran` CLI: `--mode`, `--dest-ip`, `--vm-ip`, `--qmp`,
  `--replay-cmdline-from-pod`, `--tunnel-mode`, and the rest of the migration
  flags (`internal/nodecli/cli.go`). `KATAMARAN_MIGRATION_ID` overrides the
  generated ID (`internal/nodecli/cli.go:281`).
- Factory: `--listen`, `--watch-dir`, `--log-format`, `--log-level`
  (`cmd/katamaran-factory/main.go:146`).
- In-cluster: `KUBERNETES_SERVICE_HOST` and `KUBERNETES_SERVICE_PORT` select
  the apiserver (`internal/migration/podresolve.go:484`); host and port are
  validated before use (`internal/migration/podresolve.go:484`, `internal/migration/podresolve.go:491`).
- Shim: `KATAMARAN_SHIM_LISTENER_FD`, `KATAMARAN_SHIM_SOCKET_PATH`
  (`cmd/containerd-shim-katamaran-adopted-v2/main.go:356`). The shim
  refuses to run without the listener-FD variable
  (`cmd/containerd-shim-katamaran-adopted-v2/main.go:356`), so a bare
  invocation is not a listener.

Untrusted input:

- HTTP request bodies, headers (`X-Request-Id`, `Origin`, `Referer`,
  `Sec-Fetch-Site`) and form fields on the dashboard
  (`internal/dashboard/middleware.go:68`,
  `internal/dashboard/middleware.go:209`,
  `internal/dashboard/migrate.go:109`). Bodies are capped at 1 MiB
  (`internal/dashboard/response.go:37`, cap `maxBodySize` at `internal/dashboard/server.go:91`, applied via `http.MaxBytesReader` at `internal/dashboard/response.go:53`).
- `AdmissionReview` JSON from the apiserver, capped at 3 MiB
  (`internal/mgr/webhook.go:327`).
- QEMU JSON responses over the QMP socket (`internal/qmp/client.go:232`).
- Source pod logs and `/proc/<pid>/cmdline` captured from another pod
  (`internal/migration/cmdlinefetch.go:23`).
  Captured cmdline files are also read back from the shared hostPath
  (`readCmdlineFile` at `internal/migration/destspawn.go:1129`, 2 MiB cap `maxCmdlineFileBytes` at `internal/migration/destspawn.go:1125`).
- `katamaran-orchestrator` reads one JSON `orchestrator.Request` from stdin
  and submits it (`cmd/katamaran-orchestrator/main.go:178`). It checks
  `orchestrator.Validate` (`cmd/katamaran-orchestrator/main.go:184`) and
  nothing else: no image allowlist, no namespace pin. It is a third route
  to the privileged Job, alongside the dashboard and the CRD. The stdin
  body is capped at 1 MiB with unknown fields and trailing data rejected
  (`cmd/katamaran-orchestrator/request.go:12`,
  `cmd/katamaran-orchestrator/request.go:33`).
- `deploy/migrate.sh` takes `--image`, node names, pod names and QMP paths
  as arguments and renders the same Job templates
  (`deploy/migrate.sh:179`). It checks shell-safe characters
  (`deploy/migrate.sh:302`) but applies no image allowlist, so the image
  the caller names is the image that runs privileged. It is the fourth
  route. `scripts/sweep.sh` wraps it for downtime sweeps and adds its own
  `KATAMARAN_IMAGE` input (`scripts/sweep.sh:105`, passed at `scripts/sweep.sh:239`);
  no new authority, same boundary.
- Kubernetes objects: the namespaced `Migration` CRD, which is itself an entry
  point for anyone holding `create` on it (`config/crd/migration.yaml:13`),
  plus the node and pod listings the dashboard and manager read.

## 2. Trust boundaries and data flow

```
caller --HTTP--> dashboard --apiserver--> Jobs in kube-system
tenant --CRD--> controller --apiserver--> the same Jobs
operator --stdin--> katamaran-orchestrator --apiserver--> the same Jobs
operator --shell--> deploy/migrate.sh --kubectl--> the same Jobs (B10)
DaemonSet init --host filesystem--> containerd, Kata, /usr/local/bin (B11)
Job --pod log--> QEMU argv on the destination node
source node --TCP 4444 / 10809 / IPIP|GRE--> destination node
node process --unix socket--> factory and QMP
apiserver --HTTPS--> admission webhook
```

**B1, caller to dashboard.** The dashboard authenticates nobody. Trust is
entirely a property of who can open the port. `deploy/dashboard.yaml` alone
publishes nothing: the port is then reachable only from the pod network
(and by port-forward to the pod). Applying the separate opt-in
`deploy/metrics-services.yaml` (`deploy/metrics-services.yaml:43`) —
which `deploy/monitoring.yaml`'s recipe also applies — publishes it as a
cluster-wide ClusterIP Service, so every pod in the cluster can open it.
An operator who never applies that Service and reaches the dashboard only
through `kubectl port-forward` narrows the caller set to whoever holds
`pods/portforward` in `kube-system`; that narrowing is the
`dashboard.yaml`-only install, not an extra step on top of a default
Service. The earlier revision's "default install" wording inverted this:
`README.md:816` and `scripts/e2e.sh` apply `dashboard.yaml` without the
metrics Services, so T1's Critical rating is conditional on the opt-in
Service, not on every install.

**B2, dashboard to apiserver.** The dashboard's ServiceAccount holds a
cluster-scoped Role: `get`, `list`, `patch`, and `delete` on every pod, and
`get`, `list` on nodes (`deploy/dashboard.yaml:63`). A compromise of the
dashboard process is a compromise of those verbs, not just of the HTTP API.
The ClusterRole grants `patch` and `delete` on every pod in the cluster, not
only reads, so a compromise of the dashboard pod can alter or remove any pod,
not only read its log. The reconciliation of that asymmetry belongs to the
authorization review.

**B3, apiserver to webhook.** The webhook is the only TLS listener, but it
fails open (`deploy/manager.yaml:333`) and its certificate is generated in
every process and replaced on every process start, but only the leader
publishes it as the `caBundle`
(`internal/mgr/webhook.go:111`, `cmd/katamaran-mgr/main.go:341`,
`cmd/katamaran-mgr/main.go:401`, leader-only patch in `OnStartedLeading` at `cmd/katamaran-mgr/main.go:386`). A caller who can port-forward the webhook
port presents an `AdmissionReview` the handler accepts, because the handler
checks the body shape, not the peer
(`internal/mgr/webhook.go:262`). The pending-adoption bypass is SA-gated:
`ShouldDenyPodCreateForUser` (`internal/controller/admission.go:177`) grants
it only when the apiserver-authenticated creator equals
`DefaultAdoptionCreatorUser`
(`system:serviceaccount:kube-system:katamaran-mgr`,
`internal/controller/admission.go:135`) *and* the pod is adoption-shaped
(`internal/controller/admission.go:181`); the handler passes
`review.Request.UserInfo.Username`
(`internal/mgr/webhook.go:350`). Caller-supplied labels alone no longer
spoof the bypass (the pre-gate label-only check was a demonstrated bypass
class; see §7 history). The no-creator compat wrapper never grants the
bypass (`internal/controller/admission.go:160`).

**B4, orchestrator to Job.** Elevation is the boundary's purpose: the Job
template hardcodes `privileged`, `hostPID`, and `hostNetwork`, and the image
comes from the request subject to the single allowlist entry (T10). Tampering
of the rendered manifest is constrained by `Validate`
(`internal/orchestrator/validation.go:39`, shell-arg subset
`validateRequestShellArgs` at `internal/orchestrator/validation.go:200`) and by the template being embedded
rather than fetched. Repudiation: Job creation is attributable only through
apiserver audit logs; the dashboard attributes requests by `remote_addr`
only, with no user identity (request-ID handling at `internal/dashboard/middleware.go:68`).

**B9, Kubernetes user to the Migration CRD.** The CRD is namespaced
(`config/crd/migration.yaml:13`), so RBAC can grant `create` on it to a
tenant in a single namespace, but the resulting action is cluster-wide.
Elevation: the author does not choose a pod spec, only spec fields, but the
controller renders the same `privileged: true`, `hostNetwork: true`,
`hostPID: true` Job into `kube-system`
(`internal/orchestrator/orchestrator.go:107`, `internal/orchestrator/templates/job-source.yaml:47`) using its own
cluster-wide ServiceAccount, and the Job mounts hostPaths `/run/vc`, `/sys`
and `/lib/modules` (`internal/orchestrator/templates/job-source.yaml:104`, `internal/orchestrator/templates/job-source.yaml:106`, `internal/orchestrator/templates/job-dest.yaml:79`).
Reaching a privileged, hostPID, host-network pod that mounts `/sys` and
`/lib/modules` is equivalent to node compromise, so a CR author in namespace
`team-a` gets node-root through a namespace-scoped grant. The repo narrows the
blast radius in two places: pod references are pinned to the CR's own namespace
(`specToRequest` at `internal/controller/reconciler.go:1322`, checks at `internal/controller/reconciler.go:1366` and `internal/controller/reconciler.go:1376`) so the author cannot name a
pod in someone else's namespace, and `spec.image` must equal the operator's
configured image (`authorizeImage` at `internal/controller/reconciler.go:1336`, checked in
dispatch at `internal/controller/reconciler.go:696` and again on the
recovery/`Resume` path at `internal/controller/reconciler.go:1194`). Both leave the
privileged Job itself in reach. `Resume` additionally re-runs the
shell-arg subset (`validateRequestShellArgs`,
`internal/orchestrator/native.go:855`) because its CR-rebuilt fields are
interpolated verbatim into the rendered `/bin/sh -c` command without the
full `Validate` that `Apply` runs.

Tampering within that grant: `spec.destNode` and `spec.destNodeSelector` place
the privileged Job on a node the author picks, so an author can steer a
hostPID pod onto a chosen node. `spec.tunnelMode` selects the encapsulation
from a closed set (`internal/orchestrator/validation.go:33`) and
`spec.sourceCleanup` selects `none`, `delete` or `orphan`
(`internal/orchestrator/types.go:166`); `delete` removes the source pod — pinned to the dispatch-time pod UID recorded in `status.sourcePodUID` (captured at dispatch, `internal/controller/reconciler.go:697`; persisted at `internal/controller/reconciler.go:1669`; replay re-pins from status at `internal/controller/reconciler.go:1128`) so a pod recreated under the same name after dispatch is not deleted — through the controller's cluster-wide `pods: delete`
(`internal/controller/reconciler.go:873`, in `handleMigrationOutcome`
at `internal/controller/reconciler.go:833`), which is a workload-disruption
primitive for anyone holding only the CR grant. This cleanup is CRD-path
only: the dashboard form has no `source_cleanup` field
(`internal/dashboard/migrate.go:41` form keys) and `formToOrchestratorRequest`
never sets `SourceCleanup`, so A2 below does not apply to dashboard callers.
Denial of service: nothing
limits how many Migrations a namespace may hold, so a CR author can queue
privileged Jobs until the nodes are saturated.

**B10, operator workstation.** Elevation relative to the other two paths:
`katamaran-orchestrator` and `deploy/migrate.sh` reach the same privileged Job
with none of the image or namespace checks that B1 and B9 apply. The caller
already holds credentials that can create Jobs in `kube-system`, so this adds
no privilege the caller did not have; what it removes is the last check in
front of it. A scripted caller, or a credential shared more widely than the
operator intended, can run an image of its choosing as `privileged` with
`hostPID` and `hostNetwork`.

**B11, DaemonSet to host.** The init container rewrites
`configuration-qemu.toml`, writes a containerd drop-in, appends to
`config.toml`'s `imports`, and runs `systemctl restart containerd`
(`deploy/daemonset.yaml:87`, `deploy/daemonset.yaml:196`). A tampered image
gets host root without exploiting anything else (T11). The containerd drop-in
is not removed on DaemonSet deletion (`deploy/daemonset.yaml:172`), so a
removed install leaves containerd loading a shim that no longer exists.

**B5, node to factory and QMP.** No peer authentication, so spoofing is free
for any local process that can open the socket (umask `0077` + mode `0600`
still limits peers to the owning UID; the umask closes the pre-`Chmod`
window). `Quit` is the denial-of-service path (T12),
`GetBaseVM` is the live-VM handover path, and `Config`
(`internal/factory/server.go:357`) discloses the stored VM/agent config
without consuming the queue (T9). `Status`
(`internal/factory/server.go:409`) discloses queued VM PIDs/CPU/memory.
The factory queue is capped at 8 with a 5 min TTL
(`internal/factory/server.go:37`, `internal/factory/server.go:47`):
stale offers expire instead of being handed out indefinitely, but neither
bound authenticates the peer. The `persist.json` scan feeds the same
served config (see §1): oversized entries are skipped at 1 MiB and an
empty/invalid `HypervisorConfig` yields no blob
(`internal/sandboxpersist/sandboxpersist.go:30`,
`internal/sandboxpersist/sandboxpersist.go:132`). The same holds for the QMP socket: any
process on the node that can open it controls the guest; the 4 MiB line cap
and 1000-event buffer bound memory, not authority
(`internal/qmp/client.go:51`, `internal/qmp/client.go:45`). The adoption
shim's pod-controlled OCI `config.json` (see §1) is a second input at this
boundary: a crafted sandbox-id that passed validation could make a
root-running shim adopt and later signal an arbitrary QEMU on the node,
which is why the single-component check
(`internal/adopt/adopt.go:50`, enforced at
`cmd/containerd-shim-katamaran-adopted-v2/main.go:686`) is load-bearing; the bundle read itself is capped at 1 MiB (`maxBundleConfigBytes` at `cmd/containerd-shim-katamaran-adopted-v2/main.go:1159`, annotations-map decode at `cmd/containerd-shim-katamaran-adopted-v2/main.go:1195`).
Its ttrpc socket is likewise bound under umask `0077` then pinned `0600`
(`cmd/containerd-shim-katamaran-adopted-v2/main.go:246`,
`cmd/containerd-shim-katamaran-adopted-v2/main.go:246`).

**B6, pod log to QEMU.** Tampering: a writer of the source pod log controls
much of the argument vector the destination execs, but `transformCmdline`
now sanitizes it (`transformCmdline` at `internal/migration/destspawn.go:568`). The binary path is
pinned to the configured absolute override or the bundled Kata QEMU, never
the captured argv[0]
(`destReplayQEMUBinary` at `internal/migration/destspawn.go:90`,
`spawnReplayedQEMU` at `internal/migration/destspawn.go:1305`); the nvdimm copy refuses symlinks
(`O_NOFOLLOW`) and non-regular files
(`copyNvdimmImage` at `internal/migration/destspawn.go:1506`, `O_NOFOLLOW` at `internal/migration/destspawn.go:1506`); and `sanitizeCapturedOptValue`
drops `file=`/`path=`/`socket=`/`mem-path=` pairs whose host path is outside
the Kata roots or dest sandbox dir (RAM under `/dev/shm` excepted for
`mem-path=` only) and forces tap `script=`/`downscript=` to `no` — QEMU would
otherwise exec them as shell on the dest host
(`capturedPathAllowedPrefixes` at `internal/migration/destspawn.go:131`,
`sanitizeCapturedOptValue` at `internal/migration/destspawn.go:220`). Single-dash long options are normalized (`canonicalCapturedOption`, `internal/migration/destspawn.go:398`) so `-chardev`/`-netdev` spellings cannot evade the `chardev:`/`netdev:` denylist. The allowlist is not lexical
only: `resolvedWithinRoot` resolves symlinks in existing ancestors, so a
symlink planted under an allowed root pointing outside it does not pass
(`resolvedWithinRoot` at `internal/migration/destspawn.go:160`). Dotted sub-options
(`out.filename=`/`in.filename=`) are folded to `filename=`, host-device
block drivers (`driver=host_device`/`host_cdrom`/`host_floppy`) and
`listen=` socket keys are dropped, and extra path keys (`logfile=`,
`image=`, `snapshotfile=`, …) take the same allowlist treatment
(`internal/migration/destspawn.go:220`). Captured `-chardev file` backends,
`-monitor`, `-pidfile`, non-Unix `-qmp` transports, and host-file options
(`-kernel`/`-initrd`/`-bios`/…) outside the Kata roots are dropped
(`internal/migration/destspawn.go:568`), as are `-plugin` (loads a host
shared library into the privileged QEMU), `-spice`/`-semihosting-config`/
`-chardev-preload`, and the disk shorthands (`-hda`…`-cdrom`, whose next
token is a bare host path with no `file=` key), early-exit `-incoming`
terms (`migrate`, `exec:`, `fd:`), and bare absolute positional paths
outside the allowlist (`internal/migration/destspawn.go:568`,
`internal/migration/destspawn.go:297`).
`stripFDKeys` (`internal/migration/destspawn.go:1099`) also drops
`host=`/`port=`/`listen=` TCP keys from captured `-chardev`/`-netdev`/
`-device` values, so a socket chardev cannot replay as a
capture-chosen TCP listener (`internal/migration/destspawn.go:1099`).
This closes the arbitrary-exec,
arbitrary-host-file-open/write, tap-script-exec, and symlink-read variants
of T7; what remains is attacker choice among QEMU flags that take no host
path (device/model selection, guest-visible configuration), which still
controls the destination process arguments. The read is bounded
by `maxPodLogLineSize`, `maxPodLogScanBytes` and `cmdlineStreamTTL`
(`internal/migration/cmdlinefetch.go:23`,
`internal/migration/cmdlinefetch.go:29`,
`internal/migration/cmdlinefetch.go:44`), and the destination execs without a
shell.

**B7, node to node.** Disclosure and tampering: anyone on the node network
path can read or modify guest RAM and disk state in flight (T4). There is no
authentication of the migration peer, so a host that can answer on 4444 or
10809 can impersonate the destination. The redirect tunnel adds a host route
that any process able to create tunnels on the source node can interfere
with. This is tracked as a known gap in `docs/ROADMAP.md:43`. The source
also opens a raw ICMP socket for RTT/auto-downtime measurement
(`icmp.ListenPacket` at `internal/migration/source.go:604`, needs
`CAP_NET_RAW`): replies are matched on id+seq with a bounded unrelated-reply
count (`internal/migration/source.go:624`), so a spoofed echo can skew the
downtime estimate but cannot steer the migration; the probe is egress-only
from the already-privileged source Job.

**B8, operator to observability.** expvar exposes runtime internals on
both workloads under `--enable-debug`; pprof (CPU profiling, goroutine
and heap dumps) exists only on the dashboard, mounted on a dedicated
mux carrying only the pprof handlers — never `http.DefaultServeMux`,
whose process-global registrations any future import could silently
ride (`internal/dashboard/server.go:405`,
`internal/dashboard/server.go:392`). The controller's
`DebugMux` has no pprof route (`internal/mgr/debug.go:91`). Neither
shipped Deployment passes `--enable-debug`. Without the flag both serve
`/metrics` only, still unauthenticated (T8). Label values on both
listeners are escaped with `httpserve.PromLabelValue` (see §4), so a hostile
migration id cannot break the scrape format itself even though the
endpoint remains unauthenticated.

Recurring classes: the repository's own history shows repeated hardening at
the HTTP input layer (CSRF, security headers, request-ID character filtering,
SSRF screening), so regressions in `internal/dashboard` validation are the
class most likely to recur. The privileged-job and pod-log boundaries have no
equivalent validation depth.

## 3. Assets and impact

- **Guest memory and disk contents.** The whole point of the data plane. A
  reader on the node network path gets the guest's RAM and the blocks being
  mirrored (T4).
- **Node root.** The migration Job is `privileged` with `hostPID` and
  `hostNetwork` (`internal/orchestrator/templates/job-source.yaml:47`, `internal/orchestrator/templates/job-source.yaml:46`),
  and the DaemonSet init container is `privileged` with the host root mounted
  (`deploy/daemonset.yaml:44`, `deploy/daemonset.yaml:215`). Either one is
  host compromise.
- **Cluster credentials.** The controller's ClusterRole can create and delete
  Jobs and pods cluster-wide (`deploy/manager.yaml:38`). The dashboard's
  ClusterRole can patch and delete any pod (`deploy/dashboard.yaml:63`).
  The Job's own ServiceAccount can read any pod and any pod log
  (`deploy/job-rbac.yaml:37`, `deploy/job-rbac.yaml:43`).
- **Pod logs.** The destination Job reads the source pod's logs to recover
  the QEMU command line (`internal/migration/cmdlinefetch.go:23`). Pod
  logs commonly contain credentials, tokens and startup arguments, and the
  dest Job reads them.
- **Workload placement.** `POST /api/migrate` and `spec.destNode` schedule
  privileged work on a caller-chosen node.
- **Workload disruption.** `spec.sourceCleanup: delete` lets a CR author tear
  down a running pod as the tail of a migration the caller started
  (`internal/controller/reconciler.go:873`); the dashboard cannot set this
  field (see A2), and the dashboard's stop
  endpoints cancel the migration itself.
- **VM adoption.** `Config` hands a caller the stored VM/agent config
  (`internal/factory/server.go:357`); `GetBaseVM` hands a caller the
  identity of a live migrated VM (`internal/factory/server.go:420`).
- **Cluster credentials in Jobs.** The `katamaran-source` token lives
  inside every privileged migration Job for its lifetime (see §1 secrets
  flow); a guest or Job-image compromise can steal a cluster-wide
  pod/pod-log read credential, not only node root.
- **Availability.** Migration aborts, daemon `Quit`, and load-generator
  processes all degrade the cluster's migration capability. A namespace holding
  only the CR grant can also queue privileged Jobs until nodes are saturated.

Impact is not a generic "data breach": the concrete outcome is guest memory
exfiltration or tampering in flight, node compromise through a privileged Job,
or cluster-wide secret disclosure through pod logs.

## 4. Mitigations mapping

| Control | Covers | Where |
|---|---|---|
| `KATAMARAN_ALLOWED_NAMESPACES` allowlist, defaulting to all namespaces | Narrows T1's read and migrate scope when set | `internal/dashboard/authorization.go:50` |
| Exact-match image allowlist from `KATAMARAN_MIGRATION_IMAGE` | T10, partially: one image, operator-chosen | `internal/dashboard/migrate.go:166`, `cmd/katamaran-mgr/main.go:268`, `internal/dashboard/server.go:233` (required at startup on both paths) |
| Form field allowlist, boolean literal check, shell-metacharacter rejection, 1 MiB body cap; leading BOM (`U+FEFF`) stripped from parsed form values at ingestion so browser/server trim agree (`stripBOM` via `cleanFormValues`) | Stops injection into the rendered Job command, and BOM-smuggled disagreement between UI validation and server validation | `internal/dashboard/response.go:37`, `internal/dashboard/server.go:91`, `internal/dashboard/response.go:99`, `internal/dashboard/validation.go:237` |
| Continue-token progress bound on apiserver List pagination (`advanceContinueToken` rejects a repeated token or a token that cycles back to a seen value) | A stuck/compromised apiserver List cannot pin the orchestrator/controller in an infinite page loop (B4/B9 discovery; availability) | `internal/orchestrator/discovery_native.go:59`, applied at `internal/orchestrator/discovery_native.go:98` and `internal/orchestrator/discovery_native.go:138`, `internal/orchestrator/inflight.go:227` |
| Zoned IP literals rejected at every parse boundary (`Zone() != ""` refused for dest/VM/migration IPs in the orchestrator validator, tunnel validator, and node CLI) | A scoped IPv6 literal (`fe80::1%eth0`) cannot smuggle a link-scoped address past CIDR screening or into QEMU/tunnel arguments with an ambiguous scope (B1/B7/B10 inputs) | `internal/orchestrator/validation.go:226`, `internal/migration/tunnel.go:79`, `internal/nodecli/cli.go:424` |
| Positive-int-to-uint32 range check on CPU/memory meta fields (`uint32FromPositive`) before writing `migration-meta.json` | An oversized/negative CPU or memory value cannot wrap into a small uint32 and mis-size the destination VM (B5/B6) | `internal/migration/dest.go:35`, applied at `internal/migration/dest.go:623` |
| Unicode canonicalization at identity boundaries: namespace allowlist entries and pod lookups NFC-folded (`canonicalNamespace`), form values BOM-stripped then trimmed (`cleanFormValues`) | Visually identical NFD/NFC or BOM-prefixed names cannot disagree between the allowlist check and the apiserver lookup (B1) | `internal/dashboard/authorization.go:80`, `internal/dashboard/response.go:99` |
| QMP fast-path lines copied before buffer reuse | A reused read buffer cannot retroactively corrupt a queued QMP event/response line (B5 integrity) | `internal/qmp/client.go:136` |
| Prometheus label values escaped with `httpserve.PromLabelValue` (only `\\`, `\"`, `\n`; invalid UTF-8 sanitized to U+FFFD first) on both metrics listeners | A CR-writer/dashboard-controlled migration id or phase carrying control/invalid bytes cannot emit Go `%q` `\xNN` escapes that make Prometheus reject the whole scrape (availability of the metrics path) | `internal/httpserve/httpserve.go:97`, `internal/dashboard/metrics.go:217`, `internal/mgr/debug.go:286` |
| Node-name comparison under NFC (`SameNode`); dashboard same-node rejection and orchestrator `Validate` both use it, so a manually entered NFD node name cannot bypass the distinctness check against the apiserver's NFC name | Stops a node-routing confusion bypass at B1/B4/B9 validation | `internal/orchestrator/validation.go:54`, `internal/dashboard/migrate.go:332` |
| Target screening: loopback, unspecified, link-local, multicast, three pinned metadata addresses, and the CGNAT `100.64.0.0/10` / local-use NAT64 `64:ff9b:1::/48` ranges (IPv4-mapped forms normalized first), re-checked in the dialer, redirects refused; RFC1918/ULA deliberately allowed (loadgen purpose) | The screened part of T3 only | `internal/dashboard/validation.go:111` (`blockedTargetIP`), `internal/dashboard/validation.go:146` (`lookupSafeTargetIPs`), `internal/dashboard/loadgen.go:37` (`safeDialContext`) |
| CSRF check on `Origin`, `Referer`, and `Sec-Fetch-Site` | Browser cross-site requests; not non-browser callers | `internal/dashboard/middleware.go:209` |
| Security headers and a same-origin CSP, with `'unsafe-inline'` because the page uses inline scripts | Browser confinement of the dashboard UI | `internal/dashboard/middleware.go:274` |
| Cross-namespace pod reference rejection | Keeps B9 inside the CR's namespace | `specToRequest` at `internal/controller/reconciler.go:1346`, checks at `internal/controller/reconciler.go:1366` and `internal/controller/reconciler.go:1376` |
| One-migration-per-source-pod guard, fail-closed when the Job list fails | Stops a second destructive copy of a live VM | `internal/orchestrator/inflight.go:78` (`createUnlessInFlight`, list-error fail-closed at `internal/orchestrator/inflight.go:82`), `internal/orchestrator/inflight.go:165` (`inflightForSourcePod`) |
| QEMU binary pinned (never captured argv[0]); nvdimm copy uses `O_NOFOLLOW` and requires a regular file; captured host paths allowlisted to Kata roots/dest sandbox dir (`/dev/shm` RAM exception for `mem-path=` only) with symlink-resolved roots, tap `script=`/`downscript=` forced off, host-device `driver=`/`listen=`/dotted `*.filename`/`*.path` keys dropped, single-dash long options normalized (`canonicalCapturedOption`) so `-chardev`/`-netdev` spellings cannot evade the denylist, `-plugin`/`-spice`/disk shorthands/`-chardev file`/`-monitor`/`-pidfile`/non-Unix `-qmp`/early-exit `-incoming`/bare absolute positionals dropped; `stripFDKeys` drops `fd=`/`fds=`/`vhostfd=`/`vhostfds=` and `host=`/`port=`/`listen=` keys from captured option values, and `readonly=` clauses are stripped on every rewritten token (not only drive flags) | The arbitrary-exec, arbitrary-host-file, tap-script-exec, symlink-read, inherited-fd, and capture-chosen-TCP-listener variants of T7; residual attacker choice among path-free QEMU flags remains | `internal/migration/destspawn.go:90`, `internal/migration/destspawn.go:1506`, `internal/migration/destspawn.go:131`, `internal/migration/destspawn.go:160`, `internal/migration/destspawn.go:220`, `internal/migration/destspawn.go:398`, `internal/migration/destspawn.go:568`, `internal/migration/destspawn.go:297`, `internal/migration/destspawn.go:1099`, `internal/migration/destspawn.go:288` |
| Job template injection rejected in `renderJob` before typed decode (forbidden characters in rendered values) | CR/dashboard values cannot smuggle template syntax into privileged Job manifests (B4/B9) | `internal/orchestrator/native_jobs.go:98` |
| `Resume` re-runs `validateRequestShellArgs` on the CR-rebuilt request before rendering the dest Job | Shell injection via CR fields on the controller recovery path (B9/B4); `Apply` runs the same subset inside full `Validate` | `internal/orchestrator/native.go:855`, `internal/orchestrator/validation.go:200`, `internal/orchestrator/resume_shell_test.go:17` |
| NFC canonicalization of node/pod/namespace names before same-node and duplicate checks | NFD-spelled dest/source names cannot slip past byte-equality same-node rejection or the dedup label lookup (B9, A3 adjacent) | `internal/orchestrator/validation.go:54`, `internal/migcontract/migcontract.go:268` |
| Pod-log scan caps: 8 MiB line, 16 MiB total, 60 s stream | Bounds B6's read | `internal/migration/cmdlinefetch.go:23`, `internal/migration/cmdlinefetch.go:29`, `internal/migration/cmdlinefetch.go:44` |
| Webhook body capped at 3 MiB | Bounds B3's read | `internal/mgr/webhook.go:327` |
| Factory socket bound under umask `0077`, pinned `0600`; pending-VM queue capped at 8, offers expire after 5 min; `migration-meta.json` reads capped at 1 MiB; `persist.json` reads capped at 1 MiB (`MaxPersistBytes`) with oversized entries skipped, and `MarshalVMConfig` refusing an empty/invalid `HypervisorConfig` (no null blob served) | Local-user separation for B5 (no pre-`Chmod` world-connectable window), bounded stale-offer and hostile-meta growth; no peer authentication | `cmd/katamaran-factory/main.go:425`, `cmd/katamaran-factory/main.go:433`, `internal/factory/server.go:37`, `internal/factory/server.go:47`, `internal/factory/watcher.go:33`, `internal/sandboxpersist/sandboxpersist.go:30`, `internal/sandboxpersist/sandboxpersist.go:132` |
| Shim ttrpc socket bound under umask `0077`, pinned `0600` | No other local UID can connect (and `Kill`/`Delete` the adopted VM) even in the pre-`Chmod` window | `cmd/containerd-shim-katamaran-adopted-v2/main.go:245`, `cmd/containerd-shim-katamaran-adopted-v2/main.go:253` |
| Shim log file mode `0600` (opened with `0o600`, then `Chmod(0o600)` to pin pre-existing files) | Shim operational logs not readable by other local UIDs | `cmd/containerd-shim-katamaran-adopted-v2/main.go:158`, `cmd/containerd-shim-katamaran-adopted-v2/main.go:161` |
| QMP inbound caps: 4 MiB line, 1000 buffered async events, desync latch on oversize | Bounds a hostile/buggy QEMU's memory growth at B5; grants no authority | `internal/qmp/client.go:51`, `internal/qmp/client.go:45`, `internal/qmp/client.go:218` (`isDesynced` latch, set at `internal/qmp/client.go:138`) |
| Adoption-shim sandbox-id validation: bundle `config.json` read capped at 1 MiB, decoded annotations map only, single safe path component enforced at adoption | Stops a pod-controlled OCI `config.json` from traversing out of the cgroup root and adopting/signalling an arbitrary QEMU (B5-adjacent) | `cmd/containerd-shim-katamaran-adopted-v2/main.go:1167`, `cmd/containerd-shim-katamaran-adopted-v2/main.go:1195`, `internal/adopt/adopt.go:50`, `cmd/containerd-shim-katamaran-adopted-v2/main.go:636` |
| `--multifd-channels` bounded to QEMU uint8 max 255 (`MaxMultifdChannels`) | Overflowing channel counts cannot wrap QEMU's field (B1/B9 input validation) | `internal/migcontract/migcontract.go:121`, enforced in `Validate` at `internal/orchestrator/validation.go:122` |
| `runCmd` gains a bounded default timeout when the caller context has none (`cleanupTimeout`) | A hung local `ip`/`tc`/`nsenter` subcommand cannot pin a migration to the Job deadline | `internal/migration/exec.go:88`, `internal/migration/config.go:108` |
| Leader election, 15 s lease | One reconciler, one webhook certificate publisher | `cmd/katamaran-mgr/main.go:388` |
| Adoption bypass gated on apiserver creator identity: `ShouldDenyPodCreateForUser` grants the pending-adoption bypass only when the `AdmissionReview` username is the mgr ServiceAccount (`DefaultAdoptionCreatorUser`, overridable via `AdoptionCreatorUser`); adoption-shaped labels/annotations alone never bypass, and the creator-less `ShouldDenyPodCreate` never bypasses | A tenant who can create Pods cannot spoof the bypass with caller-set labels/annotations to slip a workload-controller replacement past the pending-adoption deny (B3) | `internal/controller/admission.go:135`, `internal/controller/admission.go:150`, `internal/controller/admission.go:177`, `internal/mgr/webhook.go:373` (username from `review.Request.UserInfo.Username`) |
| `Idempotency-Key` dedup on `POST /api/migrate` (bounded 64-key ledger) and on load-generator starts (same-key/same-target replay, different-target 422, different-key 409) | A retried migration/loadgen start after a lost response does not launch a second migration or silently adopt another caller's generator (B1, T12-adjacent) | `internal/dashboard/migrate.go:32`, `internal/dashboard/migrate.go:37`, `internal/dashboard/loadgen.go:69`, `internal/dashboard/loadgen.go:103` |
| Non-root, read-only root filesystem, dropped capabilities and `RuntimeDefault` seccomp on the manager and dashboard workloads | Containment of the control-plane processes, not of the Jobs | `deploy/manager.yaml:271`, `deploy/dashboard.yaml:173` |
| QMP block-job terminal classification (`BlockJobStatus.IsTerminal` at `internal/qmp/types.go:59`) and typed `Error string` on `BlockJobInfo` (`internal/qmp/types.go:78`) | A doomed mirror job (concluded/null/pending/aborting/undefined, or carrying an error) fails the storage-sync wait fast instead of polling to the 2 h timeout; the error text is log-only, never interpolated into the Job command (B5 availability) | `internal/qmp/types.go:59`, `internal/qmp/types.go:78`, `internal/migration/source.go:900` |
| Adoption-shim sandbox-id validation: bundle `config.json` read capped at 1 MiB, decoded annotations map only, single safe path component enforced at adoption | Stops a pod-controlled OCI `config.json` from traversing out of the cgroup root and adopting/signalling an arbitrary QEMU (B5-adjacent) | `cmd/containerd-shim-katamaran-adopted-v2/main.go:1159`, `cmd/containerd-shim-katamaran-adopted-v2/main.go:1195`, `internal/adopt/adopt.go:50`, `cmd/containerd-shim-katamaran-adopted-v2/main.go:685` |
| `--multifd-channels` bounded to QEMU uint8 max 255 (`MaxMultifdChannels`) | Overflowing channel counts cannot wrap QEMU's field (B1/B9 input validation) | `internal/migcontract/migcontract.go:121`, enforced in `Validate` at `internal/orchestrator/validation.go:122` |
| `runCmd` gains a bounded default timeout when the caller context has none (`cleanupTimeout` at `internal/migration/config.go:108`) | A hung local `ip`/`tc`/`nsenter` subcommand cannot pin a migration to the Job deadline | `internal/migration/exec.go:106`, `internal/migration/config.go:108` |
| QMP progress percentages clamped to `[0,100]` (`clampPct` at `internal/migration/source.go:766`, NaN/`+Inf` folded) for RAM (`ramProgressPct` at `internal/migration/source.go:756`) and block copies | A QEMU reporting Offset past Len (or NaN/Inf) cannot poison progress thresholds or suppress every later progress log (B5 availability/integrity) | `internal/migration/source.go:766`, `internal/migration/source.go:756`, `internal/migration/source.go:918` |
| Leader election, 15 s lease | One reconciler, one webhook certificate publisher | `cmd/katamaran-mgr/main.go:388` |
| Adoption bypass gated on apiserver creator identity: `ShouldDenyPodCreateForUser` (at `internal/controller/admission.go:177`) grants the pending-adoption bypass only when the `AdmissionReview` username is the mgr ServiceAccount (`DefaultAdoptionCreatorUser` at `internal/controller/admission.go:135`, overridable via `AdoptionCreatorUser`); adoption-shaped labels/annotations alone never bypass, and the creator-less `ShouldDenyPodCreate` never bypasses | A tenant who can create Pods cannot spoof the bypass with caller-set labels/annotations to slip a workload-controller replacement past the pending-adoption deny (B3) | `internal/controller/admission.go:135`, `internal/controller/admission.go:177`, `internal/mgr/webhook.go:373` (username from `review.Request.UserInfo.Username`) |
| `Idempotency-Key` dedup on `POST /api/migrate` (bounded 64-key ledger) and on load-generator starts (same-key/same-target replay, different-target 422, different-key 409) | A retried migration/loadgen start after a lost response does not launch a second migration or silently adopt another caller's generator (B1, T12-adjacent) | `internal/dashboard/migrate.go:32`, `internal/dashboard/migrate.go:37`, `internal/dashboard/loadgen.go:69`, `internal/dashboard/loadgen.go:103` |
| Non-root, read-only root filesystem, dropped capabilities and `RuntimeDefault` seccomp on the manager and dashboard workloads (`securityContext` at `deploy/manager.yaml:272`, `deploy/dashboard.yaml:175`) | Containment of the control-plane processes, not of the Jobs | `deploy/manager.yaml:272`, `deploy/dashboard.yaml:175` |
| `imagePullPolicy: Always` on every shipped workload and both Job templates | A stale or substituted node-cached image cannot satisfy a pull by tag alone; the runtime must re-resolve the reference (usually digest-pinned) on every start — complements, does not replace, digest pinning for T10 | `deploy/manager.yaml:222`, `deploy/dashboard.yaml:151`, `deploy/daemonset.yaml:46`, `internal/orchestrator/templates/job-source.yaml:63`, `internal/orchestrator/templates/job-dest.yaml:59` |
| QMP progress percentages clamped to `[0,100]` (`clampPct` at `internal/migration/source.go:766`, NaN/`+Inf` folded) for RAM (`ramProgressPct` at `internal/migration/source.go:756`) and block copies | A QEMU reporting Offset past Len (or NaN/Inf) cannot poison progress thresholds or suppress every later progress log (B5 availability/integrity) | `internal/migration/source.go:766`, `internal/migration/source.go:756`, `internal/migration/source.go:918` |
| Leader election, 15 s lease | One reconciler, one webhook certificate publisher | `cmd/katamaran-mgr/main.go:388` |
| Adoption bypass gated on apiserver creator identity: `ShouldDenyPodCreateForUser` (at `internal/controller/admission.go:177`) grants the pending-adoption bypass only when the `AdmissionReview` username is the mgr ServiceAccount (`DefaultAdoptionCreatorUser` at `internal/controller/admission.go:135`, overridable via `AdoptionCreatorUser`); adoption-shaped labels/annotations alone never bypass, and the creator-less `ShouldDenyPodCreate` never bypasses | A tenant who can create Pods cannot spoof the bypass with caller-set labels/annotations to slip a workload-controller replacement past the pending-adoption deny (B3) | `internal/controller/admission.go:135`, `internal/controller/admission.go:177`, `internal/mgr/webhook.go:373` (username from `review.Request.UserInfo.Username`) |
| `Idempotency-Key` dedup on `POST /api/migrate` (bounded 64-key ledger) and on load-generator starts (same-key/same-target replay, different-target 422, different-key 409) | A retried migration/loadgen start after a lost response does not launch a second migration or silently adopt another caller's generator (B1, T12-adjacent) | `internal/dashboard/migrate.go:32`, `internal/dashboard/migrate.go:37`, `internal/dashboard/loadgen.go:69`, `internal/dashboard/loadgen.go:103` |
| Non-root, read-only root filesystem, dropped capabilities and `RuntimeDefault` seccomp on the manager and dashboard workloads (`securityContext` at `deploy/manager.yaml:272`, `deploy/dashboard.yaml:175`) | Containment of the control-plane processes, not of the Jobs | `deploy/manager.yaml:272`, `deploy/dashboard.yaml:175` |
| `imagePullPolicy: Always` on every shipped workload and both Job templates | A stale or substituted node-cached image cannot satisfy a pull by tag alone; the runtime must re-resolve the reference (usually digest-pinned) on every start — complements, does not replace, digest pinning for T10 | `deploy/manager.yaml:222`, `deploy/dashboard.yaml:151`, `deploy/daemonset.yaml:46`, `internal/orchestrator/templates/job-source.yaml:63`, `internal/orchestrator/templates/job-dest.yaml:59` |
| `imagePullPolicy: Always` on every shipped workload and both Job templates | A stale or substituted node-cached image cannot satisfy a pull by tag alone; the runtime must re-resolve the reference (usually digest-pinned) on every start — complements, does not replace, digest pinning for T10 | `deploy/manager.yaml:222`, `deploy/dashboard.yaml:151`, `deploy/daemonset.yaml:46`, `internal/orchestrator/templates/job-source.yaml:63`, `internal/orchestrator/templates/job-dest.yaml:59` |
| Manifest hardening floor pinned by tests: every container carries resource requests/limits, `allowPrivilegeEscalation: false`, and a seccomp profile; long-running workloads carry liveness+readiness (or startup) probes; privileged and root-by-design containers are allowlisted by file+name; the DaemonSet factory runs as uid 1000 (node-setup chowns the socket dir) | Stops a manifest silently scheduling zero-resource, root-by-default, or probe-less; keeps the privileged set explicit. Pause containers (`scripts/manifests/pod-src.yaml`, `pod-dest.yaml`) are probe-exempt — no shell, no port, any probe always fails — keyed by file+name so a new unprobed container cannot hide | `internal/manifests/hardening_test.go:59`, `internal/manifests/hardening_test.go:151`, `deploy/daemonset.yaml:280` |
| Recommended-label and graceful-shutdown floor pinned by tests: every workload carries `app.kubernetes.io/name|version|component|part-of|managed-by` (version = `buildinfo.Version`) on metadata and pod-template labels, long-running containers carry `lifecycle.preStop` with `terminationGracePeriodSeconds` >= 30 covering the drain window | Stops selectors (NetworkPolicy/PDB/ServiceMonitor/HPA) silently matching nothing when a label is dropped, and stops SIGTERM racing endpoint removal on every rollout | `internal/manifests/hardening_test.go:TestWorkloadsDeclareRecommendedLabels`, `internal/manifests/hardening_test.go:TestLongRunningWorkloadsDeclarePreStop` |
| Container security floor pinned by tests: every non-privileged container declares `capabilities.drop: ["ALL"]` and `readOnlyRootFilesystem: true` (writable paths on volumes), `capabilities.add` entries need a documented allowlist entry, heredoc-inline pods carry the same label/`runAsNonRoot`/`readOnlyRootFilesystem`/cap floors, and the DaemonSet token mount is pinned with the other token-free pods (writable-root exception: demo/minikube-test nginx) | Stops a manifest edit silently retaining default Linux capabilities or a writable container layer, and stops an inline heredoc pod bypassing the file-manifest floors | `internal/manifests/hardening_test.go:TestWorkloadsDeclareHardening`, `internal/manifests/heredoc_test.go:TestHeredocManifestsMeetHardeningFloor` |
| Panic recovery and per-request logging with a validated request ID | Bounds a handler crash to one request; attributes by address only | `internal/dashboard/middleware.go:187`, `internal/dashboard/middleware.go:68` |
| Load-generator singleton under one mutex: replay/conflict/idempotency-key-mismatch decided atomically in `tryStartLoadgen` (key recorded at claim time) | Bounds concurrent loadgen processes to one and makes retries safe, with second start getting 409 on conflict (T12, A4); run has a cancel context but no automatic duration bound — it runs until stopped | `internal/dashboard/loadgen.go:229`, `internal/dashboard/loadgen.go:135` |
| Fuzz targets on QMP parsing, cmdline/progress-marker/pod-ref parsing, orchestrator argument validation, dashboard form/target validation and the dashboard migrate/status HTTP handlers, the admission webhook handler, the orchestrator stdin parser, the factory `migration-meta.json` scan, the `sandboxpersist` `persist.json` scanner, CR spec conversion, and the adoption shim's sandbox-id check | Regression net for the parsers at these boundaries; each has a `fuzz-long` entry (`Makefile:495`) | `internal/qmp/fuzz_test.go:17`, `internal/migration/cmdline_fuzz_test.go:18`, `internal/orchestrator/progress_fuzz_test.go:17`, `internal/orchestrator/fuzz_test.go:13`, `internal/dashboard/validation_fuzz_test.go:15`, `internal/dashboard/http_fuzz_test.go:26`, `internal/mgr/webhook_test.go:140`, `cmd/katamaran-orchestrator/main_test.go:94`, `internal/factory/meta_fuzz_test.go:25`, `internal/sandboxpersist/fuzz_test.go:24`, `internal/controller/spec_fuzz_test.go:17`, `cmd/containerd-shim-katamaran-adopted-v2/main_test.go:320` |
| `persist.json` reads capped at 1 MiB (`ReadPersist`) and `MarshalVMConfig` rejects empty/invalid hypervisor config (no null-carrying blob served) | Bounds hostile/corrupt sandbox-dir memory at B5-adjacent reads; prevents serving an unusable VMConfig | `internal/sandboxpersist/sandboxpersist.go:30`, `internal/sandboxpersist/sandboxpersist.go:132` |

The CSRF row is not authentication: requests with no Origin, Referer or
`Sec-Fetch-Site` pass (`internal/dashboard/middleware.go:209`), which is every
non-browser client. The namespace row is opt-in and unset by default
(`deploy/dashboard.yaml:153`, commented out), and it does nothing for the CRD path (T2).
The cross-namespace row keeps a CR author inside their own namespace; it does
not constrain which node the privileged Job lands on. The image row on the
CRD path is a second copy, `authorizeImage`
(`internal/controller/reconciler.go:873`, checked at
`internal/controller/reconciler.go:687` and again on the resume path at
`internal/controller/reconciler.go:1180`), and the orchestrator and
`deploy/migrate.sh` routes consult neither copy. CR fields that pick node
placement, encapsulation and source teardown are closed enums
(`internal/orchestrator/validation.go:39`,
`internal/orchestrator/validation.go:152`); the tunnel and cleanup values are
typed (`SourceCleanup` in `internal/orchestrator/types.go:166`,
`TunnelMode` in `internal/migcontract/migcontract.go:85`) so the dashboard,
controller and tmux/restore paths share one closed set instead of free
strings.

Not mitigated, in the order the summary ranks them:

- **T1, T5.** No authentication on the dashboard. The namespace allowlist is
  opt-in and the CSRF check does not apply to non-browser clients.
- **T2.** No admission policy restricts who may create a Migration, and the
  webhook does not review Migration CRs at all. RBAC is the only gate.
- **T3.** RFC1918, cluster service CIDRs, and pod CIDRs are all dialable;
  the CGNAT and local-use NAT64 ranges are now screened
  (`internal/dashboard/validation.go:92`).
- **T4.** No TLS and no peer authentication on 4444, 10809, or the tunnel.
  `README.md` and `docs/ROADMAP.md` both say so and point at WireGuard,
  IPsec, or QEMU `tls-creds-x509` as future work.
- **T6.** `failurePolicy: Ignore` is a deliberate availability choice, and it
  is load-bearing: every other admission-time control fails open with it. The adoption bypass itself is now SA-gated: only the apiserver-authenticated `katamaran-mgr` ServiceAccount username (`DefaultAdoptionCreatorUser`, `internal/controller/admission.go:135`, check at `internal/controller/admission.go:181`) may use the label-shaped bypass; caller-supplied labels alone no longer suffice — see B3.
- **T7.** Path-free QEMU flag choice in the captured cmdline (see B6):
  host-path, tap-script, and arbitrary-binary variants are sanitized in
  `transformCmdline`, but device/model flags with no host path are not
  allowlisted (`internal/migration/destspawn.go:568`).
- **T8.** No authentication on the metrics listener and, under
  `--enable-debug`, the debug listeners. Debug is off by default; neither
  shipped Deployment sets the flag (`deploy/dashboard.yaml`,
  `deploy/manager.yaml`).
- **T9.** No peer authentication on the factory socket.
- **T11.** No signing or digest pin on any shipped image: DaemonSet,
  dashboard, and manager all pull `localhost/*:dev` tags with
  `imagePullPolicy: Always` (`deploy/daemonset.yaml:46`,
  `deploy/dashboard.yaml:151`, `deploy/manager.yaml:222`), and no admission
  policy on the DaemonSet itself. `Always` stops a stale cached `:dev`
  copy masking a rebuild, but the tag itself stays mutable. Operators are
  expected to substitute a trusted image (`README.md:867` says "prefer a
  digest"; shipped values are mutable `localhost/*:dev` tags, so the pin
  is operator homework). The release workflow's SLSA `provenance: mode=max` and `sbom: true` attestations (`.github/workflows/release.yml:259`) attest artifact provenance once built; they do not pin the deployed reference, which remains an operator substitution.
- **T12.** No duration bound or rate limit on the load-generator endpoints;
  the singleton guard (`internal/dashboard/loadgen.go:229`) caps concurrency
  at one run, not its length or cumulative reach.

Single point of failure: `KATAMARAN_MIGRATION_IMAGE` is the sole control
standing between an API caller and a privileged Job, and it is a plain
environment variable (`deploy/dashboard.yaml:153`, `deploy/manager.yaml:225`).

## 5. Abuse cases

- **A1, load-generator occupation from a network caller.**
  `POST /api/ping` and `POST /api/httpgen` each take a single target and
  spawn one goroutine for it (`internal/dashboard/loadgen.go:415`,
  `internal/dashboard/loadgen.go:569`); `tryStartLoadgen` rejects a second
  concurrent run with 409 (`internal/dashboard/loadgen.go:229`), but the
  run's context is `context.WithCancel` with no deadline
  (`internal/dashboard/loadgen.go:229`) and nothing authenticates the stop
  caller. One unauthenticated caller can therefore occupy the generator
  indefinitely, aimed at an in-cluster address the SSRF screening permits
  (T3 plus T12).
- **A2, destructive actions through the CRD (not the dashboard).**
  `spec.sourceCleanup=delete`/`orphan` on a `Migration` CR ends in the
  controller deleting the source pod
  (`internal/controller/reconciler.go:873`), subject only to the namespace
  allowlist-equivalent pin in B9. The dashboard has no such field:
  `migrateFormKeys` (`internal/dashboard/migrate.go:41`) lists no
  `source_cleanup` and `formToOrchestratorRequest` never sets
  `SourceCleanup`, so a dashboard caller cannot trigger source-pod deletion
  this way (its destructive reach is the privileged Job itself, T1/T5, plus
  its SA's cluster-wide `pods: patch/delete`, B2).
- **A3, workflow gaming of the dedup guard.** The one-migration-per-pod guard
  keys on labels that are dropped when the pod name exceeds 63 characters
  (`labelValueOrEmpty` at `internal/orchestrator/orchestrator.go:143`, `sourcePodLabelValue` at `internal/orchestrator/orchestrator.go:153`). A Migration whose source pod
  name is longer than that gets no duplicate protection, so two Migrations
  for it both run to completion against one live VM. The CRD schema allows
  pod names up to 253 characters (`config/crd/migration.yaml:44`).
- **A4, tenant quota bypass.** Migration Jobs land in `kube-system`
  regardless of the requesting namespace
  (`internal/orchestrator/orchestrator.go:107`), so a namespace's resource
  quota never sees them. The only bound is the controller's own admission,
  which fails open (T6).

## 6. Residual risk

The controls in section 4 hold only as far as their references say, and each
one has a boundary it does not cross:

- The CSRF checks do not authenticate. A request carrying none of `Origin`,
  `Referer` or `Sec-Fetch-Site` is served (`internal/dashboard/middleware.go:209`),
  so every non-browser caller is trusted once it can reach the port.
- The namespace allowlist is unset by default
  (`deploy/dashboard.yaml:153`, commented out). Unset means every namespace
  (`internal/dashboard/authorization.go:50`); a set-but-empty value fails
  startup instead of widening access.
- The image allowlist is an environment variable on two Deployments
  (`deploy/dashboard.yaml:153`, `deploy/manager.yaml:225`). It is not a
  signature check, and the two CLI routes do not consult it at all.
- Namespace containment on the CRD path is enforced by the controller
  (`internal/controller/reconciler.go:873`), not by RBAC. The repository
  ships no Role granting `create` on `migrations`, so who holds that grant
  in a real cluster is a cluster-admin decision this repository does not
  record.
- Node routing and pod selection are validated only for syntax and
  distinctness (`SameNode` at `internal/orchestrator/validation.go:54`); whether the caller
  is entitled to move a given pod is not decided anywhere in this repository.
- The factory socket mode keeps other UIDs out
  (`cmd/katamaran-factory/main.go:425` (umask `0077` at bind, then
  `os.Chmod` at `cmd/katamaran-factory/main.go:433`)) and says nothing about a process
  running as the factory's own UID.
- `failurePolicy: Ignore` (`deploy/manager.yaml:333`) means every
  admission-time control is best-effort.

## 7. Model maintenance

This document drifts. An earlier revision cited mitigations and line
numbers the code has since outgrown, and described the destination as
executing an attacker-chosen binary with an unsanitized argument vector,
which `internal/migration/destspawn.go` no longer does (see B6). The
2026-12-11 passes re-verified every `file:line` reference against the
tree and corrected those that had drifted (webhook `failurePolicy`,
CRD namespace pin, pod-log scan caps, load-generator and dedup-guard
locations, image-pull-policy lines); a same-day follow-up corrected
mitigations added after that pass (dedicated pprof mux, umask-bound
factory/shim sockets, factory queue/meta bounds, adoption-pod SA token)
and the citations they moved; a later same-day pass recorded the
QEMU-replay/SSRF hardening (`resolvedWithinRoot`, `-plugin`/disk-shorthand
drops, CGNAT/NAT64 screening) and the `sandboxpersist` surface that
landed after the socket/pprof correction; the latest pass removed a
stale unbounded-watcher claim (capped reads via `readMigrationMeta`)
and a self-contradictory watcher note, corrected `sourceCleanup` to the
CRD-only path, and added `persist.json`, ICMP, and expanded fuzz rows;
the 2026-12-11 `stripFDKeys` TCP-key drop on captured chardevs, the
`Resume` shell-arg re-check, and NFC same-node canonicalization are
recorded above with current citations; the latest pass re-verified every
citation after the Prometheus-escaping/BOM/NFC and typed-enum commits
(including the stranded `cmd/katamaran-mgr` tests those commits left
referring to pre-move symbols) and recorded those controls in §4;
this pass re-verified citations after the adoption-bypass creator gate
(`ShouldDenyPodCreateForUser`, §4), the broadened `stripFDKeys`/
`readonly=` drops and `Idempotency-Key` dedup, and the `httpserve`
consolidation (`httpserve.PromLabelValue`), and corrected the drifted
rows they moved; this same-day follow-up re-verified every `file:line` citation after the pagination-bound (`advanceContinueToken`), QMP fast-path copy, zoned-IP rejection, padded-flag/socket rejection, tunnel-wrapper deletion, BOM/NFD canonicalization, clock-replay, factory `Quit`-context, readyz-envelope/loadgen-422, and watch-leak commits, and recorded those controls in §4; the latest pass re-verified citations after the Always-pull (`imagePullPolicy: Always` on all workloads/Jobs, §4), QMP terminal-status classification (`BlockJobStatus.IsTerminal`, §4), webhook cert padded-flag trim, manager readyz cache, clamped QMP progress percentages, and the new Job-render/stop-list fuzz targets, and recorded those controls in §4; re-verify rather than trusting them.

`SECURITY.md` names a private reporting contact and states there is no
promised response or fix-shipped SLA. The supported-version table there is
the only statement of what receives security fixes. Response readiness
(note only): the documented path from report to shipped fix is thin — a
private email report, then the `v*` tag trigger in
`.github/workflows/release.yml:19` (verify, build/push images with SLSA
`provenance: mode=max` and `sbom: true` attestations at `.github/workflows/release.yml:259`, GitHub
Release from the matching `CHANGELOG.md` section) once a fix lands on the
current line. There is no documented triage owner, acknowledgement, or
backport path beyond that; inventing one is an organizational decision
this file does not make. Security-relevant events without a durable audit
trail: dashboard actions attribute only by client address (no user
identity), Job creation is attributable only through apiserver audit
logs, and factory/QMP socket calls log at most a line in the daemon's
own stdout — none is tamper-evident.

Audit trail: the dashboard logs each request with method, path, status, and a
client-supplied `X-Request-Id` that is validated before use
(`internal/dashboard/middleware.go:68`, `internal/dashboard/middleware.go:131`).
The controller logs admission decisions and migration phase changes. Neither
is a tamper-evident audit log, and neither attributes a dashboard action to a
person, because the dashboard has no user identity.
