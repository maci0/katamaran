# Stage 1: builder
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
# SOURCE_DATE_EPOCH (seconds) pins layer timestamps; 0 is the epoch itself.
# BuildKit already honors it when passed, so this is the local-build case.
ARG SOURCE_DATE_EPOCH=0
WORKDIR /src
COPY go.mod go.sum ./
RUN GOTOOLCHAIN=local GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOROOT= GO111MODULE= GOFIPS140= GOPROXY=https://proxy.golang.org,direct GOSUMDB=sum.golang.org GOPRIVATE=off go mod download -mod=readonly
COPY cmd/katamaran/ cmd/katamaran/
COPY cmd/katamaran-factory/ cmd/katamaran-factory/
COPY cmd/containerd-shim-katamaran-adopted-v2/ cmd/containerd-shim-katamaran-adopted-v2/
COPY internal/ internal/
ARG VERSION=dev
# GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOROOT= GO111MODULE= GOFIPS140= GOAMD64=v1 GOARM64=v8.0 TZ=UTC LC_ALL=C: no ambient
# host flags, go/env file, workspace, experiment, microarch level, locale or timezone
# may reach the shipped binary (mirrors the Makefile build-% rule).
ENV GOTOOLCHAIN=local GOFLAGS= GOENV=off GOWORK=off GOPROXY=off GOSUMDB=off GOEXPERIMENT= GOROOT= GO111MODULE= GOFIPS140= GOAMD64=v1 GOARM64=v8.0 TZ=UTC LC_ALL=C SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH}
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -buildvcs=false -mod=readonly \
    -ldflags "-X github.com/maci0/katamaran/internal/buildinfo.Version=${VERSION} -B none -buildid=" \
    -o /katamaran ./cmd/katamaran/ && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -buildvcs=false -mod=readonly \
    -ldflags "-X github.com/maci0/katamaran/internal/buildinfo.Version=${VERSION} -B none -buildid=" \
    -o /katamaran-factory ./cmd/katamaran-factory/ && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -buildvcs=false -mod=readonly \
    -ldflags "-X github.com/maci0/katamaran/internal/buildinfo.Version=${VERSION} -B none -buildid=" \
    -o /containerd-shim-katamaran-adopted-v2 ./cmd/containerd-shim-katamaran-adopted-v2/

# Stage 2: runtime
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
# iproute2 provides the `ip` and `tc` the migration path shells out to
# (tunnels, tap devices, sch_plug qdiscs). kmod provides modprobe, which
# deploy/daemonset.yaml runs via nsenter to load the tunnel modules on the
# host; busybox's applet does not cover the full module syntax.
# util-linux-misc provides nsenter: the migration path and the DaemonSet
# init container invoke it with long options (--net=<file>, --target 1
# --mount [--pid]), which busybox nsenter (short options, no
# --net=<file> form) cannot parse. Version-pinned to the alpine:3.25
# release the digest above names, so a repository republish cannot change
# the shipped binaries silently.
RUN apk add --no-cache iproute2==7.3.0-r0 kmod==34.4-r0 util-linux-misc==2.42.4-r3
COPY --from=builder /katamaran /usr/local/bin/katamaran
COPY --from=builder /katamaran-factory /usr/local/bin/katamaran-factory
COPY --from=builder /containerd-shim-katamaran-adopted-v2 /usr/local/bin/containerd-shim-katamaran-adopted-v2
# GPL-3.0 license text ships with the binaries it covers.
COPY LICENSE /usr/share/licenses/katamaran/LICENSE
# The factory binary bundled above embeds internal/factory/cachepb
# (vendored Apache-2.0 Kata CacheService bindings), so ship its license
# text too. The OCI licenses label below stays GPL-only: it names the
# entrypoint binary (katamaran), which does not embed cachepb, and the
# shim does not either (only katamaran-factory links it).
COPY internal/factory/cachepb/LICENSE-APACHE-2.0 /usr/share/licenses/katamaran/LICENSE-APACHE-2.0
# No USER: the node-setup init container in deploy/daemonset.yaml runs this
# image privileged and needs root to write the host binaries under
# /host/usr/local/bin and to nsenter into the host for modprobe and the
# containerd restart. A non-root process drops the capability set even in a
# privileged container, which breaks that path. The CLI exits on SIGTERM
# (cmd/katamaran/main.go); declare it so a stop does not fall through to
# SIGKILL after the engine's default grace period.
ENTRYPOINT ["/usr/local/bin/katamaran"]
STOPSIGNAL SIGTERM

ARG VERSION=dev
# REVISION (git commit) and CREATED (RFC3339 from SOURCE_DATE_EPOCH) are
# label-only provenance: same commit yields the same labels, so they never
# reach the binary bytes (make repro-check stays byte-identical). Empty
# when a caller builds without them rather than a fabricated stamp.
ARG REVISION=
ARG CREATED=
LABEL org.opencontainers.image.title="katamaran" \
      org.opencontainers.image.source="https://github.com/maci0/katamaran" \
      org.opencontainers.image.documentation="https://github.com/maci0/katamaran/blob/main/docs/INSTALL.md" \
      org.opencontainers.image.description="Zero-packet-drop live migration for Kata Containers" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.created="${CREATED}" \
      org.opencontainers.image.licenses="GPL-3.0-or-later"
