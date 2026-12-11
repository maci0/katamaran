# Vendored cachepb bindings

`cache.proto`, `cache.pb.go`, and `cache_grpc.pb.go` are vendored from
kata-containers (`src/runtime/protocols/cache/cache.proto` in
<https://github.com/kata-containers/kata-containers>); each carries an
`SPDX-License-Identifier: Apache-2.0` header. The `go_package` option in the
proto was rewritten to `github.com/maci0/katamaran/internal/factory/cachepb`
so the bindings compile in-tree; the regeneration commands are:

- `doc.go` is first-party packaging, not upstream code.
- `LICENSE-APACHE-2.0` is the upstream Apache-2.0 text, shipped beside the
  binaries (Dockerfile and Dockerfile.factory) that embed these bindings.

`SHA256SUMS` pins the exact bytes that ship, mirroring
`internal/dashboard/assets/SHA256SUMS`: regenerating or editing a vendored
file without updating its digest fails
`TestVendoredCachepbMatchSHA256SUMS` in
`internal/factory/cachepb_provenance_test.go`. Upstream version is not
recorded because the proto carries no version field and the vendored tree
records no upstream commit; the digest, not a tag name, is the pin. If the
proto changes upstream, take the new file here, update the manifest, and
bump `SHA256SUMS` (`cd internal/factory/cachepb && sha256sum cache.pb.go cache_grpc.pb.go cache.proto doc.go > SHA256SUMS`).
