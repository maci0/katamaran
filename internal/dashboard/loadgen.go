package dashboard

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
)

var pingRe = regexp.MustCompile(`time=([0-9]+(?:\.[0-9]+)?) ms`)

// cLocaleEnv is the environment handed to the ping subprocess. iputils
// renders both the latency line and the "Destination Host Unreachable" text
// in the caller's locale: with LANG=zh_CN.UTF-8 it prints
// "时间=0,123 毫秒", which pingRe never matches and whose comma decimal
// separator ParseFloat rejects anyway, so every sample is recorded as a 0 ms
// "Timeout/Unreachable". Pinning LC_ALL and LANG keeps the parsed form
// locale-independent.
func cLocaleEnv() []string {
	return append(os.Environ(), "LC_ALL=C", "LANG=C")
}

var loadgenFormKeySet = formFieldSet("target")

func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := lookupSafeTargetIPs(ctx, host)
	if err != nil {
		return nil, err
	}
	// Bound each dial attempt like the QMP dialer (client.go dialTimeout):
	// the caller's ctx is the only bound in production via the HTTP
	// client's 2s Timeout, and an unbounded ctx (tests, future callers)
	// would let one blackholed IP block for the OS TCP timeout per
	// address. Per-attempt, so a dead first IP cannot starve the rest.
	dialer := &net.Dialer{Timeout: httpClientTimeout}
	var lastErr error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (a *App) stopLoadgen() {
	a.loadgenMutex.Lock()
	defer a.loadgenMutex.Unlock()
	if a.loadgenCancel != nil {
		a.loadgenCancel()
	}
}

// loadgenIdempotencyKey validates the optional Idempotency-Key header on
// a loadgen start, mirroring /api/migrate: an invalid key is a 400
// before any state is touched. Empty means the caller sent no key.
func (a *App) loadgenIdempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.Header.Get(migrateIdempotencyKeyHeader)
	if key != "" && !validRequestID(key) {
		slog.Warn("Load generator request rejected: invalid Idempotency-Key", "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Invalid Idempotency-Key header", http.StatusBadRequest)
		return "", false
	}
	return key, true
}

// loadgenKeyMismatch reports whether idemKey was already used to start
// the running generator with a different type or target. Mirrors
// /api/migrate: reusing a key for a different request is a 422, while a
// retry of the same request replays the accepted start above and a
// different key keeps the legacy 409.
func (a *App) loadgenKeyMismatch(loadgenType, target, idemKey string) bool {
	if idemKey == "" {
		return false
	}
	a.loadgenMutex.Lock()
	defer a.loadgenMutex.Unlock()
	return a.loadgenRunning && a.loadgenIdemKey == idemKey && !(a.loadgenType == loadgenType && a.loadgenTarget == target)
}

// loadgenAlreadyRunningAs reports whether the running generator is
// exactly this logical start (same type and target). A retry whose
// 202 was lost, or a double-click, carries the same type and target;
// replaying the accepted start (202, no new generator, no ping-log
// reset) is the idempotent outcome. A start naming a different type
// or target is a genuine conflict and keeps the legacy 409. A retry
// carrying a different Idempotency-Key than the running generator's is
// a different logical start colliding with it, not a replay of it: keep
// the 409 tryStartLoadgen returns instead of silently adopting another
// client's generator.
func (a *App) loadgenAlreadyRunningAs(loadgenType, target, idemKey string) bool {
	a.loadgenMutex.Lock()
	defer a.loadgenMutex.Unlock()
	if idemKey != "" && a.loadgenIdemKey != "" && idemKey != a.loadgenIdemKey {
		return false
	}
	return a.loadgenRunning && a.loadgenType == loadgenType && a.loadgenTarget == target
}

// loadgenIdemKeyReplay reports whether key was already spent on a
// completed loadgen start (same type and target). A retry whose 202 was
// lost can arrive after the generator stopped or exited on its own;
// without this ledger it would spawn a fresh generator (resetting the
// ping log) for a logical start that already ran. A key spent on a
// different type or target is a client bug (422, like /api/migrate).
func (a *App) loadgenIdemKeyReplay(key, loadgenType, target string) (seen, same bool) {
	if key == "" {
		return false, false
	}
	a.loadgenMutex.Lock()
	defer a.loadgenMutex.Unlock()
	prevType, ok := a.loadgenIdemKeys[key]
	if !ok {
		return false, false
	}
	prev := a.loadgenIdemReqs[key]
	return true, prevType == loadgenType && prev == target
}

