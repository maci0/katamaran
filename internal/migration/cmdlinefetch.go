package migration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"github.com/maci0/katamaran/internal/migcontract"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"
)

const maxPodLogLineSize = 8 * 1024 * 1024

// maxPodLogScanBytes bounds how much log data we will fetch/scan looking for
// migration markers. The markers are emitted near source-job startup and are
// capped individually by maxMarkerB64Size, so scanning beyond this is wasted
// I/O on chatty pods.
const maxPodLogScanBytes = 16 * 1024 * 1024

// maxMarkerB64Size caps the base64 payload accepted from a single marker
// line before we attempt to allocate the decoded buffer. 6 MiB of base64
// decodes to ~4.5 MiB, a comfortable headroom over real cmdline /
// VMConfig payloads while preventing a malicious or runaway pod log from
// driving an unbounded allocation.
const maxMarkerB64Size = 6 * 1024 * 1024

// cmdlineStreamTTL bounds how long one followed pod-log stream is trusted.
// A kubelet/apiserver hiccup can leave a stream silently stalled; closing
// and redialing guarantees forward progress (same design as the
// orchestrator's tailProgress). Each redial re-scans at most
// maxPodLogScanBytes of backfill, so worst-case cost stays bounded by the
// same cap as a one-shot fetch.
const cmdlineStreamTTL = time.Minute

// cmdlineFetchTimeout bounds fetchCmdlineFromPodLog end to end: the source
// pod may not have started when the dest comes up.
const cmdlineFetchTimeout = 5 * time.Minute

// vmConfigFetchTimeout bounds the one-shot fetchVMConfigFromPodLog scan.
// Sibling fetchCmdlineFromPodLog bounds its followed stream by
// cmdlineStreamTTL; the one-shot path previously inherited only the
// caller's ctx, so a stalled apiserver/kubelet proxy hung writeMigrationMeta
// (and RunDestination) until the Job deadline with no error. One minute
// matches cmdlineStreamTTL: the marker burst is at source startup, already
// long past by meta-write time, so one bounded scan suffices.
const vmConfigFetchTimeout = cmdlineStreamTTL

// cmdlineFetchRetryInterval is the pause between followed-stream attempts
// in fetchCmdlineFromPodLog (pod not up yet, stream ended marker-less, or
// cmdlineStreamTTL expired on a stalled stream).
const cmdlineFetchRetryInterval = 2 * time.Second

// The marker prefixes scanned from source pod logs below are the exported
// constants in internal/migcontract, shared with the emitters and the orchestrator's
// scrapers so the spellings cannot drift.

// podLogVMConfig holds the VMConfig markers harvested alongside the
// cmdline in the same followed stream, so writeMigrationMeta reuses this
// scan instead of re-transferring the whole source log, keyed on the
// normalized source pod ref they were harvested from. The key is not
// decoration: a dest process serving a different source pod must miss
// here, not inherit the previous pod's VMConfig. The single slot is
// enough: harvest and meta-write are sequential in one migration.
var podLogVMConfig struct {
	mu          sync.Mutex
	ref         string
	vmConfig    []byte
	agentConfig []byte
}

// setPodLogVMConfig publishes harvested markers atomically: harvest and
// meta-write run in the same migration, but a concurrent caller must never
// observe a torn (ref, vmConfig) pair — that would serve one pod's
// VMConfig to another.
func setPodLogVMConfig(ref string, markers map[string]string) {
	vmConfig, agentConfig := decodePodLogVMConfigMarkers(markers)
	podLogVMConfig.mu.Lock()
	podLogVMConfig.ref = ref
	podLogVMConfig.vmConfig = vmConfig
	podLogVMConfig.agentConfig = agentConfig
	podLogVMConfig.mu.Unlock()
}

// cachedPodLogVMConfig returns the harvested pair for ref, or nil, nil on
// a miss, under the same lock the publisher holds.
func cachedPodLogVMConfig(ref string) (vmConfig, agentConfig []byte) {
	podLogVMConfig.mu.Lock()
	defer podLogVMConfig.mu.Unlock()
	if podLogVMConfig.ref == ref && podLogVMConfig.vmConfig != nil {
		return podLogVMConfig.vmConfig, podLogVMConfig.agentConfig
	}
	return nil, nil
}

