package dashboard

import (
	"context"
	"errors"
	"fmt"
	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/migcontract"
	"log/slog"
	"math"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// migrateIdempotencyKeyHeader is the optional client-supplied dedup key for
// POST /api/migrate. A retry of one logical submission (lost 202 response,
// double-click, operator resend) carries the same key and must not start a
// second VM migration once the first has finished; the existing isMigrating
// guard only covers the still-running window. Requests without the header
// keep the legacy behaviour.
const migrateIdempotencyKeyHeader = "Idempotency-Key"

// maxMigrateIdempotencyKeys bounds the dedup ledger: it is a retry horizon,
// not a history. Keys older than the newest maxMigrateIdempotencyKeys
// submissions are forgotten, so the ledger cannot grow without bound.
const maxMigrateIdempotencyKeys = 64

// migrateFormKeys is the set of /api/migrate form fields scrubbed for shell
// metacharacters before any value is forwarded to the orchestrator.
var migrateFormKeys = []string{
	"source_node", "dest_node", "qmp_source", "qmp_dest", "tap", "tap_netns",
	"dest_ip", "vm_ip", "image", "shared_storage", "downtime",
	"source_pod_name", "source_pod_namespace", "dest_pod_name", "dest_pod_namespace",
	"replay_cmdline", "tunnel_mode", "auto_downtime",
}

var migrateFormKeySet = formFieldSet(migrateFormKeys...)

// migrateBoolFormKeys is the subset of /api/migrate fields whose value, when
// supplied, must be the literal string "true" or "false".
var migrateBoolFormKeys = []string{"shared_storage", "replay_cmdline", "auto_downtime"}

// formToOrchestratorRequest reads the (already-validated) form fields and
// builds an orchestrator.Request. resolvedSrcNode and resolvedDestIP are the
// values handleMigrate looked up via the Discoverer when the form is in pod
// mode; pass empty strings in legacy mode.
func formToOrchestratorRequest(r *http.Request, podMode bool, resolvedSrcNode, resolvedDestIP string, downtimeMS int) orchestrator.Request {
	req := orchestrator.Request{
		DestNode:      r.PostFormValue("dest_node"),
		Image:         r.PostFormValue("image"),
		SharedStorage: r.PostFormValue("shared_storage") == "true",
		ReplayCmdline: r.PostFormValue("replay_cmdline") == "true",
		AutoDowntime:  r.PostFormValue("auto_downtime") == "true",
		TapNetns:      r.PostFormValue("tap_netns"),
		TunnelMode:    migcontract.TunnelMode(r.PostFormValue("tunnel_mode")),
		SourceQMP:     r.PostFormValue("qmp_source"),
		DestQMP:       r.PostFormValue("qmp_dest"),
		VMIP:          r.PostFormValue("vm_ip"),
		TapIface:      r.PostFormValue("tap"),
		DowntimeMS:    downtimeMS,
		// The form has no multifd field, so dashboard migrations carry the
		// same default as the katamaran CLI. Leaving this zero would render
		// --multifd-channels 0 and silently disable parallel RAM transfer
		// for every dashboard-initiated migration.
		MultifdChannels: migcontract.DefaultMultifdChannels,
	}
	if podMode {
		req.SourceNode = resolvedSrcNode
		req.DestIP = resolvedDestIP
		req.SourcePod = &orchestrator.PodRef{
			Namespace: r.PostFormValue("source_pod_namespace"),
			Name:      r.PostFormValue("source_pod_name"),
		}
		if dpNS := r.PostFormValue("dest_pod_namespace"); dpNS != "" {
			req.DestPod = &orchestrator.PodRef{
				Namespace: dpNS,
				Name:      r.PostFormValue("dest_pod_name"),
			}
		}
	} else {
		req.SourceNode = r.PostFormValue("source_node")
		req.DestIP = r.PostFormValue("dest_ip")
	}
	return req
}

// clockOrReal returns the App clock reading (time.Now unless a replay
// scripts it), preserving the monotonic reading production relies
// on for DurationMS arithmetic.
func (a *App) clockOrReal() time.Time {
	if a.clock != nil {
		return a.clock()
	}
	return time.Now()
}

// handleMigrate processes a form POST to start a new migration.
func (a *App) handleMigrate(w http.ResponseWriter, r *http.Request) {
	// parseFormPOST rejects non-form content types early. Without that check,
	// ParseForm silently ignores non-form bodies (e.g. JSON), and all fields
	// appear empty, producing confusing "Missing required field" errors.
	if !parseFormPOST(w, r, "Migration request") {
		return
	}
	// Every migrate field lives in the body. A query parameter must be
	// rejected rather than ignored: ParseForm merges query and body into
	// r.Form (query first), so a field sent in both would be shadowed by
	// the query value and the intended body value silently discarded,
	// unlike /api/ping and /api/status, which document query parameters.
	if !rejectQueryParams(w, r, formFieldSet(), "Migration request") {
		return
	}
	if !rejectUnknownPostFormFields(w, r, migrateFormKeySet, "Migration request") {
		return
	}
	idemKey := r.Header.Get(migrateIdempotencyKeyHeader)
	if idemKey != "" && !validRequestID(idemKey) {
		slog.Warn("Migration request rejected: invalid Idempotency-Key", "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Invalid Idempotency-Key header", http.StatusBadRequest)
		return
	}

	// Validate all form values against shell metacharacters before use.
	for _, key := range migrateFormKeys {
		if v := r.PostFormValue(key); v != "" && !validFormValue(v) {
			slog.Warn("Rejected invalid form value", "field", key, "request_id", requestIDFromContext(r.Context()))
			jsonError(w, r, fmt.Sprintf("Invalid value for %s", key), http.StatusBadRequest)
			return
		}
	}

	for _, key := range migrateBoolFormKeys {
		if v := r.PostFormValue(key); v != "" && v != "true" && v != "false" {
			slog.Warn("Rejected invalid boolean form value", "field", key, "request_id", requestIDFromContext(r.Context()))
			jsonError(w, r, fmt.Sprintf("Invalid value for %s (must be 'true' or 'false')", key), http.StatusBadRequest)
			return
		}
	}

	if v := r.PostFormValue("tunnel_mode"); v != "" && v != string(migcontract.TunnelModeIPIP) && v != string(migcontract.TunnelModeGRE) && v != string(migcontract.TunnelModeNone) {
		slog.Warn("Rejected invalid tunnel_mode value", "field", "tunnel_mode", "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Invalid value for tunnel_mode (must be 'ipip', 'gre', or 'none')", http.StatusBadRequest)
		return
	}

	// A missing image is a malformed request (400, like every other
	// required field below), not a forbidden one: only a supplied image
	// that differs from the pinned one is the 403 case.
	image := r.PostFormValue("image")
	if image == "" {
		slog.Warn("Migration request rejected: missing required field", "field", "image", "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Missing required field: image", http.StatusBadRequest)
		return
	}
	if a.allowedImage != "" && image != a.allowedImage {
		slog.Warn("Rejected disallowed migration image", "request_id", requestIDFromContext(r.Context()))
		// 403 like the namespace allowlist below: the request is well-formed
		// but names a target this dashboard is not permitted to use.
		jsonError(w, r, "Invalid value for image (not the allowed migration image)", http.StatusForbidden)
		return
	}

	// Reject requests missing required fields. The frontend validates
	// these too, but direct API callers (curl, scripts) bypass that.
	//
	// Pod-picker mode: when source_pod_name is set, the user picked a pod
	// from the dropdown and we resolve source_node + dest_ip via the
	// Discoverer; the legacy explicit-fields path stays unchanged for
	// backward compat.
	podMode := r.PostFormValue("source_pod_name") != "" || r.PostFormValue("source_pod_namespace") != ""
	required := []string{"image"}
	if podMode {
		required = append(required, "source_pod_namespace", "source_pod_name", "dest_node")
	} else {
		required = append(required, "source_node", "dest_node", "qmp_source", "qmp_dest", "dest_ip", "vm_ip", "tap")
	}
	for _, key := range required {
		if r.PostFormValue(key) == "" {
			slog.Warn("Migration request rejected: missing required field", "field", key, "pod_mode", podMode, "request_id", requestIDFromContext(r.Context()))
			jsonError(w, r, fmt.Sprintf("Missing required field: %s", key), http.StatusBadRequest)
			return
		}
	}
	destPodNS := r.PostFormValue("dest_pod_namespace")
	destPodName := r.PostFormValue("dest_pod_name")
	if destPodNS == "" && destPodName != "" {
		slog.Warn("Migration request rejected: missing paired dest pod field", "field", "dest_pod_namespace", "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "dest_pod_namespace is required when dest_pod_name is set", http.StatusBadRequest)
		return
	}
	if destPodNS != "" && destPodName == "" {
		slog.Warn("Migration request rejected: missing paired dest pod field", "field", "dest_pod_name", "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "dest_pod_name is required when dest_pod_namespace is set", http.StatusBadRequest)
		return
	}

	// Authorization: the dashboard's ServiceAccount acts cluster-wide, so
	// both pod references are checked against the operator's namespace
	// allowlist before any of them reach the orchestrator. Mirrors the CRD
	// path's pin (controller.specToRequest) for the same reason.
	for _, ref := range []struct{ ns, field string }{
		{r.PostFormValue("source_pod_namespace"), "source_pod_namespace"},
		{destPodNS, "dest_pod_namespace"},
	} {
		if ref.ns != "" && !a.namespaces.allows(ref.ns) {
			slog.Warn("Migration request rejected: namespace not allowed", "field", ref.field, "namespace", ref.ns, "remote_addr", r.RemoteAddr, "request_id", requestIDFromContext(r.Context()))
			jsonError(w, r, "Namespace not allowed", http.StatusForbidden)
			return
		}
	}

	// Validate optional fields before acquiring the migration lock to avoid
	// needing state rollback on validation failure.
	// Omitted downtime means the shared default, like the CLI --downtime
	// and the CRD. Leaving 0 would reach the dest Job without a
	// --downtime arg (native_jobs forwards only >0), so QEMU would run
	// with no downtime bound while every other entry point defaults 25ms.
	downtimeMS := migcontract.DefaultDowntimeMS
	if dt := r.PostFormValue("downtime"); dt != "" {
		d, err := strconv.Atoi(dt)
		if err != nil || d < 1 || d > migcontract.MaxDowntimeMS {
			slog.Warn("Migration request rejected: invalid downtime value", "request_id", requestIDFromContext(r.Context()))
			jsonError(w, r, fmt.Sprintf("Invalid value for downtime (must be between 1 and %d milliseconds)", migcontract.MaxDowntimeMS), http.StatusBadRequest)
			return
		}
		downtimeMS = d
	}

	// Resolve pod-picker fields via the Discoverer up front, before
	// acquiring the migration lock, which keeps state-rollback off the failure
	// paths.
	var resolvedSrcNode, resolvedDestIP string
	if podMode {
		disc := a.discoverer
		if disc == nil {
			slog.Warn("Migration request rejected: discoverer not configured", "request_id", requestIDFromContext(r.Context()), "remote_addr", r.RemoteAddr)
			jsonError(w, r, "Discoverer not configured (no in-cluster config or KUBECONFIG)", http.StatusServiceUnavailable)
			return
		}
		pod := r.PostFormValue("source_pod_name")
		ns := r.PostFormValue("source_pod_namespace")
		dest := r.PostFormValue("dest_node")
		// Bound both lookups like the controller's discovery path
		// (reconciler.go, 30s): r.Context() alone only cancels when the
		// client disconnects, so a hung apiserver Get would pin this
		// handler goroutine indefinitely — the server WriteTimeout does
		// not cancel the handler context.
		lookupCtx, lookupCancel := context.WithTimeout(r.Context(), discovererTimeout)
		defer lookupCancel()
		// The pod lookup and the node lookup are independent apiserver Gets
		// (different objects, neither input depends on the other), so run
		// them concurrently instead of paying two sequential round trips.
		// Error precedence stays pod-first, matching the sequential order.
		var srcErr, destErr error
		var wg sync.WaitGroup
		wg.Add(2)
		// A panic in a spawned goroutine is not recovered by the HTTP
		// server and would crash the process, so recover here and surface
		// it as that lookup's error instead.
		go func() {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					// Stack rides the error into the caller's rejection log line
					// ("error" field): value-only left the panic site unfindable.
					srcErr = fmt.Errorf("pod lookup panic: %v\n%s", rec, debug.Stack())
				}
			}()
			resolvedSrcNode, srcErr = disc.LookupPodNode(lookupCtx, ns, pod)
		}()
		go func() {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					// Stack rides the error into the caller's rejection log line.
					destErr = fmt.Errorf("node lookup panic: %v\n%s", rec, debug.Stack())
				}
			}()
			resolvedDestIP, destErr = disc.LookupNodeInternalIP(lookupCtx, dest)
		}()
		wg.Wait()
		if srcErr != nil {
			slog.Warn("Migration request rejected: source pod lookup failed", "source_pod", ns+"/"+pod, "dest_node", dest, "error", srcErr, "request_id", requestIDFromContext(r.Context()))
			// 502, not 400: the form was well-formed, the apiserver lookup
			// behind it failed. Matches List pods/nodes, which answer an
			// upstream discoverer failure the same way. The same-node check
			// below stays 400: that one is a client-supplied contradiction.
			// A lookup that proves the named pod does not exist is the one
			// exception: 404, the same distinction handleAPIFallback makes
			// for an unknown path. Other lookup failures (pod has no
			// nodeName yet, or the apiserver is unreachable) stay as above:
			// 502 for an upstream failure, 400 for a known scheduling state.
			status := http.StatusBadGateway
			msg := "Source pod lookup failed"
			switch {
			case apierrors.IsNotFound(srcErr) || errors.Is(srcErr, orchestrator.ErrPodNotFound):
				status = http.StatusNotFound
				msg = "Source pod not found (" + ns + "/" + pod + ")"
			case strings.Contains(srcErr.Error(), "has no nodeName"):
				status = http.StatusBadRequest
				msg = "Source pod lookup failed (pod not yet scheduled)"
			}
			jsonError(w, r, msg, status)
			return
		}
		if destErr != nil {
			slog.Warn("Migration request rejected: destination node lookup failed", "source_pod", ns+"/"+pod, "dest_node", dest, "error", destErr, "request_id", requestIDFromContext(r.Context()))
			status := http.StatusBadGateway
			msg := "Destination node lookup failed"
			switch {
			case apierrors.IsNotFound(destErr) || errors.Is(destErr, orchestrator.ErrNodeNotFound):
				status = http.StatusNotFound
				msg = "Destination node not found (" + dest + ")"
			case strings.Contains(destErr.Error(), "has no InternalIP"):
				status = http.StatusBadRequest
				msg = "Destination node lookup failed (node has no InternalIP)"
			}
			jsonError(w, r, msg, status)
			return
		}
		if orchestrator.SameNode(resolvedSrcNode, dest) { // NFC: manual NFD entry == apiserver NFC node
			slog.Warn("Migration request rejected: source pod already on destination node", "source_pod", ns+"/"+pod, "node", dest, "request_id", requestIDFromContext(r.Context()))
			jsonError(w, r, "Source and dest node must differ", http.StatusBadRequest)
			return
		}
	}

	// Build and validate the orchestrator request before touching migration
	// state, so a bad request cannot pollute /api/status.
	req := formToOrchestratorRequest(r, podMode, resolvedSrcNode, resolvedDestIP, downtimeMS)
	if err := orchestrator.Validate(req); err != nil {
		slog.Warn("Migration request rejected: invalid orchestrator request", "error", err, "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Invalid migration request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if a.orch == nil {
		slog.Error("Migration request rejected: orchestrator not configured", "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Orchestrator not configured (no in-cluster config or KUBECONFIG)", http.StatusServiceUnavailable)
		return
	}

	a.migrationMutex.Lock()
	if idemKey != "" {
		if prevID, seen := a.migrateIdempotencyKeys[idemKey]; seen {
			prevReq := a.migrateIdempotencyReqs[prevID]
			same := requestsEqual(prevReq, req)
			a.migrationMutex.Unlock()
			if same {
				writeJSON(w, r, http.StatusAccepted, map[string]string{"message": "Migration already started", "migration_id": prevID})
			} else {
				jsonError(w, r, "Idempotency-Key already used for a different migration request", http.StatusUnprocessableEntity)
			}
			return
		}
	}
	if a.isMigrating {
		runningID := a.migrationID
		a.migrationMutex.Unlock()
		slog.Warn("Migration request rejected: already running", "running_migration_id", runningID, "request_id", requestIDFromContext(r.Context()), "remote_addr", r.RemoteAddr)
		writeJSON(w, r, http.StatusConflict, map[string]string{
			"error":        "Migration already running",
			"migration_id": runningID,
		})
		return
	}
	a.isMigrating = true
	a.migrationOutput = nil
	a.migrationLogSeq++
	a.logBufferWrapped = false
	a.latestProgress = nil
	migrationID := a.newID()
	a.migrationID = migrationID
	a.migrationStart = a.clockOrReal()
	a.migrationsStarted++
	if idemKey != "" {
		a.recordIdempotencyKeyLocked(idemKey, migrationID, req)
	}
	dashboardMigrationsActive.Add(1)
	// Use context.Background() so the migration process survives after
	// the HTTP response is sent (r.Context() cancels on response write),
	// bounded by migrateRunTimeout so a stalled apiserver cannot wedge the
	// dashboard permanently.
	ctx, cancel := context.WithTimeout(context.Background(), migrateRunTimeout)
	a.migrationCancel = cancel
	a.migrationMutex.Unlock()

	reqID := requestIDFromContext(r.Context())
	slog.Info("Migration initiated", "migration_id", migrationID, "request_id", reqID, "remote_addr", r.RemoteAddr, "source_node", req.SourceNode, "dest_node", req.DestNode, "image", req.Image, "dest_ip", req.DestIP, "vm_ip", req.VMIP, "shared_storage", req.SharedStorage, "pod_mode", podMode, "replay_cmdline", req.ReplayCmdline)
	go a.runOrchestrator(ctx, cancel, a.orch, req, migrationID, reqID)

	writeJSON(w, r, http.StatusAccepted, map[string]string{"message": "Migration started", "migration_id": migrationID})
}

