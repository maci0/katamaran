package migration

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/migcontract"
)

// sandboxUUIDRe restricts sandbox identifiers to characters that cannot have
// special meaning when interpolated into the `pgrep -f` regex. Sandbox dir
// names come from /run/vc/vm/<uuid>; rejecting unexpected characters bounds
// the input even if a bug or attacker creates an oddly named directory.
var sandboxUUIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// procFS abstracts the host-process / netns probing so tests can stub it.
// PIDsForSandboxes locates the QEMU PID for each of the given sandbox UUIDs
// in a single pass over /proc. NetnsHasIP reports whether the network
// namespace of the given PID contains the given IP address on any interface.
type procFS interface {
	PIDsForSandboxes(uuids []string) map[string]int
	NetnsHasIP(ctx context.Context, pid int, ip string) (bool, error)
}

// Resolved is the output of sandbox resolution: the matched sandbox UUID and
// the QEMU PID running inside it.
type Resolved struct {
	Sandbox string
	PID     int
}

// resolveSandbox scans root (typically /run/vc/vm) for sandbox directories,
// resolves the QEMU PID for every sandbox in a single /proc pass, and returns
// the unique sandbox whose network namespace contains podIP. It returns an
// error on zero matches or on multiple matches (it refuses to guess).
//
// Sandboxes whose PID lookup fails and NetnsHasIP errors for individual
// entries are tolerated and logged so that a single transient failure (e.g.
// a sandbox that has just been torn down) does not abort the whole scan.
func resolveSandbox(ctx context.Context, root string, p procFS, podIP string) (Resolved, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return Resolved{}, fmt.Errorf("read %s: %w", root, err)
	}
	var uuids []string
	for _, e := range entries {
		if e.IsDir() {
			uuids = append(uuids, e.Name())
		}
	}
	// One /proc scan for all sandboxes: per-sandbox scans would cost
	// O(sandboxes x processes) cmdline reads on a busy node.
	pids := p.PIDsForSandboxes(uuids)
	// Probe netns membership concurrently: each probe forks nsenter (up to
	// netnsTimeout), so serial probes make startup latency
	// O(sandboxes x probe) for every ResolveSandbox call. Bounded by the
	// sandbox count already on the node, and results are collected before
	// sorting so ambiguous-match diagnostics stay deterministic.
	type probe struct {
		uuid string
		pid  int
		ok   bool
		err  error
	}
	probes := make([]probe, 0, len(uuids))
	for _, uuid := range uuids {
		if pid, ok := pids[uuid]; ok {
			probes = append(probes, probe{uuid: uuid, pid: pid})
		} else {
			slog.Warn("No QEMU process found for sandbox; skipping", "sandbox", uuid)
		}
	}
	var wg sync.WaitGroup
	wg.Add(len(probes))
	for i := range probes {
		go func(pr *probe) {
			defer wg.Done()
			pr.ok, pr.err = p.NetnsHasIP(ctx, pr.pid, podIP)
		}(&probes[i])
	}
	wg.Wait()
	var matches []Resolved
	for _, pr := range probes {
		if pr.err != nil {
			slog.Warn("NetnsHasIP failed; skipping", "sandbox", pr.uuid, "pid", pr.pid, "error", pr.err)
			continue
		}
		if pr.ok {
			matches = append(matches, Resolved{Sandbox: pr.uuid, PID: pr.pid})
		}
	}
	switch len(matches) {
	case 0:
		return Resolved{}, fmt.Errorf("no sandbox under %s contains pod IP %s", root, podIP)
	case 1:
		return matches[0], nil
	default:
		return Resolved{}, fmt.Errorf("ambiguous: %d sandboxes match pod IP %s: %+v", len(matches), podIP, matches)
	}
}

