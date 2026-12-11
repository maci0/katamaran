package mgr

import (
	"context"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// TestPatchWebhookConfigCABundle pins the leader-side CA patch: every
// webhook entry must carry the new bundle, a second identical patch must
// be a no-op (no Update call), a missing config is a skip not an error,
// and a failed Update is reported rather than treated as patched -- if
// the bundle never lands, apiserver TLS validation fails open and every
// admission is allowed unchecked.
func TestPatchWebhookConfigCABundle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	newBundle := []byte("new-ca-bundle")

	mk := func(bundles ...string) *fake.Clientset {
		whs := make([]admissionv1.ValidatingWebhook, len(bundles))
		for i, b := range bundles {
			whs[i] = admissionv1.ValidatingWebhook{Name: "w", ClientConfig: admissionv1.WebhookClientConfig{CABundle: []byte(b)}}
		}
		return fake.NewSimpleClientset(&admissionv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: WebhookConfigName},
			Webhooks:   whs,
		})
	}
	updates := func(cs *fake.Clientset) int {
		n := 0
		for _, a := range cs.Actions() {
			if a.GetVerb() == "update" {
				n++
			}
		}
		return n
	}
	bundlesOf := func(cs *fake.Clientset) [][]byte {
		cfg, err := cs.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, WebhookConfigName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get patched config: %v", err)
		}
		out := make([][]byte, len(cfg.Webhooks))
		for i := range cfg.Webhooks {
			out[i] = cfg.Webhooks[i].ClientConfig.CABundle
		}
		return out
	}

	t.Run("patches every entry", func(t *testing.T) {
		cs := mk("old", "keep-old")
		if err := PatchWebhookConfigCABundle(ctx, cs, WebhookConfigName, newBundle); err != nil {
			t.Fatalf("PatchWebhookConfigCABundle: %v", err)
		}
		if got := updates(cs); got != 1 {
			t.Fatalf("update actions = %d, want 1", got)
		}
		for i, b := range bundlesOf(cs) {
			if string(b) != string(newBundle) {
				t.Errorf("webhook[%d] caBundle = %q, want %q", i, b, newBundle)
			}
		}
	})

	t.Run("already patched is a no-op", func(t *testing.T) {
		cs := mk(string(newBundle), string(newBundle))
		if err := PatchWebhookConfigCABundle(ctx, cs, WebhookConfigName, newBundle); err != nil {
			t.Fatalf("PatchWebhookConfigCABundle: %v", err)
		}
		if got := updates(cs); got != 0 {
			t.Fatalf("update actions = %d, want 0 for an already-patched config", got)
		}
	})

	t.Run("missing config is skipped", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		if err := PatchWebhookConfigCABundle(ctx, cs, WebhookConfigName, newBundle); err != nil {
			t.Fatalf("PatchWebhookConfigCABundle on missing config: %v, want nil (skip)", err)
		}
	})

	t.Run("update failure is reported", func(t *testing.T) {
		cs := mk("old")
		cs.PrependReactor("update", "validatingwebhookconfigurations", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, &apierrors.StatusError{ErrStatus: metav1.Status{Message: "conflict: object modified"}}
		})
		err := PatchWebhookConfigCABundle(ctx, cs, WebhookConfigName, newBundle)
		if err == nil || !strings.Contains(err.Error(), "conflict") {
			t.Fatalf("PatchWebhookConfigCABundle error = %v, want one mentioning the update conflict", err)
		}
	})
}
