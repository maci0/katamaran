// Package mgr holds the katamaran-mgr HTTP servers that are not part of
// the reconciler itself: the validating admission webhook and the
// health/metrics debug server. cmd/katamaran-mgr wires them up, the same
// thin-main split internal/dashboard uses.
package mgr

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"expvar"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"mime"
	"net/http"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/maci0/katamaran/internal/controller"
)

// Admission webhook counters surfaced by katamaran-mgr's /metrics endpoint
// (see debug.go). The webhook runs with failurePolicy=Ignore, so internal
// errors fall through to "allow" silently: webhookFailOpenTotal is the only
// signal that race-window protection has stopped working. Alert on it.
var (
	webhookAdmissionsTotal = expvar.NewInt("katamaran_webhook_admissions_total")
	webhookDeniedTotal     = expvar.NewInt("katamaran_webhook_denied_total")
	webhookFailOpenTotal   = expvar.NewInt("katamaran_webhook_fail_open_total")
	// Panics are counted in fail-open too (see handleAdmit's recover): the
	// apiserver still allows the Pod, so the same alert must fire.
	webhookDurationMSTotal = expvar.NewInt("katamaran_webhook_duration_ms_total")
	webhookDurationBuckets = expvar.NewMap("katamaran_webhook_duration_ms_buckets")
)

// recordWebhookDuration buckets one admission's latency. The apiserver gives
// the webhook 5s (timeoutSeconds in manager.yaml) before failurePolicy=Ignore
// allows the Pod unchecked, so a slow ShouldDeny is indistinguishable from a
// fast one without this: counts alone never showed approaching the timeout.
func recordWebhookDuration(d time.Duration) {
	if d < 0 {
		d = 0
	}
	webhookDurationMSTotal.Add(d.Milliseconds())
	var bucket string
	switch {
	case d < 100*time.Millisecond:
		bucket = "lt_100ms"
	case d < 500*time.Millisecond:
		bucket = "lt_500ms"
	case d < time.Second:
		bucket = "lt_1s"
	case d < 3*time.Second:
		bucket = "lt_3s"
	default:
		bucket = "gte_3s"
	}
	webhookDurationBuckets.Add(bucket, 1)
}

// certExpiry returns the instant one calendar year after now, clamping
// Feb 29 to Feb 28 in the (non-leap) target year instead of Go's AddDate
// rollover to Mar 1, which would grant a leap-day-minted cert an extra day.
func certExpiry(now time.Time) time.Time {
	exp := now.AddDate(1, 0, 0)
	if exp.Month() == time.March && exp.Day() == 1 && now.Month() == time.February && now.Day() == 29 {
		return exp.AddDate(0, 0, -1)
	}
	return exp
}

// GenerateWebhookCert returns a self-signed TLS cert + the PEM-encoded
// CA bundle suitable for the ValidatingWebhookConfiguration's caBundle
// field. SAN includes the full Service DNS form so the apiserver can
// dial https://<service>.<namespace>.svc:9443.
func GenerateWebhookCert(serviceName, namespace string) (tls.Certificate, []byte, error) {
	return GenerateWebhookCertWithClock(serviceName, namespace, webhookNow)
}

// GenerateWebhookCertWithClock is GenerateWebhookCert with an injected
// clock, for scripted replays that pin the cert validity window.
// Production passes time.Now (see GenerateWebhookCert). A nil clock
// means time.Now. Key/serial randomness stays crypto/rand.
func GenerateWebhookCertWithClock(serviceName, namespace string, clock func() time.Time) (tls.Certificate, []byte, error) {
	return generateWebhookCertWithClock(serviceName, namespace, clock)
}

// GenerateWebhookCertWithClock is GenerateWebhookCert with an injected
// clock for replay tests in other packages; nil means time.Now. The key
// and serial stay crypto/rand so a scripted clock never mints a
// predictable TLS key.
func GenerateWebhookCertWithClock(serviceName, namespace string, clock func() time.Time) (tls.Certificate, []byte, error) {
	return generateWebhookCertWithClock(serviceName, namespace, clock)
}

// GenerateWebhookCertWithClock is GenerateWebhookCert on an injected
// clock, exported so cmd/katamaran-mgr's replay tests can pin the cert
// validity window without reaching into this package's internals.
func GenerateWebhookCertWithClock(serviceName, namespace string, clock func() time.Time) (tls.Certificate, []byte, error) {
	return generateWebhookCertWithClock(serviceName, namespace, clock)
}

// GenerateWebhookCertWithClock is GenerateWebhookCert with an injected
// clock, for scripted replays that pin the cert validity window.
// Production passes time.Now (see GenerateWebhookCert).
func GenerateWebhookCertWithClock(serviceName, namespace string, clock func() time.Time) (tls.Certificate, []byte, error) {
	return generateWebhookCertWithClock(serviceName, namespace, clock)
}

