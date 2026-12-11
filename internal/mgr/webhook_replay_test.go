package mgr

import (
	"crypto/x509"
	"testing"
	"time"
)

// The scripted-clock replay pin lives with the seam in internal/mgr
// (TestGenerateWebhookCertWithClockScriptedReplay). This test
// pins the public contract the binary relies on: GenerateWebhookCert
// mints a cert whose validity window is backdated 5 minutes and
// expires one year out.
func TestGenerateWebhookCert_ValidityWindow(t *testing.T) {
	t.Parallel()
	before := time.Now()
	cert, _, err := GenerateWebhookCert("svc", "ns")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if leaf.NotBefore.Before(before.Add(-5*time.Minute).Add(-time.Minute)) ||
		leaf.NotBefore.After(after.Add(-5*time.Minute).Add(time.Minute)) {
		t.Fatalf("NotBefore = %v, want ~5m before %v..%v", leaf.NotBefore, before, after)
	}
	// NotAfter = now+1 calendar year; NotBefore = now-5m, so the window
	// is one year plus the 5-minute backdate (leap-day clamp aside).
	if want := leaf.NotBefore.Add(5*time.Minute).AddDate(1, 0, 0); !leaf.NotAfter.Equal(want) {
		t.Fatalf("NotAfter = %v, want %v", leaf.NotAfter, want)
	}
}

// TestGenerateWebhookCert_ScriptedClockReplay pins the cert clock seam:
// NotBefore/NotAfter derive only from the injected reading, so two
// replays at the same scripted instant produce the same validity
// window. Key/serial randomness stays crypto/rand in production (a
// scripted source must never mint a predictable TLS key).
func TestGenerateWebhookCert_ScriptedClockReplay(t *testing.T) {
	t.Parallel()
	stamp := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	clock := func() time.Time { return stamp }
	run := func() (time.Time, time.Time) {
		cert, _, err := generateWebhookCertWithClock("svc", "ns", clock)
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
	if _, _, err := generateWebhookCertWithClock("svc", "ns", nil); err != nil {
		t.Fatalf("nil clock: %v", err)
	}
}
