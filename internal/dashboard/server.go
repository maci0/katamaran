// Package dashboard implements the katamaran web UI HTTP server.
//
// It owns the transport layer, request validation, in-memory UI state,
// load-generation endpoints, and the wiring to the orchestrator package.
// Migration orchestration rules remain in internal/orchestrator so the
// dashboard, controller, and structured CLI share one application boundary.
package dashboard

import (
	"bytes"
	"context"
	"embed"
	"expvar"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/clispec"
	"github.com/maci0/katamaran/internal/httpserve"
	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/orchestrator"
)

//go:embed index.html
var indexHTML []byte

// assetsFS holds the vendored third-party JS bundles (Tailwind CSS runtime,
// Chart.js). Vendoring instead of loading them from a CDN removes unverified
// remote script execution from the dashboard origin and keeps the UI working
// on air-gapped or egress-restricted clusters.
//
// assets/ also holds ATTRIBUTION.md and SHA256SUMS, the provenance record for
// the bundles. newMux serves each file by explicit name, so neither manifest
// is reachable over HTTP.
//
//go:embed assets
var assetsFS embed.FS

const (
	maxLogLines  = 1000
	maxPingLines = 500

	// trimSlackLog/trimSlackPing/trimSlackHist are how far below their cap
	// a capped buffer is trimmed on overflow. Deleting one entry at a time
	// from the front memmoves the whole buffer on every append once full
	// (O(cap) per append for the life of the process); trimming to
	// cap-slack in one Delete makes the copy amortized O(1) per append. The
	// buffer still never exceeds its cap, and cursorWindow accounts length
	// via the sequence counter, so dropping extra stale entries only ever
	// answers reset=true to lagging clients.
	trimSlackLog  = 250
	trimSlackPing = 125
	trimSlackHist = 25

	// HTTP server timeouts.
	httpReadHeaderTimeout = 5 * time.Second
	httpReadTimeout       = 10 * time.Second
	httpWriteTimeout      = 30 * time.Second
	httpIdleTimeout       = 60 * time.Second
	shutdownTimeout       = 30 * time.Second
	// readinessDependencyTimeout bounds the apiserver round-trip inside
	// /readyz (see handleReadyz) so a hung apiserver fails the probe
	// instead of holding it open. It sits under the manifest's
	// readinessProbe timeoutSeconds (3s) with room for the response
	// write, mirroring mgr's readinessDependencyTimeout.
	readinessDependencyTimeout = 2 * time.Second
	// readyzCacheTTL memoizes the last successful NodeExists probe:
	// kubelet beats /readyz every periodSeconds (10s in
	// deploy/dashboard.yaml), and the boolean cannot flip usefully
	// faster than a probe period. Half a period, so a genuinely
	// broken apiserver still surfaces within one extra probe.
	readyzCacheTTL = 5 * time.Second
	// discovererTimeout bounds the apiserver list/lookup round-trips
	// behind /api/pods, /api/nodes and the pod-picker lookups in
	// /api/migrate. Mirrors the controller's discovery bound
	// (reconciler.go, 30s) and sits at the server WriteTimeout edge.
	discovererTimeout = 30 * time.Second

	// maxBodySize is the maximum request body size (1 MB), used by
	// MaxBytesReader on form POSTs.
	maxBodySize = 1 << 20

	// maxHeaderBytes caps the total size of HTTP request headers. Smaller
	// than maxBodySize because legitimate requests do not need megabytes of
	// headers, and a tight cap mitigates header-bomb DoS.
	maxHeaderBytes = 64 * 1024

	scannerInitBuf = 64 * 1024
	scannerMaxSize = 1024 * 1024
	maxLogLineSize = 8 * 1024

	httpLoadInterval = 200 * time.Millisecond
	// pingInterval stays at a whole second. iputils (the ping the dashboard
	// image ships, see Dockerfile.dashboard) rejects any -i below one second
	// unless the caller is root or holds CAP_NET_RAW, and the dashboard
	// process runs as the unprivileged "dashboard" user. A fractional value
	// makes ping exit immediately, so the load generator records nothing.
	pingInterval      = time.Second
	httpClientTimeout = 2 * time.Second
	// httpLoadIdleConnTimeout bounds how long the loadgen's pooled
	// connection survives between paced requests; the loadgen holds at
	// most one connection (MaxConnsPerHost=1) and closes it on stop.
	httpLoadIdleConnTimeout = 30 * time.Second

	// maxResponseDiscard is the maximum response body bytes to consume
	// and discard from HTTP load generator responses (for connection reuse).
	maxResponseDiscard = 1 << 20
)

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `katamaran-dashboard: Web dashboard for Kata Containers live migration

Usage:
  katamaran-dashboard [flags]
  katamaran-dashboard schema [command]
  katamaran-dashboard version
  katamaran-dashboard --version
  katamaran-dashboard --help

Flags:
  --addr string          HTTP listen address (default ":8080")
  --enable-debug         Enable /debug/pprof/ and /debug/vars endpoints
  --log-format string    Log output format: 'text' or 'json' (default "text")
  --log-level string     Log level: 'debug', 'info', 'warn'/'warning', or 'error' (default "info")

Other:
  -o, --output FMT       Output format: auto, text, or json [default: auto]; also -oFMT and --output=FMT. auto stays text on a pipe
  -v, --version          Show version and exit
  -h, --help             Show this help and exit

Exit codes:
  0   Clean shutdown (signal received)
  1   Runtime error (port already in use, Kubernetes unreachable)
  2   Argument or configuration error

Environment variables:
  KATAMARAN_MIGRATION_IMAGE       Required trusted image for /api/migrate; all other images are rejected
  KATAMARAN_ALLOWED_NAMESPACES    Comma-separated namespaces the dashboard may read pods
                                  from and migrate (default: every namespace in the cluster)

Examples:
  # Start on default port
  katamaran-dashboard

  # Custom address and text logging
  katamaran-dashboard --addr 0.0.0.0:9090 --log-format text
`)
}

