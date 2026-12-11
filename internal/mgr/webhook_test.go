package mgr

import (
	"bytes"
	"encoding/json"
	"expvar"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/maci0/katamaran/internal/controller"
)

// postAdmit runs handleAdmit against an in-memory request and returns the
// decoded AdmissionReview response plus the HTTP status code. It sends no
// Content-Type, which handleAdmit tolerates; see postAdmitWithContentType.
func postAdmit(t *testing.T, body []byte) (admissionv1.AdmissionReview, int) {
	t.Helper()
	return postAdmitWithContentType(t, body, "")
}

func postAdmitWithContentType(t *testing.T, body []byte, contentType string) (admissionv1.AdmissionReview, int) {
	t.Helper()
	rec := controller.NewReconciler(nil, nil, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/admit", strings.NewReader(string(body)))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rr := httptest.NewRecorder()
	HandleAdmit(rr, req, rec)

	var out admissionv1.AdmissionReview
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v (body=%s)", err, rr.Body.String())
	}
	return out, rr.Code
}

func admissionReviewWithPod(t *testing.T, uid string, pod corev1.Pod) []byte {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatalf("marshal pod: %v", err)
	}
	review := admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			UID:    types.UID(uid),
			Object: runtime.RawExtension{Raw: raw},
		},
	}
	body, err := json.Marshal(review)
	if err != nil {
		t.Fatalf("marshal review: %v", err)
	}
	return body
}

// A well-formed request for a pod with no pending-adoption mark must be
// allowed, and the response must echo the request UID so the apiserver can
// correlate it.
func TestHandleAdmit_AllowsPodWithoutPendingMark(t *testing.T) {
	t.Parallel()
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", GenerateName: "web-"}}
	out, code := postAdmit(t, admissionReviewWithPod(t, "uid-allow", pod))

	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if out.Response == nil {
		t.Fatal("response is nil")
	}
	if !out.Response.Allowed {
		t.Fatalf("pod without pending mark must be allowed; result=%+v", out.Response.Result)
	}
	if out.Response.UID != types.UID("uid-allow") {
		t.Fatalf("response UID = %q, want uid-allow (must echo request UID)", out.Response.UID)
	}
}

// failurePolicy=Ignore relies on the handler failing OPEN: a body that is not
// a decodable AdmissionReview must still produce an Allowed response so a
// busted webhook never wedges pod creation cluster-wide.
func TestHandleAdmit_FailsOpenOnMalformedBody(t *testing.T) {
	t.Parallel()
	out, code := postAdmit(t, []byte("this is not json"))

	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if out.Response == nil || !out.Response.Allowed {
		t.Fatalf("malformed body must fail open (Allowed=true); got %+v", out.Response)
	}
}

// Failing open is the dangerous path (race-window protection silently
// disabled), so it must be observable: webhookFailOpenTotal has to advance.
// Counters are process-global and other parallel tests may also fail open, so
// assert the delta is at least 1 rather than exactly 1.
func TestHandleAdmit_FailOpenIncrementsCounter(t *testing.T) {
	before := webhookFailOpenTotal.Value()
	postAdmit(t, []byte("this is not json"))
	if delta := webhookFailOpenTotal.Value() - before; delta < 1 {
		t.Fatalf("webhookFailOpenTotal delta = %d, want >= 1", delta)
	}
}

// An AdmissionReview that decodes but carries no Request must also fail open
// rather than panicking on the nil pointer.
func TestHandleAdmit_FailsOpenOnNilRequest(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(admissionv1.AdmissionReview{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out, code := postAdmit(t, body)

	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if out.Response == nil || !out.Response.Allowed {
		t.Fatalf("nil request must fail open (Allowed=true); got %+v", out.Response)
	}
}

// FuzzHandleAdmit drives the admission webhook's untrusted HTTP entry point
// with arbitrary request bodies. The webhook runs failurePolicy=Ignore, so the
// hard invariants are: it must never panic on malformed input (including a nil
// Request, a non-Pod embedded object, or truncated JSON), and it must always
// emit an HTTP 200 carrying a decodable AdmissionReview with a non-nil
// Response: anything else either crashes the webhook or wedges pod creation
// cluster-wide.
func FuzzHandleAdmit(f *testing.F) {
	rec := controller.NewReconciler(nil, nil, nil, nil)

	podRaw, err := json.Marshal(corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", GenerateName: "web-"}})
	if err != nil {
		f.Fatalf("marshal seed pod: %v", err)
	}
	seedReview, err := json.Marshal(admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			UID:    types.UID("uid-seed"),
			Object: runtime.RawExtension{Raw: podRaw},
		},
	})
	if err != nil {
		f.Fatalf("marshal seed review: %v", err)
	}
	seeds := [][]byte{
		[]byte(""),
		[]byte("not json"),
		[]byte("{}"),
		[]byte("[1,2,3]"),
		[]byte(`{"request":null}`),
		[]byte(`{"request":{"uid":"u","object":{"raw":"!!!"}}}`),
		seedReview,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, body []byte) {
		req := httptest.NewRequest(http.MethodPost, "/admit", bytes.NewReader(body))
		rr := httptest.NewRecorder()
		HandleAdmit(rr, req, rec) // must not panic

		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (webhook must always answer)", rr.Code)
		}
		var out admissionv1.AdmissionReview
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("response is not a decodable AdmissionReview: %v (body=%q)", err, rr.Body.String())
		}
		if out.Response == nil {
			t.Fatalf("response has nil Response field; body=%q", rr.Body.String())
		}
	})
}

