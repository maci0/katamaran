package dashboard

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestHTTPloadgenSampleError pins the sample classification: a non-2xx
// status and a body-read failure are error samples, a clean 2xx is not.
// Before the fix the generator called addPing(lat, "") for every
// transport-successful response, so a target answering 500 looked
// healthy in the loadgen log.
type errBody struct{ err error }

func (b errBody) Read([]byte) (int, error) { return 0, b.err }
func (b errBody) Close() error             { return nil }

func TestHTTPloadgenSampleError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		resp *http.Response
		want string
	}{
		{"500 is error", &http.Response{StatusCode: 500, Status: "500 Internal Server Error", Body: io.NopCloser(strings.NewReader("no"))}, "HTTP 500 Internal Server Error"},
		{"404 is error", &http.Response{StatusCode: 404, Status: "404 Not Found", Body: io.NopCloser(strings.NewReader(""))}, "HTTP 404 Not Found"},
		{"200 clean", &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(strings.NewReader("ok"))}, ""},
		{"read failure", &http.Response{StatusCode: 200, Status: "200 OK", Body: errBody{err: errors.New("boom")}}, "Read error: boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := httpLoadgenSampleError(tc.resp); got != tc.want {
				t.Fatalf("sample error = %q, want %q", got, tc.want)
			}
		})
	}
}
