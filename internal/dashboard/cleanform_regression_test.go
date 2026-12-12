package dashboard

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Regression: cleanFormValues cleaned r.PostForm but skipped the r.Form
// copy of the same body key. ParseForm allocates separate backing arrays,
// so FormValue (which reads r.Form, body first) kept returning the padded
// tab-wrapped value while PostFormValue returned the cleaned value. The
// loadgen endpoints read FormValue("target") and are documented to accept
// target in body or query, and trimFormKeys includes "target", so a padded
// body target must validate identically via either accessor.
func TestCleanFormValues_CleansFormCopyOfBodyKey(t *testing.T) {
	t.Parallel()
	body := "target=%098.8.8.8%09&source_node=%09worker-a%09"
	r := httptest.NewRequest(http.MethodPost, "/api/ping?source_node=%09query-worker%09", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := r.ParseForm(); err != nil {
		t.Fatal(err)
	}
	cleanFormValues(r)
	if got := r.FormValue("target"); got != "8.8.8.8" {
		t.Fatalf("FormValue(target) = %q, want %q (r.Form copy of body key must be cleaned like r.PostForm)", got, "8.8.8.8")
	}
	if got := r.PostFormValue("target"); got != "8.8.8.8" {
		t.Fatalf("PostFormValue(target) = %q, want %q", got, "8.8.8.8")
	}
	if got := r.PostFormValue("source_node"); got != "worker-a" {
		t.Fatalf("PostFormValue(source_node) = %q, want %q", got, "worker-a")
	}
	// r.Form for a body key holds body then query values; the first
	// (body) entry must be the cleaned one FormValue returns.
	if got := r.Form["source_node"][0]; got != "worker-a" {
		t.Fatalf("Form[source_node][0] = %q, want %q", got, "worker-a")
	}
	// Query-only trim key must also be cleaned in r.Form.
	rq := httptest.NewRequest(http.MethodGet, "/api/ping?target=%09%091.1.1.1%09%09", nil)
	if err := rq.ParseForm(); err != nil {
		t.Fatal(err)
	}
	cleanFormValues(rq)
	if got := rq.FormValue("target"); got != "1.1.1.1" {
		t.Fatalf("query-only FormValue(target) = %q, want %q", got, "1.1.1.1")
	}
}
