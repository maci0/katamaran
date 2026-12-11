package controller

import "testing"

// authorizeImage compares the CR's spec.image (author-controlled,
// possibly NFD from a macOS client) against the operator-pinned
// AllowedImage (env, typically NFC). Canonically-equivalent spellings
// of the pinned image must match; any other difference must not.
func TestAuthorizeImageNFCEquivalence(t *testing.T) {
	t.Parallel()
	nfc := "localhost/caf\u00e9:dev"
	nfd := "localhost/cafe\u0301:dev"
	rec := &Reconciler{AllowedImage: nfc}
	if err := rec.authorizeImage(nfd); err != nil {
		t.Fatalf("authorizeImage(NFD trusted) = %v, want nil", err)
	}
	if err := rec.authorizeImage(nfc); err != nil {
		t.Fatalf("authorizeImage(NFC trusted) = %v, want nil", err)
	}
	if err := rec.authorizeImage("localhost/cafe:dev"); err == nil {
		t.Fatal("authorizeImage(unpinned image) succeeded, want rejection")
	}
	if err := rec.authorizeImage("localhost/caf\u00e9:other"); err == nil {
		t.Fatal("authorizeImage(wrong tag) succeeded, want rejection")
	}
	// Reversed direction: NFD pin, NFC spec.
	recNFD := &Reconciler{AllowedImage: nfd}
	if err := recNFD.authorizeImage(nfc); err != nil {
		t.Fatalf("authorizeImage(NFC vs NFD pin) = %v, want nil", err)
	}
}
