package qmp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/qmptest"
)

func TestNewClient_FullHandshake(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	if c.conn == nil {
		t.Fatal("expected non-nil connection")
	}
}

func TestNewClient_NoGreeting(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		// No greeting sent: the client should time out on greeting read and proceed.
		buf := make([]byte, 4096)
		conn.Read(buf)
		conn.Write([]byte(`{"return":{}}` + "\n"))
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient with no greeting: %v", err)
	}
	defer c.Close()
}

func TestNewClient_CapabilityRejected(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		conn.Write([]byte(`{"QMP":{}}` + "\n"))
		buf := make([]byte, 4096)
		conn.Read(buf)
		conn.Write([]byte(`{"error":{"class":"GenericError","desc":"caps rejected"}}` + "\n"))
	})

	ctx := context.Background()
	_, err := NewClient(ctx, sock)
	if err == nil {
		t.Fatal("expected error for rejected capabilities")
	}
	if !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("expected 'rejected' in error, got: %v", err)
	}
}

func TestNewClient_BadSocket(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, err := NewClient(ctx, "/nonexistent/qmp.sock")
	if err == nil {
		t.Fatal("expected error for nonexistent socket")
	}
}

func TestNewClient_ContextCancelled(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		// Block until client disconnects, never sending greeting.
		io.Copy(io.Discard, conn)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	// The context must abort the handshake, not merely fail it later: the
	// per-step deadlines alone would take greetingTimeout+dialTimeout to
	// surface an error, so anything close to those bounds means the
	// connection was never torn down on cancellation.
	start := time.Now()
	_, err := NewClient(ctx, sock)
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("NewClient took %v to fail a context cancelled after 100ms: "+
			"the cancellation did not close the connection", elapsed)
	}
}