// recordLoadgenIdemKeyLocked binds key to its loadgen start. Caller holds
// loadgenMutex. FIFO-evicts beyond maxMigrateIdempotencyKeys so the
// ledger stays a retry horizon, never an unbounded history.
func (a *App) recordLoadgenIdemKeyLocked(key, loadgenType, target string) {
	if a.loadgenIdemKeys == nil {
		a.loadgenIdemKeys = make(map[string]string)
	}
	if a.loadgenIdemReqs == nil {
		a.loadgenIdemReqs = make(map[string]string)
	}
	if _, dup := a.loadgenIdemKeys[key]; dup {
		return
	}
	a.loadgenIdemKeys[key] = loadgenType
	a.loadgenIdemReqs[key] = target
	a.loadgenIdemOrder = append(a.loadgenIdemOrder, key)
	for len(a.loadgenIdemOrder) > maxMigrateIdempotencyKeys {
		old := a.loadgenIdemOrder[0]
		a.loadgenIdemOrder[0] = ""
		a.loadgenIdemOrder = a.loadgenIdemOrder[1:]
		delete(a.loadgenIdemKeys, old)
		delete(a.loadgenIdemReqs, old)
	}
}

// loadgenReplayResponse writes the accepted-start replay for a retry of
// an already-started loadgen (running or completed). Shared by both
// start handlers so ping and http replays stay byte-identical.
func (a *App) loadgenReplayResponse(w http.ResponseWriter, r *http.Request, loadgenType, target string) {
	writeJSON(w, r, http.StatusAccepted, map[string]string{"message": loadgenTypeName(loadgenType) + " load generator already running", "target": target})
}

// claimLoadgenStart runs the shared start preamble for both loadgen
// handlers: running-replay, ledger replay/mismatch, running-key
// mismatch, then the atomic claim. It writes the response and returns
// ok=false on any non-claiming outcome, so the two handlers cannot
// drift in replay/422/409 handling. target is the logical-start target
// (the ping IP literal for ping, the validated target for http).
func (a *App) claimLoadgenStart(w http.ResponseWriter, r *http.Request, loadgenType, target, idemKey string) (context.Context, bool) {
	if a.loadgenAlreadyRunningAs(loadgenType, target, idemKey) {
		a.loadgenReplayResponse(w, r, loadgenType, target)
		return nil, false
	}
	if seen, same := a.loadgenIdemKeyReplay(idemKey, loadgenType, target); seen {
		if !same {
			jsonError(w, r, "Idempotency-Key already used for a different load generator request", http.StatusUnprocessableEntity)
			return nil, false
		}
		a.loadgenReplayResponse(w, r, loadgenType, target)
		return nil, false
	}
	if a.loadgenKeyMismatch(loadgenType, target, idemKey) {
		slog.Warn("Load generator request rejected: Idempotency-Key reused for a different request", "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Idempotency-Key already used for a different load generator request", http.StatusUnprocessableEntity)
		return nil, false
	}
	ctx, claim := a.tryStartLoadgen(loadgenType, target, idemKey)
	if claim != loadgenClaimed {
		a.writeLoadgenClaimOutcome(w, r, loadgenType, target, claim)
		return nil, false
	}
	return ctx, true
}

// loadgenClaim is the outcome of tryStartLoadgen's atomic check-and-claim.
type loadgenClaim int

const (
	// loadgenClaimed: this caller won the slot and owns a new generator.
	loadgenClaimed loadgenClaim = iota
	// loadgenReplayed: a generator for this exact logical start (same
	// type, target, and — when the caller supplied one — Idempotency-Key)
	// is already running; the caller replays its accepted start.
	loadgenReplayed
	// loadgenKeyMismatch: the caller's Idempotency-Key already started a
	// different generator (type or target). Reusing a key for a different
	// request is a client bug, mirroring /api/migrate's 422.
	loadgenKeyMismatch
	// loadgenConflict: a generator is running that is not this logical
	// start (different type/target and no key match). Legacy 409.
	loadgenConflict
)