// progressLogInterval bounds how often a migration worker logs a RAM
// progress marker. The orchestrator emits one every few seconds for up to
// hours, so logging each one drowns the log without adding information.
const progressLogInterval = 30 * time.Second

// requestsEqual reports whether two orchestrator requests are the same
// logical migration request. Identity-bearing string fields compare under
// NFC: a retry resubmitted from a macOS client (NFD) must replay the
// first migration, not 422 as a different request (and start a second
// migration once the first finishes). Dashboard-built requests have nil
// DestNodeSelector/DestTolerations, but compare them anyway so a future
// selector-bearing request cannot false-match on a reused key.
func requestsEqual(a, b orchestrator.Request) bool {
	nfc := norm.NFC.String
	podRefEqual := func(x, y *orchestrator.PodRef) bool {
		if (x == nil) != (y == nil) {
			return false
		}
		return x == nil || (nfc(x.Namespace) == nfc(y.Namespace) && nfc(x.Name) == nfc(y.Name) && x.UID == y.UID)
	}
	if !podRefEqual(a.SourcePod, b.SourcePod) || !podRefEqual(a.DestPod, b.DestPod) {
		return false
	}
	selectorEqual := func(x, y map[string]string) bool {
		if len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[nfc(k)]
			if !ok {
				// Fall back to the raw key so an NFC/NFD twin stored
				// under different spellings still compares.
				w, ok = y[k]
			}
			if !ok || nfc(v) != nfc(w) {
				return false
			}
		}
		return true
	}
	return nfc(a.SourceNode) == nfc(b.SourceNode) && nfc(a.DestNode) == nfc(b.DestNode) &&
		selectorEqual(a.DestNodeSelector, b.DestNodeSelector) &&
		slices.Equal(a.DestTolerations, b.DestTolerations) &&
		nfc(a.SourceQMP) == nfc(b.SourceQMP) && nfc(a.VMIP) == nfc(b.VMIP) && nfc(a.DestQMP) == nfc(b.DestQMP) &&
		nfc(a.DestIP) == nfc(b.DestIP) && nfc(a.Image) == nfc(b.Image) && a.SharedStorage == b.SharedStorage &&
		a.ReplayCmdline == b.ReplayCmdline && a.TunnelMode == b.TunnelMode &&
		a.DowntimeMS == b.DowntimeMS && a.AutoDowntime == b.AutoDowntime &&
		nfc(a.TapNetns) == nfc(b.TapNetns) && nfc(a.TapIface) == nfc(b.TapIface) && a.MultifdChannels == b.MultifdChannels &&
		a.AutoDowntimeFloorMS == b.AutoDowntimeFloorMS && a.CNIConvergenceDelaySeconds == b.CNIConvergenceDelaySeconds &&
		a.PodWaitTimeoutSeconds == b.PodWaitTimeoutSeconds && a.SourceCleanup == b.SourceCleanup &&
		a.AdoptVM == b.AdoptVM && a.LogLevel == b.LogLevel && a.LogFormat == b.LogFormat
}

