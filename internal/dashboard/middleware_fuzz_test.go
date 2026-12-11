package dashboard

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// FuzzCSRFAndRequestID drives arbitrary method/origin/referer/
// sec-fetch-site/request-id/status-cursor inputs through the real
// middleware chain (csrfCheck + validRequestID via requestLogger) that
// wraps every dashboard route in production. The existing handler
// fuzzers call handlers directly, bypassing this chain entirely.
// Invariants: never panics; allowed means the inner handler ran, and a
// state-changing request is allowed only when the checker independently
// agrees every present header proves same-origin (parseable URL whose
// host equals r.Host; sec-fetch-site absent, same-origin, or none);
// rejected means 403 and the inner handler never ran; safe methods are
// never rejected; a valid client X-Request-Id is echoed verbatim and
// an invalid one is replaced by the minted id, so no response header
// or log value ever carries attacker bytes outside [A-Za-z0-9._-];
// parseStatusCursor accepts only a non-negative int64 that round-trips.
func FuzzCSRFAndRequestID(f *testing.F) {
	type seed struct{ method, origin, referer, sfs, reqID, cursor, host string }
	seeds := []seed{
		{"POST", "http://example.com", "", "", "abc-1", "0", "example.com"},
		{"POST", "https://evil.com", "", "", "", "", "example.com"},
		{"POST", "", "https://evil.com/x", "", "", "", "example.com"},
		{"POST", "", "http://example.com/", "", "", "1", "example.com"},
		{"POST", "://not-a-url", "", "", "", "", "example.com"},
		{"POST", "http://example.com", "", "cross-site", "", "", "example.com"},
		{"POST", "http://example.com", "", "same-site", "", "", "example.com"},
		{"POST", "http://example.com", "", "same-origin", "", "", "example.com"},
		{"POST", "http://example.com", "", "none", "", "", "example.com"},
		{"POST", "http://example.com", "", "SAME-ORIGIN", "", "", "example.com"},
		{"GET", "https://evil.com", "", "cross-site", "", "", "example.com"},
		{"HEAD", "https://evil.com", "", "", "x\r\nSet-Cookie: pwned", "", "example.com"},
		{"POST", "", "", "", "valid.id_1-2", "9223372036854775807", "example.com"},
		{"POST", "", "", "", strings.Repeat("a", 129), "9223372036854775808", "example.com"},
		{"POST", "", "", "", "has space", "-1", "example.com"},
		{"DELETE", "//example.com@evil.com/", "", "", "a/b", "+1", "example.com"},
		{"POST", "http://example.com%09@evil.com", "", "", "", "01", "example.com"},
		{"POST", "http://EXAMPLE.COM", "", "", "İd", " 1", "example.com"},
		{"OPTIONS", "", "", "cross-origin", "", "", "example.com"},
		{"POST", "http://example.com:8080", "", "", "", "1.5", "example.com:8080"},
		{"POST", "http://example.com:8080", "", "", "", "", "example.com"},
		{"PUT", "", "", "", "", "99999999999999999999999", "example.com"},
	}
	for _, s := range seeds {
		f.Add(s.method, s.origin, s.referer, s.sfs, s.reqID, s.cursor, s.host)
	}

	f.Fuzz(func(t *testing.T, method, origin, referer, sfs, reqID, cursor, host string) {
		innerRan := false
		inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			innerRan = true
			w.WriteHeader(http.StatusTeapot)
		})
		handler := requestLoggerWithClock(csrfCheck(inner), time.Now, func() string { return "minted0000000000" })

		path := "/api/migrate"
		if method == http.MethodGet || method == http.MethodHead {
			path = "/api/status"
		}
		// httptest.NewRequest panics on an empty/lowercase method token;
		// the production server only ever sees valid tokens, so
		// substitute POST (state-changing anyway) for anything else.
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		default:
			method = http.MethodPost
		}
		req := httptest.NewRequest(method, path, nil)
		if host != "" {
			req.Host = host
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		if sfs != "" {
			req.Header.Set("Sec-Fetch-Site", sfs)
		}
		if reqID != "" {
			req.Header.Set("X-Request-Id", reqID)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req) // must not panic

		safe := method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
		proves := func(raw string) bool {
			u, err := url.Parse(raw)
			return err == nil && u != nil && u.Host == req.Host
		}
		wantAllow := safe
		if !safe {
			wantAllow = true
			if sfs != "" && sfs != "same-origin" && sfs != "none" {
				wantAllow = false
			} else if origin != "" && !proves(origin) {
				wantAllow = false
			} else if origin == "" && referer != "" && !proves(referer) {
				wantAllow = false
			}
		}
		if wantAllow {
			if !innerRan || rr.Code != http.StatusTeapot {
				t.Fatalf("method=%q origin=%q referer=%q sfs=%q host=%q: want allow (inner, 418), got ran=%v code=%d",
					method, origin, referer, sfs, req.Host, innerRan, rr.Code)
			}
		} else {
			if innerRan || rr.Code != http.StatusForbidden {
				t.Fatalf("method=%q origin=%q referer=%q sfs=%q host=%q: want reject (403, no inner), got ran=%v code=%d",
					method, origin, referer, sfs, req.Host, innerRan, rr.Code)
			}
		}

		gotID := rr.Header().Get("X-Request-Id")
		if validRequestID(reqID) {
			if gotID != reqID {
				t.Fatalf("valid X-Request-Id %q echoed as %q", reqID, gotID)
			}
		} else if gotID != "minted0000000000" {
			t.Fatalf("invalid X-Request-Id %q: echoed %q, want minted id", reqID, gotID)
		}
		if !validRequestID(gotID) {
			t.Fatalf("response X-Request-Id %q fails validRequestID", gotID)
		}
		if validRequestID(reqID) {
			for i := 0; i < len(reqID); i++ {
				c := reqID[i]
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
					t.Fatalf("validRequestID accepted %q with byte %q outside allowlist", reqID, c)
				}
			}
			if len(reqID) == 0 || len(reqID) > maxRequestIDLen {
				t.Fatalf("validRequestID accepted %q with out-of-range length %d", reqID, len(reqID))
			}
		}

		n, ok := parseStatusCursor(cursor)
		if ok {
			// Accepted set is exactly: ParseInt succeeds and n >= 0.
			if n < 0 {
				t.Fatalf("parseStatusCursor(%q) accepted negative %d", cursor, n)
			}
			if _, err := strconv.ParseInt(cursor, 10, 64); err != nil {
				t.Fatalf("parseStatusCursor(%q) accepted %d but ParseInt rejects it", cursor, n)
			}
		} else if cursor != "" {
			if v, err := strconv.ParseInt(cursor, 10, 64); err == nil && v >= 0 {
				t.Fatalf("parseStatusCursor(%q) rejected %d that ParseInt accepts", cursor, v)
			}
		}
	})
}
