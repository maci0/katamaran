# Roadmap

Current release: **v0.10.0** (2026-12-12)

---

## Project Status

katamaran is feature-complete for single-pod, multi-disk, single-NIC live migration within a single Kubernetes cluster. All user stories in `docs/STORIES.md` are implemented and verified. The CRD controller, web dashboard, and CLI all drive the same Native orchestrator path.

| Area | Status |
|------|--------|
| 3-phase migration (storage → compute → network) | Done |
| Local storage (NBD drive-mirror) | Done |
| Shared storage (Ceph RBD, NFS: skip mirror) | Done |
| Zero-drop network cutover (sch_plug + IPIP/GRE) | Done |
| IPv4 and IPv6 | Done |
| Pod-picker mode (resolve sandbox at runtime) | Done |
| Cmdline replay (dest spawns its own QEMU) | Done |
| Auto-downtime from RTT | Done |
| Multifd parallel RAM channels | Done |
| Migration CRD + controller (HA, leader election) | Done |
| Web dashboard with live progress | Done |
| CI: lint, test (amd64 + arm64), fuzz seeds, govulncheck, shellcheck, build + smoke, Docker | Done |
| Multi-arch release workflow (amd64 + arm64) | Done |
| E2E across CNIs (OVN, Cilium, Calico, Flannel), manual via `e2e.sh --cni` | Done (manual harness) |
| E2E across providers (minikube, kind), manual via `e2e.sh --provider` | Done (manual harness) |
| TCG (no-KVM) E2E via `e2e.sh --tcg`, manual only (removed from CI: too slow on shared runners) | Done (manual harness) |

---

## Short Term

Improvements that harden existing functionality without adding new migration capabilities.

### Observability

- **Storage and dirty-rate metrics**: controller `/metrics` already exposes phase, RAM transfer, downtime, applied downtime, and RTT; add storage sync percentage and RAM dirty-page rate when those signals are emitted by the source job
- **Full per-pod log streaming for the dashboard**: the dashboard currently tails structured markers from the source pod log; full log streaming would show raw QEMU output in the UI log pane

### Encryption

- **Encrypted migration streams**: NBD drive-mirror and RAM pre-copy traffic are currently unencrypted. For cross-rack or cross-AZ deployments, wrap migration streams in WireGuard or IPsec tunnels. Evaluate whether QEMU's built-in TLS migration support (`tls-creds-x509`) is sufficient or if a host-level mesh is simpler.

### Multi-Disk VMs

- ~~**Parallel or sequential NBD mirrors for multi-disk pods**~~: Done. `--drive-id` accepts comma-separated IDs. All mirrors run in parallel and must reach Ready before RAM pre-copy starts.

### Test Reliability

- ~~**Fix QMP tests on macOS**~~: Done. Fake QMP servers bind in a short `os.MkdirTemp` directory (`testutil.ShortTempDir`, via `qmptest.StartFakeQMP`) instead of `t.TempDir()`, whose `/var/folders/...` names overrun Darwin's 104-byte `sun_path` limit. `qmptest.StartFakeQMP` fails with the offending path when a socket path would still exceed the limit.
- **E2E `--method direct`**: currently accepted but exits as not implemented. Either implement direct-mode E2E (katamaran binary invoked outside of Kubernetes Jobs) or remove the flag.

---

## Medium Term

Features that expand what can be migrated or how migration is triggered.

### Migration Scheduling

- ~~**Node selection policy**~~: Done (v0.3.0+). `spec.destNode` is now optional. When omitted, source pod's nodeSelector and tolerations are copied to the dest Job with an anti-affinity to exclude the source node. `spec.destNodeSelector` allows label-based constraints without naming a specific node.

### Source Pod Lifecycle

