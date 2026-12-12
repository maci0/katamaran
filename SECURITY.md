# Security policy

## Reporting a vulnerability

Report suspected vulnerabilities privately to **maci.stgn@gmail.com**.
Include the affected commit, attacker prerequisites, impact, and a minimal
reproducer. Do not publish exploit payloads, guest data, or credentials in a
public issue. There is no promised response or fix-shipped SLA.

## Supported versions

The project is pre-1.0 and carries no API stability promise
(`CHANGELOG.md:8`). Every release is supported for security fixes on the
current line only; there is no long-term support branch.

| Version | Supported |
|---|---|
| 0.12.x (current) | yes |
| 0.11.x and older | no |

## What counts as a security issue

The threat model in `docs/THREAT_MODEL.md` is the authority on scope. In
short, a report is in scope when it concerns:

- Reaching a privileged, `hostPID` migration Job, or the `katamaran-mgr`
  ClusterRole, through the dashboard API (`docs/THREAT_MODEL.md` B1, B4) or
  through the `Migration` CRD (B9).
- Reading or altering guest memory or disk images in flight (B7), which
  cross node boundaries unencrypted.
- Controlling the destination QEMU's flags that carry no host path, and
  through it the guest, through a crafted source pod log (B6). The binary
  executed is pinned (`destReplayQEMUBinary`,
  `internal/migration/destspawn.go:90`) and is not attacker-chosen, and
  host-path-bearing captured options are sanitized in `transformCmdline`
  (`internal/migration/destspawn.go:568`, sanitizer
  `internal/migration/destspawn.go:220`); path-free device/model flags
  remain attacker-chosen.
- Reaching the factory gRPC socket or the QMP socket on a node (B5).
- Bypassing the target screening on the dashboard load generators (B1).
- Pushing a compromised image through the node DaemonSet, whose privileged
  init container rewrites host containerd and Kata configuration (B11, T11).
- Spoofing the adoption bypass: adoption-shaped pod labels/annotations
  alone do not bypass the pending-adoption deny; only the mgr
  ServiceAccount creator identity does (`docs/THREAT_MODEL.md` B3, §4).

Not in scope: performance or availability findings that require the attacker's
own workload, and anything needing physical access to a node.

## Deployment posture the threat model assumes

These are operator choices, not project defaults, and they are what the
threat model's severity ratings are stated against:

- The dashboard has no authentication of its own; an unset
  `KATAMARAN_ALLOWED_NAMESPACES` means every namespace, while a
  set-but-empty value fails startup (`internal/dashboard/authorization.go:50`). `deploy/dashboard.yaml`
  defines no Service, so applying it alone publishes nothing beyond the
  pod network. The separate opt-in `deploy/metrics-services.yaml`
  (`deploy/metrics-services.yaml:43`), also applied by
  `deploy/monitoring.yaml`'s recipe, publishes the whole unauthenticated
  `:8080` API — not only `/metrics` — as the cluster-wide ClusterIP
  `katamaran-dashboard-metrics`, so every pod in the cluster can reach it.
  Restricting reach to `kubectl port-forward` by a cluster admin means not
  applying that Service (or deleting it); the `dashboard.yaml`-only
  install already has that shape.
- `KATAMARAN_MIGRATION_IMAGE` is expected to be set to a trusted image
  (`README.md:867` says "prefer a digest"); the shipped manifests use
  mutable `localhost/*:dev` tags with `imagePullPolicy: Always`
  (`deploy/dashboard.yaml:151`, `deploy/manager.yaml:222`, and the
  `${IMAGE}` Jobs at `internal/orchestrator/templates/job-source.yaml:63`,
  `internal/orchestrator/templates/job-dest.yaml:59`), so a rebuilt
  `:dev` tag is re-pulled instead of a stale cached copy being reused;
  digest-pinning is still operator homework, not a shipped default.
- The `katamaran-adopted` runtime class is optional and experimental
  (`AGENTS.md`).

Once the opt-in ClusterIP Service is applied, the dashboard is on an
internet-adjacent boundary: T1's Critical rating is stated against that
applied-Service posture. Without it the rating is High (pod-network /
port-forward reach). Earlier wording called the Service the "default
install"; it is not — `dashboard.yaml` alone applies no Service.
