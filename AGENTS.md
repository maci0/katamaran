# katamaran

Live migration for Kata Containers on Kubernetes. `CLAUDE.md` is a symlink
to this file; edit `AGENTS.md` only.

## Gate

`make check` (`go mod verify`, vet, race tests + Node harness, smoke,
fuzz seeds, lint-shell, lint-js, lint-yaml, build all binaries; `test`
also needs `CGO_ENABLED=1` + a C compiler — see below) must pass before a
change is done. Fix failures; never weaken the gate. `make vuln` (needs
network) and `make repro-check` are not in `check`; run `repro-check`
before release changes.

Exact Go is pinned too: `GO_PIN` in the Makefile (= the `golang:` tag in
every Dockerfile and every CI `setup-go go-version`; `go.mod`'s `go` is only
the floor). Bump `GO_PIN`, every Dockerfile, and every workflow `go-version`
together — `TestGoPinMatchesDockerBuilderTags` and
`TestSetupGoUsesPinnedVersion` fail otherwise. The `check-go`
prerequisite of `check` and `build-%` fails loud on a mismatch.
`make doctor` reports every missing/mismatched pinned tool at once.

Other pinned tools must be on `PATH` — no `package.json` installs them:
`node` (`.node-version`), `biome` (`biome.json` `$schema`), `yamllint`
(1.38.0, `YAMLLINT_VERSION` in `.github/actions/setup-yamllint`),
`shellcheck` (0.9.0, `SHELLCHECK_VERSION` in the `shellcheck` job of
`.github/workflows/ci.yml` and the `verify` job of
`.github/workflows/release.yml`). `test`/`lint-js`/`lint-yaml`/
`lint-shell` fail loud without them, and `test` without `CGO_ENABLED=1` +
a C compiler (`-race`).

## Constraints

- Binaries are built by the `build-%` pattern rule in the Makefile only:
  every command under `cmd/` must have a matching name in `BINARIES`, and
  the flag set lives in that one rule.
- `cmd/qmp-hotplug-disk` is an E2E tool. `scripts/e2e.sh` builds it and copies
  it to the test node, so the node needs no Python or QEMU tooling. It is in
  `BINARIES` for build and repro coverage only; release.yml ships the other
  four images and must not gain a matrix entry for it.
- `make repro-check` builds everything twice (different locale, timezone,
  path, and host env) and diffs the result. Binaries must stay
  byte-identical; a diff means host state reached the build.
- The four shipped images (`Dockerfile{,.dashboard,.factory,.mgr}`) are
  checked by `internal/images`: digest-pinned bases, exec-form `ENTRYPOINT`;
  exec-form `HEALTHCHECK` where present (required on the three daemons,
  forbidden on the CLI image), `STOPSIGNAL SIGTERM`, pinned
  `SOURCE_DATE_EPOCH`, OCI
  title/source/documentation/description/version/revision/created/licenses
  labels (exact SPDX per image: `Dockerfile.factory`
  `GPL-3.0-or-later AND Apache-2.0` [vendored cachepb],
  `Dockerfile.dashboard` `GPL-3.0-or-later AND MIT`,
  `Dockerfile` and `Dockerfile.mgr` `GPL-3.0-or-later` — the node
  image bundles the factory binary and ships the Apache text beside
  it, but its entrypoint/shim do not link cachepb), numeric
  `USER 1000:1000` (or `No USER:` rationale), exact `apk==` pins,
  license texts shipped beside binaries (Apache-2.0 in `Dockerfile`/
  `Dockerfile.factory`, MIT in `Dockerfile.dashboard`;
  `util-linux-misc`/`nsenter` in `Dockerfile`).
- `cmd/containerd-shim-katamaran-adopted-v2` is experimental and not yet
  live-verified (see `docs/ROADMAP.md`). It is not a user CLI.
- User-facing commands accept `schema` and `-o` / `--output` `auto|text|json` before the command. `auto` is text on TTY and pipe alike. Log format stays on stderr. `KATAMARAN_*` marker lines and orchestrator status lines stay unchanged in every output mode. `containerd-shim-katamaran-adopted-v2` is the exception above: no `schema`/`-o`.
- Dashboard assets are vendored under `internal/dashboard/assets/` and served
  same-origin. No CDN references, no remote script loads.