> [!IMPORTANT]
> **Standalone pods work fully**: katamaran-mgr owns the migration
> lifecycle end-to-end: source cleanup, dest QEMU, network cutover.
> `sourceCleanup: orphan` or `delete` handles the source pod cleanly.
>
> **Controller-managed pods (Deployments, StatefulSets, Jobs) are
> limited.** These controllers expect to own pod lifecycle: when the
> source pod dies, they create a replacement. The migrated VM is a
> raw QEMU process on the destination, not a Kata pod visible to the
> controller. The Deployment sees N-1 healthy replicas and may
> reschedule. Workarounds: cordon the source node, use
> `sourceCleanup: orphan` (prevents rescheduling by removing
> ownerReferences), or accept the replica count discrepancy.
>
> Full controller-managed migration requires Kata sandbox adoption
> (see Long Term section), creating a new Kata pod on the
> destination that wraps the migrated QEMU process.

- ~~**Admission webhook for rescheduling prevention**~~: Done. A validating admission webhook (served by `katamaran-mgr`, see `internal/mgr/webhook.go`) denies replacement pod creation by the source pod's controller while that controller is marked adoption-pending for a migration with `adoptVM: true`. Entries expire after 5 minutes so a crashed reconciler cannot wedge a Deployment forever.

### Pod Checkpoint / Restore

- **Rollback capability**: snapshot the pod spec, container state, and block device before migration starts. If migration fails after STOP, restore the source VM from the checkpoint instead of relying on `migrate-cancel` (which requires the source QEMU to still be alive).

### Preemption

- **Mid-flight migration cancellation**: if the destination node runs out of resources during transfer, cancel the migration gracefully. QEMU's `migrate-cancel` is already supported; the orchestrator needs to detect resource pressure and trigger it automatically.

### Dashboard Improvements

- **Durable migration history**: the dashboard keeps the last 100 completed/failed migrations in memory; persist them across dashboard restarts if operators need historical audit data
- **Multi-migration view**: support concurrent migrations in the UI (the backend already supports concurrent migrations via distinct Job names)

---

## Long Term

Architectural extensions and new use cases.

### Cross-Cluster Migration

Migrate a Kata VM pod between Kubernetes clusters for cluster upgrades, region failover, or hybrid-cloud burst.

- Federation-aware orchestration (Cluster API, Admiralty)
- Cross-cluster data path (WireGuard, Submariner, Cilium ClusterMesh)
- IP address handoff via DNS / service mesh (pod CIDR will differ)
- Storage replication across clusters (stretched Ceph or NBD over WAN)
- Credential and secret migration
- RBAC and admission policy alignment

### Multi-NIC Pod Migration (Multus)

Kata supports Multus for multiple network interfaces including SR-IOV passthrough. Migrating multi-NIC pods requires per-interface tunnel and qdisc setup, handling non-migratable passthrough devices, and reconstructing PCI topology on the destination.

### Kata Sandbox Adoption (Controller-Managed Pod Migration)

Today katamaran migrates the QEMU process but the destination VM is not a Kubernetes-managed Kata pod. This limits migration to standalone pods: Deployments and StatefulSets will try to reschedule a replacement for the dead source pod, and the migrated VM is invisible to the cluster.

Full controller-managed migration requires three components working together:

1. **Pre-migration annotation + admission webhook**: Before migration starts, katamaran annotates the source pod's owner (Deployment/ReplicaSet) with `katamaran.io/migrating=true`. A validating admission webhook rejects replacement pod creation while the annotation is present, preventing the race between source pod death and cleanup. After migration, the annotation is removed.

   **Status:** partially shipped in a simpler form: the validating webhook exists (`internal/mgr/webhook.go`, `internal/controller/admission.go`) but consults an in-memory adoption-pending registry marked by the reconciler when the migration succeeds, not owner annotations. See the Source Pod Lifecycle section under Short Term.