// decodePodLogVMConfigMarkers decodes VMConfig/AgentConfig markers from a
// scan result. Oversize or malformed markers decode to nil (best-effort).
func decodePodLogVMConfigMarkers(markers map[string]string) (vmConfig, agentConfig []byte) {
	decode := func(name, b64 string) []byte {
		if b64 == "" {
			return nil
		}
		if len(b64) > maxMarkerB64Size {
			slog.Warn(name+" marker exceeds max size; ignoring", "size", len(b64), "max", maxMarkerB64Size)
			return nil
		}
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			slog.Warn("Failed to decode "+name+" marker from pod log", "error", err)
			return nil
		}
		return decoded
	}
	return decode("VMConfig", markers[migcontract.VMConfigB64Marker]), decode("AgentConfig", markers[migcontract.AgentConfigB64Marker])
}

// podLogClient bundles the apiserver pod-log fetch parameters: the
// authenticated HTTP client, the resolved log URL, the bearer token,
// and the parsed <namespace, pod> tuple. Two URL/client pairs are
// exposed: endpoint/client for one-shot fetches (bounded by the shared
// client's overall Timeout) and followEndpoint/followClient for
// long-lived followed streams, where the per-attempt context, not a
// fixed client deadline, must bound the transfer.
type podLogClient struct {
	client         *http.Client
	endpoint       string
	followClient   *http.Client
	followEndpoint string
	token          string
	ns             string
	pod            string
}

// newPodLogClient builds authenticated HTTP clients and the apiserver
// pod-log URLs for the given <ns>/<pod> ref. Reuses the shared in-cluster
// client plumbing (SA token + CA bundle + no-redirect policy) from
// podresolve.go so every apiserver-driven fetch stays consistent.
func newPodLogClient(ref string) (*podLogClient, error) {
	ns, pod, err := parsePodRef(ref)
	if err != nil {
		return nil, err
	}
	host, port, err := resolveAPIServerHostPort()
	if err != nil {
		return nil, err
	}
	api, err := sharedInClusterAPIClient()
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("container", "katamaran")
	q.Set("limitBytes", fmt.Sprint(maxPodLogScanBytes))
	base := fmt.Sprintf("https://%s/api/v1/namespaces/%s/pods/%s/log?",
		net.JoinHostPort(host, port), url.PathEscape(ns), url.PathEscape(pod))
	endpoint := base + q.Encode()
	// followClient drops the 10s http.Client.Timeout (which also caps
	// body reads): a followed stream is open-ended by design and is
	// bounded per attempt by cmdlineStreamTTL instead.
	followClient := *api.http
	followClient.Timeout = 0
	q.Set("follow", "true")
	return &podLogClient{
		client:         api.http,
		endpoint:       endpoint,
		followClient:   &followClient,
		followEndpoint: base + q.Encode(),
		token:          api.token,
		ns:             ns,
		pod:            pod,
	}, nil
}

