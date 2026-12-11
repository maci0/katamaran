# Contributing

The runnable contributor path lives in [docs/TESTING.md](docs/TESTING.md#local-contributor-loop):
prerequisites (Go 1.27.5 from `GO_PIN` in the Makefile, Node from `.node-version`, ShellCheck 0.9.0,
Biome from `biome.json`, yamllint 1.38.0), then:

```bash
GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=https://proxy.golang.org,direct GOSUMDB=sum.golang.org GOPRIVATE=off GOTOOLCHAIN=local go mod download  # once per clone: builds are GOPROXY=off and never fetch (bare form can edit go.mod/go.sum; see docs/TESTING.md)
make doctor      # optional: every missing/mismatched pinned tool at once
make check       # module verify, vet, race tests, smoke, fuzz seeds, shell/JS/YAML lint, builds
make help        # every target
```

Single-package loop: `make test-pkg PKG=./internal/qmp/ [TEST=<regex>]`
(anchor the regex; `$$` escapes Make's `$`). `make vuln` reproduces CI's
govulncheck step (pinned in the workflows; needs network, not in `make check`).
`make cross-check` reproduces CI's darwin/windows cross-build job locally;
`make fmt` applies the `gofmt -s` fix `make vet` reports.

Add regression tests in `*_test.go` alongside the change; new fuzz targets
also go in the Makefile `fuzz-long` target (see AGENTS.md). Note notable
behavior changes under `## [Unreleased]` in CHANGELOG.md. Open PRs against
`main`; CI also runs both architectures, govulncheck, dependency
review (PRs), and multi-arch image builds/smoke.