// tryStartLoadgen atomically checks if a load generator is already running
// for this logical start, and if not, marks it as started and returns a
// cancellable context. The replay check, the key-mismatch check, and the
// claim all happen under one lock hold: splitting the already-running
// check from the claim (a separate helper before tryStartLoadgen) left a
// window where two concurrent duplicate starts both saw "not running"
// and both claimed the slot, spawning two generators. On replay the
// caller writes 202; on mismatch 422; on conflict 409. This function
// writes no response itself.
func (a *App) tryStartLoadgen(loadgenType string, target, idemKey string) (context.Context, loadgenClaim) {
	a.loadgenMutex.Lock()
	defer a.loadgenMutex.Unlock()
	if a.loadgenRunning {
		if idemKey != "" && a.loadgenIdemKey == idemKey {
			if a.loadgenType == loadgenType && a.loadgenTarget == target {
				return nil, loadgenReplayed
			}
			return nil, loadgenKeyMismatch
		}
		// Keyless start: replay only an exact type+target match
		// (double-click / lost 202 without a key). A fresh key naming
		// the running generator's target is a new logical start
		// colliding with a live one, so it stays a conflict.
		if idemKey == "" && a.loadgenType == loadgenType && a.loadgenTarget == target {
			return nil, loadgenReplayed
		}
		return nil, loadgenConflict
	}
	a.loadgenGen++
	gen := a.loadgenGen
	a.loadgenRunning = true
	a.loadgenType = loadgenType
	a.loadgenTarget = target
	a.loadgenIdemKey = idemKey
	a.pingLog = a.pingLog[:0]
	a.pingSeq++
	if idemKey != "" {
		a.recordLoadgenIdemKeyLocked(idemKey, loadgenType, target)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ctx = context.WithValue(ctx, loadgenGenKey{}, gen)
	a.loadgenCancel = cancel
	return ctx, loadgenClaimed
}

// writeLoadgenClaimOutcome answers a non-claiming start: replay (202),
// key mismatch (422), or conflict (409). claimed never reaches here.
func (a *App) writeLoadgenClaimOutcome(w http.ResponseWriter, r *http.Request, loadgenType, target string, claim loadgenClaim) {
	switch claim {
	case loadgenReplayed:
		writeJSON(w, r, http.StatusAccepted, map[string]string{"message": loadgenTypeName(loadgenType) + " load generator already running", "target": target})
	case loadgenKeyMismatch:
		slog.Warn("Load generator request rejected: Idempotency-Key reused for a different start", "requested_type", loadgenType, "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Idempotency-Key already used for a different load generator request", http.StatusUnprocessableEntity)
	default: // loadgenConflict
		a.loadgenMutex.Lock()
		runningType := a.loadgenType
		a.loadgenMutex.Unlock()
		slog.Warn("Load generator request rejected: already running", "running_type", runningType, "requested_type", loadgenType, "request_id", requestIDFromContext(r.Context()))
		writeJSON(w, r, http.StatusConflict, map[string]string{
			"error":        "Load generator already running",
			"loadgen_type": runningType,
		})
	}
}

// loadgenTypeName renders the success-message prefix callers already used:
// "Ping" / "HTTP" for the replayed-start message.
func loadgenTypeName(loadgenType string) string {
	if loadgenType == "http" {
		return "HTTP"
	}
	return "Ping"
}

// loadgenGenFromContext reads the generation tryStartLoadgen stamped on the
// context; the zero value means no generation (legacy callers).
func loadgenGenFromContext(ctx context.Context) int64 {
	if gen, ok := ctx.Value(loadgenGenKey{}).(int64); ok {
		return gen
	}
	return 0
}

type loadgenGenKey struct{}

// resetLoadgen clears the running state for the generation stamped on ctx.
// A generator that exits late — its ctx was cancelled by a stop, a new
// generator claimed the slot, then the old one finally unwinds — must not
// clobber the new generator's running/cancel state (which would let a third
// start overlap the second, and cancel the second's context underneath it).
// Generation 0 (no stamp, legacy/test callers) clears unconditionally, but
// only when nothing newer is registered: a live generation suppresses it.
func (a *App) resetLoadgen(ctx context.Context) {
	gen := loadgenGenFromContext(ctx)
	a.loadgenMutex.Lock()
	defer a.loadgenMutex.Unlock()
	if gen != 0 && gen != a.loadgenGen {
		return // a newer generator owns the slot now
	}
	if a.loadgenCancel != nil {
		a.loadgenCancel()
	}
	a.loadgenRunning = false
	a.loadgenType = ""
	a.loadgenTarget = ""
	a.loadgenIdemKey = ""
	a.loadgenCancel = nil
	a.loadgenGen++
}

func (a *App) handleLoadgenStop(w http.ResponseWriter, r *http.Request) {
	// The body carries no parameters, but it still has to clear the same
	// content-type and size checks as the load generator start endpoints.
	if !parseFormPOST(w, r, "Load generator stop request") {
		return
	}
	// Same query rejection as the start endpoints' merged r.Form check:
	// stop takes no parameters in either transport, so an unknown or
	// repeated query parameter is a client bug, not ignored input.
	if !rejectQueryParams(w, r, formFieldSet(), "Load generator stop request") {
		return
	}
	if !rejectUnknownPostFormFields(w, r, formFieldSet(), "Load generator stop request") {
		return
	}
	a.loadgenMutex.Lock()
	wasRunning := a.loadgenRunning
	loadgenType := a.loadgenType
	a.loadgenMutex.Unlock()
	a.stopLoadgen()
	if wasRunning {
		slog.Info("Load generator stop requested", "loadgen_type", loadgenType, "remote_addr", r.RemoteAddr, "request_id", requestIDFromContext(r.Context()))
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"message": "Load generator stop requested", "stopped": wasRunning, "loadgen_type": loadgenType})
}

