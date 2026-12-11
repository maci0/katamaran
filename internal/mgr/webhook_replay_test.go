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
