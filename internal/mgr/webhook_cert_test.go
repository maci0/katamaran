package mgr

import (
	"crypto/x509"
	"strings"
	"testing"
	"time"
)

// TestGenerateWebhookCert_ScriptedClockReplay pins the cert clock seam:
// NotBefore/NotAfter derive only from the injected reading, so two
// replays at the same scripted instant produce the same validity
// window. Key/serial randomness stays crypto/rand in production (a
// scripted source must never mint a predictable TLS key).
func TestGenerateWebhookCertWithClockScriptedReplay(t *testing.T) {
	t.Parallel()
	stamp := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	clock := func() time.Time { return stamp }
	run := func() (time.Time, time.Time) {
		cert, _, err := GenerateWebhookCertWithClock("svc", "ns", clock)
		if err != nil {
			t.Fatalf("generateWebhookCertWithClock: %v", err)
		}
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatalf("parse cert: %v", err)
		}
		return leaf.NotBefore, leaf.NotAfter
	}
	nb1, na1 := run()
	nb2, na2 := run()
	if !nb1.Equal(nb2) || !na1.Equal(na2) {
		t.Fatalf("cert window diverged: %v..%v vs %v..%v", nb1, na1, nb2, na2)
	}
	if want := stamp.Add(-5 * time.Minute); !nb1.Equal(want) {
		t.Fatalf("NotBefore = %v, want scripted %v", nb1, want)
	}
	if want := stamp.AddDate(1, 0, 0); !na1.Equal(want) {
		t.Fatalf("NotAfter = %v, want scripted %v", na1, want)
	}
	if _, _, err := GenerateWebhookCertWithClock("svc", "ns", nil); err != nil {
		t.Fatalf("nil clock: %v", err)
	}
}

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
