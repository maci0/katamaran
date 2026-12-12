# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

The project is pre-1.0 and carries no API stability promise. A minor release
(`0.x.0`) may break users, and every such change is listed under Breaking
changes or Removed; a patch release (`0.x.y`) carries fixes only. The release
workflow refuses to publish a tag that has no section below.

## [Unreleased]

## [0.12.0] - 2026-12-12

### Fixed

- Image builds: the Dockerfiles' `go mod download` step passed
  `-mod=readonly`, a flag that command does not accept, so every image
  build failed and the 0.11.0 release published no images. The flag stays
  on each `go build`, where a `go.mod`/`go.sum` mismatch is caught.
- CI `cross-build` runs one job per darwin/windows target; the four
  targets in one job never finished inside its 5-minute timeout, which
  also kept the `docker` job from running.
- The CI `docker` and release `images` jobs run on `ubuntu-latest`. The
  self-hosted runner has no Docker daemon but advertises `ubuntu-24.04`,
  so image jobs pinned to that label could land on it and fail.

## [0.11.0] - 2026-12-12

### Changed

- All four runtime images move from alpine 3.24 to alpine 3.25, with the
  `apk` pins updated to the 3.25 versions: `iproute2` 7.3.0-r0, `kmod`
  34.4-r0, `util-linux-misc` 2.42.4-r3 (`iputils` and `ca-certificates`
  unchanged).

### Fixed

- CI and the release `verify` job download Go modules before the offline
  (`GOPROXY=off`) vet, build, and test steps. A setup-go cache miss
  otherwise failed every Go job, which is why the 0.9.0 and 0.10.0 release
  runs published no images.
- The `setup-yamllint` action installs the hash-pinned yamllint into a venv
  with `pip`; `pipx` rejected the `-r`/`--require-hashes` install on every
  cache miss.

## [0.10.0] - 2026-12-12

### Added

- Manifest hygiene: every shipped workload now carries the full recommended-label set (`app.kubernetes.io/name|version|component|part-of|managed-by`, version pinned to `buildinfo.Version`), the privileged NFS e2e fixture gains a `preStop` drain hook with a covering grace period and drops unused capabilities, and `internal/manifests` pins both floors so a dropped label or hook fails the gate.
- Container security floor pinned by tests: `capabilities.drop: ["ALL"]`,
  `readOnlyRootFilesystem: true` (writable paths on volumes), an allowlist
  for `capabilities.add`, and the same label/`runAsNonRoot`/cap floors for
  heredoc-inline pods in `deploy/migrate.sh`/`scripts/minikube-test.sh`,
  which also gain the recommended labels; the DaemonSet's token mount joins
  the pinned token-free set.

- Hotplug attach is now idempotent: re-running `qmp-hotplug-disk` after a lost
  response converges on the already-attached device instead of failing on
  QEMU's duplicate node-name/device-id rejection.
- Fuzz coverage for the captured-QEMU-cmdline rewriter and the factory
  migration-meta watcher; the cmdline harness found and fixed bare-token
  sanitization bypasses, `readonly=` surviving on non-drive flags, and
  inherited-fd keys surviving outside `-netdev`/`-device`.
- Fuzz coverage for the orchestrator Job-template renderers (privileged
  YAML/`sh -c` sink) and the dashboard stop/list endpoints (rejected-stop
  side-effect freedom, scope-filtered pods, non-null arrays).
- Controller and factory observability: `katamaran-mgr` `/metrics` gains
  `katamaran_migrations_results_total{outcome}`,
  `katamaran_migrations_duration_ms_total` and
  `katamaran_migrations_duration_ms_bucket_total{bucket}`, and the
  `katamaran_migrations_worker_busy` /
  `katamaran_migrations_worker_saturated_total` worker-pool series behind
  the 32-concurrent-migration cap (migrations past the cap wait for the
  next reconcile tick; none are dropped). `katamaran-factory` counts
  offered/served/dropped VMs, empty-queue fallbacks, unavailable VMConfig
  responses, and watcher scan errors/panics, logged every five minutes
  and again at shutdown.
- `deploy/monitoring.yaml` gains a `PrometheusRule` with mgr and dashboard
  alerts (webhook fail-open, migrations failing, terminal status patch
  lost, worker saturation/panics, readiness and reconcile errors, and
  dashboard 5xx/watch failures). Applying that file requires a
  Prometheus Operator, like the ServiceMonitors it already carried.
- `warning` is accepted as an alias for the `warn` log level in
  `--log-level` on every binary (`internal/logging`, `deploy/migrate.sh`,
  and the orchestrator's `logLevel` validation, which forwards the value
  to the source/dest binaries). The Migration CRD has no `logLevel` field
  (`config/crd/migration.yaml` predates it), so `spec.logLevel: warning`
  was never a supported CRD spelling.
- The Migration CR `status` gains `sourcePodUID` (metadata.uid of the
  source pod as observed at dispatch). Recovery replays source cleanup
  against exactly that pod incarnation; a same-named replacement pod is
  left alone. It is controller-written, like the rest of `status`.

### Breaking changes

- The default RAM migration now enables multifd with 4 parallel channels on
  the entry points that previously defaulted to disabled: `deploy/migrate.sh`
  and dashboard `POST /api/migrate` (default 0 -> 4), and the Migration CRD
  (`spec.multifdChannels` default 0 -> 4). The `katamaran migrate` CLI and the
  Native orchestrator already defaulted to 4. Set `--multifd-channels 0` (or
  `spec.multifdChannels: 0`) for the previous single-connection behavior.
  Existing Jobs render the new default on their next migration; no stored data
  needs migration.
- An omitted downtime limit now defaults to 25ms on the entry points that
  previously forwarded 0: dashboard `POST /api/migrate` with no `downtime`
  field, and direct `RunSource` callers with `DowntimeLimitMS: 0`. Both now
  share `migcontract.DefaultDowntimeMS` (25) with the `katamaran --downtime`
  CLI default and the Migration CRD's `spec.downtimeMS` default, which did
  not change. QEMU treats downtime-limit 0 as unbounded, so an omitted
  value previously paused the guest with no cutover trigger on those paths;
  explicitly configured values are unaffected.
- The dashboard fails fast on a misconfigured `KATAMARAN_ALLOWED_NAMESPACES`:
  a value that names no namespace (e.g. only commas/spaces) or contains a
  malformed namespace now exits with an error at startup instead of silently
  allowing every namespace. Unset the variable for the allow-all posture.
- A missing or non-integer Migration CR field (e.g. `spec.downtimeMS`,
  `spec.multifdChannels`, `spec.sharedStorage`) is now rejected as
  `InvalidMigrationSpec` instead of being silently read as 0/false and
  migrated with the wrong parameters; previously-correct specs are unaffected.
- `katamaran-mgr` validates `--webhook-service` and `--webhook-namespace` at
  startup and exits on a malformed value instead of starting a webhook the
  apiserver can never dial. Valid values (the defaults included) are unaffected.
- Fail-fast validation rejects previously-accepted requests instead of
  starting a doomed Job: `stop` with an empty/`--` migration id, migration ids
  whose 36-char suffix is not a well-formed prefix+date prefix, and
  `replayCmdline` combined with an empty destination node. Correctly formed
  requests are unaffected.
- `katamaran-mgr` validates `--leader-namespace` and `--leader-name` as
  DNS-1123 values at startup (only when leader election is enabled, i.e.
  without `--skip-leader-elect`) and exits on a malformed value instead of
  failing later on the Lease object. Valid values are unaffected.
- Dashboard `POST /api/migrate` now rejects query-string parameters and
  repeated form fields with 400 instead of reading the first value and
  ignoring the rest. Put every field in the form body, once. The stop
  endpoints (`POST /api/migrate/stop`, `POST /api/ping/stop`,
  `POST /api/httpgen/stop`) now also reject query-string parameters with
  400, and every dashboard POST now rejects a repeated form field
  instead of reading the first value.
- `--help`/`-h` and `--version`/`-v` on the CLI-contract binaries now exit 2
  with `Error: unexpected arguments` when followed by stray positional
  arguments, instead of printing help/version and exiting 0. Drop the stray
  arguments.
