# Installation Guide

This guide covers three install paths:

1. Local binary build (single host or manual node copy)
2. Container image build
3. Kubernetes node install via DaemonSet

## Prerequisites

- Linux host
- cgroup v2 unified hierarchy on every node that runs a migration (the
  adoption path re-parents the migrated QEMU through
  `/sys/fs/cgroup/katamaran-adopted`; a cgroup v1 host cannot hold the
  process outside the Job's cgroup)
- Go 1.27.5 (the `GO_PIN` in the Makefile / `golang:1.27.5` builder
  tag; `make check-go` fails loud on any other compiler)
- Node (see `.node-version`), only for `make test`; the dashboard unit
  tests use the built-in Node test runner
- Root privileges on nodes where migration runs (`sudo`)
- `iproute2` tools (`ip`, `tc`)
- `iputils` (`ping`): only for the dashboard ICMP load generator
- `nsenter` (`util-linux` on Debian/Ubuntu, `util-linux-misc` on Alpine):
  the migration path enters the source/destination network namespaces
  with `nsenter --net=<file> ip|tc ...`, and BusyBox `nsenter` cannot
  parse that form. The container images ship the full `nsenter`; a
  local-binary install needs the host package providing it.
- `modprobe` (`kmod` on Debian/Ubuntu and Alpine): the DaemonSet
  node-setup init container loads the tunnel modules below via
  `nsenter --target 1 --mount -- modprobe ...` on the host, and
  BusyBox `modprobe` does not cover the full module syntax. The node
  image ships `kmod` pinned; a local install needs the host package.
- Kernel modules available on migration nodes:
  - `sch_plug`
  - `ipip`
  - `ip6_tunnel`
  - `ip_gre`
  - `ip6_gre`

**AMD Zen 4+ hosts:** Disable AVIC before running Kata VMs. A known AMD errata (#1235) causes KVM crashes with nested virtualization when AVIC is enabled (default since Linux 6.18). See the [Testing Guide](TESTING.md#disable-avic-on-amd-zen-4-hosts) for details.

For Kubernetes install paths:

- Kubernetes cluster
- Kata Containers runtime installed on target nodes
- `kubectl`: operator-side only, for applying manifests. The shipped
  dashboard/mgr images need no `kubectl` (Native client-go orchestrator);
  `kubectl` + `envsubst` on the operator host are required only for the
  ad-hoc `deploy/migrate.sh` path, which fails loud naming the missing
  command.
- `podman` (or Docker-compatible workflow)

## Option 1: Build Local Binary

From repository root:

```bash
make
```

`make` builds every binary into `bin/`. For the main binary only:

```bash
make build
```

Install globally on a host (binaries plus the license texts they are
distributed under, matching what the container images ship):

```bash
sudo install -m 0755 ./bin/katamaran /usr/local/bin/katamaran
sudo install -d -m 0755 /usr/share/licenses/katamaran
sudo install -m 0644 ./LICENSE /usr/share/licenses/katamaran/LICENSE
```

Install the factory and shim the same way when you use VM-cache
adoption (`katamaran-factory` embeds the vendored Apache-2.0 cachepb
bindings, so its license text ships beside it, as in the node image):

```bash
sudo install -m 0755 ./bin/katamaran-factory /usr/local/bin/katamaran-factory
sudo install -m 0755 ./bin/containerd-shim-katamaran-adopted-v2 /usr/local/bin/containerd-shim-katamaran-adopted-v2
sudo install -m 0644 ./internal/factory/cachepb/LICENSE-APACHE-2.0 /usr/share/licenses/katamaran/LICENSE-APACHE-2.0
```

The dashboard's ICMP load generator shells out to `ping`
(`iputils` package); a local dashboard binary without it reports every
ping as a timeout. The dashboard image ships it pinned.

Quick sanity check:

```bash
katamaran --help
```

## Option 2: Build Container Image

Build image:

```bash
make image
```

Or manually using podman/docker directly (pass `VERSION` or the binary
stamps itself `dev`; `REVISION`/`CREATED` feed the OCI provenance labels
and are label-only, never compiled in):

```bash
podman build --pull --platform="linux/$(go env GOARCH)" \
  --build-arg TARGETARCH="$(go env GOARCH)" \
  --build-arg VERSION="$(git describe --tags --exact-match 2>/dev/null || grep '^var Version =' internal/buildinfo/buildinfo.go | cut -d'"' -f2)" \
  --build-arg REVISION="$(git rev-parse HEAD)" \
  --build-arg CREATED="$(date -u -d "@$(git log -1 --format=%ct)" +%Y-%m-%dT%H:%M:%SZ)" \
  --build-arg SOURCE_DATE_EPOCH="$(git log -1 --format=%ct)" \
  -t localhost/katamaran:dev .
```

`--pull` + `--platform`/`TARGETARCH` mirror `make image`: a stale
local base or a cross-arch binary in a same-arch image otherwise
changes the shipped layers with no source change.

Sanity check:

```bash
podman run --rm localhost/katamaran:dev --help
```

## Option 2b: Pull the Published Image

Every `v*` release publishes four multi-arch (`linux/amd64`, `linux/arm64`)
images to GHCR, tagged with the release version, with `latest` moving only for
stable releases:

| Image | Repository |
| --- | --- |
| node CLI + DaemonSet binaries | `ghcr.io/maci0/katamaran` |
| dashboard | `ghcr.io/maci0/katamaran-dashboard` |
| CRD controller | `ghcr.io/maci0/katamaran-mgr` |
| VM factory | `ghcr.io/maci0/katamaran-factory` |

```bash
podman pull ghcr.io/maci0/katamaran:v0.10.0
podman run --rm ghcr.io/maci0/katamaran:v0.10.0 --version
```

Retag it to the name `deploy/daemonset.yaml` expects, then load it into the
cluster as described under Option 3:

```bash
podman tag ghcr.io/maci0/katamaran:v0.10.0 localhost/katamaran:dev
```

## Option 3: Install on Kubernetes Nodes (DaemonSet)

This installs `katamaran`, `katamaran-factory`, and `containerd-shim-katamaran-adopted-v2` into `/usr/local/bin` on nodes labeled for Kata runtime (basic migrations only need `katamaran`; the other two support VM-cache adoption, see [Roadmap](ROADMAP.md)). The DaemonSet also loads the kernel modules needed by katamaran (`ipip`, `ip6_tunnel`, `ip_gre`, `ip6_gre`, `sch_plug`) and enables the Kata QMP extra-monitor socket when the default Kata 3.25+ QEMU config path is present.

### Step 1: Build image

```bash
make image
```

### Step 2: Load image into cluster

(The `make image` command automatically exports `katamaran.tar`)

Minikube example:

```bash
minikube -p <profile> image load katamaran.tar
```

Kind example:

```bash
kind load image-archive katamaran.tar --name <cluster-name>
```

### Step 3: Apply DaemonSet

```bash
kubectl apply -f deploy/daemonset.yaml
kubectl -n kube-system rollout status daemonset/katamaran-deploy --timeout=120s
```

### Step 4: Verify install

```bash
kubectl -n kube-system get pods -l app=katamaran
```

Then on a target node:

```bash
ls -l /usr/local/bin/katamaran
/usr/local/bin/katamaran --help
```

## Migration CRD + Controller (Optional)

For declarative `kubectl apply` workflows, install the Migration CRD and the
`katamaran-mgr` controller. The controller reconciles Migration CRs through the
same Native orchestrator the dashboard uses.

```bash
make mgr
minikube image load mgr.tar     # or kind load docker-image, etc.
kubectl apply -f config/crd/migration.yaml
kubectl apply -f deploy/job-rbac.yaml
kubectl apply -f deploy/manager.yaml
```

Submit a Migration:

```bash
kubectl apply -f deploy/migration-example.yaml
kubectl get migration -w
```

Inspect a migration's full state, including the assigned `migrationID`,
`startedAt`, `completedAt`, and any error:

```bash
kubectl get migration <name> -n <namespace> -o yaml | yq .status
```

The controller exposes operational endpoints on port `8081`:

| Path | Description |
|------|-------------|
| `/healthz`     | Kubelet liveness and startup probe. Dependency-free on purpose: an apiserver outage must not restart the controller |
| `/readyz`      | Kubelet readiness probe. 503 while draining or while the apiserver's `/readyz` is unreachable, so the pod leaves the webhook Service's endpoints instead of answering admission it cannot act on |
| `/metrics`     | Prometheus text-format controller counters (`katamaran_migrations_*`) plus per-migration gauges for RAM, phase, downtime, applied downtime, and RTT |
| `/debug/vars`  | Same controller counters via Go expvar JSON, plus runtime memstats. Not served unless the process was started with `--enable-debug` |

`katamaran-mgr` also accepts `--pod-wait-timeout` (default 60s) and
`KATAMARAN_POD_WAIT_TIMEOUT`, which set how long to wait for migration Job
pods to appear; per-CR `spec.podWaitTimeoutSeconds` wins over both, and an
invalid environment value is fatal at startup. It validates
`--webhook-service` and `--webhook-namespace` at startup and exits on a
malformed value; `--disable-webhook` skips the admission webhook
(development only).

Point a Prometheus scrape at the `katamaran-mgr` pod's `:8081/metrics`
to ingest the migration counters. `deploy/metrics-services.yaml` publishes
that endpoint (and the dashboard's) as a ClusterIP Service on any cluster;
`deploy/monitoring.yaml` adds the ServiceMonitors and needs a Prometheus
Operator. Warning: the dashboard Service fronts the whole unauthenticated
`:8080` UI and API, not only `/metrics` — applying those files publishes
that API cluster-wide (see `docs/THREAT_MODEL.md` B1, T1). No `prometheus/client_golang` runtime dependency: the handler
walks the in-process expvar registry and emits text-format directly.

## Job-Based Migration Install (Optional)

If you plan to run migrations through Kubernetes Jobs, these assets are included:

- `internal/orchestrator/templates/job-dest.yaml` (canonical destination Job template, embedded into the binaries)
- `internal/orchestrator/templates/job-source.yaml` (canonical source Job template, embedded into the binaries)
- `deploy/job-rbac.yaml` (the `katamaran-source` ServiceAccount both templates pin; every Job producer needs it)
- `deploy/migrate.sh` (renders the templates above via `envsubst` and `kubectl apply` for ad-hoc CLI runs and CI smoke; production paths use the in-cluster Native orchestrator)

The dashboard (`deploy/dashboard.yaml`) and `katamaran-mgr` (`deploy/manager.yaml`) run migrations through the Native orchestrator (client-go), which embeds the same Job templates and submits them directly via the apiserver: no `envsubst`, no kubectl, no `migrate.sh` invocation. The standalone `katamaran-orchestrator` CLI uses the same client-go path for structured local or CI runs.

Both deployments require `KATAMARAN_MIGRATION_IMAGE` set to the trusted migration Job image (see the `env` value in `deploy/dashboard.yaml` and `deploy/manager.yaml`); the dashboard refuses to start without it, and migration requests naming any other image are rejected. Set `KATAMARAN_ALLOWED_NAMESPACES` on the dashboard to restrict which namespaces it may read pods from and migrate; leave it unset to allow every namespace.

Show required flags for the `migrate.sh` path:

```bash
deploy/migrate.sh --help
```

## Uninstall

### Remove DaemonSet install

```bash
kubectl -n kube-system delete daemonset katamaran-deploy
```

The DaemonSet preStop hook removes `/usr/local/bin/katamaran`,
`/usr/local/bin/katamaran-factory`, and
`/usr/local/bin/containerd-shim-katamaran-adopted-v2` from host nodes.
It cannot reach the rest of what the privileged node-setup init
container wrote, so remove those residuals by hand on each node
before considering katamaran uninstalled:

- `/etc/containerd/config.d/katamaran-adopted.toml`, plus the
  `katamaran-adopted.toml` entry node-setup appended to `imports` in
  `/etc/containerd/config.toml`; restart containerd afterwards, or
  it keeps referencing a shim binary that no longer exists and
  `katamaran-adopted` pods fail to start.
- The Kata QEMU config edits in
  `/opt/kata/share/defaults/kata-containers/(runtimes/qemu/)configuration-qemu.toml`:
  `enable_debug = true`, `extra_monitor_socket = "qmp"`, and the
  `[factory]` `vm_cache_endpoint` / `vm_cache_number = 0` lines.
  Restarting kata-shim/containerd picks up reverted values.
- `/var/run/katamaran/` (the factory socket directory; harmless to
  leave, removed here for a clean node).

Loaded kernel modules (`ipip`, `ip6_tunnel`, `ip_gre`, `ip6_gre`,
`sch_plug`) stay loaded until reboot; that is benign and shared with
any other consumer, so no unload step is required.

### Remove local binary

```bash
sudo rm -f /usr/local/bin/katamaran /usr/local/bin/katamaran-factory /usr/local/bin/containerd-shim-katamaran-adopted-v2
sudo rm -rf /usr/share/licenses/katamaran
rm -rf ./bin
```

### Remove local image

```bash
podman rmi localhost/katamaran:dev
```

## Troubleshooting

- `modprobe: not found` in job init container
  - Ensure the runtime (node) image includes `kmod` (`Dockerfile` pins
    `kmod==34.2-r1`) and the host has the required modules; the
    DaemonSet node-setup logs `skipped <mod> (not available)` per module
    it cannot load.
- DaemonSet not scheduling
  - Check node label `katacontainers.io/kata-runtime=true`.

For runtime errors (`dialing QMP socket`, `failed to add plug qdisc`, etc.), see the full [Troubleshooting](TESTING.md#troubleshooting) table in the Testing Guide.