// validateLoadgenTarget runs the shared validation preamble for both load
// generator start endpoints: form content-type check, unknown-field
// rejection, and SSRF-safe target validation. The resolved, screened IPs are
// returned alongside the target so callers that probe by IP literal can pin
// to the validated address without a second DNS lookup. Writes the error
// response and returns ok=false on rejection.
func (a *App) validateLoadgenTarget(w http.ResponseWriter, r *http.Request, label string) (target string, ips []net.IP, ok bool) {
	if !parseFormPOST(w, r, label) {
		return "", nil, false
	}
	// Both endpoints take target from either the form body or the query
	// string (the dashboard UI uses the query string, curl uses the body),
	// so the allowlist covers r.Form, which is the merge of the two.
	// Without this a typo'd query parameter is dropped silently while the
	// same typo in the body is a 400.
	if !rejectUnknownFormFields(w, r, loadgenFormKeySet, label) {
		return "", nil, false
	}
	// Fold a fullwidth colon (CJK IME paste) to ASCII so the validated
	// target and the dialed/pinged target are the same string.
	target = foldFullwidthColon(r.FormValue("target"))
	if target == "" {
		slog.Warn("Load generator request rejected: missing target", "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Missing required field: target", http.StatusBadRequest)
		return "", nil, false
	}
	ips, ok = safeTargetIPs(r.Context(), target)
	if !ok {
		slog.Warn("Rejected invalid target", "target", target, "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Invalid value for target", http.StatusBadRequest)
		return "", nil, false
	}
	return target, ips, true
}

