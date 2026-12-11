package dashboard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/maci0/katamaran/internal/logging"
)

// contextKey is an unexported type for context keys in this package,
// preventing collisions with keys defined in other packages.
type contextKey string

const requestIDKey contextKey = "request_id"

// requestIDFromContext returns the request ID stored in the context,
// or an empty string if none is set.
func requestIDFromContext(ctx context.Context) string {
	if id, ok := ctx.Value(requestIDKey).(string); ok {
		return id
	}
	return ""
}

func isAPIPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}

// newID mints a dashboard ID through the App's injected source,
// tolerating zero-value Apps built without main's wiring.
func (a *App) newID() string {
	if a.ids != nil {
		return a.ids()
	}
	return generateID()
}

// generateID returns a random 16-character hex string suitable for
// request and migration correlation IDs.
func generateID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand.Read failing indicates a broken system (no entropy).
		// Panic rather than silently producing zero-value IDs that break correlation.
		panic("crypto/rand.Read failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// requestLogger wraps an http.Handler on the production clock; see
// requestLoggerWithClock for the injectable seam.
func requestLogger(next http.Handler) http.Handler {
	return requestLoggerWithClock(next, time.Now, generateID)
}

// requestLogger is the App-scoped production handler: IDs come from
// the App's injected source (generateID unless a replay scripts it)
// and durations from App.clockOrReal (time.Now in production, the
// scripted reading in a replay), so a replayed App stamps byte-identical
// durations and slow-request decisions instead of escaping App.clock.
// Tolerating a nil App receiver keeps zero-value wiring working.
// Existing tests keep calling the package-level requestLogger above.
func (a *App) requestLogger(next http.Handler) http.Handler {
	clock := time.Now
	if a != nil {
		clock = a.clockOrReal
	}
	// a.newID tolerates a nil receiver via the zero-value path only when
	// a is non-nil; a nil App falls back to generateID through newID on
	// a zero App.
	newID := generateID
	if a != nil {
		newID = a.newID
	}
	return requestLoggerWithClock(next, clock, newID)
}

// responseWriter wraps http.ResponseWriter to capture the status code and
// response body size for request logging.
type responseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	bytesOut    int
}

func (rw *responseWriter) WriteHeader(code int) {
	if rw.wroteHeader {
		return
	}
	rw.status = code
	rw.wroteHeader = true
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *responseWriter) Write(b []byte) (int, error) {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	n, err := rw.ResponseWriter.Write(b)
	rw.bytesOut += n
	return n, err
}

// maxRequestIDLen is the maximum length of a client-supplied X-Request-Id header.
const maxRequestIDLen = 128

// slowRequestThreshold is the duration above which HTTP requests are logged
// at WARN level instead of INFO, making them visible to alerting systems.
const slowRequestThreshold = 5 * time.Second

// validRequestID checks that a client-supplied request ID is safe to propagate.
// Restricts to alphanumerics plus `._-` so the value cannot smuggle whitespace,
// quotes, or other shell/log-meta characters into response headers or log lines.
func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > maxRequestIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-':
		default:
			return false
		}
	}
	return true
}

// requestLoggerWithClock is the requestLogger core on injected seams:
// the per-request duration metric and slow-request decision read from
// clock instead of the wall clock, and a missing/invalid X-Request-Id is
// minted by newID instead of crypto/rand directly, so a replayed request
// stream records identical durations and response headers. Production
// passes time.Now and generateID. It propagates a valid client-supplied
// X-Request-Id unchanged.
func requestLoggerWithClock(next http.Handler, clock func() time.Time, newID func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := clock()

		reqID := r.Header.Get("X-Request-Id")
		if !validRequestID(reqID) {
			reqID = newID()
		}

		rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}
		rw.Header().Set("X-Request-Id", reqID)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey, reqID))
		next.ServeHTTP(rw, r)
		// Skip metric recording and logging for health, readiness, metrics,
		// and debug scrape paths.
		if isObservabilityPath(r.URL.Path) {
			return
		}
		duration := clock().Sub(start)
		recordHTTPRequest(rw.status, duration)
		slow := duration >= slowRequestThreshold
		failed := rw.status >= http.StatusInternalServerError
		// Suppress INFO logs for the dashboard's 1-Hz status poll. Errors and
		// slow responses still surface via the WARN path; metrics still record.
		if r.URL.Path == "/api/status" && !slow && !failed {
			return
		}
		attrs := make([]any, 0, 16)
		attrs = append(attrs, "method", r.Method, "path", r.URL.Path)
		if r.URL.RawQuery != "" {
			attrs = append(attrs, "has_query", true)
		}
		attrs = append(attrs, "status", rw.status, "duration_ms", logging.DurationMS(duration), "bytes_out", rw.bytesOut, "content_length", r.ContentLength, "remote_addr", r.RemoteAddr, "request_id", reqID)
		if slow || failed {
			slog.Warn("Slow or failed HTTP request", attrs...)
		} else {
			slog.Info("HTTP request", attrs...)
		}
	})
}