// recordIdempotencyKeyLocked binds key to migrationID and its request.
// Caller holds migrationMutex. FIFO-evicts beyond the retention bound so
// the ledger stays a retry horizon, never an unbounded history.
func (a *App) recordIdempotencyKeyLocked(key, migrationID string, req orchestrator.Request) {
	if a.migrateIdempotencyKeys == nil {
		a.migrateIdempotencyKeys = make(map[string]string)
	}
	if a.migrateIdempotencyReqs == nil {
		a.migrateIdempotencyReqs = make(map[string]orchestrator.Request)
	}
	if _, dup := a.migrateIdempotencyKeys[key]; dup {
		// Re-recording a live key would append a second order entry;
		// evicting the first would then delete the live binding.
		// Mirrors recordLoadgenIdemKeyLocked's guard.
		return
	}
	a.migrateIdempotencyKeys[key] = migrationID
	a.migrateIdempotencyReqs[migrationID] = req
	a.migrateIdempotencyOrder = append(a.migrateIdempotencyOrder, key)
	for len(a.migrateIdempotencyOrder) > maxMigrateIdempotencyKeys {
		old := a.migrateIdempotencyOrder[0]
		a.migrateIdempotencyOrder[0] = ""
		a.migrateIdempotencyOrder = a.migrateIdempotencyOrder[1:]
		if oldID, ok := a.migrateIdempotencyKeys[old]; ok {
			delete(a.migrateIdempotencyKeys, old)
			delete(a.migrateIdempotencyReqs, oldID)
		}
	}
}