func TestExecute_Success(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		conn.Read(buf)
		conn.Write([]byte(`{"return":{"status":"completed"}}` + "\n"))
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	raw, err := c.Execute(ctx, "query-migrate", nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	var result MigrateInfo
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if result.Status != "completed" {
		t.Fatalf("expected status=completed, got %s", result.Status)
	}
}

func TestExecute_WithArgs(t *testing.T) {
	t.Parallel()
	receivedCh := make(chan []byte, 1)

	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		n, _ := conn.Read(buf)
		data := make([]byte, n)
		copy(data, buf[:n])
		receivedCh <- data
		conn.Write([]byte(`{"return":{}}` + "\n"))
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	_, err = c.Execute(ctx, "migrate", MigrateArgs{URI: "tcp:10.0.0.1:4444"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	received := <-receivedCh
	var req struct {
		Execute   string          `json:"execute"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(received, &req); err != nil {
		t.Fatalf("unmarshal request: %v; raw=%s", err, string(received))
	}
	if req.Execute != "migrate" {
		t.Fatalf("execute = %q, want %q", req.Execute, "migrate")
	}
	var args MigrateArgs
	if err := json.Unmarshal(req.Arguments, &args); err != nil {
		t.Fatalf("unmarshal arguments: %v; raw=%s", err, string(req.Arguments))
	}
	if args.URI != "tcp:10.0.0.1:4444" {
		t.Fatalf("uri = %q, want %q", args.URI, "tcp:10.0.0.1:4444")
	}
}

func TestExecute_QMPError(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		conn.Read(buf)
		conn.Write([]byte(`{"error":{"class":"GenericError","desc":"device not found"}}` + "\n"))
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	_, err = c.Execute(ctx, "drive-mirror", nil)
	if err == nil {
		t.Fatal("expected QMP error")
	}
	if !strings.Contains(err.Error(), "device not found") {
		t.Fatalf("expected 'device not found' in error, got: %v", err)
	}
}

func TestExecute_EmptyCommand(t *testing.T) {
	t.Parallel()
	c := &Client{}
	_, err := c.Execute(context.Background(), "", nil)
	if err == nil || !strings.Contains(err.Error(), "QMP command is required") {
		t.Fatalf("Execute error = %v, want empty command validation", err)
	}
}

func TestExecute_BuffersEvents(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		conn.Read(buf)
		// Send an event before the response.
		conn.Write([]byte(`{"event":"STOP"}` + "\n"))
		conn.Write([]byte(`{"return":{}}` + "\n"))
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	_, err = c.Execute(ctx, "query-migrate", nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	c.mu.Lock()
	eventCount := len(c.events)
	var firstEvent string
	if eventCount > 0 {
		firstEvent = c.events[0].Event
	}
	c.mu.Unlock()

	if eventCount != 1 {
		t.Fatalf("expected 1 buffered event, got %d", eventCount)
	}
	if firstEvent != "STOP" {
		t.Fatalf("expected buffered event STOP, got %q", firstEvent)
	}
}

func TestExecute_ClosedConnection(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.Close()

	_, err = c.Execute(ctx, "query-migrate", nil)
	if err == nil {
		t.Fatal("expected error on closed connection")
	}
	if !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected 'closed' in error, got: %v", err)
	}
}

func TestExecute_ContextCancelled(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		conn.Read(buf)
		// Block until client disconnects, never responding.
		io.Copy(io.Discard, conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// Cancel explicitly rather than by deadline: ctx.Err() must be set before
	// the read unblocks, which is what puts Execute on its interruption path.
	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	_, err = c.Execute(execCtx, "query-migrate", nil)
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute error = %v, want it to wrap context.Canceled", err)
	}
	// A cancelled context is reported as an interruption, not as the read
	// timeout that a silent QEMU produces; callers rely on the distinction.
	if !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("Execute error = %v, want an 'interrupted' report rather than a timeout", err)
	}
}

func TestWaitForEvent_FromBuffer(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		conn.Read(buf)
		conn.Write([]byte(`{"event":"STOP"}` + "\n"))
		conn.Write([]byte(`{"return":{}}` + "\n"))
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// Execute buffers the STOP event.
	_, err = c.Execute(ctx, "query-migrate", nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// WaitForEvent should find it in the buffer immediately.
	err = c.WaitForEvent(ctx, "STOP", time.Second)
	if err != nil {
		t.Fatalf("WaitForEvent: %v", err)
	}

	// Buffer should now be empty.
	c.mu.Lock()
	count := len(c.events)
	c.mu.Unlock()
	if count != 0 {
		t.Fatalf("expected 0 buffered events after consumption, got %d", count)
	}
}

func TestWaitForEvent_FromWire(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		conn.Write([]byte(`{"event":"RESUME"}` + "\n"))
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	err = c.WaitForEvent(ctx, "RESUME", 5*time.Second)
	if err != nil {
		t.Fatalf("WaitForEvent: %v", err)
	}
}

func TestWaitForEvent_BuffersNonMatchingFromWire(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		conn.Write([]byte(`{"event":"BLOCK_JOB_READY"}` + "\n"))
		conn.Write([]byte(`{"event":"STOP"}` + "\n"))
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	err = c.WaitForEvent(ctx, "STOP", 5*time.Second)
	if err != nil {
		t.Fatalf("WaitForEvent: %v", err)
	}

	c.mu.Lock()
	count := len(c.events)
	c.mu.Unlock()
	if count != 1 {
		t.Fatalf("expected 1 buffered event (BLOCK_JOB_READY), got %d", count)
	}

	err = c.WaitForEvent(ctx, "BLOCK_JOB_READY", time.Second)
	if err != nil {
		t.Fatalf("WaitForEvent(BLOCK_JOB_READY) from buffer: %v", err)
	}
}

func TestWaitForEvent_Timeout(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	err = c.WaitForEvent(ctx, "RESUME", 200*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("expected net.Error timeout, got: %v", err)
	}
}

func TestWaitForEvent_ContextCancelled(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		// Block until client disconnects.
		io.Copy(io.Discard, conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	err = c.WaitForEvent(waitCtx, "RESUME", 30*time.Second)
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
	// The 30s event timeout is far longer than the cancellation, so this error
	// can only come from the interruption branch; assert it says so.
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForEvent error = %v, want it to wrap context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("WaitForEvent error = %v, want an 'interrupted' report rather than a timeout", err)
	}
}

func TestWaitForEvent_ClosedConnection(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.Close()

	err = c.WaitForEvent(ctx, "RESUME", time.Second)
	if err == nil {
		t.Fatal("expected error on closed connection")
	}
	if !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected 'closed' in error, got: %v", err)
	}
}

func TestClose_Idempotent(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close should return nil, got: %v", err)
	}
}

func TestClose_ThreadSafe(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Close()
		}()
	}
	wg.Wait()
}

func TestError_Format(t *testing.T) {
	t.Parallel()
	e := &Error{Class: "GenericError", Desc: "something broke"}
	want := "QMP error [GenericError]: something broke"
	if got := e.Error(); got != want {
		t.Fatalf("Error.Error() = %q, want %q", got, want)
	}
}

func TestArgs_JSONSerialization(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args Args
		want map[string]any
	}{
		{
			name: "NBDServerStartArgs",
			args: NBDServerStartArgs{
				Addr: NBDServerAddr{
					Type: "inet",
					Data: NBDServerAddrData{Host: "0.0.0.0", Port: "10809"},
				},
			},
			want: map[string]any{
				"addr": map[string]any{
					"type": "inet",
					"data": map[string]any{
						"host": "0.0.0.0",
						"port": "10809",
					},
				},
			},
		},
		{
			name: "NBDServerAddArgs",
			args: NBDServerAddArgs{Device: "virtio0", Writable: true},
			want: map[string]any{
				"device":   "virtio0",
				"writable": true,
			},
		},
		{
			name: "DriveMirrorArgs",
			args: DriveMirrorArgs{
				Device: "virtio0",
				Target: "nbd:10.0.0.1:10809:exportname=virtio0",
				Sync:   "full",
				Mode:   "existing",
				JobID:  "mirror-virtio0",
			},
			want: map[string]any{
				"device": "virtio0",
				"target": "nbd:10.0.0.1:10809:exportname=virtio0",
				"sync":   "full",
				"mode":   "existing",
				"job-id": "mirror-virtio0",
			},
		},
		{
			name: "BlockJobCancelArgs",
			args: BlockJobCancelArgs{Device: "mirror-virtio0", Force: true},
			want: map[string]any{
				"device": "mirror-virtio0",
				"force":  true,
			},
		},
		{
			name: "MigrateSetCapabilitiesArgs",
			args: MigrateSetCapabilitiesArgs{
				Capabilities: []MigrationCapability{
					{Capability: "auto-converge", State: true},
				},
			},
			want: map[string]any{
				"capabilities": []any{
					map[string]any{
						"capability": "auto-converge",
						"state":      true,
					},
				},
			},
		},
		{
			name: "MigrateSetParametersArgs",
			args: MigrateSetParametersArgs{DowntimeLimit: 50, MaxBandwidth: 10_000_000_000, MultifdChannels: 4},
			want: map[string]any{
				"downtime-limit":   float64(50),
				"max-bandwidth":    float64(10_000_000_000),
				"multifd-channels": float64(4),
			},
		},
		{
			name: "MigrateArgs",
			args: MigrateArgs{URI: "tcp:10.0.0.1:4444"},
			want: map[string]any{
				"uri": "tcp:10.0.0.1:4444",
			},
		},
		{
			name: "AnnounceSelfArgs",
			args: AnnounceSelfArgs{Initial: 50, Max: 550, Rounds: 5, Step: 100},
			want: map[string]any{
				"initial": float64(50),
				"max":     float64(550),
				"rounds":  float64(5),
				"step":    float64(100),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}

			var got map[string]any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}

			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("JSON mismatch:\n  got:  %#v\n  want: %#v", got, tc.want)
			}
		})
	}
}

func TestRequest_Serialization(t *testing.T) {
	t.Parallel()

	req := request{Execute: "migrate", Arguments: MigrateArgs{URI: "tcp:10.0.0.1:4444"}}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got struct {
		Execute   string          `json:"execute"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("Unmarshal request: %v; raw=%s", err, string(b))
	}
	if got.Execute != "migrate" {
		t.Fatalf("execute = %q, want %q", got.Execute, "migrate")
	}
	var args MigrateArgs
	if err := json.Unmarshal(got.Arguments, &args); err != nil {
		t.Fatalf("Unmarshal arguments: %v; raw=%s", err, string(got.Arguments))
	}
	if args.URI != "tcp:10.0.0.1:4444" {
		t.Fatalf("uri = %q, want %q", args.URI, "tcp:10.0.0.1:4444")
	}
}

func TestRequest_NoArgs(t *testing.T) {
	t.Parallel()

	req := request{Execute: "query-migrate"}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got map[string]json.RawMessage
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("Unmarshal request: %v; raw=%s", err, string(b))
	}
	if string(got["execute"]) != `"query-migrate"` {
		t.Fatalf("execute = %s, want %q", got["execute"], "query-migrate")
	}
	if _, ok := got["arguments"]; ok {
		t.Fatalf("expected no arguments field with omitempty, got: %s", string(b))
	}
}

func TestExecute_MultipleEventsBeforeResponse(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		conn.Read(buf)
		conn.Write([]byte(`{"event":"BLOCK_JOB_READY"}` + "\n"))
		conn.Write([]byte(`{"event":"STOP"}` + "\n"))
		conn.Write([]byte(`{"event":"RESUME"}` + "\n"))
		conn.Write([]byte(`{"return":{"status":"completed"}}` + "\n"))
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	_, err = c.Execute(ctx, "query-migrate", nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	c.mu.Lock()
	count := len(c.events)
	c.mu.Unlock()
	if count != 3 {
		t.Fatalf("expected 3 buffered events, got %d", count)
	}

	// Consume them in order.
	for _, name := range []string{"BLOCK_JOB_READY", "STOP", "RESUME"} {
		if err := c.WaitForEvent(ctx, name, time.Second); err != nil {
			t.Fatalf("WaitForEvent(%s): %v", name, err)
		}
	}

	c.mu.Lock()
	count = len(c.events)
	c.mu.Unlock()
	if count != 0 {
		t.Fatalf("expected 0 buffered events after consuming all, got %d", count)
	}
}

func TestBlockJobInfo_Unmarshal(t *testing.T) {
	t.Parallel()
	raw := `[{"device":"mirror-virtio0","len":1073741824,"offset":536870912,"ready":false,"status":"running","type":"mirror"}]`
	var jobs []BlockJobInfo
	if err := json.Unmarshal([]byte(raw), &jobs); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}
	j := jobs[0]
	if j.Device != "mirror-virtio0" {
		t.Fatalf("Device = %q, want %q", j.Device, "mirror-virtio0")
	}
	if j.Len != 1073741824 {
		t.Fatalf("Len = %d, want %d", j.Len, 1073741824)
	}
	if j.Offset != 536870912 {
		t.Fatalf("Offset = %d, want %d", j.Offset, 536870912)
	}
	if j.Ready {
		t.Fatal("Ready = true, want false")
	}
	if j.Status != "running" {
		t.Fatalf("Status = %q, want %q", j.Status, "running")
	}
	if j.Type != "mirror" {
		t.Fatalf("Type = %q, want %q", j.Type, "mirror")
	}
}

func TestMigrateInfo_Unmarshal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		raw    string
		status MigrateStatus
		errMsg string
	}{
		{"completed", `{"status":"completed"}`, MigrateStatusCompleted, ""},
		{"failed_with_desc", `{"status":"failed","error-desc":"out of memory"}`, MigrateStatusFailed, "out of memory"},
		{"active", `{"status":"active"}`, "active", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var info MigrateInfo
			if err := json.Unmarshal([]byte(tc.raw), &info); err != nil {
				t.Fatalf("Unmarshal(%s): %v", tc.raw, err)
			}
			if info.Status != tc.status {
				t.Fatalf("status: got %s, want %s", info.Status, tc.status)
			}
			if info.ErrorDesc != tc.errMsg {
				t.Fatalf("error-desc: got %s, want %s", info.ErrorDesc, tc.errMsg)
			}
		})
	}

	// Verify numeric fields (RAM, timing stats) used in production logging.
	t.Run("full_stats", func(t *testing.T) {
		t.Parallel()
		raw := `{"status":"completed","downtime":15,"setup-time":50,"total-time":1200,"ram":{"total":1073741824,"transferred":1073741824,"remaining":0}}`
		var info MigrateInfo
		if err := json.Unmarshal([]byte(raw), &info); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if info.Downtime != 15 {
			t.Fatalf("Downtime = %d, want 15", info.Downtime)
		}
		if info.SetupTime != 50 {
			t.Fatalf("SetupTime = %d, want 50", info.SetupTime)
		}
		if info.TotalTime != 1200 {
			t.Fatalf("TotalTime = %d, want 1200", info.TotalTime)
		}
		if info.RAM.Total != 1073741824 {
			t.Fatalf("RAM.Total = %d, want 1073741824", info.RAM.Total)
		}
		if info.RAM.Transferred != 1073741824 {
			t.Fatalf("RAM.Transferred = %d, want 1073741824", info.RAM.Transferred)
		}
		if info.RAM.Remaining != 0 {
			t.Fatalf("RAM.Remaining = %d, want 0", info.RAM.Remaining)
		}
	})
}