// resolvePodSandbox resolves a kata pod to its sandbox directory and
// QEMU PID: fetch status.podIP via LookupPodIP, then find the unique
// sandbox whose netns carries that IP. The parsed pod IP is returned
// alongside because RunSource programs it into tunnel/route setup;
// RunDestination ignores it. Shared by both ends so their resolution
// semantics cannot drift.
func resolvePodSandbox(ctx context.Context, namespace, name string) (podIP netip.Addr, res Resolved, err error) {
	// Fail fast on a misconfigured pod reference instead of issuing an
	// apiserver GET that can only 404: ValidateSource/DestConfig cannot
	// see this value in pod mode (the CLI takes --pod-name and
	// --pod-namespace as separate flags, and direct library callers may
	// set either to ".."). The same DNS-1123 rules parsePodRef applies
	// to "<ns>/<name>" refs. An empty name still flows through to the
	// existing invalid-ref error shape below via LookupPodIP's 404;
	// only a non-empty-but-invalid part is rejected here so the error
	// names the configuration instead of the apiserver.
	if namespace != "" && !migcontract.ValidateDNSLabel(namespace) {
		return netip.Addr{}, Resolved{}, fmt.Errorf("invalid pod namespace %q: must be a DNS-1123 label", namespace)
	}
	if name != "" && !migcontract.ValidateDNSSubdomain(name) {
		return netip.Addr{}, Resolved{}, fmt.Errorf("invalid pod name %q: must be a DNS-1123 subdomain", name)
	}
	ip, err := lookupPodIP(ctx, namespace, name)
	if err != nil {
		return netip.Addr{}, Resolved{}, fmt.Errorf("lookup pod IP: %w", err)
	}
	podIP, err = netip.ParseAddr(ip)
	if err != nil {
		return netip.Addr{}, Resolved{}, fmt.Errorf("parse resolved pod IP %q: %w", ip, err)
	}
	res, err = resolveSandbox(ctx, sandboxRoot, procImpl, ip)
	if err != nil {
		return netip.Addr{}, Resolved{}, fmt.Errorf("resolve sandbox: %w", err)
	}
	return podIP, res, nil
}

// sandboxQMPSocket is the per-sandbox extra-monitor socket path Kata
// binds under sandboxRoot/<sandboxID>/.
func sandboxQMPSocket(sandboxID string) string {
	return filepath.Join(sandboxRoot, sandboxID, extraMonitorSocketName)
}

// overrideQMPSocket applies the QMP-socket override rule shared by both
// ends of a migration: an empty socket or the role's well-known
// placeholder means "no explicit override", and the resolved
// sandbox-specific path wins. placeholder is migcontract.DefaultQMPSocket on the
// source and migcontract.DestDefaultQMPSocket on the dest; keeping the comparison
// in one function keeps the "empty or placeholder" contract from
// drifting between the two call sites.
func overrideQMPSocket(socket, placeholder, sandboxID string) string {
	if socket == "" || socket == placeholder {
		return sandboxQMPSocket(sandboxID)
	}
	return socket
}

// realProc is the production implementation of procFS.
type realProc struct{}

// sandboxNeedlePrefix is the literal every sandbox needle starts with.
// Anchoring the /proc scan on it makes the match one pass over a cmdline
// instead of one pass per sandbox: without the anchor, S sandboxes cost S
// walks of every process's cmdline.
var sandboxNeedlePrefix = []byte("sandbox-")

// initialCmdlineBufSize is the starting capacity of the /proc walk's reused
// cmdline read buffer. A QEMU cmdline runs a few KiB, so this holds the
// overwhelming majority without a reallocation.
const initialCmdlineBufSize = 8 * 1024

// maxCmdlineBytes caps one /proc/<pid>/cmdline read. Without it the doubling
// loop grows the reused buffer without bound on a pathological file. A real
// QEMU cmdline is a few KiB; 1 MiB matches the log-scanner caps elsewhere.
const maxCmdlineBytes = 1 << 20

// procWant is the per-sandbox match state built by PIDsForSandboxes.
type procWant struct {
	uuid []byte // wanted identifier, compared as a prefix of a scanned token
	best int    // lowest matching PID so far; 0 = none yet
	gen  int    // scan generation that last matched, 0 = never
}