- Every vendored bundle under `internal/dashboard/assets/` is third-party
  code: it carries a digest in `assets/SHA256SUMS` and an origin, version,
  and license entry in `assets/ATTRIBUTION.md` (the two manifests carry no
  digest). Adding or bumping a bundle updates both;
  `TestVendoredAssetsMatchSHA256SUMS` enforces the digest list only — it
  exempts both manifests, so an `ATTRIBUTION.md` entry is review-enforced,
  not test-enforced. `newMux` serves each bundle by name, so neither
  manifest has an HTTP route.
- Every fuzz target added under `internal/` or `cmd/` gets a `fuzz-long`
  entry in the Makefile (pinned by `TestFuzzLongRunsOnSchedule`).
- Edit Job manifests only in `internal/orchestrator/templates/`: Go embeds them
  and `deploy/migrate.sh` renders the same files. Do not create deploy copies.
- Every tracked `.yml`/`.yaml` file is linted by `make lint-yaml` against
  `.yamllint`. That config keeps the defect rules (syntax, key-duplicates,
  brackets, trailing-spaces, ...) and disables or relaxes the stylistic
  ones (`key-ordering`, `document-start`, tuned `indentation`/`comments`/
  `braces`, `line-length` capped at 360), each with a stated reason in the
  file.
- One owner per object — two files emitting it makes apply/teardown
  ordering decide the winner: `deploy/job-rbac.yaml` owns `katamaran-source`
  SA (templates pin it), `deploy/metrics-services.yaml` the metrics Services,
  `deploy/manager.yaml` the webhook Service. Never redeclare elsewhere.
  `internal/manifests` enforces only part: *referenced* SAs get exactly one
  `deploy/` owner (`TestServiceAccountReferencesResolve`); Services get
  resolvability checks only (`TestServicesSelectAPodTemplate`,
  `TestWebhookServicesResolve`, `TestServiceMonitorsSelectADeclaredService`)
  — single ownership of the metrics/webhook Services themselves is by
  review. Typed-decode (`TestManifestsDecodeTyped`) covers `deploy/`,
  `config/crd/`, `demo/`, templates, `scripts/manifests/` except
  CRD-group kinds (`katamaran.io`, `monitoring.coreos.com`,
  `apiextensions.k8s.io`, `kind.x-k8s.io`); CRDs use
  `TestCRDsAreWellFormed`.
- Migration-budget timeouts/buffers are named constants, never literals
  (short operational `WithTimeout`s stay literal).
  One budget: `migcontract.JobActiveDeadline` (4h) = controller
  `StatusTimeout` (`reconciler.go`, set from it) = dashboard
  `migrateRunTimeout` (`migrate.go`, set from it) = both Jobs'
  `activeDeadlineSeconds`; must exceed `storageSyncTimeout` (2h) +
  `migrationTimeout` (1h) with startup/CNI headroom. Pinned by
  `TestJobDeadlineAgreesWithTemplates` +
  `TestJobDeadlineMatchesStatusTimeout` — change the constant and YAML
  together, never one side.

## Release

Recurring review warranted — this file + `CLAUDE.md` (symlink) carry
checkable, drifting contracts (gate tools, image/manifest owners, timeout
budget, release steps). Re-verify each claim against `Makefile`,
workflows, Dockerfiles, and tests on every pass; prompt-review owns
scheduling it.

Only when explicitly asked to release: bump `internal/buildinfo.Version`
to `v<version>` (release.yml refuses a tag that disagrees — prerelease
suffix included), rename `CHANGELOG.md` `## [Unreleased]` to
`## [<version>] - YYYY-MM-DD` (bare semver) with a fresh `## [Unreleased]`
above, fix the footer compare links (`[Unreleased]: …/compare/v<version>...HEAD`,
`[<version>]: …/compare/v<prev>...v<version>`), update `SECURITY.md`
supported-version table (pinned by `TestSupportedVersionMatchesRelease`),
then push the `v*` tag after the gate passes. `release.yml` verifies all
of it, publishes multi-arch GHCR images, cuts the GitHub Release.
