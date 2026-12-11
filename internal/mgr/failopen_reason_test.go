package mgr

import (
	"encoding/json"
	"expvar"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// The aggregate katamaran_webhook_fail_open_total cannot distinguish a
// panic (code bug) from a body_too_large flood (apiserver-side change)
// during an incident. Each fail-open reason must land in its own
// by_reason series so the alert description's pivot is real.
func TestHandleAdmit_FailOpenByReason(t *testing.T) {
	byReason := expvar.Get("katamaran_webhook_fail_open_by_reason").(*expvar.Map)
	count := func(reason string) int64 {
		var v int64
		byReason.Do(func(kv expvar.KeyValue) {
			if kv.Key == reason {
				_ = json.Unmarshal([]byte(kv.Value.String()), &v)
			}
		})
		return v
	}
	cases := []struct {
		name string
		body string
		want string
	}{
		{"decode_review", "this is not json", "decode_review"},
		{"decode_pod", "", "decode_pod"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.name == "decode_pod" {
				// Valid JSON, but not a Pod object: decodes as a review,
				// fails on the Pod unmarshal (the decode_pod site).
				review := admissionv1.AdmissionReview{
					Request: &admissionv1.AdmissionRequest{
						UID:    types.UID("uid-x"),
						Object: runtime.RawExtension{Raw: []byte("[1,2,3]")},
					},
				}
				raw, err := json.Marshal(review)
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				body = string(raw)
			}
			before := count(tc.want)
			postAdmit(t, []byte(body))
			if delta := count(tc.want) - before; delta < 1 {
				t.Fatalf("%s delta = %d, want >= 1 (katamaran_webhook_fail_open_by_reason)", tc.want, delta)
			}
		})
	}
}

// The debug listener must render the by-reason family: a counter that
// only exists in expvar is invisible to Prometheus and to the alert.
func TestServePrometheus_IncludesFailOpenByReason(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	ServePrometheusMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "katamaran_webhook_fail_open_by_reason_total") {
		t.Fatalf("prometheus exposition lacks katamaran_webhook_fail_open_by_reason_total:\n%s", body)
	}
}