func TestNewClient_ReadGreetingError(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		// Close immediately after accept, so the read fails.
		conn.Close()
	})

	ctx := context.Background()
	_, err := NewClient(ctx, sock)
	if err == nil {
		t.Fatal("expected error when connection closes during greeting")
	}
}

func TestExecute_ConnectionClosedMidRead(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		conn.Read(buf)
		// Close without sending response.
		conn.Close()
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	_, err = c.Execute(ctx, "query-migrate", nil)
	if err == nil {
		t.Fatal("expected error when connection closes mid-read")
	}
}

func TestResponse_Unmarshal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		raw       string
		hasReturn bool
		hasError  bool
		hasEvent  bool
	}{
		{"return", `{"return":{"status":"ok"}}`, true, false, false},
		{"error", `{"error":{"class":"GenericError","desc":"fail"}}`, false, true, false},
		{"event", `{"event":"STOP"}`, false, false, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var resp response
			if err := json.Unmarshal([]byte(tc.raw), &resp); err != nil {
				t.Fatalf("Unmarshal(%s): %v", tc.raw, err)
			}
			if (resp.Return != nil) != tc.hasReturn {
				t.Fatalf("Return: got %v, want hasReturn=%v", resp.Return, tc.hasReturn)
			}
			if (resp.Error != nil) != tc.hasError {
				t.Fatalf("Error: got %v, want hasError=%v", resp.Error, tc.hasError)
			}
			if (resp.Event != "") != tc.hasEvent {
				t.Fatalf("Event: got %q, want hasEvent=%v", resp.Event, tc.hasEvent)
			}
		})
	}
}