func specDoc() clispec.Doc {
	return clispec.New("katamaran-dashboard", buildinfo.Version, "Web dashboard for Kata Containers live migration.", []clispec.Command{{
		Name:        "serve",
		Bare:        true,
		Description: "Listen for the web UI. Invoked as katamaran-dashboard with no subcommand; the word serve is accepted as a no-op prefix. A retry is not safe.",
		Effects:     "non_idempotent",
		OutputKind:  "opaque",
		MediaType:   "text/plain",
	}}, clispec.Errors())
}

// gateDoc is specDoc plus the value-flag names derived from a FlagSet
// mirroring the flags the binary parses, so Gate's --output scan never
// mistakes a flag value for the output flag.
func gateDoc() clispec.Doc {
	fs := flag.NewFlagSet("katamaran-dashboard", flag.ContinueOnError)
	fs.String("addr", "", "")
	fs.Bool("enable-debug", false, "")
	fs.String("log-level", "", "")
	fs.String("log-format", "", "")
	var common buildinfo.CommonFlags
	common.Register(fs)
	doc := specDoc()
	doc.ValueFlags = clispec.ValueFlags(fs)
	return doc
}

// Run contains all CLI logic: flag parsing, validation, and server startup.
// Extracted from main() so the CLI validation paths can be tested without os.Exit.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	mode, rest, code, handled := clispec.Gate(args, stdout, stderr, "katamaran-dashboard", buildinfo.Version, gateDoc(), printUsage)
	if !handled {
		code = runCLI(ctx, rest, stdout, stderr, mode)
	}
	clispec.Finish(stderr, mode, code)
	return code
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer, mode string) int {
	fs := flag.NewFlagSet("katamaran-dashboard", flag.ContinueOnError)
	fs.SetOutput(stderr)

	addr := fs.String("addr", ":8080", "HTTP listen address")
	enableDebug := fs.Bool("enable-debug", false, "Enable /debug/pprof/ and /debug/vars endpoints")
	logLevel := fs.String("log-level", "info", "Log level: 'debug', 'info', 'warn'/'warning', or 'error'")
	logFormat := fs.String("log-format", "text", "Log output format: 'text' or 'json'")
	var common buildinfo.CommonFlags
	common.Format = mode
	common.Register(fs)

	fs.Usage = func() { printUsage(stderr) }

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if code, handled := common.Act(fs, "katamaran-dashboard", stdout, stderr, printUsage); handled {
		return code
	}

	// Trim and store trimmed before validating, matching katamaran-mgr's
	// --addr/--leader-namespace: ValidListenAddr trims too, but the value
	// stored here is the one net.Listen dials, so a padded value validated
	// trimmed but stored raw would fail on a value startup appeared to accept.
	*addr = strings.TrimSpace(*addr)
	if !httpserve.ValidListenAddr(*addr) {
		fmt.Fprintf(stderr, "Error: invalid --addr %q (expected host:port, for example :8080 or 0.0.0.0:8080)\n\n", *addr)
		printUsage(stderr)
		return 2
	}

	// Normalize enum flags for case-insensitive matching.
	*logFormat = logging.AsciiLower(*logFormat)
	*logLevel = logging.AsciiLower(*logLevel)

	if err := logging.SetupLogger(stderr, *logFormat, *logLevel, "dashboard"); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printUsage(stderr)
		return 2
	}

	// Trim before the empty check: a whitespace-only value passes the
	// character allowlist below, then can never match a real migrate
	// request, so every migration is rejected at request time instead of
	// the process refusing to start.
	allowedImage := strings.TrimSpace(os.Getenv("KATAMARAN_MIGRATION_IMAGE"))
	if allowedImage != "" && !validFormValue(allowedImage) {
		fmt.Fprintf(stderr, "Error: KATAMARAN_MIGRATION_IMAGE contains invalid characters\n\n")
		printUsage(stderr)
		return 2
	}
	if allowedImage == "" {
		fmt.Fprintln(stderr, "Error: KATAMARAN_MIGRATION_IMAGE is required; set it to a trusted migration image")
		printUsage(stderr)
		return 2
	}

	// LookupEnv (not Getenv) so a variable set to empty is distinguishable
	// from unset: empty names no namespace and must fail startup below,
	// while unset is the documented cluster-wide default.
	rawNamespaces, namespacesSet := os.LookupEnv("KATAMARAN_ALLOWED_NAMESPACES")
	namespaces, err := newNamespaceScope(rawNamespaces, namespacesSet)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printUsage(stderr)
		return 2
	}
	if len(namespaces.allowed) == 0 {
		slog.Warn("KATAMARAN_ALLOWED_NAMESPACES is unset: /api/pods and /api/migrate reach every namespace in the cluster")
	} else {
		slog.Info("Namespace allowlist active", "namespaces", namespaces.names())
	}

	app := &App{startTime: time.Now(), allowedImage: allowedImage, namespaces: namespaces, ids: generateID, clock: time.Now}

	// The dashboard needs a Kubernetes connection: try in-cluster
	// service-account creds first, then a kubeconfig-loaded client (handy
	// when running on a developer laptop).
	if nat, err := orchestrator.New(""); err == nil {
		app.orch = nat
		if disc, derr := orchestrator.NewDiscoverer(""); derr == nil {
			app.discoverer = disc
		} else {
			slog.Warn("Discoverer unavailable: /api/pods and /api/nodes will return 503", "error", derr)
		}
		slog.Info("Migration: orchestrator using client-go")
	} else {
		// No Kubernetes API reachable. Keep the dashboard up so /healthz,
		// the static UI, and the loadgen endpoints still work; migration
		// + discovery handlers return 503 until app.orch is wired. Real
		// deployments hit the branch above; this is the fallback for unit
		// tests + a developer-laptop dry run.
		slog.Warn("Kubernetes API unreachable: migration handlers will return 503 until in-cluster config or KUBECONFIG is available", "error", err)
	}

	publishExpvars(app)

	mux := app.newMux(*enableDebug)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           app.requestLogger(recoverMiddleware(securityHeaders(csrfCheck(mux)))),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}

	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		slog.Error("HTTP listen error", "error", err)
		return 1
	}
	slog.Info("Katamaran Dashboard listening", "version", buildinfo.Version, "addr", *addr, "pid", os.Getpid())
	if err := app.serve(ctx, srv, listener); err != nil {
		slog.Error("HTTP server error", "error", err)
		return 1
	}
	return 0
}