2. **Kata sandbox adoption**: Make the migrated QEMU process appear as a regular Kata pod on the destination, visible to `kubectl`, manageable by Deployments, monitored by kubelet.

   **Research (May 2026):**

   ~~*Approach A: synthetic persist.json*~~: **Dead end.** Kata's `fetchSandbox` calls `createSandbox` → `hypervisor.CreateVM()` unconditionally. It always starts a new QEMU regardless of persisted `HypervisorState`. The persist file rebuilds Go structs, not VM connections. The containerd restart recovery path works because **shims stay alive** (containerd reconnects to shims via ttrpc, shims never restart or re-adopt QEMU).

   ~~*Approach B: upstream Kata patch*~~: Adding `CreateSandboxFromExisting(pid, qmpSocket, vsockCID)` to `virtcontainers` would work but requires Kata upstream buy-in. [Issue #1690](https://github.com/kata-containers/kata-containers/issues/1690) has been open since 2021 with no PRs or assignees. Kata's focus is on Confidential Containers and the Rust runtime rewrite: live migration is not on their active roadmap.

   *Approach C: standalone adoption shim*: implements containerd ttrpc TaskService from scratch and loses all Kata features (exec, logs, metrics, agent integration). Superseded by Approach E below, which is this shim built on the surviving-QEMU cgroup.

   **Approach D: Kata VM Factory**. **Blocked** (see the update below). Kata has a built-in Factory interface (`virtcontainers.Factory`) with `GetVM(ctx, config) (*VM, error)` designed to provide pre-existing VMs to sandboxes. The factory is used for VM caching/templating but can be repurposed for migration adoption:

   1. Migration completes: dest QEMU running with known PID, QMP socket, vsock CID
   2. katamaran runs a **factory gRPC server** on the dest node that implements Kata's Factory protocol
   3. `GetVM` returns a `*VM` constructed via `NewVMFromGrpc()` wrapping the migrated QEMU
   4. New Kata pod created → shim calls factory → gets the migrated VM → connects to kata-agent via vsock
   5. Full Kata functionality: exec, logs, metrics, container lifecycle: all work because the real Kata shim manages the VM

   Approach D needs no custom shim, Kata patch, or system file change beyond the DaemonSet's factory-endpoint config. It uses Kata's Factory extension point; `deploy/daemonset.yaml` writes `vm_cache_endpoint` to katamaran's factory server (with `vm_cache_number = 0`, so the hook stays dormant; see the update below).

   **Implementation status (May 2026):** Factory server built, DaemonSet sidecar deployed, migration-meta.json written, controller creates adoption pods. **Verified on real KVM:** the Kata shim calls the factory's Config() and proceeds to config validation. **Remaining blocker:** `"hypervisor config does not match"`. The factory must return a VMConfig that matches the node's actual Kata configuration field-for-field. A minimal stub causes fallback to direct VM creation. Needs:
   - Capturing VMConfig from the first Kata sandbox persist.json on the node (works when a sandbox exists, fails on fresh nodes)
   - Or importing Kata's TOML config parser to construct the exact VMConfig struct
   - Or having the Kata shim skip the config comparison when the factory is a "migration factory" (upstream change)

   **Update (live investigation, May 2026):** the Approach D path is blocked by Kata's factory ownership model in the 3.27 build we tested. `kata-runtime factory init` returns `"vm factory or VMCache is not enabled"` even when both `vm_cache_number = 1` and `enable_template = true` are set in the [factory] section, because:

   - `enable_template = true` requires `initrd =` in the hypervisor config: kata-deploy 3.27 ships an `image =` (PMEM) layout, not an initrd, so templating is structurally unavailable.
   - `vm_cache_number > 0` alone is insufficient: kata-runtime's factory init still reports the factory disabled, and `lsof` on the configured `vm_cache_endpoint` socket shows zero kata-shim connections during fresh sandbox creation. The runtime appears to require the factory process to have been registered through a code path other than just the config file.
   - Setting `vm_cache_number = 1` while pointing the endpoint at the katamaran factory broke fresh pod creation cluster-wide with `CheckRequest timed out: context deadline exceeded`: the half-handshake codepath kata-shim enters when it sees a configured factory it can't actually use timed out every sandbox start.

   The current daemonset therefore writes `vm_cache_endpoint = /var/run/katamaran/factory.sock` AND `vm_cache_number = 0`, leaving the wiring in place but the runtime hook dormant (`deploy/daemonset.yaml` runs `katamaran-factory` as a sidecar). The factory holds migration-meta.json + VMConfig payloads for future use; it isn't on the live-pod-creation path.

   **What the adoption pod does today:** the controller creates `adopted-<id8>` with the source pod's labels + ownerReferences (Strategy A part 1) so the Deployment view stays consistent and the validating webhook (Strategy A part 2) blocks RS replacements. When the `katamaran-adopted` RuntimeClass is installed (`config/crd/runtimeclass-adopted.yaml`; not installed by `docs/INSTALL.md`), the pod dispatches to the adopted shim and inherits the surviving migrated QEMU (Approach E step 2). When that RuntimeClass is absent, the controller falls back to `kata-qemu` and the pod **cold-boots a fresh VM on the destination node**: the migrated QEMU is not inherited. See `adoptionRuntimeClass` in `internal/controller/reconciler.go`.

   **Paths forward**:
   - **Approach C (standalone adoption shim):** superseded by Approach E below; kept here only as the fallback if cgroup re-parenting proves unreliable.
   - **Approach D revival:** patch upstream kata-runtime to recognize an externally-bound factory socket (skip the `factory init` ownership check) and accept a per-sandbox `factory_endpoint` annotation. Requires Kata maintainer buy-in.
   - **Approach E (process re-parenting): in progress.** Step 1 (cgroup re-parent so the migrated QEMU survives the dest job's container exit) is **landed**: `internal/migration/dest.go::surviveContainerExit` writes the QEMU pid + its KVM helper kernel threads (`kvm-nx-lpage-recovery-<qemupid>`) into `/sys/fs/cgroup/katamaran-adopted/<sandbox-id>/cgroup.procs`. Live-verified end-to-end: 9m20s hang → 35s clean success. The QEMU now outlives the dest job container and is reachable on its QMP socket from any process on the dest node. Step 2 (custom containerd v2 shim that adopts the surviving QEMU into a new pod's lifecycle) is **implemented but not yet verified against a real migrated VM**: `cmd/containerd-shim-katamaran-adopted-v2/main.go` daemonizes on containerd's `start` command, serves both the v3 and v2 TTRPC TaskService APIs on the shim socket, resolves the sandbox id from the pod's `katamaran.io/adopted-sandbox-id` annotation, locates the QEMU pid in the surviving cgroup, and implements Create/Start/State/Wait/Kill/Delete/Connect/Pids. Exit detection polls `/proc/<pid>` instead of pidfd (no CGO requirement; pidfd availability varies by kernel version); Delete removes the surviving cgroup; exec is unsupported by design (use `kata-runtime exec` via vsock) and checkpoint is unsupported; Pause/Resume are no-ops (QMP stop/cont not wired). `config/crd/runtimeclass-adopted.yaml` provides the matching RuntimeClass; the controller uses it only when installed and otherwise falls back to `kata-qemu` (see `adoptionRuntimeClass`). Remaining work: live end-to-end verification and QMP `cont` if the post-migrate VM is paused. Treat `runtimeClassName: katamaran-adopted` as experimental until then.

   **Prior art:** [Exotanium](https://katacontainers.io/blog/kata-containers-exotanium-case-study/) modified Kata into a distributed runtime with live migration (Xen-based, details undisclosed). No other public implementation exists.

3. **Owner patching**: After the adoption shim creates a functioning pod on the destination, katamaran patches the source pod's owner (Deployment/ReplicaSet) or uses the admission webhook to redirect replacements to the dest node, keeping the replica count correct.

This is roughly what KubeVirt does with its VirtualMachineInstance lifecycle: `virt-controller` owns the virt-launcher pods and manages the source→dest handoff.

#### Adoption-pod identity: Strategy A (chosen) vs. Strategy B (deferred experiment)

When a Deployment-managed pod migrates, katamaran must decide how the adoption pod relates to the original. Two strategies were evaluated; **Strategy A** is the implementation path. Strategy B is recorded here as a future experiment.

**Strategy A: separate adoption pod, prevent RS replacement (in progress)**

- Controller creates a *new* pod object (`adopted-<id8>`) on the destination node.
- The adoption pod inherits the source's labels (so it matches the Deployment selector + RS pod-template-hash) and ownerReferences (so the ReplicaSet treats it as one of its own pods).
- Source pod is then deleted via `spec.sourceCleanup: orphan|delete`.
- A 5s race window remains between source-delete and adoption-create where the RS sees zero matching pods and may spawn a fresh replacement. A **validating admission webhook** intercepts that spurious create and denies it while the source pod's controller is marked adoption-pending in the reconciler's in-memory registry (`internal/controller/admission.go`); entries expire after 5 minutes so a crashed reconciler cannot wedge a Deployment forever.
- End state: Deployment view is unchanged (one pod matching the selector), the migrated VM lives inside the new adoption pod, the original pod object is gone.
- **Trade-off:** the migrated VM lives in a *different k8s pod object* than it started in. Tools that key off pod UID across the migration (for example some monitoring stacks) will see a "new pod". Same pattern KubeVirt uses with VirtualMachineInstance, so this is industry standard for live VM migration on k8s.
- **Why chosen:** smallest blast radius (one webhook rule, simple controller diff), bounded race window, end-state semantics match RS expectations exactly.

**Strategy B: adoption pod takes source identity, defer source delete (experiment)**

- Controller creates the adoption pod with the source's full labels + ownerReferences *first*, leaving the source pod alive.
- Both pods now match the Deployment selector. RS sees `current = 2 > desired = 1` and marks one for delete.
- Webhook intercepts that DELETE: if the target carries `katamaran.io/adopted-vm: true`, deny: RS keeps trying, eventually picks the source pod instead, and that delete is allowed through.
- After source delete, RS sees `current = 1`, settles. End state: identical to Strategy A from the cluster's view.

**Why B avoids the visible gap:** it removes the visible window where pod count goes from 1 → 0 → 1; the swap happens entirely within k8s's reconcile-then-prune loop instead of a controller-orchestrated delete-then-create. Some monitoring stacks tolerate this pattern better.

**Why B is deferred:**

1. **More complex webhook.** A must deny *creates* during a known window. B must deny *deletes* and pick winners between two pods that look identical to the RS: race-handling logic is finicky and the webhook has to make a non-obvious "which pod has the migrated VM" judgement on every RS-driven delete.
2. **RS pod-pick is non-deterministic.** Kubernetes' RS controller selects pods to delete using a heuristic (newest-first, then by pod status). The webhook has to enforce katamaran's preferred winner regardless of what the RS chose, which means more denied-then-retried API calls.
3. **End state identical to A.** Pod name + UID still change (k8s pod names are immutable; can't truly transfer identity). The "gap-free" swap is real but small: it only matters during the ~1s window between adoption-create and source-delete.
4. **k8s primitive constraints.** `pod.spec.nodeName` is immutable post-binding, and pod names are unique-per-namespace. There is no API path that would let the *same* Pod object survive migration; both strategies converge on a new adoption Pod object carrying the migrated VM.

**When to revisit B:**

- If a real-world workload's monitoring stack breaks visibly in the A flow's brief 0-pod window, B's "always at least one matching pod" property becomes worth the webhook complexity.
- If we add cross-cluster migration where different clusters have different pod-name namespaces, B's identity-handover model maps more cleanly.
- If a future kubelet/scheduler change makes pod nodeName mutable (none on the horizon), B becomes the natural representation.

For now, A's simpler webhook + smaller diff wins. Track this section if you want to prototype B as an experimental branch.

### Live Migration Scheduling Operator

A full operator that watches node resource utilization, detects imbalance or maintenance events, and automatically triggers migrations to rebalance the cluster, similar to how vSphere DRS works for traditional VMs.

### GPU / Accelerator Passthrough

NVIDIA is exploring Kata + confidential containers for GPU workloads. If VFIO-passthrough GPUs become live-migratable (for example via NVIDIA's vGPU migration or future PCIe hot-migration support), katamaran would need to coordinate GPU device detach/attach alongside the existing 3-phase flow.

---

## Non-Goals

Things katamaran intentionally does not do:

- **Container checkpoint/restore (CRIU)**: katamaran migrates the VM, not the container process. CRIU-based migration is a different approach for runc containers.
- **CNI plugin development**: katamaran works with existing CNIs. IP tunnel + sch_plug bridges the convergence gap without modifying the CNI itself.
- **Hypervisor development**: katamaran orchestrates QEMU's existing migration primitives (drive-mirror, migrate, announce-self). It does not patch or extend QEMU.