// runOrchestrator submits req to orch, reflects each StatusUpdate into the
// dashboard log buffer, and finalises migration counters when the watch
// channel closes, so /api/status behaves identically regardless of which
// orchestrator backs the migration.
func (a *App) runOrchestrator(ctx context.Context, cancel context.CancelFunc, orch orchestrator.Orchestrator, req orchestrator.Request, migrationID, requestID string) {
	logger := slog.Default().With("migration_id", migrationID)
	if requestID != "" {
		logger = logger.With("request_id", requestID)
	}
	start := a.clockOrReal()
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()
	defer func() {
		a.migrationMutex.Lock()
		a.isMigrating = false
		a.migrationCancel = nil
		a.orchMigrationID = ""
		outcome := a.lastMigrationResult
		a.migrationMutex.Unlock()
		dashboardMigrationsActive.Add(-1)
		recordMigrationDuration(a.clockOrReal().Sub(start), outcome)
	}()
	defer func() {
		if rec := recover(); rec != nil {
			dashboardMigrationWorkerPanicsTotal.Add(1)
			msg := fmt.Sprintf("migration worker panic: %v", rec)
			logger.Error("Migration worker panic", "panic", rec, "stack", string(debug.Stack()))
			a.appendLog("Error: internal migration worker panic")
			a.setMigrationResult("error", msg)
		}
	}()

	a.appendLog(">>> Submitting migration via Native orchestrator…")
	id, err := orch.Apply(ctx, req)
	if err != nil {
		dashboardMigrationApplyErrorsTotal.Add(1)
		logger.Error("Migration apply failed", "error", err)
		a.appendLog("Error: " + err.Error())
		a.setMigrationResult("error", err.Error())
		return
	}
	a.appendLog(">>> Migration submitted, id=" + string(id))
	a.migrationMutex.Lock()
	a.orchMigrationID = id
	a.migrationMutex.Unlock()
	updates, err := orch.Watch(ctx, id)
	if err != nil {
		dashboardMigrationWatchErrorsTotal.Add(1)
		logger.Error("Migration watch failed", "orchestrator_id", string(id), "error", err)
		a.appendLog("Error: " + err.Error())
		a.setMigrationResult("error", err.Error())
		return
	}
	// If we abandon this stream early (the recovered-panic path below), keep
	// draining so the orchestrator's producer can always finish; see
	// orchestrator.DrainInBackground.
	defer orchestrator.DrainInBackground(updates)
	var terminal orchestrator.StatusPhase
	var terminalErr error
	phaseAt := map[orchestrator.StatusPhase]time.Time{}
	var lastLoggedPhase orchestrator.StatusPhase
	var lastProgressLog time.Time
	for u := range updates {
		if terminal != "" {
			// Post-terminal redelivery: drain without re-recording.
			// The first terminal update already set the outcome, the
			// log line and latestProgress; replaying a second one
			// would append a duplicate ">>> phase" line and could
			// overwrite latestProgress with a stale replay.
			continue
		}
		if _, seen := phaseAt[u.Phase]; !seen {
			phaseAt[u.Phase] = u.When
		}
		// Repeated progress markers inside one phase are throttled to one
		// line per progressLogInterval; the first marker of a phase, a
		// terminal phase and any error always log.
		phaseChanged := u.Phase != lastLoggedPhase
		progressDue := a.clockOrReal().Sub(lastProgressLog) >= progressLogInterval
		if phaseChanged || u.Phase.IsTerminal() || u.Error != nil || (u.RAMTotal > 0 && progressDue) {
			attrs := []any{"orchestrator_id", string(id), "phase", u.Phase}
			if u.Message != "" {
				attrs = append(attrs, "message", u.Message)
			}
			if u.RAMTotal > 0 {
				attrs = append(attrs, "ram_transferred", u.RAMTransferred, "ram_total", u.RAMTotal)
			}
			if u.DowntimeMS > 0 {
				attrs = append(attrs, "downtime_ms", u.DowntimeMS)
			}
			if u.Error != nil {
				attrs = append(attrs, "error", u.Error)
				logger.Warn("Migration phase update", attrs...)
			} else {
				logger.Info("Migration phase update", attrs...)
			}
			lastLoggedPhase = u.Phase
			if u.RAMTotal > 0 && !u.Phase.IsTerminal() {
				lastProgressLog = a.clockOrReal()
			}
		}
		if u.RAMTotal > 0 || u.Phase == orchestrator.PhaseSucceeded {
			a.migrationMutex.Lock()
			a.latestProgress = &MigrationProgress{
				Phase:          string(u.Phase),
				RAMTransferred: u.RAMTransferred,
				RAMTotal:       u.RAMTotal,
				DowntimeMS:     u.DowntimeMS,
			}
			a.migrationMutex.Unlock()
		}
		line := ">>> " + string(u.Phase)
		switch {
		case u.AppliedDowntimeMS > 0 && u.RAMTotal == 0:
			// Pre-cutover downtime-limit announcement (separate
			// StatusUpdate emitted by tailProgress when it sees the
			// KATAMARAN_DOWNTIME_LIMIT marker). Shows up between
			// "submitted" and the first transferring%.
			line += fmt.Sprintf(": downtime limit %dms", u.AppliedDowntimeMS)
			if u.AutoDowntime {
				line += fmt.Sprintf(" (auto from %dms RTT)", u.RTTMS)
			} else {
				line += " (manual)"
			}
		case u.Phase == orchestrator.PhaseSucceeded && u.RAMTotal > 0:
			line += fmt.Sprintf(": %s transferred", humanBytes(u.RAMTotal))
			if u.DowntimeMS > 0 {
				line += fmt.Sprintf(", %dms downtime", u.DowntimeMS)
			}
			if u.AppliedDowntimeMS > 0 {
				if u.AutoDowntime {
					line += fmt.Sprintf(" (limit %dms, auto)", u.AppliedDowntimeMS)
				} else {
					line += fmt.Sprintf(" (limit %dms)", u.AppliedDowntimeMS)
				}
			}
			if breakdown := phaseBreakdown(start, phaseAt, u.When); breakdown != "" {
				line += ", " + breakdown
			}
		case u.RAMTotal > 0:
			// Float math on purpose: RAMTransferred * 100 would overflow
			// int64 for transfers above ~92 PB (see parseInt64 in the
			// orchestrator, which deliberately persists unmultiplied byte
			// counts), while float64 keeps this display percent exact well
			// past any plausible value.
			//
			// Rounded and clamped, not truncated, to match the progress bar's
			// Math.round + Math.min/max in index.html. Truncating showed "99%"
			// for a transfer at 99.9% while the bar next to it read 100%, and
			// a negative transferred count (the marker is scraped from a pod
			// log, and parseInt64 accepts a leading '-') would otherwise print
			// a negative percentage.
			pct := transferPercent(u.RAMTransferred, u.RAMTotal)
			line += fmt.Sprintf(": %d%% (%s / %s)", pct, humanBytes(u.RAMTransferred), humanBytes(u.RAMTotal))
		case u.Message != "":
			line += ": " + u.Message
		}
		if u.Error != nil {
			line += ": " + u.Error.Error()
		}
		a.appendLog(line)
		// First terminal wins: a redelivered terminal update (reconnect
		// or replayed poll re-emitting the final phase) must not flip the
		// recorded outcome or its counters. Later updates are duplicates
		// of an already-final state; the loop still drains them so the
		// producer can finish, but they change nothing recorded.
		if u.Phase.IsTerminal() && terminal == "" {
			terminal = u.Phase
			terminalErr = u.Error
		}
	}
	// Canonical correlation fields, matching the controller's finished
	// line and the Job pods' logs: migration_id (plus the dashboard's
	// own request_id, bound into logger above) is the join key every
	// collector indexes, so the dashboard-to-pod pivot is a plain
	// migration_id filter. orchestrator_id stays as the dashboard-local
	// name for the same value — existing alert guidance names it — but
	// it is no longer the only spelling of the join key.
	durationMS := logging.DurationMS(a.clockOrReal().Sub(start))
	switch terminal {
	case orchestrator.PhaseSucceeded:
		a.setMigrationResult("success", "")
		logger.Info("Migration finished", "outcome", "success", "migration_id", string(id), "orchestrator_id", string(id), "duration_ms", durationMS)
	case orchestrator.PhaseFailed:
		msg := "migration failed"
		if terminalErr != nil {
			msg = terminalErr.Error()
		}
		a.setMigrationResult("error", msg)
		logger.Error("Migration finished", "outcome", "error", "migration_id", string(id), "orchestrator_id", string(id), "duration_ms", durationMS, "error", msg)
	default:
		msg := "watch closed without terminal status"
		dashboardMigrationWatchLostTotal.Add(1)
		a.setMigrationResult("error", msg)
		logger.Error("Migration finished", "outcome", "error", "migration_id", string(id), "orchestrator_id", string(id), "duration_ms", durationMS, "error", msg)
	}
}