func (a *App) serve(ctx context.Context, srv *http.Server, listener net.Listener) error {
	return httpserve.Serve(ctx, srv, func() error { return srv.Serve(listener) }, shutdownTimeout, func() {
		a.draining.Store(true)
		slog.Info("Shutting down", "addr", srv.Addr)
	})
}

// apiRoutes is the complete list of /api endpoints. newMux registers each
// entry and derives the 405 Allow values from the same patterns, so a new
// endpoint cannot be routed without also being advertised to clients that
// probe it with the wrong method.
func (a *App) apiRoutes() []apiRoute {
	return []apiRoute{
		{"POST /api/migrate", a.handleMigrate},
		{"POST /api/migrate/stop", a.handleMigrateStop},
		{"GET /api/pods", a.handleListPods},
		{"GET /api/nodes", a.handleListNodes},
		{"GET /api/status", a.handleStatus},
		{"GET /api/history", a.handleHistory},
		{"POST /api/ping", a.handlePingStart},
		{"POST /api/ping/stop", a.handleLoadgenStop},
		{"POST /api/httpgen", a.handleHTTPStart},
		{"POST /api/httpgen/stop", a.handleLoadgenStop},
	}
}

// apiRoute pairs a Go 1.22 method-aware ServeMux pattern with its handler.
type apiRoute struct {
	pattern string
	handler http.HandlerFunc
}