// recoverMiddleware catches panics in HTTP handlers, logs them, and returns 500.
func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("HTTP handler panic", "method", r.Method, "path", r.URL.Path, "panic", rec, "stack", string(debug.Stack()), "request_id", requestIDFromContext(r.Context()))
				if isAPIPath(r.URL.Path) {
					jsonError(w, r, "Internal server error", http.StatusInternalServerError)
				} else {
					http.Error(w, "Internal server error", http.StatusInternalServerError)
				}
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// csrfCheck rejects cross-origin state-changing requests. It validates the
// Origin header first; if absent, it falls back to the Referer header.
// Requests with neither header (e.g., curl, scripts) are allowed through,
// since non-browser clients cannot be CSRF'd. Modern browsers also send
// Sec-Fetch-Site; if it indicates cross-site/cross-origin, the request is
// rejected even if Origin/Referer somehow pass.
func csrfCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			// Sec-Fetch-Site is browser-set and unforgeable from script. The
			// only values that prove the request originated from our exact
			// origin (or a non-browser caller) are "same-origin" and "none";
			// "same-site" still allows a sibling subdomain to attack us.
			if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
				slog.Warn("CSRF check rejected request (sec-fetch-site)", "method", r.Method, "path", r.URL.Path, "sec_fetch_site", sfs, "remote_addr", r.RemoteAddr, "request_id", requestIDFromContext(r.Context()))
				csrfForbidden(w, r)
				return
			}
			origin := r.Header.Get("Origin")
			if origin != "" {
				u, err := url.Parse(origin)
				if err != nil || u.Host != r.Host {
					slog.Warn("CSRF check rejected request", "method", r.Method, "path", r.URL.Path, "origin", origin, "host", r.Host, "remote_addr", r.RemoteAddr, "request_id", requestIDFromContext(r.Context()))
					csrfForbidden(w, r)
					return
				}
			} else if ref := r.Header.Get("Referer"); ref != "" {
				// Fallback: some browser edge cases omit Origin but include
				// Referer. If Referer is present, validate its host matches.
				u, err := url.Parse(ref)
				if err != nil || u.Host != r.Host {
					refHost := ""
					if u != nil {
						refHost = u.Host
					}
					slog.Warn("CSRF check rejected request (referer)", "method", r.Method, "path", r.URL.Path, "referer_host", refHost, "host", r.Host, "remote_addr", r.RemoteAddr, "request_id", requestIDFromContext(r.Context()))
					csrfForbidden(w, r)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func csrfForbidden(w http.ResponseWriter, r *http.Request) {
	dashboardCSRFRejectionsTotal.Add(1)
	if isAPIPath(r.URL.Path) {
		jsonError(w, r, "Forbidden", http.StatusForbidden)
	} else {
		http.Error(w, "Forbidden", http.StatusForbidden)
	}
}

// contentSecurityPolicy is the value written to Content-Security-Policy on every
// response. Held as a single concatenated const so the per-request header path
// is one map write. All scripts and styles are served same-origin (vendored
// into the binary); 'unsafe-inline' stays because the Tailwind runtime
// config block and the page's inline scripts require it.
const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; " +
	"connect-src 'self'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'; " +
	"object-src 'none'"

// securityHeaders wraps an http.Handler to set standard security headers
// on every response.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("X-XSS-Protection", "0")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		next.ServeHTTP(w, r)
	})
}