// transferPercent renders transferred/total as a whole percentage in [0,100].
// Shared by the log line and the status endpoint so the two cannot disagree
// about what share of a migration is done. Computed in float64 so the
// numerator is never multiplied in integer arithmetic, which would overflow
// for byte counts past ~92 PB.
func transferPercent(transferred, total int64) int {
	if total <= 0 {
		return 0
	}
	pct := math.Round(float64(transferred) / float64(total) * 100)
	return int(math.Min(100, math.Max(0, pct)))
}

// phaseBreakdown formats the wall-clock split between phases for the
// final succeeded log line, e.g. "35s wall (4s setup + 31s xfer)".
// Returns "" when the timing data is incomplete (e.g. no transferring
// phase was seen, as in fast paths or test fakes).
func phaseBreakdown(start time.Time, phaseAt map[orchestrator.StatusPhase]time.Time, end time.Time) string {
	wall := end.Sub(start).Round(time.Second)
	if wall <= 0 {
		return ""
	}
	xferStart, ok := phaseAt[orchestrator.PhaseTransferring]
	// The per-phase stamps come from StatusUpdate.When, produced by the
	// orchestrator; start and end are the dashboard's own. When the two
	// disagree, or the stamp is simply absent, the split is arithmetic on
	// incomparable instants and would render as a negative or year-sized
	// duration. Report the wall total, which needs no cross-producer
	// subtraction.
	// Sub-based bounds, not Before/After: Before/After ignore the
	// monotonic reading, so a forward wall step between start and the
	// orchestrator stamp would spuriously reject a healthy split
	// (and a backward step would accept a bogus one). Sub uses the
	// monotonic reading when both stamps carry one; cross-producer
	// stamps are wall-only on both sides, where Sub is still correct.
	if !ok || xferStart.IsZero() || xferStart.Sub(start) < 0 || end.Sub(xferStart) < 0 {
		return fmt.Sprintf("%s wall", wall)
	}
	setup := xferStart.Sub(start)
	// Round the split, then reconcile with the independently rounded wall
	// total: rounding each piece separately makes setup+xfer differ from
	// wall by a second (e.g. wall 1s = 0s setup + 0s xfer at 100ms/400ms).
	// Attribute the residual to xfer so the printed parts sum to the total.
	setupR := setup.Round(time.Second)
	xferR := wall - setupR
	if xferR < 0 {
		xferR = 0
		setupR = wall
	}
	return fmt.Sprintf("%s wall (%s setup + %s xfer)", wall, setupR, xferR)
}