func TestArgs_SealedInterface(t *testing.T) {
	t.Parallel()
	// Verify all Args types implement the sealed qmpArgs() method.
	// This is a compile-time check: if any type doesn't implement Args,
	// the package won't compile.
	var _ Args = NBDServerStartArgs{}
	var _ Args = NBDServerAddArgs{}
	var _ Args = DriveMirrorArgs{}
	var _ Args = BlockJobCancelArgs{}
	var _ Args = MigrateSetCapabilitiesArgs{}
	var _ Args = MigrateSetParametersArgs{}
	var _ Args = MigrateArgs{}
	var _ Args = AnnounceSelfArgs{}
}

func TestWaitForEvent_BufferEventRemoval(t *testing.T) {
	t.Parallel()
	// Manually seed the event buffer and verify correct removal.
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// Seed 3 events manually.
	c.mu.Lock()
	c.events = []response{
		{Event: "BLOCK_JOB_READY"},
		{Event: "STOP"},
		{Event: "RESUME"},
	}
	c.mu.Unlock()

	// Consume the middle one.
	if err := c.WaitForEvent(ctx, "STOP", time.Second); err != nil {
		t.Fatalf("WaitForEvent(STOP): %v", err)
	}

	c.mu.Lock()
	remaining := make([]string, len(c.events))
	for i, e := range c.events {
		remaining[i] = e.Event
	}
	c.mu.Unlock()

	if len(remaining) != 2 || remaining[0] != "BLOCK_JOB_READY" || remaining[1] != "RESUME" {
		t.Fatalf("expected [BLOCK_JOB_READY, RESUME], got %v", remaining)
	}
}

