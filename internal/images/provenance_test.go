package images

import (
	"strings"
	"testing"
)

// TestTLSImagesShipCATrustStore pins the dependency honesty of the two
// images whose binaries dial HTTPS: the dashboard and mgr build a
// Kubernetes client from in-cluster config (mounted CA, works without a
// shipped bundle) or a kubeconfig (--kubeconfig / KUBECONFIG, for local
// and out-of-cluster runs). The bare alpine base ships no trust store, so
// the kubeconfig path's TLS handshakes against a public-CA apiserver
// endpoint would fail on a fresh image. The node and factory binaries
// never dial TLS (QMP/exec and a Unix-socket gRPC server), so they ship
// none: the bundle is not free and an unneeded one widens the image.
func TestTLSImagesShipCATrustStore(t *testing.T) {
	for _, name := range []string{"Dockerfile.dashboard", "Dockerfile.mgr"} {
		if !strings.Contains(readDockerfile(t, name), "ca-certificates==") {
			t.Errorf("%s: HTTPS-dialing image ships no CA trust store (ca-certificates== pin missing); "+
				"the kubeconfig apiserver path cannot verify a public-CA endpoint", name)
		}
	}
	for _, name := range []string{"Dockerfile", "Dockerfile.factory"} {
		if strings.Contains(readDockerfile(t, name), "ca-certificates") {
			t.Errorf("%s: no TLS dialing, so no CA trust store should ship (dead weight)", name)
		}
	}
}

// TestProvenanceLabelsAreBuildArgs pins that revision/created come from
// build args (fed the git commit and SOURCE_DATE_EPOCH by the Makefile
// image targets and both workflows) rather than a literal stamp in the
// Dockerfile, which would go stale on the next commit and lie about the
// source. The defaults stay empty so a bare docker build without the
// args stamps no fabricated provenance.
func TestProvenanceLabelsAreBuildArgs(t *testing.T) {
	for name := range dockerfiles {
		body := readDockerfile(t, name)
		for _, want := range []string{
			"ARG REVISION=\n",
			"ARG CREATED=\n",
			`org.opencontainers.image.revision="${REVISION}"`,
			`org.opencontainers.image.created="${CREATED}"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: provenance label plumbing missing %q", name, want)
			}
		}
	}
	mk := readDockerfile(t, "Makefile")
	for _, want := range []string{"REVISION ?=", "--build-arg REVISION=$(REVISION)", "--build-arg CREATED=$(CREATED)"} {
		if !strings.Contains(mk, want) {
			t.Errorf("Makefile: image targets do not feed %q (the Dockerfile args would stamp empty)", want)
		}
	}
	if n := strings.Count(mk, "--build-arg REVISION=$(REVISION)"); n != 4 {
		t.Errorf("Makefile: REVISION build-arg appears %d times, want 4 (one per image target)", n)
	}
	for _, wf := range []string{".github/workflows/release.yml", ".github/workflows/ci.yml"} {
		body := readDockerfile(t, wf)
		for _, want := range []string{"REVISION=${{ env.REVISION }}", "CREATED=${{ env.CREATED }}"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: image build does not pass %q", wf, want)
			}
		}
	}
}
