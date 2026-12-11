package mgr

import (
	"crypto/x509"
	"strings"
	"testing"
)

// TestGenerateWebhookCertSANs pins the TLS SAN contract: the cert must
// carry exactly the webhook Service DNS forms. A padded Service or
// namespace (flag values are validated trimmed but were passed to the
// cert untrimmed) used to mint SANs with literal spaces that no Service
// can match, so apiserver admission then failed open under
// failurePolicy=Ignore instead of refusing to start. The implementation
// lives in internal/mgr since the server extraction; this test stayed
// behind with the old unexported name.
func TestGenerateWebhookCertSANs(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		service   string
		namespace string
	}{
		{"clean", "katamaran-mgr-webhook", "kube-system"},
		{"padded service", " katamaran-mgr-webhook ", "kube-system"},
		{"padded namespace", "katamaran-mgr-webhook", " kube-system "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cert, _, err := GenerateWebhookCert(tt.service, tt.namespace)
			if err != nil {
				t.Fatal(err)
			}
			leaf, err := x509.ParseCertificate(cert.Certificate[0])
			if err != nil {
				t.Fatal(err)
			}
			want := []string{
				"katamaran-mgr-webhook.kube-system.svc",
				"katamaran-mgr-webhook.kube-system.svc.cluster.local",
				"katamaran-mgr-webhook",
			}
			if strings.Join(leaf.DNSNames, "|") != strings.Join(want, "|") {
				t.Fatalf("DNSNames = %q, want %q", leaf.DNSNames, want)
			}
		})
	}
}