// procWantSet is the wanted-sandbox index one /proc scan resolves against.
//
// A wanted uuid matches a scanned token exactly when it is a prefix of that
// token, and prefix equality is decided entirely by length: uuid U is a prefix
// of token T iff U equals T[:len(U)] and len(U) <= len(T). Indexing by that
// length turns each anchor's match from a walk over every wanted uuid into one
// map lookup per distinct identifier length present in the set. Real sandboxes
// all share one length, so the common case is a single lookup.
type procWantSet struct {
	byName  map[string]*procWant
	lengths []int // distinct wanted-identifier lengths, ascending
}

// newProcWantSet indexes uuids, skipping any that fail sandboxUUIDRe. Returns
// nil when nothing valid remains, so callers can bail out before touching
// /proc at all.
func newProcWantSet(uuids []string) *procWantSet {
	s := &procWantSet{byName: make(map[string]*procWant, len(uuids))}
	seenLen := make(map[int]struct{}, len(uuids))
	for _, uuid := range uuids {
		if !sandboxUUIDRe.MatchString(uuid) {
			slog.Warn("Skipping invalid sandbox identifier", "sandbox", uuid)
			continue
		}
		s.byName[uuid] = &procWant{uuid: []byte(uuid)}
		if _, dup := seenLen[len(uuid)]; !dup {
			seenLen[len(uuid)] = struct{}{}
			s.lengths = append(s.lengths, len(uuid))
		}
	}
	if len(s.byName) == 0 {
		return nil
	}
	slices.Sort(s.lengths)
	return s
}

// isSandboxIDByte reports whether c can appear in a sandbox identifier, i.e.
// whether it is inside the character class sandboxUUIDRe accepts after the
// first character. The first character is excluded so a token scan cannot
// swallow a leading '.' that the regex would have rejected, keeping the
// prefix comparison equivalent to matching the full "sandbox-"+uuid needle.
func isSandboxIDByte(c byte) bool {
	return c >= 'a' && c <= 'z' ||
		c >= 'A' && c <= 'Z' ||
		c >= '0' && c <= '9' ||
		c == '_' || c == '.' || c == '-'
}

// recordSandboxMatches finds every "sandbox-" anchor in raw (a raw
// /proc/<pid>/cmdline buffer) and records a match for each wanted uuid the
// following identifier token starts with, keeping the lowest PID. gen
// identifies this process's scan so the several anchors one QEMU cmdline
// carries for the same sandbox count once. Uuids matched by more than one
// process are appended to multi.
//
// Anchoring on the shared prefix makes this equivalent to testing every
// wanted uuid with a full cmdline substring search: a wanted uuid matches iff
// the identifier token right after an anchor starts with it, because
// sandboxUUIDRe admits no character that could split the token.
func recordSandboxMatches(raw []byte, wanted *procWantSet, pid, gen int, multi *[]string) {
	for off := 0; off < len(raw); {
		i := bytes.Index(raw[off:], sandboxNeedlePrefix)
		if i < 0 {
			return
		}
		start := off + i + len(sandboxNeedlePrefix)
		end := start
		for end < len(raw) && isSandboxIDByte(raw[end]) {
			end++
		}
		token := raw[start:end]
		// Every wanted uuid that prefixes the token is one of the token's
		// prefixes at a length the set actually holds, so probing those
		// lengths is equivalent to (and cheaper than) testing each uuid.
		for _, n := range wanted.lengths {
			if n > len(token) {
				break // lengths ascend; no shorter uuid can match either
			}
			uuid := string(token[:n])
			w, ok := wanted.byName[uuid]
			if !ok {
				continue
			}
			if w.gen == gen {
				continue // already counted for this process
			}
			w.gen = gen
			if w.best == 0 {
				w.best = pid
				continue
			}
			*multi = append(*multi, uuid)
			if pid < w.best {
				w.best = pid
			}
		}
		// Resume after the anchor, not after the token: '-' is not an
		// identifier character, so no anchor can start inside the token.
		off = start
	}
}