// handlePingStart processes a request to start the ping load generator.
func (a *App) handlePingStart(w http.ResponseWriter, r *http.Request) {
	_, ips, ok := a.validateLoadgenTarget(w, r, "Ping load generator request")
	if !ok {
		return
	}

	// Pin ping to the IP literal resolved during validation so it cannot
	// resolve to a different address afterwards.
	pingTarget := ips[0].String()

	idemKey, ok := a.loadgenIdempotencyKey(w, r)
	if !ok {
		return
	}
	ctx, ok := a.claimLoadgenStart(w, r, "ping", pingTarget, idemKey)
	if !ok {
		return
	}

	reqID := requestIDFromContext(r.Context())
	slog.Info("Ping load generator started", "target", pingTarget, "request_id", reqID)

	go func() {
		defer a.resetLoadgen(ctx)
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("Ping load generator panic", "target", pingTarget, "panic", rec, "stack", string(debug.Stack()), "request_id", reqID)
			}
		}()

		// Shelling out to ping: an in-process ICMP echo needs CAP_NET_RAW or a
		// net.ipv4.ping_group_range covering this uid, neither of which the
		// dashboard pod holds.
		interval := strconv.FormatFloat(pingInterval.Seconds(), 'f', -1, 64)
		// iputils ping needs -6 for an IPv6 literal (bare `ping <v6>` may
		// default to IPv4 on some builds); select the family from the
		// validated IP instead of assuming IPv4. BusyBox ping (Alpine
		// fallback) also accepts -6.
		pingArgs := []string{"-i", interval}
		if ips[0].To4() == nil {
			pingArgs = append(pingArgs, "-6")
		}
		pingArgs = append(pingArgs, pingTarget)
		cmd := exec.CommandContext(ctx, "ping", pingArgs...)
		// Bound Wait after the deferred Kill closes stdout: a grandchild
		// inheriting the pipe would otherwise stall Wait (and the
		// loadgen reset) indefinitely on the default.
		cmd.WaitDelay = 2 * time.Second
		cmd.Env = cLocaleEnv()
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			slog.Error("Failed to create ping stdout pipe", "target", pingTarget, "error", err, "request_id", reqID)
			return
		}
		if err := cmd.Start(); err != nil {
			slog.Error("Failed to start ping process", "target", pingTarget, "error", err, "request_id", reqID)
			return
		}
		defer func() {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				slog.Warn("Failed to terminate ping process", "target", pingTarget, "error", err, "request_id", reqID)
			}
			err := cmd.Wait()
			switch {
			case err != nil && ctx.Err() == nil:
				slog.Warn("Ping command finished with error", "target", pingTarget, "error", err, "request_id", reqID)
			case err != nil:
				// We killed the process, so a non-zero exit is expected, but
				// record the cause rather than logging a clean stop.
				slog.Info("Ping load generator stopped", "target", pingTarget, "request_id", reqID, "exit", err.Error())
			default:
				slog.Info("Ping load generator stopped", "target", pingTarget, "request_id", reqID)
			}
		}()

		scanner := bufio.NewScanner(stdout)
		buf := make([]byte, 0, scannerInitBuf)
		scanner.Buffer(buf, scannerMaxSize)
		for scanner.Scan() {
			line := scanner.Text()
			matches := pingRe.FindStringSubmatch(line)
			if len(matches) > 1 {
				lat, parseErr := strconv.ParseFloat(matches[1], 64)
				if parseErr != nil {
					slog.Warn("Failed to parse ping latency", "raw", matches[1], "error", parseErr, "request_id", reqID)
					a.addPing(0, "Parse error")
				} else {
					a.addPing(lat, "")
				}
			} else if strings.Contains(line, "Unreachable") || strings.Contains(line, "timeout") {
				a.addPing(0, "Timeout/Unreachable")
			}
		}
		if scanErr := scanner.Err(); scanErr != nil {
			slog.Warn("Ping output scanner error", "target", pingTarget, "error", scanErr, "request_id", reqID)
		}
	}()

	writeJSON(w, r, http.StatusAccepted, map[string]string{"message": loadgenTypeName("ping") + " load generator started", "target": pingTarget})
}

// addPing records a sample stamped by the App clock (time.Now in
// production, scripted in a replay), so a replayed loadgen script
// emits byte-identical PingData.Time values instead of depending on
// the host wall clock. Existing tests keep calling addPingAt with an
// explicit stamp; production callers go through addPing.
func (a *App) addPing(lat float64, errStr string) {
	a.addPingAt(lat, errStr, a.clockOrReal())
}

// addPingAt records a ping latency sample or error to the loadgen log buffer.
// A non-finite or negative latency (NaN from a future ParseFloat caller, Inf
// from an overflowing duration ratio, or a clock step) is persisted here and
// later marshaled by writeJSON, which rejects NaN/Inf: one such sample would
// make every subsequent /api/status encode fail. Coerce it to an error sample.
func (a *App) addPingAt(lat float64, errStr string, at time.Time) {
	if errStr == "" && (math.IsNaN(lat) || math.IsInf(lat, 0) || lat < 0) {
		lat, errStr = 0, "Invalid latency"
	}
	// Format the timestamp outside the mutex so the lock-hold time stays
	// proportional to the slice/append work, not RFC3339Nano formatting.
	// UTC with sub-second precision, matching MigrationHistoryEntry's
	// StartedAt/CompletedAt, so every timestamp this API emits carries the
	// same zone and resolution.
	ts := at.UTC().Format(time.RFC3339Nano)
	a.loadgenMutex.Lock()
	defer a.loadgenMutex.Unlock()
	a.pingSeq++
	a.pingLog = append(a.pingLog, PingData{
		Time:    ts,
		Latency: lat,
		Error:   errStr,
	})
	if len(a.pingLog) > maxPingLines {
		a.pingLog = slices.Delete(a.pingLog, 0, len(a.pingLog)-(maxPingLines-trimSlackPing))
	}
}