// humanBytes formats a byte count as MiB / GiB for log lines (binary
// divisors, so the labels use IEC units). Avoids the overhead of pulling in a
// units library for one display string.
func humanBytes(n int64) string {
	// A negative count (scraped from a pod log; parseInt64 accepts '-')
	// cannot take a scaled branch: float64(-1024)/(1<<10) would render
	// "-1.0 KiB" while the browser renders "-1024 B" for the same value.
	// Clamp to bytes so both surfaces agree, matching transferPercent's
	// clamp of the same input.
	if n < 1<<10 {
		return fmt.Sprintf("%d B", n)
	}
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
}

// migrateRunTimeout bounds a dashboard-initiated migration end to end.
// Without a deadline, a wedged apiserver leaves the poll loop blocked
// forever, isMigrating never clears, and every later /api/migrate is
// rejected with 409 for the life of the process. It is the same budget as
// the controller's StatusTimeout and both Jobs' activeDeadlineSeconds
// (migcontract.JobActiveDeadline), which already sits above
// storageSyncTimeout + migrationTimeout with headroom for Job startup and
// CNI convergence, so the three watchers of one migration agree on when it
// has run too long.
const migrateRunTimeout = migcontract.JobActiveDeadline

// migrateStopTimeout bounds the Orchestrator.Stop call in handleMigrateStop.
// Two Job deletes against the apiserver normally finish in well under a
// second; the cap keeps a degraded apiserver from stalling the handler past
// the server's 30s write timeout.
const migrateStopTimeout = 10 * time.Second

