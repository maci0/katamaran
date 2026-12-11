package migration

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/migcontract"
)

func TestParsePodRef(t *testing.T) {
	t.Parallel()

	ns, pod, err := parsePodRef("default/kata-demo")
	if err != nil {
		t.Fatalf("parsePodRef valid ref: %v", err)
	}
	if ns != "default" || pod != "kata-demo" {
		t.Fatalf("parsePodRef = %q/%q, want default/kata-demo", ns, pod)
	}

	for _, ref := range []string{"", "default", "/kata-demo", "default/"} {
		t.Run(ref, func(t *testing.T) {
			t.Parallel()
			if _, _, err := parsePodRef(ref); err == nil {
				t.Fatalf("parsePodRef(%q) succeeded, want error", ref)
			}
		})
	}
}

func TestScanPodLogMarkersFindsMarkers(t *testing.T) {
	t.Parallel()

	const token = "test-token"
	const vmMarker = "KATAMARAN_VMCONFIG_B64="
	const agentMarker = "KATAMARAN_AGENTCONFIG_B64="
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("Authorization header = %q, want Bearer %s", got, token)
		}
		_, _ = fmt.Fprintln(w, "ordinary log line")
		_, _ = fmt.Fprintf(w, "prefix %s%s\n", vmMarker, "vm-config")
		_, _ = fmt.Fprintf(w, "%s%s   \n", agentMarker, "agent-config")
	}))
	t.Cleanup(srv.Close)

	found, scanned, err := scanPodLogMarkers(context.Background(), srv.Client(), srv.URL, token, vmMarker, agentMarker)
	if err != nil {
		t.Fatalf("scanPodLogMarkers: %v", err)
	}
	if scanned == 0 {
		t.Fatal("scanPodLogMarkers scanned 0 bytes, want log body bytes counted")
	}
	if got := found[vmMarker]; got != "vm-config" {
		t.Fatalf("VMConfig marker = %q, want vm-config", got)
	}
	if got := found[agentMarker]; got != "agent-config" {
		t.Fatalf("AgentConfig marker = %q, want agent-config", got)
	}
}

// TestScanPodLogMarkersReturnsPromptlyOnHeldOpenStream pins the drain
// bound: once the primary marker arrives, scan returns even while the
// followed stream stays open (the drain-for-reuse copy must not block
// on a network read until the stream context expires).
func TestScanPodLogMarkersReturnsPromptlyOnHeldOpenStream(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "KATAMARAN_CMDLINE_B64=%s\n", base64.StdEncoding.EncodeToString([]byte("cmdline")))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	done := make(chan error, 1)
	go func() {
		_, _, err := scanPodLogMarkers(context.Background(), srv.Client(), srv.URL, "token", "KATAMARAN_CMDLINE_B64=", "KATAMARAN_VMCONFIG_B64=", "KATAMARAN_AGENTCONFIG_B64=")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("scanPodLogMarkers: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("scanPodLogMarkers blocked on held-open stream after primary marker")
	}
}

func TestScanPodLogMarkersReturnsHTTPError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	found, scanned, err := scanPodLogMarkers(context.Background(), srv.Client(), srv.URL, "token", "KATAMARAN_CMDLINE_B64=")
	if err == nil {
		t.Fatal("scanPodLogMarkers succeeded, want HTTP status error")
	}
	if !strings.Contains(err.Error(), "503") {
		t.Fatalf("scanPodLogMarkers error = %v, want status 503", err)
	}
	if found != nil || scanned != 0 {
		t.Fatalf("scanPodLogMarkers returned found=%v scanned=%d on HTTP error, want nil/0", found, scanned)
	}
}

func TestFetchCmdlineFromPodLogWritesDecodedCmdline(t *testing.T) {
	cmdline := []byte("/usr/bin/qemu-system-x86_64\x00-name\x00sandbox-demo")
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		assertPodLogRequest(t, r, "myns", "mypod")
		if got := r.URL.Query().Get("follow"); got != "true" {
			t.Errorf("follow query = %q, want true", got)
		}
		_, _ = fmt.Fprintf(w, "noise\nKATAMARAN_CMDLINE_B64=%s\n", base64.StdEncoding.EncodeToString(cmdline))
	})

	path, err := fetchCmdlineFromPodLog(context.Background(), "myns/mypod")
	if err != nil {
		t.Fatalf("fetchCmdlineFromPodLog: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read decoded cmdline: %v", err)
	}
	if !bytes.Equal(got, cmdline) {
		t.Fatalf("decoded cmdline = %q, want %q", got, cmdline)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat decoded cmdline: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("decoded cmdline mode = %v, want 0600", got)
	}
}