// PIDsForSandboxes locates the QEMU PID associated with each given sandbox
// UUID by scanning /proc/<pid>/cmdline for the literal substring
// "sandbox-<uuid>". The whole set is resolved in one pass over /proc so N
// sandboxes cost N cmdline reads rather than N scans of every process. This
// is a native scan rather than a `pgrep -f` shellout: no external binary, and
// the substring is matched literally against the raw NUL-separated cmdline so
// a `.` in the UUID cannot act as a regex wildcard and match unrelated
// processes. If several processes match a sandbox (e.g. helpers whose cmdline
// mentions the sandbox path), the lowest PID wins. UUIDs with no matching
// process are absent from the returned map; invalid identifiers are skipped.
func (realProc) PIDsForSandboxes(uuids []string) map[string]int {
	wanted := newProcWantSet(uuids)
	if wanted == nil {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		slog.Warn("Cannot read /proc; no sandbox PIDs resolvable", "error", err)
		return nil
	}
	var multi []string
	// gen is 1-based so 0 can mean "no process has matched this uuid yet".
	gen := 0
	// One read buffer for the whole walk. A cmdline is a few KiB and the walk
	// touches every PID on the node, so a fresh allocation per process is the
	// scan's dominant cost; reusing the buffer keeps it flat in memory. It only
	// grows, and only when a cmdline exceeds what the previous one left room
	// for, so a long-lived caller settles at the largest cmdline seen.
	var buf []byte
	for _, e := range entries {
		pid, perr := strconv.Atoi(e.Name())
		if perr != nil {
			continue // not a PID directory
		}
		// A read error means the process exited mid-scan or is unreadable; skip.
		raw, rerr := readProcCmdline(filepath.Join("/proc", e.Name(), "cmdline"), &buf)
		if rerr != nil {
			continue
		}
		gen++
		recordSandboxMatches(raw, wanted, pid, gen, &multi)
	}
	out := make(map[string]int, len(wanted.byName))
	for uuid, w := range wanted.byName {
		if w.best != 0 {
			out[uuid] = w.best
		}
	}
	if len(multi) > 0 {
		slices.Sort(multi)
		slog.Warn("multiple processes match sandboxes; using lowest PID", "sandboxes", multi)
	}
	return out
}

// NetnsHasIP returns true if the network namespace of pid has an interface
// configured with ip. It runs `nsenter -t <pid> -n ip -brief addr` in a
// short-lived child rather than setns(2) on a locked goroutine thread:
// the previous implementation burned one OS thread per call (locked,
// never unlocked, so Go had to spawn a replacement — unbounded thread
// growth proportional to resolve calls over the process lifetime).
func (realProc) NetnsHasIP(ctx context.Context, pid int, ip string) (bool, error) {
	target := net.ParseIP(ip)
	if target == nil {
		return false, fmt.Errorf("invalid IP %q", ip)
	}
	return netnsHasIPViaNsenter(ctx, pid, ip)
}

// readProcCmdline reads a /proc/<pid>/cmdline file into the caller-owned
// buffer, growing it only when the contents do not fit, and returns the
// populated prefix. The returned slice aliases buf and stays valid only until
// the next call, which is what lets one buffer serve a whole /proc walk.
//
// /proc files report a size of 0, so the read cannot be sized up front; it
// grows by doubling until the file is consumed. An empty file (a kernel thread
// or a zombie) is not an error: it returns an empty, non-nil-safe result the
// caller skips, matching what os.ReadFile reports for it.
func readProcCmdline(path string, buf *[]byte) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if cap(*buf) == 0 {
		*buf = make([]byte, 0, initialCmdlineBufSize)
	}
	b := (*buf)[:0]
	for {
		if len(b) >= maxCmdlineBytes {
			*buf = b[:0]
			return nil, fmt.Errorf("%s exceeds %d bytes", path, maxCmdlineBytes)
		}
		if len(b) == cap(b) {
			b = append(b, 0)[:len(b)]
		}
		n, err := f.Read(b[len(b):cap(b)])
		b = b[:len(b)+n]
		if err != nil {
			*buf = b
			if len(b) == 0 && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return b, nil
		}
	}
}

// netnsTimeout bounds one `nsenter ... ip addr` lookup. The command is
// external and local; without it a hung nsenter/ip child stalls sandbox
// resolution (and the whole migration) until the Job deadline with no error.
const netnsTimeout = 10 * time.Second