// fetchCmdlineFromPodLog retrieves the source QEMU cmdline that the
// source binary stamped on its own pod log as a
// `KATAMARAN_CMDLINE_B64=<base64>` line. ref is `<namespace>/<podname>`.
// Returns the path of a local file containing the decoded bytes: the
// caller (dest's spawnReplayedQEMU) treats it the same as the legacy
// --replay-cmdline path.
//
// Why pod-log instead of a stager pod with hostPath:
//
//   - Eliminates the SPDY exec dance (read source pod -> create
//     stager on dest node -> write file -> delete stager). That flow
//     ran in a goroutine inside katamaran-mgr; if mgr restarted
//     mid-flight the goroutine died and the dest job had no cmdline
//     to replay.
//   - Reduces RBAC: the dest job's SA needs only `pods/log get`. No
//     pods/exec, no Pod create/delete on the controller.
//   - Source pod log lifetime is bounded by the source Job's TTL
//     (3600s in templates/job-source.yaml), which always outlives a
//     single migration.
//
// The fetch retries up to a 5-minute deadline because the source pod
// may not have started by the time the dest is up.
//
// Each followed stream also harvests the VMConfig/AgentConfig markers
// the source emits right after the cmdline marker (same startup burst),
// cached in podLogVMConfig for writeMigrationMeta. That saves a second
// full pod-log transfer (up to maxPodLogScanBytes) later at meta-write
// time. The scan returns as soon as the cmdline arrives, so markers
// sharing its log batch are captured; markers emitted later are missed
// here and fetchVMConfigFromPodLog's one-shot fallback still applies.
func fetchCmdlineFromPodLog(ctx context.Context, ref string) (string, error) {
	pc, err := newPodLogClient(ref)
	if err != nil {
		return "", err
	}

	deadline, cancel := context.WithTimeout(ctx, cmdlineFetchTimeout)
	defer cancel()

	slog.Info("Fetching source QEMU cmdline from pod log", "endpoint", pc.endpoint, "marker", migcontract.CmdlineB64Marker)
	timeoutErr := func(lastErr error) error {
		if lastErr != nil {
			return fmt.Errorf("source pod %s/%s did not emit %s within timeout: %w", pc.ns, pc.pod, migcontract.CmdlineB64Marker, lastErr)
		}
		return fmt.Errorf("source pod %s/%s did not emit %s within timeout", pc.ns, pc.pod, migcontract.CmdlineB64Marker)
	}
	var lastFetchErr error
	for attempt := 1; ; attempt++ {
		select {
		case <-deadline.Done():
			return "", timeoutErr(lastFetchErr)
		default:
		}
		// Consume the log as ONE followed stream instead of re-fetching
		// the whole log every tick: at a 2s cadence with a 16 MiB cap,
		// polling re-transfers up to ~150 x 16 MiB (~2.4 GB) through the
		// apiserver-to-kubelet proxy over the 5-minute deadline and sets
		// up a fresh HTTP request per tick. With Follow=true the backfill
		// is delivered once, then each marker line arrives exactly once
		// as the source emits it. cmdlineStreamTTL closes silently
		// stalled streams; the reconnect's backfill rescans at most
		// maxPodLogScanBytes, so worst-case cost per attempt equals one
		// legacy poll.
		streamCtx, cancelStream := context.WithTimeout(deadline, cmdlineStreamTTL)
		markers, bytesScanned, err := scanPodLogMarkers(streamCtx, pc.followClient, pc.followEndpoint, pc.token, migcontract.CmdlineB64Marker, migcontract.VMConfigB64Marker, migcontract.AgentConfigB64Marker)
		cancelStream()
		if err != nil {
			lastFetchErr = err
			logPodLogRetry("pod-log fetch attempt failed", attempt, "error", err)
		} else if b64 := markers[migcontract.CmdlineB64Marker]; b64 != "" {
			if len(b64) > maxMarkerB64Size {
				return "", fmt.Errorf("KATAMARAN_CMDLINE_B64 marker too large: %d bytes (max %d)", len(b64), maxMarkerB64Size)
			}
			decoded, derr := base64.StdEncoding.DecodeString(b64)
			if derr != nil {
				return "", fmt.Errorf("decode KATAMARAN_CMDLINE_B64: %w", derr)
			}
			setPodLogVMConfig(pc.ns+"/"+pc.pod, markers)
			slog.Info("Decoded source QEMU cmdline from pod log", "attempt", attempt, "bytes", len(decoded))
			return writeCmdlineTempFile(decoded)
		} else {
			logPodLogRetry("pod-log fetch returned no marker yet", attempt, "bytes_scanned", bytesScanned)
		}
		// Retry after a short pause. Either the pod isn't up yet (404),
		// the stream ended without the marker (limitBytes exhausted), or
		// cmdlineStreamTTL expired on a stalled stream.
		timer := time.NewTimer(cmdlineFetchRetryInterval)
		select {
		case <-deadline.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return "", timeoutErr(lastFetchErr)
		case <-timer.C:
		}
	}
}

// podLogRetryLogEvery is the Warn cadence for the repeated pod-log fetch
// attempts: warn on the first attempt and every Nth one after it, Debug for
// the rest, so a long fetch loop cannot flood the log while its first failure
// still surfaces.
const podLogRetryLogEvery = 15

func logPodLogRetry(message string, attempt int, attrs ...any) {
	attrs = append([]any{"attempt", attempt}, attrs...)
	if attempt == 1 || attempt%podLogRetryLogEvery == 0 {
		slog.Warn(message, attrs...)
		return
	}
	slog.Debug(message, attrs...)
}