// TestFetchCmdlineFromPodLogStreamsLateMarker pins the followed-stream
// contract: a marker emitted AFTER the dest connected (source pod slow to
// start) must be delivered over the still-open stream instead of waiting
// for a reconnect.
func TestFetchCmdlineFromPodLogStreamsLateMarker(t *testing.T) {
	cmdline := []byte("/usr/bin/qemu-system-x86_64\x00-name\x00late-emitter")
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		assertPodLogRequest(t, r, "myns", "mypod")
		_, _ = fmt.Fprintln(w, "backfill without marker")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = fmt.Fprintf(w, "KATAMARAN_CMDLINE_B64=%s\n", base64.StdEncoding.EncodeToString(cmdline))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done() // hold the followed stream open after the marker
	})

	path, err := fetchCmdlineFromPodLog(context.Background(), "myns/mypod")
	if err != nil {
		t.Fatalf("fetchCmdlineFromPodLog: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read decoded cmdline: %v", err)
	}
	if !bytes.Equal(got, cmdline) {
		t.Fatalf("decoded cmdline = %q, want %q", got, cmdline)
	}
}

// TestFetchCmdlineFromPodLogAbortsOnCancelledContext pins the stall bound:
// a followed stream that never delivers the marker must not outlive the
// caller's context.
func TestFetchCmdlineFromPodLogAbortsOnCancelledContext(t *testing.T) {
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		assertPodLogRequest(t, r, "myns", "mypod")
		_, _ = fmt.Fprintln(w, "noise, no marker ever")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done() // hold the stream open until the fetch gives up
	})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	path, err := fetchCmdlineFromPodLog(ctx, "myns/mypod")
	if err == nil {
		_ = os.Remove(path)
		t.Fatal("fetchCmdlineFromPodLog succeeded, want timeout error")
	}
	if !strings.Contains(err.Error(), "did not emit") {
		t.Fatalf("error = %v, want did-not-emit timeout error", err)
	}
}

func TestFetchVMConfigFromPodLogReadsMarkers(t *testing.T) {
	vmConfig := []byte(`{"HypervisorType":"qemu"}`)
	agentConfig := []byte(`{"Debug":true}`)
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		assertPodLogRequest(t, r, "myns", "mypod")
		_, _ = fmt.Fprintf(w, "KATAMARAN_AGENTCONFIG_B64=%s\n", base64.StdEncoding.EncodeToString(agentConfig))
		_, _ = fmt.Fprintf(w, "KATAMARAN_VMCONFIG_B64=%s\n", base64.StdEncoding.EncodeToString(vmConfig))
	})

	gotVMConfig, gotAgentConfig := fetchVMConfigFromPodLog(context.Background(), "myns/mypod")
	if !bytes.Equal(gotVMConfig, vmConfig) {
		t.Fatalf("VMConfig = %s, want %s", gotVMConfig, vmConfig)
	}
	if !bytes.Equal(gotAgentConfig, agentConfig) {
		t.Fatalf("AgentConfig = %s, want %s", gotAgentConfig, agentConfig)
	}
}

func assertPodLogRequest(t *testing.T, r *http.Request, ns, pod string) {
	t.Helper()

	if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
		t.Errorf("Authorization header = %q, want Bearer test-token", got)
	}
	if got, want := r.URL.Path, "/api/v1/namespaces/"+ns+"/pods/"+pod+"/log"; got != want {
		t.Errorf("URL path = %q, want %q", got, want)
	}
	if got := r.URL.Query().Get("container"); got != "katamaran" {
		t.Errorf("container query = %q, want katamaran", got)
	}
}

// resetPodLogVMConfig clears the harvested-marker cache under its lock
// and registers a locked cleanup.
func resetPodLogVMConfig(t *testing.T) {
	t.Helper()
	podLogVMConfig.mu.Lock()
	podLogVMConfig.ref, podLogVMConfig.vmConfig, podLogVMConfig.agentConfig = "", nil, nil
	podLogVMConfig.mu.Unlock()
	t.Cleanup(func() {
		podLogVMConfig.mu.Lock()
		podLogVMConfig.ref, podLogVMConfig.vmConfig, podLogVMConfig.agentConfig = "", nil, nil
		podLogVMConfig.mu.Unlock()
	})
}

