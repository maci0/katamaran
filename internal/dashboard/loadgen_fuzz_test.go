package dashboard

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FuzzHandleLoadgenStart drives arbitrary bodies, query strings, and
// Idempotency-Key headers through /api/ping and /api/httpgen — the two
// dashboard POST handlers with no fuzz target until now (sibling
// /api/migrate and /api/status are fuzzed). These endpoints are the
// SSRF surface: validateLoadgenTarget's target is handed almost
// verbatim to exec'd ping argv in the ping path and to an HTTP GET
// URL in the httpgen path, so a string that passes validation but is
// unsafe to execute or dial is the bug class. The leaf validators
// (splitTarget, validTargetPort, blockedTargetIP) are fuzzed
// separately; this covers the integrated chain — parseFormPOST
// content-type/size gating, unknown/repeated-field rejection across
// the body+query merge, fullwidth-colon folding, safeTargetIPs'
// static screens (length, leading dash / flag injection, path
// separator, shell metacharacters, ".."), Idempotency-Key
// validation, and the claim/replay/conflict state machine. Invariants:
// never panics; the response is always a decodable JSON object with
// "error" or "message"; a 202 means the (folded) target passed
// safeTargetIPs — rechecked here against blockedTargetIP, the
// independent per-address gate — and, for ping, equals the pinned
// validated IP literal the subprocess argv carries, never a raw
// hostname; a rejection leaves no generator running.
func FuzzHandleLoadgenStart(f *testing.F) {
	seeds := []struct{ body, rawQuery, idemKey string }{
		{"target=192.0.2.1", "", ""},
		{"", "target=192.0.2.1", ""},
		{"target=192.0.2.1:8080", "", "key-1"},
		{"target=[2001:db8::1]:8080", "", ""},
		{"target=127.0.0.1", "", ""},
		{"target=169.254.169.254", "", ""},
		{"target=example.com", "", ""},
		{"target=-i0.001", "", ""},
		{"target=10.0.0.1/admin", "", ""},
		{"target=10.0.0.1;id", "", ""},
		{"target=10.0.0.1%00x", "", ""},
		{"target=10..0.1", "", ""},
		{"target=", "", ""},
		{"", "", ""},
		{"targt=192.0.2.1", "", ""},
		{"target=192.0.2.1&target=192.0.2.2", "", ""},
		{"target=192.0.2.1", "target=192.0.2.2", ""},
		{"target=192.0.2.1", "", "../evil"},
		{"target=192.0.2.1", "", "bad key"},
		{"target=999.999.999.999", "", ""},
		{"target=%3Cscript%3E", "", ""},
	}
	for _, s := range seeds {
		f.Add(s.body, s.rawQuery, s.idemKey)
	}
	// Fullwidth-colon (U+FF1A) and padded-target seeds: foldFullwidthColon
	// and cleanFormValues run before the screens, so the accepted value
	// must be the folded/trimmed one, not the raw input.
	f.Add("target="+"192.0.2.1\uff1a8080", "", "")
	f.Add("target=%20192.0.2.1%20", "", "")

	// Stub `ping` so a claimed ping worker exits immediately and can
	// never reach the network (FuzzHandleMigrate's fake-orchestrator
	// precedent). This keeps a 202 bounded and deterministic, so the
	// running-state assertions below observe the claim itself, not a
	// real subprocess racing the test.
	dir := f.TempDir()
	script := "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "ping"), []byte(script), 0o700); err != nil {
		f.Fatal(err)
	}
	f.Setenv("PATH", dir)

	f.Fuzz(func(t *testing.T, body, rawQuery, idemKey string) {
		handlers := []struct {
			name string
			fn   func(*App, http.ResponseWriter, *http.Request)
		}{
			{"ping", (*App).handlePingStart},
			{"httpgen", (*App).handleHTTPStart},
		}
		for _, h := range handlers {
			app := &App{}
			// Fast, bounded exit for a claimed httpgen worker.
			t.Cleanup(func() { stopLoadgenAndWait(t, app) })

			req := httptest.NewRequest(http.MethodPost, "/api/ping", strings.NewReader(body))
			req.URL.RawQuery = rawQuery
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if idemKey != "" {
				req.Header.Set(migrateIdempotencyKeyHeader, idemKey)
			}
			rr := httptest.NewRecorder()
			h.fn(app, rr, req) // must not panic

			var out map[string]json.RawMessage
			if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s status %d: response not a JSON object (%v): %q", h.name, rr.Code, err, rr.Body.String())
			}
			_, hasErr := out["error"]
			_, hasMsg := out["message"]
			if !hasErr && !hasMsg {
				t.Fatalf("%s status %d: response carries neither error nor message: %q", h.name, rr.Code, rr.Body.String())
			}

			app.loadgenMutex.Lock()
			running := app.loadgenRunning
			recordedType, recordedTarget := app.loadgenType, app.loadgenTarget
			app.loadgenMutex.Unlock()

			if rr.Code != http.StatusAccepted {
				// Rejected (400/409/422/413/415): this fresh App must
				// not report a running generator. (A claimed worker
				// may have exited on its own between the response
				// and this read; running==false is always safe.)
				if running {
					t.Fatalf("%s status %d rejection but loadgenRunning=true (type=%q target=%q)", h.name, rr.Code, recordedType, recordedTarget)
				}
				continue
			}

			// Accepted: the response target must be exactly what the
			// claim recorded, and it must pass the independent SSRF
			// gate — whatever form encoding, trimming, and folding
			// did to the raw input, the value that reaches exec argv
			// (ping) or the GET URL (httpgen) is a screened target.
			var resp struct {
				Message string `json:"message"`
				Target  string `json:"target"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("%s 202 response does not decode: %v", h.name, err)
			}
			if resp.Target == "" {
				t.Fatalf("%s 202 without target: %q", h.name, rr.Body.String())
			}
			if recordedTarget != "" && recordedTarget != resp.Target {
				t.Fatalf("%s recorded target %q != response target %q", h.name, recordedTarget, resp.Target)
			}
			assertSafeAcceptedTarget(t, h.name, resp.Target)
			if h.name == "ping" {
				// Ping pins the validated IP literal (ips[0]); a
				// hostname here would mean a second, unscreened
				// resolution feeds the subprocess.
				ip := net.ParseIP(resp.Target)
				if ip == nil {
					t.Fatalf("ping accepted non-literal target %q; argv would carry an unscreened resolution", resp.Target)
				}
				assertSafeAcceptedTarget(t, h.name, ip.String())
			}
		}
	})
}

// assertSafeAcceptedTarget rechecks an accepted loadgen target with
// checks independent of safeTargetIPs' own code path: it must parse
// as host[:port] (or a bracketed/bare IPv6 literal), the host part
// must not be empty, over-long, path-bearing, a leading-dash flag,
// or shell-metacharacter-bearing, and a literal IP host must not be
// blocked by blockedTargetIP. A hostname host is not resolved here
// (the fuzzer must stay offline and fast); safeTargetIPs already
// resolved and screened it before accepting.
func assertSafeAcceptedTarget(t *testing.T, name, target string) {
	t.Helper()
	if len(target) > maxTargetLen+len(":65535") {
		t.Fatalf("%s accepted over-long target %q", name, target)
	}
	if strings.HasPrefix(target, "-") {
		t.Fatalf("%s accepted flag-like target %q (argv injection)", name, target)
	}
	if strings.ContainsAny(target, "/;|&$`\"'\\<>(){}!\x00\r\n\t") {
		t.Fatalf("%s accepted target with path/shell metacharacters: %q", name, target)
	}
	host, port, hasPort, ok := splitTarget(target)
	if !ok || host == "" {
		t.Fatalf("%s accepted target %q with unparseable/empty host (ok=%v host=%q)", name, target, ok, host)
	}
	if hasPort && !validTargetPort(port) {
		t.Fatalf("%s accepted target %q with invalid port %q", name, target, port)
	}
	if len(host) > maxTargetLen {
		t.Fatalf("%s accepted over-long host %q", name, host)
	}
	if strings.Contains(host, "..") {
		t.Fatalf("%s accepted host with traversal sequence: %q", name, host)
	}
	if ip := net.ParseIP(host); ip != nil && blockedTargetIP(ip) {
		t.Fatalf("%s accepted blocked literal IP %v (target %q)", name, ip, target)
	}
}

// FuzzHandleLoadgenStartTarget shapes the corpus around IP literals
// and host:port forms so the fuzzer reaches a 202 regularly despite
// DNS being offline here: unresolvable hostnames fail closed in
// safeTargetIPs (correct in production, useless as fuzz seeds), while
// literals resolve with no network. The fuzzed input is the decoded
// target value itself; the harness form-encodes it (an unescaped '&'
// or '=' would become a second field, not part of the target), so
// mutation explores the target grammar — brackets, zones, ports,
// fullwidth colons, metacharacters — rather than form syntax, which
// FuzzHandleLoadgenStart above covers. Same invariants as that
// target: never panics, JSON error/message envelope, a 202 target
// passes the independent screen, and ping's 202 target is a pinned
// IP literal.
func FuzzHandleLoadgenStartTarget(f *testing.F) {
	for _, s := range []string{
		"192.0.2.1", "192.0.2.1:8080", "[2001:db8::1]", "[2001:db8::1]:443",
		"2001:db8::1", "10.0.0.1", "127.0.0.1", "::1", "169.254.169.254",
		"0.0.0.0", "10.0.0.1:0", "10.0.0.1:65536", "example.com",
		"example.com:80", "a b", "host/path", "-oProxyCommand",
		"999.1.1.1", "1.2.3.4.5", "192.0.2.1\uff1a8080", "[fe80::1%en0]:80",
		"", ":", "[]", "[::1", "host:", ":80",
	} {
		f.Add(s)
	}

	dir := f.TempDir()
	script := "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "ping"), []byte(script), 0o700); err != nil {
		f.Fatal(err)
	}
	f.Setenv("PATH", dir)

	f.Fuzz(func(t *testing.T, target string) {
		handlers := []struct {
			name string
			fn   func(*App, http.ResponseWriter, *http.Request)
		}{
			{"ping", (*App).handlePingStart},
			{"httpgen", (*App).handleHTTPStart},
		}
		for _, h := range handlers {
			app := &App{}
			t.Cleanup(func() { stopLoadgenAndWait(t, app) })

			body := "target=" + url.QueryEscape(target)
			req := httptest.NewRequest(http.MethodPost, "/api/ping", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rr := httptest.NewRecorder()
			h.fn(app, rr, req) // must not panic

			var out map[string]json.RawMessage
			if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s target %q status %d: response not a JSON object (%v): %q", h.name, target, rr.Code, err, rr.Body.String())
			}
			_, hasErr := out["error"]
			_, hasMsg := out["message"]
			if !hasErr && !hasMsg {
				t.Fatalf("%s target %q status %d: response carries neither error nor message: %q", h.name, target, rr.Code, rr.Body.String())
			}
			if rr.Code != http.StatusAccepted {
				app.loadgenMutex.Lock()
				running := app.loadgenRunning
				app.loadgenMutex.Unlock()
				if running {
					t.Fatalf("%s target %q status %d rejection but loadgenRunning=true", h.name, target, rr.Code)
				}
				continue
			}
			var resp struct {
				Message string `json:"message"`
				Target  string `json:"target"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("%s target %q 202 response does not decode: %v", h.name, target, err)
			}
			if resp.Target == "" {
				t.Fatalf("%s target %q 202 without target: %q", h.name, target, rr.Body.String())
			}
			assertSafeAcceptedTarget(t, h.name, resp.Target)
			if h.name == "ping" {
				ip := net.ParseIP(resp.Target)
				if ip == nil {
					t.Fatalf("ping accepted non-literal target %q from input %q; argv would carry an unscreened resolution", resp.Target, target)
				}
				assertSafeAcceptedTarget(t, h.name, ip.String())
			}
		}
	})
}