// netnsHasIPViaNsenter is the seam for tests: it reports whether pid's
// network namespace carries ip by running `nsenter -t <pid> -n ip addr`.
var netnsHasIPViaNsenter = func(ctx context.Context, pid int, ip string) (bool, error) {
	cctx, cancel := context.WithTimeout(ctx, netnsTimeout)
	defer cancel()
	out, err := exec.CommandContext(cctx, "nsenter", "-t", strconv.Itoa(pid), "-n", "ip", "-brief", "addr").Output()
	if err != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("nsenter -t %d -n ip addr: %w", pid, ctx.Err())
		}
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return false, fmt.Errorf("nsenter -t %d -n ip addr: timed out after %s: %w", pid, netnsTimeout, err)
		}
		return false, fmt.Errorf("nsenter -t %d -n ip addr: %w", pid, err)
	}
	// `ip -brief addr` prints one line per interface with space-separated
	// CIDR addresses. Match whole tokens (parsing CIDR) so 10.0.0.1 does
	// not match 10.0.0.10.
	for _, f := range strings.Fields(string(out)) {
		if strings.Contains(f, "/") {
			if a, err := netip.ParsePrefix(strings.TrimPrefix(f, "+")); err == nil && a.Addr().String() == ip {
				return true, nil
			}
			if parsedIP, _, err := net.ParseCIDR(f); err == nil && parsedIP.String() == ip {
				return true, nil
			}
		} else if f == ip {
			return true, nil
		}
	}
	// Fallback: substring on token boundaries already covered above; a
	// plain substring search would false-positive on 10.0.0.10 for 10.0.0.1.
	return false, nil
}

// In-cluster apiserver lookup paths and endpoint. These are package-level
// vars (not consts) so tests can redirect them at httptest servers and at
// temp-dir credentials. Production callers leave them at their defaults.
var (
	tokenPath     = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	caPath        = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	apiserverHost = ""
	apiserverPort = ""

	// Backoff durations slept by LookupPodIP between successive attempts: one
	// entry per retry, so the slice length is the retry budget (and no entry
	// can go unread). Var-not-const so tests can collapse them to ~ms.
	lookupBackoffs = []time.Duration{1 * time.Second, 2 * time.Second}
)

// resolveAPIServerHostPort returns the apiserver host:port. It prefers the
// package-level overrides (set by tests) and otherwise falls back to the
// standard $KUBERNETES_SERVICE_HOST / $KUBERNETES_SERVICE_PORT env vars
// injected by the kubelet into every in-cluster pod.
//
// The port is validated as a number here because it is concatenated into the
// request URL: a non-numeric value produces a "no such host" or TLS error
// from the HTTP client that names neither the variable nor its value.
func resolveAPIServerHostPort() (string, string, error) {
	host := apiserverHost
	if host == "" {
		host = os.Getenv("KUBERNETES_SERVICE_HOST")
	}
	port := apiserverPort
	if port == "" {
		port = os.Getenv("KUBERNETES_SERVICE_PORT")
	}
	if host == "" || port == "" {
		return "", "", fmt.Errorf("KUBERNETES_SERVICE_HOST/PORT not set; not running in-cluster?")
	}
	// Validate the host here, like the port below: it is concatenated
	// into the request URL via JoinHostPort, so whitespace, a slash, or a
	// scheme/userinfo fragment yields a downstream TLS/dial error that
	// names neither the variable nor its value.
	if strings.TrimSpace(host) != host || strings.ContainsAny(host, "/\\?#@ \t\r\n") {
		return "", "", fmt.Errorf("KUBERNETES_SERVICE_HOST %q is not a valid host", host)
	}
	pn, err := strconv.Atoi(port)
	if err != nil || pn < 1 || pn > 65535 {
		return "", "", fmt.Errorf("KUBERNETES_SERVICE_PORT %q is not a valid TCP port (1-65535)", port)
	}
	return host, port, nil
}

// podStatusResp is the minimal shape we decode from the apiserver Pod GET.
// We only care about status.podIP; everything else is intentionally ignored.
type podStatusResp struct {
	Status struct {
		PodIP string `json:"podIP"`
	} `json:"status"`
}

// inClusterAPIClient bundles what every direct apiserver caller needs:
// an HTTP client wired with the service-account CA bundle and a strict
// no-redirect policy, plus the bearer token to set per request.
type inClusterAPIClient struct {
	http  *http.Client
	token string
}