// A request whose embedded object is not a decodable Pod must fail open while
// still echoing the request UID.
func TestHandleAdmit_FailsOpenOnUndecodablePod(t *testing.T) {
	t.Parallel()
	review := admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			UID:    types.UID("uid-baspod"),
			Object: runtime.RawExtension{Raw: []byte("[1,2,3]")}, // valid JSON, but not a Pod object
		},
	}
	body, err := json.Marshal(review)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out, code := postAdmit(t, body)

	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if out.Response == nil || !out.Response.Allowed {
		t.Fatalf("undecodable pod must fail open (Allowed=true); got %+v", out.Response)
	}
	if out.Response.UID != types.UID("uid-baspod") {
		t.Fatalf("response UID = %q, want uid-baspod", out.Response.UID)
	}
}

// A non-JSON Content-Type is rejected explicitly (fail-open, like every
// other malformed AdmissionReview) instead of being decoded as if it were
// JSON; application/json with parameters, as the apiserver sends, passes.
func TestHandleAdmit_UnsupportedContentTypeFailsOpen(t *testing.T) {
	t.Parallel()
	body := admissionReviewWithPod(t, "ct-1", corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "p"},
	})
	res, code := postAdmitWithContentType(t, body, "text/plain")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (webhook must always answer)", code)
	}
	if res.Response == nil || !res.Response.Allowed {
		t.Fatalf("response = %+v, want Allowed=true fail-open", res.Response)
	}
	if res.Response.Result == nil || !strings.Contains(res.Response.Result.Message, "content type") {
		t.Fatalf("result = %+v, want message naming the content type", res.Response.Result)
	}

	res, code = postAdmitWithContentType(t, body, "application/json; charset=utf-8")
	if code != http.StatusOK || res.Response == nil || !res.Response.Allowed {
		t.Fatalf("JSON content type: status=%d response=%+v, want allowed", code, res.Response)
	}
}

// A body larger than the read cap must fail open naming the size limit, not
// as a JSON decode error: LimitReader alone would silently truncate the
// AdmissionReview and the log/response would blame malformed JSON for what
// is an oversized request. The apiserver contract still requires HTTP 200 +
// Allowed (failurePolicy=Ignore), so the distinction is in the message.
func TestHandleAdmit_OversizedBodyFailsOpenNamingLimit(t *testing.T) {
	t.Parallel()
	uid := strings.Repeat("u", 3<<20+1024)
	body := admissionReviewWithPod(t, uid, corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "p"},
	})
	before := webhookFailOpenTotal.Value()
	res, code := postAdmit(t, body)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (webhook must always answer)", code)
	}
	if res.Response == nil || !res.Response.Allowed {
		t.Fatalf("response = %+v, want Allowed=true fail-open", res.Response)
	}
	if res.Response.Result == nil || !strings.Contains(res.Response.Result.Message, "too large") {
		t.Fatalf("result = %+v, want message naming the body size limit", res.Response.Result)
	}
	if delta := webhookFailOpenTotal.Value() - before; delta < 1 {
		t.Fatalf("webhookFailOpenTotal delta = %d, want >= 1", delta)
	}
}

// Every admission (allowed, denied, or fail-open) must land in the duration
// buckets: a slow check approaching the apiserver's 5s webhook timeout is
// otherwise invisible until it turns into silent fail-opens.
func TestHandleAdmit_RecordsDuration(t *testing.T) {
	buckets := expvar.Get("katamaran_webhook_duration_ms_buckets").(*expvar.Map)
	count := func() int64 {
		var total int64
		buckets.Do(func(kv expvar.KeyValue) {
			var v int64
			if json.Unmarshal([]byte(kv.Value.String()), &v) == nil {
				total += v
			}
		})
		return total
	}
	lo := count()
	postAdmit(t, []byte("this is not json"))
	if delta := count() - lo; delta < 1 {
		t.Fatalf("katamaran_webhook_duration_ms_buckets delta = %d, want >= 1", delta)
	}
}

// TestCertExpiryClampsLeapDay pins the one-calendar-year cert lifetime:
// AddDate(1,0,0) from Feb 29 rolls to Mar 1 in a non-leap year, granting
// an extra day. The expiry must clamp to Feb 28.
func TestCertExpiryClampsLeapDay(t *testing.T) {
	t.Parallel()
	leap := time.Date(2024, time.February, 29, 12, 0, 0, 0, time.UTC)
	if got, want := certExpiry(leap), time.Date(2025, time.February, 28, 12, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("certExpiry(leap day) = %v, want %v (Mar 1 rollover grants an extra day)", got, want)
	}
	ordinary := time.Date(2025, time.March, 15, 12, 0, 0, 0, time.UTC)
	if got, want := certExpiry(ordinary), time.Date(2026, time.March, 15, 12, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("certExpiry(ordinary) = %v, want %v", got, want)
	}
}