// fetchVMConfigFromPodLog retrieves the VMConfig emitted by the source
// binary as KATAMARAN_VMCONFIG_B64 and KATAMARAN_AGENTCONFIG_B64 markers.
// Returns nil slices if not found (best-effort, non-fatal).
func fetchVMConfigFromPodLog(ctx context.Context, ref string) (vmConfig, agentConfig []byte) {
	// Reuse markers harvested by fetchCmdlineFromPodLog's followed stream
	// only for the same source pod: re-reading lines already scanned is
	// wasted network + apiserver proxy I/O, but markers harvested from a
	// different pod describe a different VM and must never be served
	// here. parsePodRef failure falls through: newPodLogClient below
	// re-validates and reports it.
	if ns, pod, perr := parsePodRef(ref); perr == nil {
		if vmConfig, agentConfig := cachedPodLogVMConfig(ns + "/" + pod); vmConfig != nil {
			return vmConfig, agentConfig
		}
	}
	pc, err := newPodLogClient(ref)
	if err != nil {
		slog.Warn("Cannot build pod-log client for VMConfig fetch", "ref", ref, "error", err)
		return nil, nil
	}
	// Bound the scan like fetchCmdlineFromPodLog bounds its stream: a
	// caller ctx with no deadline (tests, future callers) must not hang
	// writeMigrationMeta on a stalled proxy until the Job deadline. A
	// sooner caller deadline wins via WithTimeout semantics.
	ctx, cancel := context.WithTimeout(ctx, vmConfigFetchTimeout)
	defer cancel()

	// A fetch error does not discard markers the scan did recover; decode()
	// below turns each absent or malformed marker into a nil slice.
	markers, _, err := scanPodLogMarkers(ctx, pc.client, pc.endpoint, pc.token, migcontract.VMConfigB64Marker, migcontract.AgentConfigB64Marker)
	if err != nil {
		slog.Warn("Failed to fetch source pod log for VMConfig", "ref", ref, "error", err)
	}

	return decodePodLogVMConfigMarkers(markers)
}

// parsePodRef splits "<ns>/<name>" into its components and rejects
// values whose namespace is not a DNS-1123 label or whose pod name is
// not a DNS-1123 subdomain (dots allowed, matching Kubernetes naming).
// The DNS check is defense-in-depth: callers ultimately pass the pieces
// to url.PathEscape before the request hits the apiserver, but a strict
// up-front check keeps clearly bogus references (whitespace, control
// characters, path traversal) from reaching that boundary at all.
func parsePodRef(ref string) (string, string, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid pod ref %q (expected <namespace>/<name>)", ref)
	}
	ns, pod := parts[0], parts[1]
	if !migcontract.ValidateDNSLabel(ns) {
		return "", "", fmt.Errorf("invalid pod ref %q: namespace must be a DNS-1123 label", ref)
	}
	if !migcontract.ValidateDNSSubdomain(pod) {
		return "", "", fmt.Errorf("invalid pod ref %q: pod name must be a DNS-1123 subdomain", ref)
	}
	return norm.NFC.String(ns), norm.NFC.String(pod), nil
}