// webhookClock stamps the cert validity window. Production is time.Now;
// a replay substitutes a scripted reading so NotBefore/NotAfter are
// byte-identical instead of depending on when the binary happened to
// start. Crypto rand stays production-only (key/serial must be
// unguessable; a scripted source must never mint a predictable key).
var webhookClock func() time.Time

func webhookNow() time.Time {
	if webhookClock != nil {
		return webhookClock()
	}
	return time.Now()
}

// generateWebhookCertWithClock is GenerateWebhookCertWithClock's
// implementation; a nil clock means time.Now.
func generateWebhookCertWithClock(serviceName, namespace string, clock func() time.Time) (tls.Certificate, []byte, error) {
	// startup validation trims before checking DNS shape; trim here too
	// so a padded flag value can never mint a SAN no Service matches.
	serviceName = strings.TrimSpace(serviceName)
	namespace = strings.TrimSpace(namespace)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("generate key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("generate serial: %w", err)
	}
	if clock == nil {
		clock = time.Now
	}
	now := clock().UTC()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: serviceName + "." + namespace + ".svc"},
		// One calendar year, not 365*24h: fixed-day arithmetic drifts a
		// day off around leap years. Clamp Feb 29 to Feb 28: AddDate(1,0,0)
		// from Feb 29 rolls to Mar 1 in a non-leap year (Go normalization),
		// extending the cert a day past its intended expiry.
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              certExpiry(now),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames: []string{
			serviceName + "." + namespace + ".svc",
			serviceName + "." + namespace + ".svc.cluster.local",
			serviceName,
		},
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, template, template, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("create cert: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("marshal key: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("X509KeyPair: %w", err)
	}
	return tlsCert, certPEM, nil
}

// patchWebhookConfigCABundle updates a ValidatingWebhookConfiguration's
// clientConfig.caBundle field to caBundle for every webhook entry.
// Idempotent; called once per leader-election win.
func PatchWebhookConfigCABundle(ctx context.Context, kube kubernetes.Interface, configName string, caBundle []byte) error {
	cfg, err := kube.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, configName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			slog.Info("ValidatingWebhookConfiguration not present; skipping caBundle patch", "name", configName)
			return nil
		}
		return fmt.Errorf("get %s: %w", configName, err)
	}
	changed := false
	for i := range cfg.Webhooks {
		if !bytes.Equal(cfg.Webhooks[i].ClientConfig.CABundle, caBundle) {
			cfg.Webhooks[i].ClientConfig.CABundle = caBundle
			changed = true
		}
	}
	if !changed {
		return nil
	}
	_, err = kube.AdmissionregistrationV1().ValidatingWebhookConfigurations().Update(ctx, cfg, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("update %s: %w", configName, err)
	}
	slog.Info("ValidatingWebhookConfiguration caBundle patched", "name", configName)
	return nil
}

// WebhookConfigName is the name of the ValidatingWebhookConfiguration
// shipped in deploy/manager.yaml. Hard-coded because the patch is
// install-time, not user-configurable.
const WebhookConfigName = "katamaran-mgr"

// serveWebhook starts the admission HTTPS server on addr using the
// supplied cert. Blocks until ctx cancel.
//
// The caBundle that pairs with cert MUST be patched onto the
// ValidatingWebhookConfiguration BEFORE this leader's webhook starts
// answering apiserver requests, otherwise apiserver TLS validation
// fails and (with failurePolicy=Ignore) every admission decision
// short-circuits to allow. Patching is the LEADER's job (see main()'s
// OnStartedLeading callback), not serveWebhook's, so multi-replica
// mgr deployments don't have followers overwriting the leader's
// caBundle with their own (unused) cert.
func ServeWebhook(ctx context.Context, addr string, cert tls.Certificate, rec *controller.Reconciler) error {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admit", func(w http.ResponseWriter, r *http.Request) { HandleAdmit(w, r, rec) })
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte("ok\n"))
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           securityHeaders(mux),
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    64 << 10, // same cap as the dashboard server; bounds header memory on the long-lived listener
		// Bound the whole request lifecycle and idle keep-alives. Without
		// these a stalled apiserver connection holds its goroutine and fd
		// indefinitely on this long-lived server (same budget as serveDebug).
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		},
	}
	slog.Info("Admission webhook listening", "addr", addr)
	if err := ServeHTTP(ctx, srv, func() error { return srv.ListenAndServeTLS("", "") }); err != nil {
		return fmt.Errorf("webhook server: %w", err)
	}
	return nil
}