func TestError_Implements_error(t *testing.T) {
	t.Parallel()
	var _ error = (*Error)(nil)

	e := &Error{Class: "TestClass", Desc: "test desc"}
	msg := fmt.Sprintf("wrap: %v", e)
	if !strings.Contains(msg, "TestClass") || !strings.Contains(msg, "test desc") {
		t.Fatalf("error formatting lost fields: %s", msg)
	}
}

func TestWaitForEvent_EOF(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		// Close immediately after handshake, forcing EOF on the next read.
		conn.Close()
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	err = c.WaitForEvent(ctx, "RESUME", time.Second)
	if err == nil {
		t.Fatal("expected error on EOF")
	}
	if !strings.Contains(err.Error(), "QEMU closed") {
		t.Fatalf("expected QEMU-closed message, got: %v", err)
	}
	if !strings.Contains(err.Error(), "did QEMU crash") {
		t.Fatalf("expected 'did QEMU crash' hint, got: %v", err)
	}
}

func TestMaxBufferedEvents(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		holdConnUntilClosed(conn)
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// Verify the cap constant is reasonable.
	if maxBufferedEvents < 100 {
		t.Fatal("maxBufferedEvents should be at least 100 for normal operation")
	}
	if maxBufferedEvents > 10000 {
		t.Fatal("maxBufferedEvents should not exceed 10000 to prevent OOM")
	}

	// Fill the buffer to exactly the cap via bufferEvent.
	for i := 0; i < maxBufferedEvents+10; i++ {
		c.bufferEvent(response{Event: fmt.Sprintf("EVENT_%d", i)})
	}

	c.mu.Lock()
	count := len(c.events)
	first := ""
	if count > 0 {
		first = c.events[0].Event
	}
	c.mu.Unlock()

	// Overflow drops the oldest half in one batch, so after cap+10
	// events the queue is below the cap and holds the newest events:
	// EVENT_<first> .. EVENT_<cap+9>. Assert the bound (never above
	// cap), that the newest event survived, and that the oldest half
	// was shed (first index >= drop).
	drop := maxBufferedEvents / 2
	wantFirst := fmt.Sprintf("EVENT_%d", drop)
	if count > maxBufferedEvents {
		t.Fatalf("buffer exceeded cap: %d > %d", count, maxBufferedEvents)
	}
	if count == 0 || first != wantFirst {
		t.Fatalf("expected first retained event %s after batch drop, got %q (count %d)", wantFirst, first, count)
	}
	if got := fmt.Sprintf("EVENT_%d", maxBufferedEvents+9); count > 0 && first == wantFirst {
		// Newest event must still be retrievable by name.
		found := false
		c.mu.Lock()
		for _, ev := range c.events {
			if ev.Event == got {
				found = true
				break
			}
		}
		c.mu.Unlock()
		if !found {
			t.Fatalf("newest event %s missing after overflow drops", got)
		}
	}
}