// handleMigrateStop processes a request to cancel an ongoing migration.
//
// Cancelling the run's local context alone cannot reach the native
// orchestrator: its poll/tail goroutines derive from their own
// Background-based context, so without Orchestrator.Stop the Kubernetes
// Jobs keep running to their natural end while the UI claims the migration
// was stopped. Stop is best-effort here (same call the Migration CRD
// controller's deletion path makes); failures are logged and the watch
// stream still reports the eventual terminal phase.
func (a *App) handleMigrateStop(w http.ResponseWriter, r *http.Request) {
	// The body carries no parameters, but it still has to clear the same
	// content-type and size checks as the other POST endpoints: a JSON body
	// here is a client bug, and ParseForm would otherwise drop it silently.
	if !parseFormPOST(w, r, "Migration stop request") {
		return
	}
	// Same query rejection as /api/migrate: a stray query parameter is a
	// client bug, not ignored input. Without it, ?bogus=1 stops the
	// migration while every sibling POST names the unknown field.
	if !rejectQueryParams(w, r, formFieldSet(), "Migration stop request") {
		return
	}
	if !rejectUnknownPostFormFields(w, r, formFieldSet(), "Migration stop request") {
		return
	}
	a.migrationMutex.Lock()
	wasRunning := a.migrationCancel != nil
	migrationID := a.migrationID
	// Like loadgen stop's loadgen_type ("" when nothing runs), the response
	// names no migration when none is running: echoing the last completed
	// migration's ID would read as if that migration were just stopped.
	if !wasRunning {
		migrationID = ""
	}
	orch := a.orch
	orchID := a.orchMigrationID
	if wasRunning {
		a.migrationCancel()
	}
	a.migrationMutex.Unlock()
	if wasRunning {
		slog.Info("Migration stop requested", "migration_id", migrationID, "orchestrator_id", string(orchID), "remote_addr", r.RemoteAddr, "request_id", requestIDFromContext(r.Context()))
	}
	if orch != nil && orchID != "" {
		stopCtx, cancel := context.WithTimeout(context.Background(), migrateStopTimeout)
		defer cancel()
		if err := orch.Stop(stopCtx, orchID); err != nil && !errors.Is(err, orchestrator.ErrUnknownID) {
			slog.Warn("Orchestrator stop failed; migration Jobs may continue until terminal state",
				"orchestrator_id", string(orchID), "error", err, "request_id", requestIDFromContext(r.Context()))
		}
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"message": "Migration stop requested", "stopped": wasRunning, "migration_id": migrationID})
}

// historySnapshot returns a copy of the completed-migration history, newest
// first. The copy is never nil: every list this API serves answers [] on an
// empty result, because a JSON null breaks clients that iterate the field
// directly (`data.history.forEach` throws, `resp.length` is undefined).
func (a *App) historySnapshot() []MigrationHistoryEntry {
	a.migrationMutex.Lock()
	defer a.migrationMutex.Unlock()
	if a.historyCache != nil && a.historyCacheRev == a.historyRev {
		// Hand out a copy: the cache slice is shared state, and a
		// caller mutating its result (sort/filter in place) would
		// corrupt the cache for every later reader. The entries
		// themselves are value structs, so a shallow copy suffices.
		cached := make([]MigrationHistoryEntry, len(a.historyCache))
		copy(cached, a.historyCache)
		return cached
	}
	hist := make([]MigrationHistoryEntry, len(a.migrationHistory))
	copy(hist, a.migrationHistory)
	slices.Reverse(hist)
	a.historyCache = hist
	a.historyCacheRev = a.historyRev
	// Return a copy distinct from the cached slice (see cache hit above).
	out := make([]MigrationHistoryEntry, len(hist))
	copy(out, hist)
	return out
}