// sharedInClusterAPIClient memoizes the in-cluster client per (tokenPath,
// caPath) pair plus current token content. LookupPodIP and the pod-log
// fetches run per migration (and pod-log fetch retries for minutes);
// rebuilding on every call re-reads the SA token/CA files, re-parses the
// CA pool, and discards the Transport idle connections so every attempt
// pays a fresh TLS handshake. The CA bundle is static for a pod's life,
// but the projected token rotates in place, so the memo also re-reads
// the token file and rebuilds when its content changes; tests that
// repoint the paths key off the pair and get a fresh client.
var (
	cachedInClusterMu     sync.Mutex
	cachedInClusterClient *inClusterAPIClient
	cachedInClusterToken  string
	cachedInClusterCA     string
	// cachedInClusterTokenBytes is the token content the cached client was
	// built from. Projected SA tokens rotate in place (same path, ~1h
	// lifetime, kubelet rewrites the file), so keying the memo only on
	// (tokenPath, caPath) serves the revoked token until restart and every
	// apiserver call 401s. Re-reading and comparing content each reuse
	// keeps one client (one Transport) while noticing rotation; a cheap
	// read, not a TLS rebuild.
	cachedInClusterTokenBytes []byte
)

// sharedInClusterAPIClient returns the memoized client for the current
// tokenPath/caPath, building it on first use. Callers must not close idle
// connections on the shared client.
func sharedInClusterAPIClient() (*inClusterAPIClient, error) {
	cachedInClusterMu.Lock()
	defer cachedInClusterMu.Unlock()
	if cachedInClusterClient != nil && cachedInClusterToken == tokenPath && cachedInClusterCA == caPath {
		// Token may have rotated in place since the client was built.
		// A read error here is not fatal: serve the cached token rather
		// than failing a call the cached client could still complete
		// (kubelet swaps are atomic enough that a transient read miss
		// self-heals next call).
		if cur, rerr := os.ReadFile(tokenPath); rerr == nil && !bytes.Equal(bytes.TrimSpace(cur), cachedInClusterTokenBytes) {
			// Rotated: fall through to rebuild with the fresh token.
		} else {
			return cachedInClusterClient, nil
		}
	}
	// The next client replaces the cached one below (also on the rebuild
	// failure path, which nils the cache): close the replaced Transport's
	// idle connections so a rotation cannot leak one pooled connection
	// per rebuild for the life of this process. Callers holding the old
	// client are unaffected: in-flight requests keep their connections,
	// only idle ones are dropped.
	old := cachedInClusterClient
	client, err := newInClusterAPIClient()
	if old != nil {
		old.http.CloseIdleConnections()
	}
	if err != nil {
		cachedInClusterClient = nil
		cachedInClusterTokenBytes = nil
		return nil, err
	}
	cachedInClusterClient = client
	cachedInClusterToken = tokenPath
	cachedInClusterCA = caPath
	cachedInClusterTokenBytes = []byte(client.token)
	return client, nil
}

// newInClusterAPIClient builds the shared apiserver HTTP client: SA token +
// CA bundle from the service-account mount, TLS 1.2 minimum, and redirects
// refused so a crafted redirect can never divert the bearer token off-cluster.
func newInClusterAPIClient() (*inClusterAPIClient, error) {
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		return nil, fmt.Errorf("read service account token: %w", err)
	}
	caBytes, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read service account CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		return nil, fmt.Errorf("CA file %s did not contain any PEM certificates", caPath)
	}
	return &inClusterAPIClient{
		http: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				// Bound idle pooled connections: the shared client is
				// reused for the pod's whole life but migrations are
				// sporadic, so the zero IdleConnTimeout default would
				// pin the apiserver connection (fd + TLS state) forever
				// between migrations. 90s matches the loadgen transport
				// in internal/dashboard and is peer-safe (apiserver
				// keep-alives are minutes).
				IdleConnTimeout:     90 * time.Second,
				MaxIdleConns:        2,
				MaxIdleConnsPerHost: 2,
				TLSClientConfig: &tls.Config{
					RootCAs:    pool,
					MinVersion: tls.VersionTLS12,
				},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		token: strings.TrimSpace(string(tokenBytes)),
	}, nil
}