func holdConnUntilClosed(conn net.Conn) {
	_, _ = io.Copy(io.Discard, conn)
}

func TestReadLine_SlowPath(t *testing.T) {
	t.Parallel()
	// The slow path in readLine handles reassembly of partial data that was
	// accumulated during a previous timeout (saved in c.buf). Verify that the
	// accumulated prefix is correctly joined with new data from the next read.
	rest := bytes.NewBufferString(`urn":{}}` + "\n")
	c := &Client{
		r:   bufio.NewReader(rest),
		buf: []byte(`{"ret`),
	}

	line, err := c.readLine()
	if err != nil {
		t.Fatalf("readLine: %v", err)
	}
	want := `{"return":{}}` + "\n"
	if string(line) != want {
		t.Fatalf("readLine = %q, want %q", string(line), want)
	}
	if c.buf != nil {
		t.Fatalf("buf should be nil after slow path reassembly, got %d bytes", len(c.buf))
	}
}

func TestReadLine_MaxLineSizeGuard(t *testing.T) {
	t.Parallel()

	// Verify the maxLineSize constant is reasonable.
	if maxLineSize < 1024*1024 {
		t.Fatal("maxLineSize should be at least 1 MiB for normal QMP messages")
	}
	if maxLineSize > 16*1024*1024 {
		t.Fatal("maxLineSize should not exceed 16 MiB")
	}

	// Create a fake QMP server that sends data exceeding maxLineSize without
	// a newline, then closes the connection to trigger the guard.
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		conn.Read(buf) // consume command

		// Send data exceeding maxLineSize without a newline terminator.
		// We use a deadline to avoid hanging if the client disconnects.
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		chunk := make([]byte, 64*1024) // 64 KiB chunks
		for i := range chunk {
			chunk[i] = 'x'
		}
		written := 0
		for written < maxLineSize+1 {
			n, err := conn.Write(chunk)
			if err != nil {
				return
			}
			written += n
		}
		// Close without newline, forcing ReadBytes to return with error.
		conn.Close()
	})

	ctx := context.Background()
	c, err := NewClient(ctx, sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	_, err = c.Execute(ctx, "query-migrate", nil)
	if err == nil {
		t.Fatal("expected error for oversized line")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size guard error containing 'exceeds', got: %v", err)
	}
}