// httpLoadgenSampleError drains and closes resp.Body and returns the
// sample error for the response: a body-read/close failure, or the HTTP
// status for a non-2xx reply. A 500 with its server-side latency is not
// a success sample: recording lat with no error would report a healthy
// target while every request failed. Empty means a clean 2xx read.
func httpLoadgenSampleError(resp *http.Response) string {
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDiscard)); err != nil {
		_ = resp.Body.Close()
		return fmt.Sprintf("Read error: %s", err.Error())
	}
	if err := resp.Body.Close(); err != nil {
		return fmt.Sprintf("Read error: %s", err.Error())
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Sprintf("HTTP %s", resp.Status)
	}
	return ""
}

// handleHTTPStart processes a request to start the HTTP load generator.
func (a *App) handleHTTPStart(w http.ResponseWriter, r *http.Request) {
	// The HTTP client revalidates DNS in its dialer (safeDialContext), so the
	// validated IP list from validation is not reused here.
	target, _, ok := a.validateLoadgenTarget(w, r, "HTTP load generator request")
	if !ok {
		return
	}

	idemKey, ok := a.loadgenIdempotencyKey(w, r)
	if !ok {
		return
	}
	ctx, ok := a.claimLoadgenStart(w, r, "http", target, idemKey)
	if !ok {
		return
	}

	reqID := requestIDFromContext(r.Context())
	slog.Info("HTTP load generator started", "target", target, "request_id", reqID)

	go func() {
		defer func() {
			slog.Info("HTTP load generator stopped", "target", target, "request_id", reqID)
			a.resetLoadgen(ctx)
		}()
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("HTTP load generator panic", "target", target, "panic", rec, "stack", string(debug.Stack()), "request_id", reqID)
			}
		}()

		transport := &http.Transport{
			Proxy:               nil,
			DialContext:         safeDialContext,
			MaxIdleConns:        2,
			MaxIdleConnsPerHost: 1,
			MaxConnsPerHost:     1,
			IdleConnTimeout:     httpLoadIdleConnTimeout,
		}
		defer transport.CloseIdleConnections()
		client := &http.Client{
			Timeout:   httpClientTimeout,
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				// Block redirects to prevent SSRF bypass: an attacker-controlled
				// target could redirect to internal/metadata IPs, bypassing the
				// safeTargetIPs check on the original URL.
				return http.ErrUseLastResponse
			},
		}
		ticker := time.NewTicker(httpLoadInterval)
		defer ticker.Stop()

		// Wrap bare IPv6 addresses in brackets for valid URL construction.
		// Without brackets, "http://2001:db8::1" is malformed (colons are
		// ambiguous with port separators in URLs). ParseIP only succeeds for
		// bare hosts (no port and no brackets), which is the only form that
		// needs rewriting; targets that already include a port or brackets
		// pass through unchanged.
		urlTarget := target
		if ip := net.ParseIP(target); ip != nil && ip.To4() == nil {
			urlTarget = "[" + target + "]"
		}
		targetURL := "http://" + urlTarget
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			start := a.clockOrReal()
			req, err := http.NewRequestWithContext(ctx, "GET", targetURL, nil)
			if err != nil {
				a.addPing(0, "Request error: "+err.Error())
				return
			}
			resp, err := client.Do(req)
			// Fractional milliseconds, matching the ping path: Duration
			// .Milliseconds() truncates, and a sub-millisecond round trip to
			// a local target would report as a 0ms sample.
			lat := float64(a.clockOrReal().Sub(start)) / float64(time.Millisecond)

			if err != nil {
				if ctx.Err() != nil {
					return
				}
				a.addPing(0, err.Error())
			} else {
				a.addPing(lat, httpLoadgenSampleError(resp))
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	writeJSON(w, r, http.StatusAccepted, map[string]string{"message": loadgenTypeName("http") + " load generator started", "target": target})
}