// Concurrent harvest/reuse must not tear the (ref, vmConfig) pair: every
// reader that hits on ref must get the vmConfig published with that ref.
func TestPodLogVMConfigConcurrentHarvestAndReuse(t *testing.T) {
	resetPodLogVMConfig(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			markers := map[string]string{
				migcontract.VMConfigB64Marker:    base64.StdEncoding.EncodeToString([]byte("vm")),
				migcontract.AgentConfigB64Marker: base64.StdEncoding.EncodeToString([]byte("ag")),
			}
			for range 500 {
				setPodLogVMConfig("ns/pod", markers)
			}
		}()
		go func() {
			defer wg.Done()
			for range 500 {
				vm, ag := cachedPodLogVMConfig("ns/pod")
				if vm != nil && (string(vm) != "vm" || string(ag) != "ag") {
					t.Errorf("torn cache pair: vm=%q agent=%q", vm, ag)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestFetchCmdlineFromPodLogCachesVMConfigMarkers(t *testing.T) {
	resetPodLogVMConfig(t)

	cmdline := []byte("/usr/bin/qemu\x00-name\x00sb")
	vmConfig := []byte(`{"HypervisorType":"qemu"}`)
	agentConfig := []byte(`{"Debug":true}`)
	requests := 0
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		assertPodLogRequest(t, r, "myns", "mypod")
		requests++
		_, _ = fmt.Fprintf(w, "KATAMARAN_CMDLINE_B64=%s\n", base64.StdEncoding.EncodeToString(cmdline))
		_, _ = fmt.Fprintf(w, "KATAMARAN_VMCONFIG_B64=%s\n", base64.StdEncoding.EncodeToString(vmConfig))
		_, _ = fmt.Fprintf(w, "KATAMARAN_AGENTCONFIG_B64=%s\n", base64.StdEncoding.EncodeToString(agentConfig))
	})

	path, err := fetchCmdlineFromPodLog(context.Background(), "myns/mypod")
	if err != nil {
		t.Fatalf("fetchCmdlineFromPodLog: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })

	gotVM, gotAgent := fetchVMConfigFromPodLog(context.Background(), "myns/mypod")
	if !bytes.Equal(gotVM, vmConfig) {
		t.Fatalf("cached VMConfig = %s, want %s", gotVM, vmConfig)
	}
	if !bytes.Equal(gotAgent, agentConfig) {
		t.Fatalf("cached AgentConfig = %s, want %s", gotAgent, agentConfig)
	}
	if requests != 1 {
		t.Fatalf("pod-log requests = %d, want 1 (no second full-log transfer)", requests)
	}
}

// The harvest cache is keyed on the source pod ref: a fetch for a
// different pod must not be served the first pod's VMConfig, it must
// take the one-shot path against its own pod log.
func TestFetchVMConfigFromPodLogCacheMissOnDifferentRef(t *testing.T) {
	resetPodLogVMConfig(t)
	podLogVMConfig.mu.Lock()
	podLogVMConfig.ref, podLogVMConfig.vmConfig, podLogVMConfig.agentConfig = "myns/first-pod",
		[]byte(`{"HypervisorType":"first"}`), []byte(`{"Debug":false}`)
	podLogVMConfig.mu.Unlock()

	otherVM := []byte(`{"HypervisorType":"other"}`)
	requests := 0
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		assertPodLogRequest(t, r, "myns", "other-pod")
		requests++
		_, _ = fmt.Fprintf(w, "KATAMARAN_VMCONFIG_B64=%s\n", base64.StdEncoding.EncodeToString(otherVM))
	})

	gotVM, _ := fetchVMConfigFromPodLog(context.Background(), "myns/other-pod")
	if !bytes.Equal(gotVM, otherVM) {
		t.Fatalf("VMConfig = %s, want %s (cached value from first-pod must not leak)", gotVM, otherVM)
	}
	if requests != 1 {
		t.Fatalf("pod-log requests = %d, want 1 (cache miss must fetch)", requests)
	}
}