func TestReadLine_MaxLineSizeGuardBeforeNewline(t *testing.T) {
	t.Parallel()

	// A trailing well-formed line models the queue that still holds the tail
	// of the oversized message.
	c := &Client{
		r: bufio.NewReader(bytes.NewBufferString(strings.Repeat("x", maxLineSize+1) + "\n" + `{"return":{}}` + "\n")),
	}
	_, err := c.readLine()
	if err == nil {
		t.Fatal("expected error for oversized newline-terminated line")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size guard error containing 'exceeds', got: %v", err)
	}
	if !errors.Is(err, ErrDesynced) {
		t.Fatalf("oversized line must report ErrDesynced, got: %v", err)
	}

	// The latch must hold: reading the tail of the oversized message would
	// return garbage, so every later read fails fast instead.
	if _, err := c.readLine(); !errors.Is(err, ErrDesynced) {
		t.Fatalf("expected ErrDesynced on the read after an oversized line, got: %v", err)
	}
}

func TestExecute_RefusesDesyncedClient(t *testing.T) {
	t.Parallel()

	client, server := net.Pipe()
	defer server.Close()
	c := &Client{conn: client, r: bufio.NewReader(client), desynced: true}
	defer c.Close()

	_, err := c.Execute(context.Background(), "query-migrate", nil)
	if !errors.Is(err, ErrDesynced) {
		t.Fatalf("expected ErrDesynced without writing to a desynced stream, got: %v", err)
	}
}
