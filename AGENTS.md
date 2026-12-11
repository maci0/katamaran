# katamaran

Live migration for Kata Containers on Kubernetes. `CLAUDE.md` links to this file;
edit `AGENTS.md`.

## Gate

`make check` (go mod verify, vet, test, smoke, fuzz, lint-shell, lint-js,
lint-yaml, build all binaries) must pass before a change is done. Fix failures
without weakening the gate.

`node` (version in `.node-version`), `biome` (version in `biome.json`'s
`$schema`), `yamllint` (version in the `lint-yaml` CI job's
`YAMLLINT_VERSION`), and `shellcheck` (version in the `shellcheck` CI job's
`SHELLCHECK_VERSION`) must be on `PATH`: the repo ships no `package.json`, so
nothing installs them, and `test`, `lint-js`, `lint-yaml`, and `lint-shell`
fail loud when one is absent.

## Constraints

- Binaries are built by the `build-%` pattern rule in the Makefile: every
  command under `cmd/` must have a matching name in `BINARIES`, and the flag
  set lives in that one rule.
- `cmd/qmp-hotplug-disk` is an E2E tool. `scripts/e2e.sh` builds it and copies
  it to the test node, so the node needs no Python or QEMU tooling. It is in
  `BINARIES` for build and repro coverage only; release.yml ships the other
  four images and must not gain a matrix entry for it.
- `make repro-check` builds everything twice under a different locale and
  timezone and diffs the result. The binaries must stay byte-identical; a diff
  means host state reached the build.
- The four shipped images (`Dockerfile`, `Dockerfile.dashboard`,
  `Dockerfile.factory`, `Dockerfile.mgr`) are checked by
  `internal/images/images_test.go`: digest-pinned bases, exec-form ENTRYPOINT
  and HEALTHCHECK where present, `STOPSIGNAL SIGTERM`, pinned
  `SOURCE_DATE_EPOCH`, the OCI title/source/documentation/description/version
  labels, and a `USER` in the runtime stage unless the file carries a
  `No USER:` rationale.
- `cmd/containerd-shim-katamaran-adopted-v2` is experimental. It is not a user CLI.
- User-facing commands accept `schema` and `-o` / `--output` `auto|text|json` before the command. `auto` is text on TTY and pipe alike. Log format stays on stderr. `KATAMARAN_*` marker lines and orchestrator status lines stay unchanged in every output mode. `containerd-shim-katamaran-adopted-v2` is the exception above: no `schema`/`-o`.
- Dashboard assets are vendored under `internal/dashboard/assets/` and served
  same-origin. No CDN references, no remote script loads.
- Every vendored bundle under `internal/dashboard/assets/` is third-party
  code, so it carries a digest in `assets/SHA256SUMS` and an origin, version,
  and license entry in `assets/ATTRIBUTION.md` (the two manifests themselves
  carry no digest). Adding or bumping a bundle updates both;
  `TestVendoredAssetsMatchSHA256SUMS` fails otherwise. `newMux` serves each
  bundle by name, so neither manifest has an HTTP route.
- Every fuzz target added under `internal/` or `cmd/` gets a `fuzz-long` entry
  in the Makefile.
- Edit Job manifests only in `internal/orchestrator/templates/`: Go embeds them
  and `deploy/migrate.sh` renders the same files. Do not create deploy copies.
- Every tracked `.yml`/`.yaml` file is linted by `make lint-yaml` against
  `.yamllint`, which keeps the defect rules (syntax, key-duplicates, brackets,
  trailing-spaces) and disables only the stylistic ones, each with a stated
  reason.
- `deploy/job-rbac.yaml` is the only file that declares the
  `katamaran-source` ServiceAccount the Job templates pin, and
  `deploy/metrics-services.yaml` is the only file that declares the metrics
  Services. `deploy/manager.yaml` owns the webhook Service. Two files emitting
  the same object makes the applier's ordering decide which one's teardown
  removes it, so each object has exactly one owner. `internal/manifests` fails
  the gate if a referenced ServiceAccount gains a second owner in `deploy/`,
  or if any non-CRD manifest in `deploy/`, `config/crd/`, `demo/`,
  `internal/orchestrator/templates/`, or `scripts/manifests/` stops decoding
  into a typed API object (CRDs get `TestCRDsAreWellFormed` instead). No
  other file may declare those objects either.
- Migration timeouts and buffer sizes are named constants, not literals. Keep
  the controller's `StatusTimeout` and both Jobs' `activeDeadlineSeconds` equal
  in duration and above `storageSyncTimeout + migrationTimeout`, with headroom
  for Job startup and CNI convergence, to avoid aborting healthy migrations.

## Release

Only when explicitly asked to release: rename the `## [Unreleased]` heading in
`CHANGELOG.md` to `## [<version>] - YYYY-MM-DD` (bare semver, no `v`, the
`## [<version>]` prefix `release.yml` matches), add a fresh empty
`## [Unreleased]` above it, point `[Unreleased]` at
`compare/v<version>...HEAD` and add `[<version>]: compare/v<prev>...v<version>`
for the previous release, and push the matching `v*` tag after the gate passes.
`.github/workflows/release.yml` verifies, publishes multi-arch GHCR images, and
creates the GitHub Release from the matching changelog section.