// scanPodLogMarkers fetches the pod's log via the apiserver and scans it
// line-by-line for marker values. The endpoint decides one-shot vs
// followed-stream semantics; callers pass a context that bounds each
// attempt either way. Non-2xx responses are surfaced as errors so callers
// can retry.
func scanPodLogMarkers(ctx context.Context, client *http.Client, endpoint, token string, markers ...string) (map[string]string, int64, error) {
	found := make(map[string]string, len(markers))
	if len(markers) == 0 {
		return found, 0, nil
	}
	type markerSpec struct {
		text  string
		bytes []byte
	}
	specs := make([]markerSpec, 0, len(markers))
	for _, marker := range markers {
		if marker == "" {
			continue
		}
		specs = append(specs, markerSpec{text: marker, bytes: []byte(marker)})
	}
	if len(specs) == 0 {
		return found, 0, nil
	}

	// The request context is cancelled on return, before the body is
	// closed: on a followed stream the body stays open after the
	// primary marker arrives (the early return below), so the
	// drain-for-reuse copy would otherwise block on a network read
	// until cmdlineStreamTTL expires the caller's stream context.
	// Cancelling aborts that read; on a one-shot fetch the body is
	// already at EOF and the cancel is a no-op.
	reqCtx, cancelReq := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		cancelReq()
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	// apiserver's pod-log endpoint returns 406 for `Accept: text/plain`;
	// it picks the encoding itself, so leave the header off (Go's
	// default `*/*` works for both wget and our client).
	resp, err := client.Do(req)
	if err != nil {
		cancelReq()
		return nil, 0, err
	}
	defer func() {
		cancelReq()
		if _, derr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); derr != nil {
			slog.Warn("Failed to drain pod log response body", "error", derr)
		}
		if cerr := resp.Body.Close(); cerr != nil {
			slog.Warn("Failed to close pod log response body", "error", cerr)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("apiserver returned %d for %s", resp.StatusCode, endpoint)
	}

	limited := &io.LimitedReader{R: resp.Body, N: maxPodLogScanBytes + 1}
	var bytesScanned int64
	// The cmdline marker is primary on the followed-stream path: later
	// VMConfig markers are opportunistic harvest only. Once the primary
	// arrives, drain only complete lines already buffered from the same
	// read chunk (the source emits all markers in one startup burst);
	// waiting for more network data would hang streams that never emit
	// them. Missed markers fall back to fetchVMConfigFromPodLog's fetch.
	primaryIsCmdline := specs[0].text == migcontract.CmdlineB64Marker
	br := bufio.NewReaderSize(limited, 64*1024)
	var lineBuf []byte
	for {
		if _, primaryFound := found[specs[0].text]; primaryIsCmdline && primaryFound {
			buffered := br.Buffered()
			if buffered == 0 {
				return found, bytesScanned, nil
			}
			peek, _ := br.Peek(buffered)
			if !bytes.Contains(peek, []byte{'\n'}) {
				return found, bytesScanned, nil
			}
		}
		lineBuf = lineBuf[:0]
		var readErr error
		for {
			frag, ferr := br.ReadSlice('\n')
			lineBuf = append(lineBuf, frag...)
			if len(lineBuf) > maxPodLogLineSize {
				return found, bytesScanned, fmt.Errorf("scan response: pod log line exceeds %d bytes", maxPodLogLineSize)
			}
			if ferr == bufio.ErrBufferFull {
				continue
			}
			readErr = ferr
			break
		}
		if len(lineBuf) > 0 {
			bytesScanned += int64(len(lineBuf))
			if bytesScanned > maxPodLogScanBytes {
				return found, bytesScanned, fmt.Errorf("pod log scan exceeded %d bytes", maxPodLogScanBytes)
			}
			line := bytes.TrimSuffix(lineBuf, []byte{'\n'})
			for _, spec := range specs {
				if _, ok := found[spec.text]; ok {
					continue
				}
				if i := bytes.Index(line, spec.bytes); i >= 0 {
					found[spec.text] = strings.TrimSpace(string(line[i+len(spec.bytes):]))
					if len(found) == len(specs) {
						return found, bytesScanned, nil
					}
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return found, bytesScanned, fmt.Errorf("scan response: %w", readErr)
		}
	}
	if limited.N == 0 {
		return found, bytesScanned, fmt.Errorf("pod log scan exceeded %d bytes", maxPodLogScanBytes)
	}
	return found, bytesScanned, nil
}

// writeCmdlineTempFile materializes the decoded cmdline at a unique per-call
// path under /tmp/katamaran-cmdlines so the existing file-based replay path
// can read it. The directory is a hostPath shared by every katamaran-{source,dest}
// job pod on the node, so a predictable filename combined with the directory's
// shared lifetime would expose us to symlink/TOCTOU pre-creation by a
// coresident pod. os.CreateTemp uses O_EXCL|O_CREATE which fails on existing
// symlinks and gives each invocation its own random name.
func writeCmdlineTempFile(data []byte) (string, error) {
	dir := migcontract.CmdlineHostDir
	// 0o700: keep the directory unreadable to other UIDs sharing /tmp.
	// The decoded cmdline can include hostPath or socket addresses worth
	// hiding from coresident workloads; the file mode is also 0o600.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, "cmdline-from-podlog-*.txt")
	if err != nil {
		return "", fmt.Errorf("create temp cmdline file under %s: %w", dir, err)
	}
	path := f.Name()
	// CreateTemp opens with mode 0o600 on Unix, but be explicit so a future
	// stdlib change can't silently weaken the mode.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("chmod %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close %s: %w", path, err)
	}
	return path, nil
}
