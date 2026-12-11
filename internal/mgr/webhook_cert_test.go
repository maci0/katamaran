package mgr

import (
	"crypto/x509"
	"testing"
	"time"
)

// TestGenerateWebhookCertWithClock pins the cert clock seam:
// NotBefore/NotAfter derive only from the injected reading, so two
// replays at the same scripted instant produce the same validity
// window. Key/serial randomness stays crypto/rand in production (a
// scripted source must never mint a predictable TLS key).
//
// This replay test was stranded in cmd/katamaran-mgr after the cert
// generator moved to internal/mgr: it called the then-unexported
// helper from package main and broke vet for the whole tree. It
// lives with the generator now, calling the same helper directly.
func TestGenerateWebhookCertWithClockScriptedReplay(t *testing.T) {
	t.Parallel()
	stamp := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	clock := func() time.Time { return stamp }
	run := func() (time.Time, time.Time) {
		cert, _, err := GenerateWebhookCertWithClock("svc", "ns", clock)
		if err != nil {
			t.Fatalf("mgr.GenerateWebhookCertWithClock: %v", err)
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

// TestGenerateWebhookCertViaMgr pins the public entry point main
// calls: GenerateWebhookCert mints a parseable cert.
func TestGenerateWebhookCertViaMgr(t *testing.T) {
	t.Parallel()
	cert, _, err := GenerateWebhookCert("svc", "ns")
	if err != nil {
		t.Fatalf("GenerateWebhookCert: %v", err)
	}
	if _, err := x509.ParseCertificate(cert.Certificate[0]); err != nil {
		t.Fatalf("parse cert: %v", err)
	}
}