// LookupPodIP queries the in-cluster Kubernetes API for the given pod and
// returns its status.podIP. It uses the standard service-account token + CA
// bundle mounted at /var/run/secrets/kubernetes.io/serviceaccount and the
// apiserver endpoint from $KUBERNETES_SERVICE_HOST / $KUBERNETES_SERVICE_PORT.
//
// If the pod's status.podIP is empty (e.g. the pod is still being scheduled),
// LookupPodIP makes one attempt plus two retries, sleeping 1s then 2s
// between them. After the last empty response it returns a clear error.
//
// Any non-2xx response or transport error during a single attempt is treated
// as a transient failure and aborts the call immediately (no retry): the
// retry budget is reserved for the "Pod exists but has no IP yet" race.
func LookupPodIP(ctx context.Context, ns, name string) (string, error) {
	// NFC-canonicalize at the wire boundary: the URL path below is
	// percent-encoded verbatim, so an NFD spelling (e.g. a --pod-name
	// rendered before the orchestrator's NFC canonicalization existed)
	// addresses a different byte string than the apiserver's NFC object
	// name and 404s. Mirrors parsePodRef's return normalization.
	ns, name = norm.NFC.String(ns), norm.NFC.String(name)
	host, port, err := resolveAPIServerHostPort()
	if err != nil {
		return "", err
	}
	api, err := sharedInClusterAPIClient()
	if err != nil {
		return "", err
	}

	// Escape ns/name as single path segments: callers may pass values with
	// '/' (the orchestrator validation allowlist permits it for legitimate
	// path-like arg values), but here they must address one Pod resource,
	// not subresources like /log or /exec.
	endpoint := fmt.Sprintf("https://%s/api/v1/namespaces/%s/pods/%s",
		net.JoinHostPort(host, port), url.PathEscape(ns), url.PathEscape(name))

	// One attempt, then one retry per backoff entry.
	for i := 0; i <= len(lookupBackoffs); i++ {
		ip, err := lookupPodIPOnce(ctx, api.http, endpoint, api.token)
		if err != nil {
			return "", err
		}
		if ip != "" {
			return ip, nil
		}
		// Empty IP: sleep before the next attempt unless this was the last.
		if i < len(lookupBackoffs) {
			slog.Debug("Pod has no IP yet; will retry", "pod", ns+"/"+name, "attempt", i+1, "backoff_ms", logging.DurationMS(lookupBackoffs[i]))
			timer := time.NewTimer(lookupBackoffs[i])
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", fmt.Errorf("looking up pod %s/%s IP: %w", ns, name, ctx.Err())
			case <-timer.C:
			}
		}
	}
	return "", fmt.Errorf("pod %s/%s has no IP after retries", ns, name)
}

// lookupPodIPOnce performs a single GET against the apiserver and returns the
// pod's status.podIP (which may be empty if the pod is not yet scheduled).
func lookupPodIPOnce(ctx context.Context, client *http.Client, endpoint, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("apiserver GET %s: %w", endpoint, err)
	}
	// Drain briefly before close so the keep-alive connection can be
	// reused instead of torn down; bounded so a huge error body cannot
	// pin this lookup.
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		if cerr := resp.Body.Close(); cerr != nil {
			slog.Warn("Failed to close apiserver response body", "error", cerr)
		}
	}()

	if resp.StatusCode/100 != 2 {
		// Read a little of the body to surface a useful error. A read
		// failure must not mask the status: keep the status as the error
		// and name the read failure, so a truncated apiserver error body
		// (the common 404-before-pod-registered case) still reports why
		// its detail is missing instead of an empty suffix.
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if rerr != nil {
			return "", fmt.Errorf("apiserver returned %s (reading error body failed: %v)", resp.Status, rerr)
		}
		return "", fmt.Errorf("apiserver returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var ps podStatusResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ps); err != nil {
		return "", fmt.Errorf("decode pod response: %w", err)
	}
	return ps.Status.PodIP, nil
}