- Structured-log keys renamed on every binary that calls
  `logging.SetupLogger`: JSON entries now use `@timestamp`, `log.level`,
  and `message`; the previous `time`/`level`/`msg` keys are no longer
  emitted. Text mode renames the same keys to
  `@timestamp=`/`log.level=`/`message=`. Update log queries that filter
  on the old keys.
- The controller now bounds concurrent migrations at 32 and rejects
  orchestrator requests whose `destIP`/`vmIP` address families differ or
  whose `tapIface`/`tapNetns` values fail the destination binary's own
  validation, instead of starting a Job that fails after submission.
- `katamaran-factory` now requires absolute `--listen`/`--watch-dir` paths
  (exit 2) instead of silently binding/watching relative to its working
  directory, where no client ever dials. The shipped defaults are absolute
  and are unaffected.
- Unknown-path and wrong-method responses on the dashboard non-API routes
  and every `katamaran-mgr` listener (debug and webhook) now return the
  JSON `{"error": ...}` envelope (405 with `Allow` for a known path)
  instead of net/http's `text/plain` body. Status codes are unchanged;
  clients parsing the plain-text body must switch to the envelope.
  Likewise the factory gRPC `Status`/`Config` report `Unavailable` after
  shutdown instead of a live-looking queue/config.
- Dashboard `/readyz` failures now return one generic JSON
  `{"error":"not ready"}` envelope (`application/json`, `no-store`)
  as the mgr debug listener's `/readyz` and every other dashboard
  error, instead of a `text/plain` body; the per-cause messages
  (`orchestrator not wired` / `apiserver unavailable: <err>`) stay
  in the server log only, so raw apiserver error text never
  reaches the wire. Status codes
  and the plain `200 ok` body are unchanged. Load-generator
  `Idempotency-Key` reuse now answers one `422` message
  (`...different load generator request`) on every path, instead of the
  claim race answering `...different load generator start`.
- Migration CR `status` is now a closed schema (`additionalProperties:
  false`): a status key the CRD does not declare is rejected at apply
  instead of being silently dropped. `spec` stays open, so an unknown key
  in a user-authored Migration is still pruned, not rejected at apply.
- `--multifd-channels` above 255 is now rejected at validation (including
  in the Migration CRD schema, new `maximum: 255`) instead of failing
  inside QEMU at `migrate-set-parameters`; QEMU's parameter is a uint8.
  Values 0-255 are unaffected.
- A caller deadline on `katamaran migrate` now exits 130 (signal) like an
  interrupt instead of 1; scripts keying on exit 1 for a timed-out run
  must treat 130 as aborted. Interrupts already exited 130.
- Migration IPs carrying an IPv6 zone (e.g. `fe80::1%eth0`) are now rejected
  at validation instead of being embedded as `%eth0` into tunnel/route
  commands and QEMU `tcp:`/`nbd:` URIs that fail deep inside the Job: the
  `katamaran` CLI (`--dest-ip`/`--vm-ip`), the Native orchestrator
  (`destIP`/`vmIP`), and the shared tunnel validation all refuse a zoned
  address. Zones name a host-local interface the remote endpoint cannot
  honor; pass the plain address. Unzoned addresses are unaffected.
- A migration whose `sourcePod` and `destPod` name the same pod (NFC-equal
  namespace and name) is now rejected at validation instead of starting a
  Job against a pod that is both ends of the transfer. Point `destPod` at
  a distinct pod.
- Padded QMP socket and config paths are now rejected instead of passing
  validation and then failing on a literal path with spaces: `--qmp` and
  `--replay-cmdline` on the source/destination binaries exit 2 on leading
  or trailing whitespace (a padded socket path is a different path on
  disk). `katamaran-factory probe --listen` likewise now rejects a
  relative path with exit 2 (`--listen must be an absolute path`) instead
  of reporting unhealthy (exit 1) forever against the absolute socket the
  server bound; the shipped absolute defaults are unaffected.
- `katamaran-factory` `Quit` with an already-cancelled or expired caller
  context now reports `Canceled`/`DeadlineExceeded` and does not shut
  the factory down, like every sibling RPC, instead of quitting as a side
  effect the gone caller never learns about. Subsequent `Status`/`Config`
  still report `Unavailable` after a real shutdown.

- Container-native hardening: adoption pods (pause ships no USER) now carry a
  non-root securityContext and resource requests/limits; the DaemonSet factory
  runs as uid 1000 (node-setup chowns the socket dir), the keepalive gained a
  readiness probe, the test NFS server gained TCP probes, and the dashboard's
  termination grace covers preStop plus its 30s shutdown. `internal/manifests`
  pins the floor (probes, resources, seccomp, allowPrivilegeEscalation,
  privileged allowlist) for every manifest in the tree.

### Fixed

- Dashboard `POST /api/migrate` answers 403 (not 400) for a disallowed
  `image`, matching the namespace allowlist; 502 (not 400) when the
  source-pod or destination-node lookup fails upstream in pod mode, and
  404 (not 400) naming the pod/node when the source pod or destination
  node does not exist. A missing orchestrator still answers 503, as in
  0.9.0.
- `katamaran_migrations_failed_total` now counts every migration that reaches
  a terminal failed phase, including watch-lost migrations the controller
  marks failed itself; it previously undercounted those.
- Dashboard load-generator starts (`POST /api/ping`, `POST /api/httpgen`)
  reject a repeated form field (e.g. `target`) with 400 instead of
  silently using the first value, matching `GET /api/status` cursors.
- Require Go 1.26.12 (`go.mod`, up from 1.26.9), build release images with
  Go 1.27.5 (`golang:1.27.5-alpine`, up from floating `golang:1.27-alpine`),
  and update `golang.org/x/net` to v0.65.0 (from v0.62.0) for security fixes.
  Hosts building from source now need Go >= 1.26.12.
- `deploy/migrate.sh` accepts `--cni-convergence-delay <seconds>` (0-600), matching
  the `katamaran` binary, the Migration CRD, and the Native orchestrator; it was
  previously rejected as an unknown option on the shell path.
- Test manifests pass the hardening floor: the NFS test server declares a
  pod-level seccomp profile, and the probe check exempts only the e2e pause
  fixtures (`kata-src`/`mig-helper`), which have no probe surface.
- Repeated dashboard `POST /api/migrate` submissions carrying the same
  idempotency key now converge on the first submission instead of starting
  a second migration.
- Padded `--addr`/`--webhook-addr` values (dashboard, `katamaran-mgr`) and
  a whitespace-only `KATAMARAN_MIGRATION_ID` are trimmed at startup instead
  of passing validation then failing in the listener, or stamping a blank
  correlation id on every log line.
- Dependency bumps since 0.9.0: `golang.org/x/net` v0.62.0 -> v0.65.0,
  `golang.org/x/term` v0.47.0 -> v0.49.0, `golang.org/x/sys` v0.49.0 ->
  v0.51.0 (indirect), `golang.org/x/text` v0.43.0 -> v0.45.0 (indirect),
  `k8s.io/api`/`apimachinery`/`client-go` v0.37.2 -> v0.37.4; GitHub
  Actions and Docker base-image pins updated.
- Identity text is canonicalized at the boundaries that compare it: a
  leading BOM and surrounding whitespace are stripped and the value is
  NFC-normalized, so an NFD-spelled (macOS) or BOM/space-padded namespace,
  node, or pod identity matches its NFC twin instead of being rejected as
  a cross-namespace reference or authorizing nothing. This covers the
  dashboard `KATAMARAN_ALLOWED_NAMESPACES` allowlist and form values, the
  Migration CR namespace pin (`spec.sourcePod`/`spec.destPod` namespaces
  are stored NFC), and factory VM offers. ASCII DNS-1123 values are
  unaffected.