// apiAllowedMethods maps each registered /api path to the value of the Allow
// header returned with 405. A "GET" pattern also serves HEAD, so the Allow
// value advertises both, matching what net/http actually dispatches.
func (a *App) apiAllowedMethods() map[string]string {
	routes := a.apiRoutes()
	allowed := make(map[string]string, len(routes))
	for _, rt := range routes {
		method, path, found := strings.Cut(rt.pattern, " ")
		if !found {
			continue
		}
		allow := method
		if method == http.MethodGet {
			allow = method + ", " + http.MethodHead
		}
		allowed[path] = allow
	}
	return allowed
}

// newMux creates the HTTP route table. Extracted so tests can use the same
// routing as production without duplicating pattern strings.
func (a *App) newMux(enableDebug bool) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /readyz", a.handleReadyz)
	mux.HandleFunc("GET /metrics", serveDashboardMetrics)
	mux.HandleFunc("GET /{$}", a.serveHome)
	mux.HandleFunc("GET /assets/tailwind-3.4.17.js", serveAsset("tailwind-3.4.17.js"))
	mux.HandleFunc("GET /assets/tailwind-3.4.17.LICENSE.txt", serveAsset("tailwind-3.4.17.LICENSE.txt"))
	mux.HandleFunc("GET /assets/chart-4.5.1.min.js", serveAsset("chart-4.5.1.min.js"))
	mux.HandleFunc("GET /assets/chart-4.5.1.LICENSE.txt", serveAsset("chart-4.5.1.LICENSE.txt"))
	fallback := handleAPIFallback(a.apiAllowedMethods())
	mux.HandleFunc("/api", fallback)
	mux.HandleFunc("/api/", fallback)
	// Catch-all for unmatched non-API paths: same JSON error envelope as
	// /api (and an Allow header for a known path under the wrong method,
	// mirroring handleAPIFallback) instead of net/http's text/plain 404.
	// Registered last so the specific patterns above keep precedence.
	mux.HandleFunc("/", handleNonAPIFallback())
	for _, rt := range a.apiRoutes() {
		mux.HandleFunc(rt.pattern, rt.handler)
	}
	if enableDebug {
		// Runtime diagnostics: pprof (goroutine dumps, heap profiles, CPU profiles)
		// and expvar (version, goroutine count, memstats). Zero overhead until accessed.
		// Mount a dedicated mux carrying only the pprof handlers, never
		// http.DefaultServeMux: the process-global mux accumulates every
		// package's init-time registrations, so any future import could
		// silently ride this unauthenticated mount.
		debugMux := http.NewServeMux()
		debugMux.HandleFunc("/debug/pprof/", pprof.Index)
		debugMux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		debugMux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		debugMux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		debugMux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		mux.Handle("/debug/pprof/", debugMux)
		mux.Handle("GET /debug/vars", expvar.Handler())
	}
	return mux
}