// HandleAdmit decodes the AdmissionReview, asks the reconciler whether
// the incoming Pod is a race-window replacement that must be denied,
// and writes the AdmissionReview response. failurePolicy=Ignore on the
// webhook config means decode/internal errors fall through to "allow",
// so the cluster never wedges on a busted webhook.
func HandleAdmit(w http.ResponseWriter, r *http.Request, rec *controller.Reconciler) {
	start := webhookNow()
	// A panic here must not vanish into net/http's per-connection recovery
	// (std-log line outside the slog stream, no counter): with
	// failurePolicy=Ignore the apiserver allows the Pod either way, so the
	// panic is a fail-open that webhookFailOpenTotal must count and a
	// structured log must explain. Recovered here, the response is the
	// same allow every other internal error returns.
	defer func() {
		recordWebhookDuration(webhookNow().Sub(start))
	}()
	defer func() {
		if v := recover(); v != nil {
			webhookFailOpenTotal.Add(1)
			slog.Error("Admission webhook failing open: panic in admission check", "error", fmt.Sprint(v))
			writeAdmissionAllow(w, types.UID(""), "webhook panic")
		}
	}()
	webhookAdmissionsTotal.Add(1)
	// The apiserver always sends application/json. Reject anything else
	// explicitly rather than decoding a foreign media type as if it were
	// an AdmissionReview (the dashboard's form POSTs do the same); a
	// missing header is tolerated because the body is contractually JSON
	// and failurePolicy=Ignore keeps the cluster unblocked either way.
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			webhookFailOpenTotal.Add(1)
			slog.Warn("Admission webhook failing open: unsupported content type", "content_type", ct)
			writeAdmissionAllow(w, types.UID(""), "unsupported content type")
			return
		}
	}
	const maxAdmissionBodyBytes = 3 << 20
	body, err := io.ReadAll(io.LimitReader(r.Body, maxAdmissionBodyBytes+1))
	if err != nil {
		webhookFailOpenTotal.Add(1)
		slog.Warn("Admission webhook failing open: cannot read request body", "error", err)
		writeAdmissionAllow(w, types.UID(""), fmt.Sprintf("read body: %v", err))
		return
	}
	if len(body) > maxAdmissionBodyBytes {
		// LimitReader alone would silently truncate the AdmissionReview and
		// the decode below would misreport an oversized body as malformed
		// JSON. Naming the limit keeps the fail-open observable for what it
		// is; the response is still Allowed (failurePolicy=Ignore).
		webhookFailOpenTotal.Add(1)
		slog.Warn("Admission webhook failing open: request body too large", "limit", maxAdmissionBodyBytes)
		writeAdmissionAllow(w, types.UID(""), "request body too large")
		return
	}
	var review admissionv1.AdmissionReview
	if err := json.Unmarshal(body, &review); err != nil {
		webhookFailOpenTotal.Add(1)
		slog.Warn("Admission webhook failing open: cannot decode AdmissionReview", "error", err)
		writeAdmissionAllow(w, types.UID(""), fmt.Sprintf("decode AdmissionReview: %v", err))
		return
	}
	if review.Request == nil {
		// Decodes cleanly but carries no request: a body the apiserver
		// never sends. Report the missing field rather than a nil error,
		// which would read as "no error" in the log and in the response.
		webhookFailOpenTotal.Add(1)
		slog.Warn("Admission webhook failing open: AdmissionReview carries no request")
		writeAdmissionAllow(w, types.UID(""), "AdmissionReview has no request")
		return
	}
	uid := review.Request.UID
	resp := admissionv1.AdmissionResponse{UID: uid, Allowed: true}

	var pod corev1.Pod
	if err := json.Unmarshal(review.Request.Object.Raw, &pod); err != nil {
		webhookFailOpenTotal.Add(1)
		slog.Warn("Admission webhook failing open: cannot decode Pod", "uid", uid, "error", err)
		resp.Result = &metav1.Status{Message: fmt.Sprintf("decode Pod: %v", err)}
		writeAdmissionResponse(w, resp)
		return
	}

	if msg := rec.ShouldDenyPodCreate(&pod); msg != "" {
		webhookDeniedTotal.Add(1)
		resp.Allowed = false
		resp.Result = &metav1.Status{
			Status:  metav1.StatusFailure,
			Reason:  metav1.StatusReasonForbidden,
			Message: msg,
			Code:    http.StatusForbidden,
		}
		slog.Info("Admission webhook denied Pod create",
			"uid", uid,
			"namespace", pod.Namespace,
			"name", pod.Name,
			"generateName", pod.GenerateName,
			"reason", msg)
	}
	writeAdmissionResponse(w, resp)
}

func handleAdmit(w http.ResponseWriter, r *http.Request, rec *controller.Reconciler) {
	HandleAdmit(w, r, rec)
}

func writeAdmissionResponse(w http.ResponseWriter, resp admissionv1.AdmissionResponse) {
	out := admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Response: &resp,
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		slog.Warn("Failed to encode admission response", "uid", resp.UID, "error", err)
	}
}

// writeAdmissionAllow short-circuits to an Allowed response when the
// webhook itself errored. Combined with failurePolicy=Ignore on the
// ValidatingWebhookConfiguration, this means a busted webhook never
// blocks pod creation cluster-wide.
func writeAdmissionAllow(w http.ResponseWriter, uid types.UID, msg string) {
	resp := admissionv1.AdmissionResponse{UID: uid, Allowed: true}
	if msg != "" {
		resp.Result = &metav1.Status{Message: msg}
	}
	writeAdmissionResponse(w, resp)
}