- Pod-mode destination now derives its tap from the resolved sandbox
  (`tap0_kata` in the QEMU PID's netns) when `--tap`/`--tap-netns` are
  omitted, so the documented sch_plug buffering runs instead of silently
  skipping with "No TAP interface specified". Explicit flags still win;
  supplying `--tap-netns` without `--tap` outside pod mode now warns that
  it is ignored.
- The dashboard home page no longer carries a fabricated `Last-Modified`
  (derived from process start): the embedded page has no mtime, so it
  cannot answer 304 to a future-dated `If-Modified-Since` from a previous
  pod. Clients revalidate by fetching the page.
- The adopted shim's log file (`/var/log/katamaran-shim/shim.log`) is now
  owner-only (`0600`, directory `0750`, pre-existing files re-chmodded on
  startup) instead of world-readable `0644`: the log carries argv,
  including QEMU cmdline paths. Node-local unprivileged readers lose
  access; read it as root or the shim user.
- Padded `katamaran` CLI flag values are trimmed before validation (tap,
  IPs, pod name/namespace, emit/replay cmdline paths, and each
  `--drive-id` list entry), matching the daemons' `--addr` trimming, so a
  manifest-padded value no longer becomes a literal filename or a drive
  ID with a leading space. `--qmp` is deliberately not trimmed (see
  Breaking changes).
- Paginated Kubernetes lists (controller reconcile, orchestrator pod/job
  discovery) now fail when the apiserver returns a continue token that
  repeats, instead of refetching the same page forever.
- `make check` is green again on a fresh clone: three overlong alert
  descriptions in `deploy/monitoring.yaml` are folded under the
  yamllint 360-column limit (parsed values unchanged). Two CI-only
  checks now have local entries: `make cross-check` runs CI's
  darwin/windows cross-build-and-vet job locally, and `make fmt`
  applies the `gofmt -s` fix `make vet` reports. `make doctor` now
  reports whether the module cache is actually populated, and
  `make smoke` rebuilds `bin/katamaran` after `scripts/test.sh`
  moves it into its scratch dir.

## [0.9.0] - 2026-11-13

### Added

- Katamaran is licensed under the [GNU General Public License, version 3 or later](LICENSE) (`GPL-3.0-or-later`).
- Private security vulnerability reporting contact (`maci.stgn@gmail.com`) published in `SECURITY.md`.
- Fuzz testing for OCI bundle sandbox-id decoding and status cursors.

### Changed

- `katamaran-mgr` no longer serves `/debug/vars` unless started with
  `--enable-debug`, matching `katamaran-dashboard`. `/metrics` is unchanged
  and still carries the controller counters.
- Dashboard durations round cleanly while keeping progress percentages exact.
- Shared migration deadline and signal context across components.
- Bumped Go dependencies: `golang.org/x/net` v0.62.0, `golang.org/x/sys` v0.49.0, `golang.org/x/term` v0.47.0, `google.golang.org/grpc` v1.85.0, `k8s.io/api` v0.37.2, `k8s.io/apimachinery` v0.37.2, `k8s.io/client-go` v0.37.2.
- Bumped GitHub Actions: `actions/dependency-review-action` v4.10.0 digest, `docker/login-action` v4.8.0, `softprops/action-gh-release` v3.0.4.

### Fixed

- `podWaitTimeoutSeconds` is capped at 3600, the Migration CRD schema's
  maximum. `Validate` previously accepted up to 86400, so a pod wait the
  apiserver rejects was submitted by callers that bypass admission.
- Binaries are built with `CGO_ENABLED=0` and linker flags `-B none
  -buildid=`, so a host with cgo enabled no longer produces a dynamically
  linked ELF and the Go build ID no longer changes between otherwise
  identical builds. The four Dockerfiles set `GOTOOLCHAIN=local` and use
  the same linker flags.
- A retried migration whose source Job create had already been persisted
  (the API server answered `AlreadyExists` after a lost response) failed
  the whole migration and deleted the running destination Job. The source
  Job name is the migration ID, so an existing Job is the same submission
  and is now treated as success. A genuine create failure still removes
  the destination Job.
- The dashboard ping load generator now probes once a second. iputils, the
  ping the dashboard image ships, rejects a sub-second `-i` for the
  unprivileged user the image runs as, so the previous 200ms interval made
  every probe exit before recording a sample.
- The e2e and downtime-sweep scripts treat both `uname -m` spellings of the
  arm64 target (`aarch64` and `arm64`) as arm64, and the TCG QEMU wrapper is
  written with LF line endings so a macOS host can hand it to a Linux node.
- Re-offer rewritten `migration-meta.json` and surface fsync/close errors.
- Filter Kata pod lists and optimize `/proc` scanner allocations.
- Reassemble child log lines split across character boundaries.
- Accept all valid spellings of IPv6 addresses in dashboard and CLI.
- Drop recovered migration progress entries and reject unknown/repeated status query parameters.

## [0.8.1] - 2026-10-15

### Fixed

- `go.mod` go directive on 1.26.9, clearing the stdlib advisories
  govulncheck flagged against 1.26.6 (GO-2026-6617, -6613, -6612, -6611,
  -6610, -6609, -6608, -6607, -6605, -6603, -6600, -6599), including
  GO-2026-6600 and GO-2026-6599 in `html/template`.
- All four Dockerfiles pin the golang builder at go 1.27.2 (previously
  1.27.1), so the shipped binaries carry the patched stdlib. The image
  sets `GOTOOLCHAIN=local`, and govulncheck reads the `go` directive
  rather than that image.
- `golang.org/x/net` v0.60.0, the published fix for the HTTP/2 advisories
  govulncheck also reported in v0.59.0 (GO-2026-6617, -6612, -6611,
  -6610, -6603).

## [0.8.0] - 2026-10-15

### Added

- `schema` on the user-facing commands prints a CLI Spec 0.3 document and needs no cluster, no config, and no network. `schema <command>` returns that document filtered to the command.
- `-o` / `--output` accept `auto`, `text`, or `json` before the command. `auto` stays text on a pipe. `version` and `--version` print `{"version":"..."}` in JSON mode. A usage exit (2), a failure exit (1), or a signal exit (130) then ends with an error object on stderr when JSON mode is explicit.
- Log format stays on stderr. `KATAMARAN_*` marker lines and orchestrator status lines stay the bytes they were.

## [0.7.0] - 2026-09-29

### Added

- `SECURITY.md`: supported versions and in-scope issues, stating plainly that
  no private disclosure channel is configured rather than naming one.
- `KATAMARAN_ALLOWED_NAMESPACES` on the dashboard: a comma-separated
  namespace allowlist. `/api/pods` omits pods outside it and
  `POST /api/migrate` answers 403 for a `source_pod_namespace` or
  `dest_pod_namespace` outside it, matching the pin the Migration CRD
  applies to `spec.sourcePod` and `spec.destPod`. Unset leaves the
  dashboard cluster-wide, as before.
- `deploy/metrics-services.yaml`, holding the mgr and dashboard metrics
  ClusterIP Services. Plain core/v1, so it applies on any cluster.
- `deploy/job-rbac.yaml`, holding the `katamaran-source` ServiceAccount and
  its ClusterRole and ClusterRoleBinding. The migration Job templates pin
  `serviceAccountName: katamaran-source` and all three Job producers
  (katamaran-mgr, the dashboard, `deploy/migrate.sh`) need it, so the
  objects moved out of `deploy/dashboard.yaml` to a file every install path
  applies. A katamaran-mgr-only install previously produced Jobs stuck on
  `serviceaccount "katamaran-source" not found`.
- `deploy/monitoring.yaml`, holding the ServiceMonitors for those Services.
- Removed `scripts/manifests/kata-pod.yaml`. No script or document applied it,
  `pod-src.yaml` and `pod-dest.yaml` had superseded it, and it still named a
  pause-image container `nginx` with a `containerPort: 80` nothing listened on.
- `internal/manifests`: a test that decodes every first-party manifest into
  typed API objects and checks the references between them, standing in for
  a schema validator. It rejects a field the API type does not define, a
  `serviceAccountName` no install manifest declares, a `roleRef` or binding
  subject that resolves to nothing, a ServiceMonitor whose selector matches
  no Service, an install object with no `metadata.namespace`, and a CRD whose
  name, scope or storage version is wrong.
- `make lint-js`: Biome lints the dashboard's hand-written JavaScript, and
  `make check` plus a CI job run it. The file set is scoped in `biome.json`
  so the vendored bundles under `internal/dashboard/assets/` stay out.
- `make lint-yaml`: yamllint lints every tracked `.yml`/`.yaml` file
  (manifests, CRDs, Job templates, kind configs, and the workflows), and
  `make check` plus CI and the release gate run it. `.yamllint` keeps the
  defect rules and disables only the stylistic ones, each with a reason.
- `docs/THREAT_MODEL.md`: a risk-ranked threat model naming the trust
  boundaries and the file that implements each control.
- The recommended `app.kubernetes.io/*` labels on the DaemonSet, the mgr
  and dashboard Deployments and Services, and both Job templates.
- `docs/INSTALL.md` documents pulling the four published GHCR images for a
  release, and the retag the DaemonSet install expects.

### Breaking changes

- `deploy/dashboard.yaml` no longer creates a ClusterIP Service in front of
  the dashboard UI. The dashboard ServiceAccount can list, patch, and delete
  pods in every namespace and creates hostPID migration Jobs, so the Service
  handed an admin surface to every pod in the cluster. Upgrade: any
  `kubectl port-forward -n kube-system svc/katamaran-dashboard 8080:8080`
  or Service-backed ingress, monitoring rule, or `curl` that named that
  Service must be repointed at `svc/katamaran-dashboard-metrics`, which
  now serves the UI on the same port 8080 through the apiserver proxy.
  Applying the new manifest on an existing deployment leaves the old
  Service in place until it is deleted by hand.

### Changed

- `GET /api/status` answers `400` naming the field when `logs_after` or
  `pings_after` is not a non-negative integer. It previously fell back to a
  full snapshot, so a client stuck on a bad cursor never learned why its
  incremental view stopped advancing. Omitting a cursor still returns the
  documented full snapshot.
- `/api/ping` and `/api/httpgen` apply the same `target`-only allowlist to
  the query string they already applied to the form body. A misspelled
  query parameter now answers `400` instead of being dropped while the
  request starts a generator with a defaulted target.
- `deploy/migrate.sh --help` lists its exit codes, matching every binary in
  the project: 0 on a completed migration, 1 on a runtime error, 2 on an
  argument or configuration error.
- `make lint-shell` also enables ShellCheck's `add-default-case` and
  `quote-safe-variables`.
- The dashboard's `/api` route table is now a single declaration. The 405
  `Allow` header is derived from the registered mux patterns instead of a
  hand-maintained copy, so a newly added endpoint can no longer answer 404
  to a client that probes it with the wrong method.
- `deploy/dashboard.yaml` no longer creates a ClusterIP Service in front
  of the dashboard UI. The dashboard ServiceAccount can list, patch, and
  delete pods in every namespace and creates hostPID migration Jobs, so
  the Service handed an admin surface to every pod in the cluster. Reach
  the UI with `kubectl port-forward -n kube-system
  svc/katamaran-dashboard-metrics 8080:8080`.
- The build flags live in one Makefile pattern rule, with
  `-buildvcs=false`, `-trimpath`, and `-mod=readonly` applied to every
  binary, so no command can pick up different flags than the others.
- The release pipeline runs `make repro-check` in its verify job. A build
  that reads host state is now caught before images are pushed to GHCR
  rather than shipped silently.
- `scripts/e2e.sh` builds the katamaran image with `make image` instead of
  invoking the container engine directly, matching the katamaran-mgr path
  it already used. Both images are built with the same flags and both
  archives land in the repository root instead of the caller's cwd.
- The `katamaran-factory` image owns `/var/run/katamaran`, so the
  non-root user it runs as can still create the runtime socket directory.
- The node sandbox scan matches needles in a single pass over `/proc`
  instead of one pass per needle.

### Fixed

- The in-flight migration guard no longer matches a same-named pod in another
  namespace. Migration Jobs from every namespace land in `kube-system` and
  carried only `katamaran.io/source-pod` (the pod name), so a Migration for
  `web` in one namespace joined the running migration of `web` in another and
  that migration's status was written to the wrong Migration CR. Jobs now also
  carry `katamaran.io/source-pod-namespace` and the guard selects on both.
- `TestReadAdoptedSandboxID` called `readAdoptedSandboxID` as a one-value
  function, so the adopted shim's test package failed to compile and `make
  vet` and `make test` failed. The test now checks the error the signature
  returns, and the malformed-JSON case asserts that a config.json which
  cannot be decoded is an error rather than an empty annotation.
- A Job whose `spec.activeDeadlineSeconds` overflows no longer reads as already
  expired to the orchestrator's in-flight guard. `inflightForSourcePod`
  multiplied the apiserver's int64 by `time.Second` without a bound; past
  9223372036 the product wraps to a negative `time.Duration`, and since the
  guard compares an elapsed time against that bound, a fresh Job looked
  reaped instantly. The guard would then hand out a second migration ID for a
  pod whose first migration was still running. The conversion now saturates
  (`secondsAsDuration`), so an unbounded deadline reads as "no realistic
  expiry", which is what it means.
- `spec.cniConvergenceDelaySeconds` is bounded at 600 seconds, matching the
  CRD schema's maximum. The value is rendered into the source Job as
  `--cni-convergence-delay <N>s`, which `time.ParseDuration` rejects above
  9223372036, so an oversized value crashed the already-submitted Job on
  startup instead of being rejected as a bad request. This was the only
  seconds-valued field without an upper bound.
- The migration log line's RAM percentage is rounded and clamped to `[0,100]`
  (`transferPercent`) instead of truncated, matching the progress bar's
  `Math.round` + `Math.min`/`Math.max` in `index.html`. A transfer at 99.9%
  read "99%" in the log while the bar beside it read 100%, and a negative
  count scraped from a source pod log printed a negative percentage.
- Replaying the `--replay-cmdline` dest Job submit no longer fails a live
  migration. `stageThenStartDest` treated an `AlreadyExists` create as a hard
  error, so a duplicated staging pass (or a create whose response was lost
  after the API server persisted it) ran the failure path and deleted the
  still-running source Job. It now reuses the existing dest Job, the same
  rule `Resume` already applied.
- `deploy/migrate.sh` no longer deletes a running migration when it is
  re-run. The pre-flight cleanup removed both Jobs for the `JOB_SUFFIX`
  unconditionally, so a second invocation targeting a migration still in
  flight aborted it. It now reaps only Jobs that reached a terminal
  condition and stops with an error when one is still running. Re-running
  after a finished migration is unchanged.
- Fake QMP test servers bind in a short `os.MkdirTemp` directory
  (`testutil.ShortTempDir`) instead of `t.TempDir()`. On macOS the long
  `/var/folders/...` names overrun the 104-byte `sun_path` limit and the
  listen failed with a bare `bind: invalid argument`. An over-long path is
  now reported with the offending path.
- The dest side probes for `cgroup.controllers` before writing
  `cgroup.procs`. On a cgroup v1 host the mkdir succeeded on a tmpfs and
  the write created a regular file the kernel ignores, logging a
  re-parent that never happened; it now warns and skips the move.
- `scripts/build-minikube-modules.sh` uses `sed -i.bak` instead of the
  GNU-only bare `-i`, which BSD sed rejects.
- `/proc` paths are built with `filepath.Join` rather than string
  concatenation, matching the rest of the tree.
- A rejected `katamaran` flag value exits 2, the documented argument-error
  code, instead of 1. `--tap`, `--tap-netns`, `--drive-id`,
  `--multifd-channels`, and `--emit-cmdline-to` were validated inside the
  migration, after the run had started, so a typo looked to a script like a
  failed migration. The checks are now shared between the CLI and the
  migration package and run before anything starts.
- A QMP line above the 4 MiB cap now latches the client into a desynced
  state and fails every later command with `qmp.ErrDesynced`. Previously the
  oversized fragment was consumed while the rest of that line stayed queued,
  so each subsequent read returned its tail and the source's STOP-poll loop
  retried until the migration budget ran out.
- The source migration binary checks every stdout marker write. A failed
  `KATAMARAN_CMDLINE_AT` or `KATAMARAN_CMDLINE_B64` write now aborts the
  migration at once instead of letting the dest side discover the gap five
  minutes later, after the guest is paused; a failed progress, phase, result
  or VMConfig marker is logged.
- The dashboard bounds a migration it starts with `migrateRunTimeout`. A
  wedged apiserver used to block the poll loop forever, leaving `isMigrating`
  set and answering 409 to every later `POST /api/migrate`.
- The adopted shim recovers from a panic in the ttrpc server and in the exit
  watcher. Either one previously killed the process and left containerd
  without a task to Wait on or Kill while QEMU kept running.
- The adopted shim reports an unreadable OCI `config.json` instead of
  falling back to `katamaran-dest`, which could hand it a different pod's
  QEMU pid, and it logs cgroup removal failures that leave a directory the
  next pid lookup scans.
- The dest binary returns an error when a stale socket cannot be removed,
  rather than letting `waitForSocket` report the dead path as ready.
- The factory watcher no longer marks a migration metadata file as seen when
  it fails to parse, so a transient read anomaly no longer hides that
  migration from every later scan.
- The controller logs when `spec.sourceCleanup` is requested but no discoverer
  is configured, instead of silently leaving the source pod running after a
  successful migration.
- The orchestrator's job-scheduling timeout joins the last list error with the
  deadline error, so `errors.Is` and `errors.As` see both causes.
- `scripts/build-minikube-modules.sh` no longer pipes the container build
  into `grep | head`. A build whose output matched nothing failed the
  script under `pipefail`, and a real build failure printed none of its
  own error. The full log is kept and the last 40 lines are shown on
  failure.
- The dashboard's ICMP ping subprocess runs under `LC_ALL=C`, so a host
  locale can no longer change the output it parses, and the HTML it
  serves declares `charset=utf-8`.
- Migration, webhook, and shim error paths log the failure they used to
  drop: an unreadable `persist.json`, a failed cgroup move, a stuck-in-Running
  pod found by the node scan, an AdmissionReview with no request, and a
  dropped shim log record.
- The destination's writable nvdimm copy now reports a failed `close`. The
  copy is a multi-hundred-MB write whose result dest QEMU maps as VM memory,
  so a close that could not flush was silently handing the VM a truncated
  image; it now fails the copy and removes the temp file like any other
  write error.
- A duplicate migration registration no longer builds a run it discards.
  `startRun` claims the migration id before creating its cancel context and
  update channel, so a join racing a live run leaves nothing behind.

### Security

- Cmdline replay no longer lets a captured source QEMU argv name a host path
  on the destination node. Every `-qmp` socket is repinned to the dest sandbox
  dir, `-monitor` and `-pidfile` are dropped, and a `-chardev file` backend is
  dropped, closing a VM-monitor takeover and an arbitrary root file write in
  the privileged dest job.

### Fixed

- Dashboard list endpoints answer `[]` instead of `null` when empty.
  `GET /api/history` and the `history` array in `GET /api/status` served a
  JSON null on a dashboard that had not completed a migration, while
  `logs` and `pings` in the same response already served `[]`; a client
  iterating `history` threw. `GET /api/nodes` and `GET /api/pods` now
  normalize an empty result the same way at the handler.
- Developer tooling on arm64 hosts, which the release images and the
  arm64 CI job support. `scripts/sweep.sh` hardcoded
  `qemu-system-x86_64` and the x86-only `q35,kernel_irqchip=split` machine
  type for its destination helper VM, so the sweep could not run on an
  aarch64 node; both now come from the node's `uname -m`.
  `scripts/build-minikube-modules.sh` built the kernel modules with an
  x86_64 Buildroot toolchain regardless of the node's architecture, and a
  module that failed to `insmod` was only a warning, so the mismatch
  surfaced later as a `sch_plug` qdisc error. It now selects the toolchain
  from the node architecture, rejects architectures it cannot build for, and
  fails when a module does not load. `scripts/build-minikube-iso.sh` is
  amd64-only upstream, so it now refuses to run on another host, and
  `scripts/e2e.sh` only offers the custom ISO on x86_64.
- `KATAMARAN_POD_WAIT_TIMEOUT` on the mgr now fails at startup (exit 2)
  when it is not a valid Go duration or is not positive, instead of
  logging a warning and running on the 60s default. The resolution also
  moved ahead of the Kubernetes client construction, so a bad value is
  reported before any apiserver connection. An explicitly set
  `--pod-wait-timeout` still wins over the variable, as documented.
- `KUBERNETES_SERVICE_PORT` is validated as a number before it is
  concatenated into the in-cluster apiserver URL. A non-numeric value
  previously surfaced as a TLS or "no such host" error that named
  neither the variable nor its value.
- The rendered Jobs' `activeDeadlineSeconds` and the controller's
  `StatusTimeout` now come from one constant, `migration.JobActiveDeadline`,
  with a test that fails if either Job template drifts from it. A Job
  deadline shorter than the constant silently truncates migrations the
  controller still believes are running.
- `docs/USAGE.md` documents all five runtime environment variables, with
  which binary reads each and whether it is required, instead of only
  `KATAMARAN_MIGRATION_ID`.
- `deploy/monitoring.yaml` extraction. The metrics Services and
  ServiceMonitors moved out of `deploy/dashboard.yaml` so that manifest
  applies on a cluster without a Prometheus Operator, and the mgr's
  scrape objects no longer ship in the dashboard's file.
- `deploy/migration-example.yaml` named a source pod (`kata-demo`) and
  dest node (`kata-worker-b`) that no manifest in the tree creates. It
  now points at the pod the tutorial deploys, `nginx-kata` in the
  default namespace, and at that profile's second node.

## [0.6.0] - 2026-09-28

### Changed

- Docker base image digests for golang 1.27-alpine and alpine 3.24.
- GitHub Actions: docker/setup-qemu-action v4.4.0,
  docker/setup-buildx-action v4.4.1, docker/build-push-action v7.4.0,
  softprops/action-gh-release v3.0.3, and a refreshed
  actions/dependency-review-action pin.
- `go.mod` on k8s.io v0.37.1, google.golang.org/grpc v1.84.0,
  github.com/containerd/containerd/api v1.12.0, and
  github.com/containerd/ttrpc v1.2.10.

## [0.5.0] - 2026-09-18

### Added

- Prometheus scrape targets for mgr and dashboard counters: metrics
  Services plus ServiceMonitors in `deploy/dashboard.yaml`.
- License notices for the vendored Chart.js 4.5.1 and Tailwind 3.4.17
  dashboard assets.
- `make check`, one local contributor target that runs the same
  vet/test/smoke/fuzz/lint-shell gate CI uses, then builds every binary.

### Changed

- `KATAMARAN_MIGRATION_IMAGE` is required on katamaran-mgr and the
  dashboard. They refuse to start when it is unset, and every Migration
  `spec.image` must match it exactly, including after a controller
  restart. `deploy/manager.yaml` and `deploy/dashboard.yaml` set
  `localhost/katamaran:dev`; replace that with a trusted image (prefer
  a digest) before deploying.
- Deployment shutdown for mgr and dashboard: HTTP servers keep serving
  until in-flight requests finish, main waits before exiting, and
  `/readyz` returns 503 once termination starts. Both deploy manifests
  add a 5s preStop sleep and 40s `terminationGracePeriodSeconds`.
- Controller Migration list reads are paginated.
- Dashboard Chart.js is loaded only when a history series exists, and
  form controls use the hull palette.
- Source and dest Job templates `exec` katamaran so Kubernetes SIGTERM
  reaches the binary instead of the wrapper shell.
- `go.mod` on k8s.io v0.37.0, golang.org/x/net v0.59.0,
  golang.org/x/sys v0.48.0, and google.golang.org/grpc v1.83.2.
- All four Dockerfiles pin the golang builder at 1.27-alpine and the
  runtime at alpine 3.24.
- GitHub Actions: checkout v7.0.1, setup-go v7.0.0, cache v6.1.0,
  docker setup/build/login v4, and softprops/action-gh-release v3.0.2.
- Go builds use `-mod=readonly -buildvcs=false` in the Makefile and
  Dockerfiles. `make vet` fails on gofmt drift and tool errors, and
  `make lint-shell` enables extra ShellCheck checks.

### Fixed

- Adoption pods keep the source workload's selector labels, so the
  admission webhook does not deny the replacement it just created.
- Storage mirroring fails closed on stale or terminal ready Jobs,
  cleans up after partial startup, and reports a stable error order.
- Migration cleanup is retry-safe after a controller restart; dest
  staging failure deletes the source Job; `migrate.sh` exits non-zero
  when the dest Job wait fails.
- Recovery poll budget is bounded so a stalled Job list fails closed,
  and discovery is bounded by the dispatch `StatusTimeout`.
- Status channel shutdown is synchronized; phase event time is the
  event time, not the delivery time; completion logs keep the original
  failure.
- Cmdline replay preserves QEMU argument bytes and applies tap
  defaults independently of other replayed flags.
- Auto-downtime: dashboard validation and latency stats honor the
  checkbox, the downtime field stays enabled after unchecking it, and
  sub-millisecond RTT rounds up in the source budget.
- Shim log growth is bounded at runtime; capped log and command output
  stay on UTF-8 rune boundaries.
- Dashboard unknown-field errors are reported in sorted key order;
  loadgen reaps ping processes when scanning ends.
- Smoke tests no longer clobber `bin/katamaran`, exercise stale
  binaries, or fail spuriously under `pipefail`.
- Hot-plug helper help and usage exits are correct.

### Security

- `google.golang.org/grpc` v1.83.2, which fixes GO-2026-6443 (server
  panic on missing authority or Host headers). The factory gRPC server
  is on that path.

## [0.4.2] - 2026-08-26

v0.4.0 and v0.4.1 were tagged but their release runs failed before
publishing anything: no images, no GitHub Release. Everything below
ships under v0.4.2.

### Added

- Kata sandbox adoption. A migrated VM can now be handed back to
  Kubernetes as a running pod instead of being left as a bare QEMU
  process. `spec.adoptVM: true` on a Migration makes the controller
  create an adoption pod on the destination node once the migration
  succeeds. Three pieces make that work:
  - `katamaran-factory`, a gRPC server implementing Kata's
    `CacheService` (`GetBaseVM` / `Config` / `Status` / `Quit`). It
    watches `/run/vc/vm/` for the `migration-meta.json` the dest Job
    writes and serves the migrated VM's state to the Kata shim. Runs
    as a DaemonSet sidecar; the init container points Kata's
    `vm_cache_endpoint` at its socket.
  - `internal/migration`'s `surviveContainerExit`, which re-parents the
    migrated QEMU (and its KVM helper kernel threads) into
    `/sys/fs/cgroup/katamaran-adopted/<sandbox-id>` so it outlives the
    dest Job container's cgroup.
  - `containerd-shim-katamaran-adopted-v2`, a containerd v2 shim that
    attaches to that surviving QEMU and exposes it as a containerd task.
    It serves both the v2 and v3 TTRPC TaskService APIs (containerd
    2.2.x dispatches to v2), resolves the pid from the surviving cgroup,
    and implements Create/Start/State/Wait/Kill/Delete/Connect/Pids.
    Enabled by `config/crd/runtimeclass-adopted.yaml`. Exec, checkpoint,
    and QMP pause/resume are not wired.
- Validating admission webhook on katamaran-mgr that denies replacement
  pods while an adoption is pending, closing the race where a workload
  controller sees zero replicas between the source-pod delete and the
  adoption-pod create and dispatches a cold replacement. Covers
  ReplicaSet (so Deployments), StatefulSet, DaemonSet, and Job owners.
  Certificates are self-signed in-process (ECDSA P-256) and the
  `caBundle` is patched by the leader only, so no cert-manager
  dependency. `failurePolicy: Ignore` keeps the cluster usable when mgr
  is down. New flags: `--webhook-addr`, `--webhook-service`,
  `--webhook-namespace`, `--disable-webhook`.
- Multi-disk migration. `--drive-id` accepts a comma-separated list.
  Source issues a `drive-mirror` per drive and waits for every mirror to
  reach Ready before RAM pre-copy; dest exports each drive from a single
  NBD server.
- Automatic destination node selection. `spec.destNode` is now optional.
  When omitted the controller copies the source pod's nodeSelector and
  tolerations onto the dest Job, adds anti-affinity excluding the source
  node, and lets the scheduler place it. New `spec.destNodeSelector`
  constrains that choice by label without naming a node.
- `spec.sourceCleanup` controls the source pod after a successful
  migration: `none` (default), `delete`, or `orphan` (strip
  ownerReferences, then delete, so the owner does not reschedule).
- Mid-flight controller-restart recovery via
  `Orchestrator.Resume(ctx, id, req) (created bool, err error)`. If the
  mgr leader dies between source-Job and dest-Job creation in
  ReplayCmdline mode, the new leader re-runs the staging step on every
  reconcile tick instead of letting the migration stall until
  StatusTimeout. Counted by `katamaran_migrations_resumed_total`.
  `orchestrator.SourceJobName(id)` / `DestJobName(id)` expose the
  `katamaran-{source,dest}-<id>` naming the recovery path needs.
- Per-migration Prometheus gauges on the controller's `/metrics`,
  labeled by `migration_id`: `katamaran_migration_ram_transferred_bytes`,
  `_ram_total_bytes`, `_phase`, `_downtime_ms`, `_applied_downtime_ms`,
  `_rtt_ms`. Sourced from the existing progress markers, no new QEMU
  queries.
- `dest-starting`, `src-starting`, and `cutover` phases in the status
  stream, so a migration's progress is visible before RAM transfer
  starts and at the VM pause.
- Dashboard migration history: last 100 completed migrations in memory,
  served by `GET /api/history` and included in `GET /api/status`, with a
  UI table. Resets on restart.
- `spec.cniConvergenceDelaySeconds` and the `--cni-convergence-delay`
  flag, a per-migration override for how long the source holds the IP
  tunnel open after cutover while the CNI rebinds the pod.
- `make lint-shell`, which shellchecks every tracked `.sh` file via
  `git ls-files` so scripts added outside `scripts/` cannot escape
  linting. CI runs it, plus a native arm64 job for vet, tests, and fuzz
  seeds.

### Changed

- Dashboard Tailwind and Chart.js are vendored under
  `internal/dashboard/assets/` and served same-origin via `go:embed`
  with versioned filenames. The CSP no longer lists any CDN origin. This
  removes unverified remote script execution from an origin that can
  start and stop live VM migrations, and makes the UI work on air-gapped
  clusters. Chart.js bytes were verified against the SRI hash already
  pinned in-tree.
- `deploy/manager.yaml` is the manager manifest's home; it moved out of
  `config/crd/`. The dashboard command was renamed to match its binary.
- Dest Job memory limit raised 4Gi to 8Gi to cover the `/dev/shm`-backed
  memory-backend-file allocation, which is charged to the container's
  cgroup. The previous limit OOMKilled larger VMs.
- Source's wait for the dest QEMU raised 25s to 60s. On a freshly added
  worker, dest scheduling plus image pull plus virtiofsd bind plus QEMU
  spawn overran the old budget and the first `migrate` hit connection
  refused.
- Job `activeDeadlineSeconds` and the controller's `StatusTimeout` both
  rounded up to 4h to cover drive-mirror on large disks plus CNI
  convergence. The previous 900s silently capped mirroring at 15
  minutes.
- Controller and dashboard reads come from the apiserver watch cache
  rather than quorum reads, source pod logs are followed rather than
  re-fetched on a rolling window, and transferring-phase status patches
  are coalesced to one per 10s. One poll tick of staleness in exchange
  for far less apiserver and etcd load.
- A source-side QMP stall after the VM pause is treated as a successful
  handover rather than an error: kata-shim routinely tears the source
  QEMU down once the destination has resumed.
- RBAC: katamaran-mgr gains pod `create`/`patch`/`delete` for adoption
  and source cleanup, and scoped `get`/`update` on its own
  ValidatingWebhookConfiguration so it can patch its `caBundle` and
  nothing else. The webhook Service routes only to the leader replica.
- Byte sizes in the dashboard use IEC units, and migration duration is
  measured on the monotonic clock.
- `go.mod` on k8s.io v0.36.4 and protobuf v1.36.12.

### Removed

- `orchestrator.ErrReplayCmdlineNotSupported` and the `*rest.Config`
  field on `native`. Both were load-bearing only for the v0.1.x
  SPDY/stager-pod cmdline-replay pipeline removed in v0.2.0.
  `NewFromClient(cs)` is now fully featured, tests included.
- `katamaran-dashboard` Role: `pods/exec create` and namespaced `pods
  create`/`delete`. The in-process orchestrator needs only `jobs
  create/delete/get/list/watch`, `pods get/list/watch`, and `pods/log
  get`. Cluster-scope `pods delete/patch` stays for source-pod cleanup.
  Apply the updated `deploy/dashboard.yaml` when upgrading.
- v0.1.x SPDY-era RBAC grants and the doc lines describing them.

### Fixed

- Dest Job cleanup runs on a cancellation-proof context, so a Migration
  CR deleted while Apply is still waiting for dest scheduling no longer
  orphans Jobs until their `activeDeadlineSeconds` expires.
- CR deletion is deferred until the worker registers its cancel func,
  and in-flight dispatch is cancelled on delete.
- Abandoned status streams and the config poller exit instead of
  wedging; orchestrator shutdown is bounded; QMP timeouts are reported
  as timeouts rather than generic failures.
- The migrate stop endpoint actually calls `Orchestrator.Stop`.
- Errors that previously vanished are surfaced: poller failures, stop
  path failures, pending-mark failures, dest migration cleanup, and shim
  failures.
- Marker integers that are malformed or out of range are rejected in
  `parseInt64` instead of being silently coerced.
- Pod references in the Migration CRD are validated against DNS-1123 and
  pinned to their own namespace. Source pod log URL paths are
  URL-encoded so a name containing `/` cannot address `/exec` or `/log`.
- Temporary cmdline files are removed at exit and on failure paths, the
  factory VM queue is bounded, and shim log growth is capped.
- `GetBaseVM` does not block when the queue is empty; it returns
  Unavailable so kata-shim falls back to cold VM creation instead of
  stalling every fresh sandbox.
- Arch-specific Kata QEMU binary is picked for cmdline replay.
- Certificate validity uses calendar years and timestamps are UTC.
- Stale shim sockets are cleaned up, and the dest Job is removed when
  re-rendering fails.
- `go.mod` go directive on 1.26.6, clearing the stdlib advisories
  govulncheck flagged against 1.26.2 (GO-2026-6218, -6091, -6090, -6089,
  GO-2026-5972, -5856, GO-2026-5039, -5038). This shipped in the v0.4.1
  tag, one commit before v0.4.2; it is recorded here because the v0.4.1
  notes were folded into this section.
- All four Dockerfiles pin the golang builder at go 1.26.7 (previously
  1.26.2), so the shipped binaries carry the patched stdlib and not just
  the analysis. The old pin could not build against the raised go
  directive at all: the image sets `GOTOOLCHAIN=local`.
- `make lint-shell` passes on the shellcheck build CI runs, which reports
  a trap-invoked cleanup as SC2317 where newer builds report SC2329.

## [0.3.0] - 2026-05-07

### Added

- E2E `--tcg` flag for macOS Apple Silicon (experimental): full live
  migration under QEMU software emulation on kind + Podman, no KVM
  required. Arch-aware TCG wrapper patches (accel swap on x86_64;
  gic-version, CPU model, nvdimm, PMU fixes on aarch64), reduced TCG VM
  memory to prevent OOM, and vhost-vsock/net device mounts plus kernel
  modules for kind nodes. Documented in TESTING.md section 12.
- Configurable orchestrator pod-wait timeout with a three-layer
  override chain: `--pod-wait-timeout` flag, `KATAMARAN_POD_WAIT_TIMEOUT`
  env var, and `spec.podWaitTimeoutSeconds` in the Migration CRD
  (`Request.PodWaitTimeoutSeconds`).
- CI: multi-arch container image builds (linux/amd64 + linux/arm64) via
  QEMU user-mode emulation.

### Fixed

- E2E destination QEMU cmdline replay now mirrors
  `internal/migration/destspawn.go`: strips `fd=` / `vhostfd=` / `fds=`
  args, adds `ifname` / `script=no` for tap, and assigns a fresh vsock
  guest-cid.
- E2E scripts are bash 3.2 compatible (macOS default shell); qmp disk
  hotplug uses a python3 helper instead of netcat; test disk images are
  created with `truncate` instead of `qemu-img`.
- E2E harness applies RBAC for migration Jobs and detects the container
  engine by daemon reachability rather than binary presence.
- Makefile passes `TARGETARCH=$(GOARCH)` so native ARM64 image builds work.

## [0.2.0] - 2026-05-01

Architectural refactor: cmdline replay no longer needs a stager pod
or SPDY exec. The source binary stamps the captured QEMU cmdline as
a `KATAMARAN_CMDLINE_B64=<base64>` marker on its own pod log; the
dest binary fetches that line via the in-cluster apiserver and
replays normally. Existing `--replay-cmdline=<file>` flag still
works for manual `deploy/migrate.sh` runs.

### Added

- `katamaran --replay-cmdline-from-pod <namespace>/<pod>` (dest mode):
  the dest binary fetches the source pod's log via the apiserver,
  scans for `KATAMARAN_CMDLINE_B64=`, decodes, and replays.
  Implemented in `internal/migration/cmdlinefetch.go`.
- `KATAMARAN_CMDLINE_B64` marker emitted by the source binary
  alongside the existing `KATAMARAN_CMDLINE_AT` path marker.
- New unit tests `TestInjectReplayFromPod_AppendsFlag` and
  `TestInjectReplayFromPod_NoKatamaranContainer` cover the Native
  orchestrator's argv-patch helper.

### Changed

- `internal/orchestrator/native_replay.go` shrunk from ~290 lines to
  ~17. The whole SPDY/stager/hostPath pipeline (`stageCmdline`,
  `podCat`, `podWrite`, `podStream`, `createStagerPod`,
  `waitPodReady`, `limitWriter`, `dirOf`, `hostPathType`,
  `int64ptr`, `boolptr`) is gone.
- `katamaran-mgr` RBAC: dropped `pods/exec` create + `pods` create /
  delete. Only `pods get/list/watch` and `pods/log get` remain on
  the controller's SA. **Note for upgraders:** apply the new
  `deploy/manager.yaml` to align RBAC; the controller will not
  attempt the removed verbs but stale grants are harmless.
- `katamaran-source` SA gains `pods/log get` so the dest job's
  binary can read the source pod's log over the apiserver. Apply
  the updated `deploy/dashboard.yaml` when upgrading.
- `internal/orchestrator/native.go` Apply path no longer adds
  `--replay-cmdline=<file>` to the dest job's args. Dest gets
  `--replay-cmdline-from-pod=<ns>/<pod>` patched in by
  `injectReplayFromPod` once the source pod's name is known.

### Fixed

- The dest binary's pod-log GET originally set
  `Accept: text/plain`, which the apiserver's pod-log subresource
  rejects with HTTP 406. Drop the header; Go's default `*/*` works.
  Surfaced + fixed live during the v0.2.0 verification run.

## [0.1.2] - 2026-04-30

### Added

- `Request.CNIConvergenceDelaySeconds` /
  `.spec.cniConvergenceDelaySeconds` (and source CLI flag
  `--cni-convergence-delay`): a per-migration override for how long
  the source keeps the IP tunnel alive after the cutover so the
  cluster's CNI can propagate the pod's new node binding. Zero
  falls back to the compile-time default (5s). Cilium /
  OVN-Kubernetes converge sub-second; Calico / Flannel often want
  5-10s. Surfaced when a live HTTP loadgen test against a
  kata-nginx pod showed connection-refused traffic for ~58s after
  cutover with the previous fixed 5s delay.

### Fixed

- `dashboard.Run()` panicked on second invocation in the test
  process: `expvar.NewString("version")` rejects duplicate
  registration. Replaced with an idempotent `publishExpvars`
  helper that reuses already-registered vars and rebinds the
  underlying counter functions on subsequent calls. Surfaced by
  `go test -count=3 -race ./...`.

### Changed

- `nativeRun.send`: dropped a dead first `select` that had empty
  case bodies and always exited via the `default`. The actual
  short-circuit on a closed run lives in the second select. The
  recovered-panic path now logs at Debug instead of being
  silently swallowed.

## [0.1.1] - 2026-04-29

### Added

- Release workflow (`.github/workflows/release.yml`): on every `v*`
  tag push, build multi-arch images (linux/amd64 + linux/arm64) for
  `katamaran`, `katamaran-dashboard`, and `katamaran-mgr`; push to
  `ghcr.io/<owner>/<image>:<vN.M.P>` and `:latest`; create a GitHub
  Release whose body is the CHANGELOG section for the tag. v0.1.0
  was tagged before this workflow existed; v0.1.1 is the first run.

## [0.1.0] - 2026-04-29

First tagged release. Zero-packet-drop live migration of Kata Containers
through QMP, driven from a CRD or a web dashboard.

### Added

#### Migration core (`katamaran` binary)
- Source / destination QMP-driven live-migration loops with auto-converge,
  multifd RAM channels, and IPIP / GRE / none tunnel modes.
- Pod-mode resolver: `--pod-name` / `--pod-namespace` resolves a kata pod's
  sandbox UUID, QEMU PID, and VM IP from the apiserver at runtime so
  callers don't need to hand-stitch the QMP socket path or VM IP.
- `--replay-cmdline`: dest binary spawns its own QEMU by replaying the
  source's captured `/proc/<pid>/cmdline` with `-incoming defer`. Removes
  the need for a placeholder kata pod on the destination node.
- `--auto-downtime`: ICMP-based RTT measurement to dest, downtime limit
  programmed as `max(rtt × 2 + floor, floor)`. `--auto-downtime-floor-ms`
  overrides the floor (default 25 ms).
- Structured stdout markers (`KATAMARAN_PROGRESS`, `KATAMARAN_RESULT`,
  `KATAMARAN_DOWNTIME_LIMIT`, `KATAMARAN_CMDLINE_AT`) the orchestrator
  scrapes from pod logs to drive UI / CR status updates without parsing
  slog text or JSON.

#### Native orchestrator (`internal/orchestrator`)
- In-cluster client-go path: renders the embedded source/dest Job
  templates, submits via apiserver, polls Job conditions for status.
- Per-migration Job names (`katamaran-source-<id>` /
  `katamaran-dest-<id>`) so concurrent migrations across different
  destination nodes don't collide.
- ReplayCmdline support: SPDY-execs into the source pod to read the
  cmdline file, creates a transient stager Pod on the dest node to land
  it via hostPath, then submits the dest Job.
- Final synchronous KATAMARAN_RESULT scrape on PhaseSucceeded so the
  terminal StatusUpdate carries actual downtime and final RAM totals
  even when poll fires between tailProgress ticks.

#### Migration CRD (`katamaran.io/v1alpha1`)
- `Migration` custom resource: `spec.sourcePod`, `spec.destNode`,
  `spec.image`, `spec.sharedStorage`, `spec.replayCmdline`,
  `spec.tunnelMode`, `spec.downtimeMS`, `spec.autoDowntime`,
  `spec.autoDowntimeFloorMS`, `spec.multifdChannels`.
- `.status` carries `phase`, `migrationID`, `startedAt`, `completedAt`,
  `ramTransferred`, `ramTotal`, `actualDowntimeMS`, `appliedDowntimeMS`,
  `rttMS`, `autoDowntime`, plus `message` / `error`.
- `kubectl get migration` printer columns: Source, Dest, Phase,
  Downtime (priority 1), Age.

#### Controller (`katamaran-mgr`)
- Polling reconciler with three paths: dispatch new CRs, recover
  in-flight CRs after a controller restart by inspecting the labelled
  Jobs, and run the deletion finalizer (`katamaran.io/finalizer`) so
  `kubectl delete migration` cancels the underlying Jobs.
- Lease-based leader election (15s lease, 10s renew). Default
  Deployment runs 2 replicas + PodDisruptionBudget (minAvailable=1)
  with soft pod-anti-affinity across nodes.
- Hardened pod securityContext: runAsNonRoot, drop ALL caps,
  readOnlyRootFilesystem, seccomp RuntimeDefault.
- HTTP server on `:8081` exposing `/healthz`, `/readyz`, `/debug/vars`
  (Go expvar JSON), and `/metrics` (Prometheus text-format).
- Counters: `katamaran_migrations_dispatched_total`, `_succeeded_total`,
  `_failed_total`, `_recovered_total`, `_deleted_total`, `_inflight`,
  `_reconcile_errors_total`, `_watch_lost_total`.

#### Dashboard
- Pod-picker UX: dropdowns auto-populate from `/api/pods` /
  `/api/nodes`. Pick a kata-qemu source pod and a destination node; the
  backend resolves QMP socket, sandbox UUID, QEMU PID, pod IP, and node
  internal IP from the apiserver.
- Live RAM transfer progress widget (percentage bar mid-flight, green
  "done" bar with actual VM downtime once the dest job completes).
- Auto-downtime checkbox; manual downtime field auto-disables when
  checked.
- ICMP / HTTP loadgen panels with a Chart.js latency chart that shows
  buffered packets during cutover as RTT spikes.
- Final succeeded log line includes wall-clock + setup/xfer breakdown
  and the limit recap, e.g.
  `>>> succeeded: 2.25 GB transferred, 18ms downtime (limit 25ms, auto), 30s wall (2s setup + 28s xfer)`.

#### Operations
- Multi-arch container images (`localhost/katamaran:dev`,
  `katamaran-dashboard:dev`, `katamaran-mgr:dev`) built via buildx with
  `BUILDPLATFORM` / `TARGETOS` / `TARGETARCH`.
- DaemonSet (`deploy/daemonset.yaml`) installs the katamaran binary
  onto kata-runtime-labelled nodes and loads the required kernel
  modules (`sch_plug`, `ipip`, `ip6_tunnel`, `ip_gre`, `ip6_gre`).
- `katamaran-orchestrator` CLI: NDJSON-streaming wrapper that consumes
  a JSON-encoded `orchestrator.Request` from stdin and emits StatusUpdate
  events to stdout. Useful for bash / CI pipelines that want a
  structured runner.
- E2E harness `scripts/e2e.sh` supports `--method=job` (legacy shell
  path) and `--method=crd` (CRD + controller path), both running on
  minikube and kind, with calico, cilium, flannel, OVN-Kubernetes, and
  kindnet CNIs, and `--storage=none|local|nfs`.

### Removed

- `internal/orchestrator/script.go`: the old `migrate.sh` wrapper. The
  shell script remains in `deploy/` for ad-hoc manual testing only.
- `deploy/job-source.yaml` / `deploy/job-dest.yaml`: same bytes as the
  embedded templates in `internal/orchestrator/templates/`. `migrate.sh`
  now reads the canonical files via a relative path.

### Security

- Source pod log URL paths are URL-encoded so a namespace or pod name
  containing `/` cannot accidentally address `/pods/<name>/exec` or
  `/log` instead of the pod itself.
- Dashboard handlers reject requests whose `Sec-Fetch-Site` is anything
  other than `same-origin` or `none`. SSRF blocklist covers loopback,
  link-local, multicast, and known cloud metadata IPs (AWS IMDS v4 + v6).
- `go.mod` go directive bumped to 1.26.2 to pull in the patched
  `crypto/tls` and `crypto/x509` (GO-2026-4870 / GO-2026-4946 /
  GO-2026-4947).

[Unreleased]: https://github.com/maci0/katamaran/compare/v0.12.0...HEAD
[0.12.0]: https://github.com/maci0/katamaran/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/maci0/katamaran/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/maci0/katamaran/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/maci0/katamaran/compare/v0.8.1...v0.9.0
[0.8.1]: https://github.com/maci0/katamaran/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/maci0/katamaran/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/maci0/katamaran/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/maci0/katamaran/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/maci0/katamaran/compare/v0.4.2...v0.5.0
[0.4.2]: https://github.com/maci0/katamaran/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/maci0/katamaran/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/maci0/katamaran/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/maci0/katamaran/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/maci0/katamaran/compare/v0.1.2...v0.2.0
[0.1.2]: https://github.com/maci0/katamaran/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/maci0/katamaran/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/maci0/katamaran/releases/tag/v0.1.0