// handleNonAPIFallback answers unmatched non-API paths with the JSON error
// envelope: 405 with Allow for a registered path probed with the wrong
// method (the ServeMux default body is text/plain), 404 otherwise. Paths
// under /api/ never reach it (handleAPIFallback owns them). The home page
// (GET /{$}) and assets keep their specific patterns.
func handleNonAPIFallback() http.HandlerFunc {
	return handleAPIFallback(map[string]string{
		"/healthz":                            "GET, HEAD",
		"/readyz":                             "GET, HEAD",
		"/metrics":                            "GET, HEAD",
		"/":                                   "GET, HEAD",
		"/assets/tailwind-3.4.17.js":          "GET, HEAD",
		"/assets/tailwind-3.4.17.LICENSE.txt": "GET, HEAD",
		"/assets/chart-4.5.1.min.js":          "GET, HEAD",
		"/assets/chart-4.5.1.LICENSE.txt":     "GET, HEAD",
	})
}

func handleAPIFallback(allowed map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if allow, ok := allowed[r.URL.Path]; ok {
			w.Header().Set("Allow", allow)
			writeJSON(w, r, http.StatusMethodNotAllowed, map[string]string{
				"error": fmt.Sprintf("Method %s not allowed", r.Method),
				"allow": allow,
			})
			return
		}
		jsonError(w, r, "Not found", http.StatusNotFound)
	}
}

// probeOKBody is the static probe success body, hoisted so each
// Kubernetes probe doesn't allocate a fresh []byte conversion on the
// hot path.
var probeOKBody = []byte("ok\n")

// handleHealthz is a lightweight health check endpoint for Kubernetes probes.
// Unlike /api/status, it avoids mutex acquisition and JSON serialization.
func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(probeOKBody)
}

// handleReadyz is a readiness probe for Kubernetes. It is the
// dependency-aware counterpart to the dependency-free /healthz
// liveness probe (mirroring mgr's debug listener, internal/mgr/debug.go):
// a pod whose orchestrator is unwired or whose apiserver is unreachable
// must leave the Service endpoints instead of accepting traffic it
// cannot serve, while an apiserver outage must not restart the process.
// The apiserver check is a bounded watch-cache node list through the
// discoverer every 10s probe beat; a nil discoverer (operator not yet
// wired, or a test App) falls back to the orch-wired check alone.
func (a *App) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if a.draining.Load() {
		jsonError(w, r, "shutting down", http.StatusServiceUnavailable)
		return
	}
	if a.orch == nil {
		a.readinessFailed(w, r, "orchestrator not wired")
		return
	}
	if a.discoverer != nil {
		checkCtx, cancel := context.WithTimeout(r.Context(), readinessDependencyTimeout)
		_, err := a.nodeExists(checkCtx)
		cancel()
		if err != nil {
			a.readinessFailed(w, r, "apiserver unavailable: "+err.Error())
			return
		}
	}
	a.readinessFailures.Store(0)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(probeOKBody)
}