// setMigrationResult updates the final status and error message of the completed migration.
//
// Recording is exactly-once per migration ID: a second call for the same
// migrationID (a duplicate terminal watch update, or a recovered worker
// panic firing after the terminal switch already recorded) returns
// without touching counters, history, or last-result, so rerunning the
// terminal step leaves dashboard state as one run left it. Calls with an
// empty migrationID (no migration claimed the slot yet) keep the
// historical always-record behavior the status-history tests exercise.
func (a *App) setMigrationResult(result, errMsg string) {
	a.migrationMutex.Lock()
	defer a.migrationMutex.Unlock()
	if a.migrationID != "" && a.migrationID == a.recordedMigrationID {
		return
	}
	a.recordedMigrationID = a.migrationID
	a.lastMigrationResult = result
	a.lastMigrationError = errMsg
	switch result {
	case "success":
		a.migrationsSucceeded++
	case "error":
		a.migrationsFailed++
	}

	// completedAt must keep its monotonic clock reading until the duration is
	// measured: t.UTC() strips it, and a stripped instant makes Sub fall back
	// to wall-clock arithmetic, so an NTP step or manual change mid-migration
	// would record a negative or inflated DurationMS in the history.
	completedAt := a.clockOrReal()
	// A zero migrationStart (no migration claimed the slot, as in the
	// status-history tests) would otherwise record DurationMS as the
	// ~9223372036854ms since year 1 and StartedAt as year 1. Clamp both to
	// the completion instant so the entry reports a zero-length interval
	// instead of a fabricated multi-millennium migration. A negative
	// interval (clock step) likewise clamps to 0.
	var durationMS int64
	startedAt := a.migrationStart
	// The clamp test is Sub-based, not After: After compares wall-clock
	// readings and ignores the monotonic clock both stamps carry, so a
	// forward wall step mid-migration would clamp a healthy elapsed
	// interval to zero (and rewrite StartedAt to CompletedAt) even
	// though the monotonic duration is positive. Sub uses the monotonic
	// readings, so only a genuinely negative interval clamps.
	if startedAt.IsZero() || completedAt.Sub(startedAt) < 0 {
		startedAt = completedAt
	} else {
		durationMS = completedAt.Sub(startedAt).Milliseconds()
	}
	entry := MigrationHistoryEntry{
		MigrationID: a.migrationID,
		Result:      result,
		Error:       errMsg,
		// Sub-second precision, matching PingData: second-precision stamps
		// disagree with DurationMS by up to a second, so a consumer
		// recomputing elapsed time from the two stamps gets a different
		// answer than the API reports.
		StartedAt:   startedAt.UTC().Format(time.RFC3339Nano),
		CompletedAt: completedAt.UTC().Format(time.RFC3339Nano),
		DurationMS:  durationMS,
	}
	if a.latestProgress != nil {
		entry.RAMTransferred = a.latestProgress.RAMTransferred
		entry.RAMTotal = a.latestProgress.RAMTotal
		entry.DowntimeMS = a.latestProgress.DowntimeMS
	}
	a.migrationHistory = append(a.migrationHistory, entry)
	a.historyRev++ // invalidate historyCache (see historySnapshot)
	if len(a.migrationHistory) > maxHistoryEntries {
		// slices.Delete zeroes the dropped slot before shrinking, freeing the
		// dropped entry's MigrationID/Error string headers for GC. A bare
		// re-slice (`[1:]`) would keep them alive in the underlying array.
		a.migrationHistory = slices.Delete(a.migrationHistory, 0, len(a.migrationHistory)-(maxHistoryEntries-trimSlackHist))
	}
}

// stripTerminalEscapes removes ANSI/OSC escape sequences and C0 controls
// (except tab) from text scraped out of pod logs and error strings. The
// dashboard renders lines as textContent, but the CLI prints migration
// output to a terminal, so a source pod writing OSC 8 hyperlinks or CR
// overwrites gets terminal injection into the operator console.
func stripTerminalEscapes(s string) string {
	// Fast path: most pod-log lines carry no escapes or C0 controls, so
	// return the input without copying (appendLog runs per log line).
	needsStrip := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0x1b || c == 0x7f || (c < 0x20 && c != '\t') {
			needsStrip = true
			break
		}
	}
	if !needsStrip {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			i++
			if i < len(s) {
				switch s[i] {
				case '[':
					i++
					for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
						i++
					}
					if i < len(s) {
						i++
					}
				case ']':
					i++
					for i < len(s) && s[i] != 0x07 && s[i] != 0x1b {
						i++
					}
					if i < len(s) && s[i] == 0x07 {
						i++
					} else if i+1 < len(s) && s[i] == 0x1b && s[i+1] == '\\' {
						i += 2
					}
				default:
					i++
				}
			}
			continue
		}
		if (c < 0x20 && c != '\t') || c == 0x7f {
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// appendLog adds a new log line to the migration output buffer, discarding the oldest if full.
func (a *App) appendLog(msg string) {
	// Log lines are built partly from external text (pod-log markers, API
	// errors) that need not be valid UTF-8. Sanitize before the byte-cap
	// trim so the cutback loop and the JSON encoder see the same valid
	// text: an invalid byte would otherwise be silently mangled by the
	// encoder while the buffer kept raw bytes for other consumers.
	// Pod-log / error strings can carry non-UTF-8 bytes (child wrote
	// latin-1, apiserver proxied arbitrary bytes). Storing them verbatim
	// would poison the JSON status response: encoding/json replaces them
	// with U+FFFD per-field, but the stored line itself stays invalid and
	// every consumer re-decides. Sanitize once at ingestion, preserving
	// valid text around the invalid bytes.
	if !utf8.ValidString(msg) {
		msg = strings.ToValidUTF8(msg, "�")
	}
	msg = stripTerminalEscapes(msg)
	if len(msg) > maxLogLineSize {
		// Grapheme-safe: a rune-boundary cut can still orphan a combining
		// mark or split a ZWJ/flag cluster straddling the cap.
		msg = logging.TruncateUTF8Prefix(msg, maxLogLineSize) + " ... [truncated]"
	}
	wrapped := false
	wrappedMigrationID := ""
	a.migrationMutex.Lock()
	a.migrationLogSeq++
	a.migrationOutput = append(a.migrationOutput, msg)
	if len(a.migrationOutput) > maxLogLines {
		a.migrationOutput = slices.Delete(a.migrationOutput, 0, len(a.migrationOutput)-(maxLogLines-trimSlackLog))
		if !a.logBufferWrapped {
			a.logBufferWrapped = true
			wrapped = true
			// Snapshot under lock; log after unlocking so a stalled stderr
			// write can never block /api/status, /api/migrate, and
			// /api/history behind migrationMutex.
			wrappedMigrationID = a.migrationID
		}
	}
	a.migrationMutex.Unlock()
	if wrapped {
		slog.Warn("Migration output buffer full, oldest lines dropped", "lines_max", maxLogLines, "migration_id", wrappedMigrationID)
	}
}