// readinessFailed answers 503 in the shared {"error": ...} JSON
// envelope (matching the mgr debug listener's /readyz errors), bumps
// the failure counter, and logs with TransientLevel escalation. The
// probe beats every 10s, so a permanently unwired orchestrator or a
// long apiserver outage must not log at one level forever: Debug for
// the first failures, Warn on the 10th and every 30th after
// (logging.TransientLevel), matching the mgr debug listener. The
// counter advances on every failure regardless of the log level. The
// log keeps the detailed reason; the wire error is one generic
// "not ready" for every cause, so raw apiserver error text never
// reaches clients and kubelet/curl consumers see one stable body.
func (a *App) readinessFailed(w http.ResponseWriter, r *http.Request, reason string) {
	dashboardReadinessFailuresTotal.Add(1)
	n := int(a.readinessFailures.Add(1))
	slog.Log(r.Context(), logging.TransientLevel(n), "Readiness check failed", "consecutive_failures", n, "error", reason)
	jsonError(w, r, "not ready", http.StatusServiceUnavailable)
}

// counterSnapshot returns the current values of the lifetime migration
// counters under a single lock acquisition.
// nodeExists answers the /readyz dependency boolean through a short
// TTL cache: NodeExists itself is one bounded list page, but kubelet
// plus a manual curl in the same window need not each pay an
// apiserver round trip. Only successes are cached, so an outage is
// reported on the next probe.
func (a *App) nodeExists(ctx context.Context) (bool, error) {
	a.readyzStateMu.Lock()
	cached := !a.readyzOKAt.IsZero() && a.clockOrReal().Sub(a.readyzOKAt) < readyzCacheTTL
	a.readyzStateMu.Unlock()
	if cached {
		return true, nil
	}
	ok, err := a.discoverer.NodeExists(ctx)
	if err != nil {
		return false, err
	}
	if ok {
		a.readyzStateMu.Lock()
		a.readyzOKAt = a.clockOrReal()
		a.readyzStateMu.Unlock()
	}
	return ok, nil
}

func (a *App) counterSnapshot() (started, succeeded, failed int64) {
	a.migrationMutex.Lock()
	defer a.migrationMutex.Unlock()
	return a.migrationsStarted, a.migrationsSucceeded, a.migrationsFailed
}

// serveHome serves the dashboard's embedded index.html. Embedding removes
// the CWD dependency that http.ServeFile would otherwise impose. The charset
// is set explicitly instead of left to mime.TypeByExtension, which drops it
// when the pod image has no /etc/mime.types entry for .html and leaves the
// browser to guess the encoding of a document full of non-ASCII UI strings.
func (a *App) serveHome(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Zero modtime, like serveAsset: the bytes are embedded at build
	// time, so a process-start Last-Modified is a fabricated mtime.
	// ServeContent answers 304 to any If-Modified-Since at or after
	// that stamp, so a client holding a future-dated LM from a
	// previous pod (clock skew, snapshot restore with a stepped-back
	// clock) would keep revalidating the old document against a new
	// binary until its clock passes the old stamp. No LM means no
	// conditional serving; the page is already no-cache-sensitive
	// (status polls every second carry the live state).
	http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(indexHTML))
}

// serveAsset serves one vendored asset from the embedded assetsFS by name.
// Asset filenames carry their upstream version, so responses are immutable
// and cacheable forever; a bump means editing the filename in both places
// (index.html and newMux).
func serveAsset(name string) http.HandlerFunc {
	body, err := assetsFS.ReadFile("assets/" + name)
	if err != nil {
		// The file is embedded at build time via go:embed, so a miss is a
		// programming error. Panic during mux construction (fail fast at
		// startup) rather than 500-ing every request later.
		panic("dashboard: missing embedded asset " + name + ": " + err.Error())
	}
	contentType := "text/javascript; charset=utf-8"
	license := ""
	if strings.HasSuffix(name, ".LICENSE.txt") {
		contentType = "text/plain; charset=utf-8"
	} else {
		license = strings.TrimSuffix(strings.TrimSuffix(name, ".js"), ".min") + ".LICENSE.txt"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		if license != "" {
			w.Header().Set("Link", "</assets/"+license+">; rel=\"license\"")
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
	}
}

// requireDiscoverer writes the 503 preamble when the app has no discoverer
// and reports whether the caller may proceed. subject names the listing in
// the warning ("pods", "nodes").
func (a *App) requireDiscoverer(w http.ResponseWriter, r *http.Request, subject string) bool {
	if a.discoverer != nil {
		return true
	}
	slog.Warn("List "+subject+" failed: discoverer not configured", "request_id", requestIDFromContext(r.Context()))
	jsonError(w, r, "Discoverer not configured (no in-cluster config or KUBECONFIG)", http.StatusServiceUnavailable)
	return false
}

func (a *App) handleListPods(w http.ResponseWriter, r *http.Request) {
	if !rejectQueryParams(w, r, formFieldSet(), "List pods request") {
		return
	}
	if !a.requireDiscoverer(w, r, "pods") {
		return
	}
	// Bound the apiserver list like handleReadyz's dependency check:
	// r.Context() alone only cancels on client disconnect, so a hung
	// apiserver Get would pin this handler indefinitely.
	listCtx, cancel := context.WithTimeout(r.Context(), discovererTimeout)
	defer cancel()
	pods, err := a.discoverer.ListKataPods(listCtx)
	if err != nil {
		slog.Warn("list kata pods failed", "error", err, "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Failed to list pods", http.StatusBadGateway)
		return
	}
	writeJSON(w, r, http.StatusOK, a.namespaces.filterPods(pods))
}

func (a *App) handleListNodes(w http.ResponseWriter, r *http.Request) {
	if !rejectQueryParams(w, r, formFieldSet(), "List nodes request") {
		return
	}
	if !a.requireDiscoverer(w, r, "nodes") {
		return
	}
	listCtx, cancel := context.WithTimeout(r.Context(), discovererTimeout)
	defer cancel()
	nodes, err := a.discoverer.ListKataNodes(listCtx)
	if err != nil {
		slog.Warn("list kata nodes failed", "error", err, "request_id", requestIDFromContext(r.Context()))
		jsonError(w, r, "Failed to list nodes", http.StatusBadGateway)
		return
	}
	// The list is serialized here, at the boundary: a nil slice would reach
	// the client as JSON null, which breaks callers that iterate the result.
	if nodes == nil {
		nodes = []orchestrator.NodeInfo{}
	}
	writeJSON(w, r, http.StatusOK, nodes)
}

func (a *App) handleHistory(w http.ResponseWriter, r *http.Request) {
	if !rejectQueryParams(w, r, formFieldSet(), "History request") {
		return
	}
	writeJSON(w, r, http.StatusOK, a.historySnapshot())
}

// handleStatus returns the current dashboard state, including active
// migrations, loadgen samples, and incremental log/ping cursors.
// statusQueryKeys is the query-string allowlist for GET /api/status. A name
// outside it is a client bug, same as an unknown form field on the POST
// endpoints, and is rejected rather than ignored.
var statusQueryKeys = formFieldSet("logs_after", "pings_after")

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !rejectQueryParams(w, r, statusQueryKeys, "Status request") {
		return
	}
	q := r.URL.Query()
	rawLogs := q.Get("logs_after")
	rawPings := q.Get("pings_after")
	// A cursor this endpoint cannot parse is a client bug, so it is rejected
	// like any other invalid field rather than silently answered with the
	// full snapshot: a client stuck on a rejected value would otherwise keep
	// asking and never learn why its incremental view is not advancing.
	cursors := []struct {
		name   string
		raw    string
		after  int64
		active bool
	}{
		{name: "logs_after", raw: rawLogs},
		{name: "pings_after", raw: rawPings},
	}
	for i := range cursors {
		if cursors[i].raw == "" {
			continue
		}
		after, ok := parseStatusCursor(cursors[i].raw)
		if !ok {
			slog.Warn("Status request rejected: malformed cursor", "field", cursors[i].name, "value", cursors[i].raw, "request_id", requestIDFromContext(r.Context()))
			jsonError(w, r, fmt.Sprintf("Invalid value for %s (expected a non-negative integer cursor)", cursors[i].name), http.StatusBadRequest)
			return
		}
		cursors[i].after, cursors[i].active = after, true
	}

	a.migrationMutex.Lock()
	logView, logsNext, logsReset := cursorWindow(a.migrationOutput, a.migrationLogSeq, cursors[0].after, cursors[0].active)
	logs := make([]string, len(logView))
	copy(logs, logView)
	status := a.isMigrating
	migrationID := a.migrationID
	migrationStart := a.migrationStart
	lastResult := a.lastMigrationResult
	lastError := a.lastMigrationError
	started := a.migrationsStarted
	succeeded := a.migrationsSucceeded
	failed := a.migrationsFailed
	var progress *MigrationProgress
	if a.latestProgress != nil {
		p := *a.latestProgress // copy under lock so caller mutation is safe
		progress = &p
	}
	a.migrationMutex.Unlock()
	hist := a.historySnapshot()

	var elapsedSeconds int64
	if status && !migrationStart.IsZero() {
		// Round, don't truncate: the badge reads "0s" for the whole first
		// second of a migration and then jumps, and the same truncation
		// made a process up for 1.9s report one second of uptime.
		elapsedSeconds = wholeSeconds(a.clockOrReal().Sub(migrationStart))
	}

	a.loadgenMutex.Lock()
	pingView, pingsNext, pingsReset := cursorWindow(a.pingLog, a.pingSeq, cursors[1].after, cursors[1].active)
	pings := make([]PingData, len(pingView))
	copy(pings, pingView)
	loadgenRunning := a.loadgenRunning
	loadgenType := a.loadgenType
	a.loadgenMutex.Unlock()

	writeJSON(w, r, http.StatusOK, StatusResponse{
		Version:                 buildinfo.Version,
		UptimeSeconds:           wholeSeconds(a.clockOrReal().Sub(a.startTime)),
		Migrating:               status,
		MigrationID:             migrationID,
		MigrationElapsedSeconds: elapsedSeconds,
		MigrationProgress:       progress,
		LastMigrationResult:     lastResult,
		LastMigrationError:      lastError,
		MigrationsStarted:       started,
		MigrationsSucceeded:     succeeded,
		MigrationsFailed:        failed,
		History:                 hist,
		LoadgenRunning:          loadgenRunning,
		LoadgenType:             loadgenType,
		Logs:                    logs,
		LogsNext:                logsNext,
		LogsReset:               logsReset,
		Pings:                   pings,
		PingsNext:               pingsNext,
		PingsReset:              pingsReset,
	})
}

func parseStatusCursor(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// trimToCap drops oldest entries once len(items) exceeds capN, leaving capN-slack entries.
func trimToCap[S any](items []S, capN, slack int) []S {
	if len(items) > capN {
		return slices.Delete(items, 0, len(items)-(capN-slack))
	}
	return items
}

// cursorWindow returns the portion of buf visible to a client resuming from
// sequence number after. seq is buf's head sequence number; delta reports
// whether the client sent a cursor at all. When the cursor is missing or
// outside [start..seq] the full buffer is returned and reset is true, telling
// the client to discard its view. Shared by the logs and pings windows in
// handleStatus so their index arithmetic cannot drift.
func cursorWindow[T any](buf []T, seq, after int64, delta bool) (view []T, next int64, reset bool) {
	start := seq - int64(len(buf))
	view = buf
	if delta {
		switch {
		case after < start || after > seq:
			reset = true
		case after > start:
			view = buf[after-start:]
		}
	}
	return view, seq, reset
}
