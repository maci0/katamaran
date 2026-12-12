// Package qmp implements a minimal synchronous client for the QEMU Machine Protocol.
//
// QMP is a JSON-based protocol for programmatic control of a QEMU instance.
// This client supports synchronous command execution and asynchronous event
// waiting. Execute and WaitForEvent are safe for concurrent use: an internal
// mutex serializes whole round-trips on the shared stream. Close is safe to
// call concurrently with in-flight calls and unblocks them.
package qmp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/maci0/katamaran/internal/logging"
)

// Client timeouts.
const (
	// dialTimeout is the maximum time to wait for a QMP socket connection.
	dialTimeout = 10 * time.Second

	// greetingTimeout is the maximum time to wait for the QMP greeting banner
	// during initial connection. If no greeting arrives (e.g. the greeting was
	// already consumed by a prior connection), we proceed after this timeout.
	greetingTimeout = 1 * time.Second

	// executeTimeout is the maximum time to wait for a synchronous QMP
	// command response. If QEMU becomes unresponsive mid-command, Execute()
	// returns a timeout error instead of blocking forever.
	executeTimeout = 2 * time.Minute

	// maxBufferedEvents caps the in-memory event queue size. Normal operation
	// buffers 1-3 events between Execute and WaitForEvent calls. This limit
	// prevents unbounded memory growth if a misbehaving QEMU floods the
	// socket with asynchronous events.
	maxBufferedEvents = 1000

	// maxLineSize caps the partial-line accumulation buffer. Prevents
	// unbounded memory growth if QEMU sends continuous data without
	// newlines (malicious or buggy). 4 MiB is far above any legitimate
	// QMP message (~10 KiB typical).
	maxLineSize = 4 * 1024 * 1024

	// slowCommandThreshold is the round-trip time above which a successful
	// command is logged at Warn instead of Debug.
	slowCommandThreshold = 1 * time.Second
)

// ErrDesynced reports that the QMP stream is no longer framed correctly and
// every later command would read the tail of the message that caused the
// desync. The only recovery is Close, which the caller already defers.
var ErrDesynced = errors.New("QMP stream desynchronized")

// Client is a minimal synchronous client for the QEMU Machine Protocol.
type Client struct {
	mu       sync.Mutex
	ioMu     sync.Mutex // Serializes whole Execute/WaitForEvent round-trips: conn, r, and buf are not safe for concurrent use.
	conn     net.Conn
	r        *bufio.Reader
	events   []response // Buffered events received during synchronous command execution.
	buf      []byte     // Unprocessed partial line data from timeouts.
	socket   string     // Socket path for diagnostic logging.
	desynced bool       // Stream framing is lost; see ErrDesynced.
	dropped  int        // Consecutive event-buffer overflows, for log escalation.
	// now readings stamp elapsed/slow-command logs and timeout
	// deadlines. Production is time.Now (NewClient); a replay script
	// substitutes a fixed clock so a scripted QMP run replays its
	// elapsed fields byte-for-byte instead of flipping on scheduler
	// stalls. Nil means time.Now, for struct-literal clients in tests.
	now func() time.Time
}

// clockOrReal returns the client clock reading (time.Now unless a
// replay script substituted one).
func (c *Client) clockOrReal() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// bufferEvent adds an asynchronous event to the internal queue.
// The queue is capped at maxBufferedEvents; oldest events are dropped.
// On overflow the oldest half is dropped in one Delete (slices.Delete
// zeroes the vacated tail slots) rather than one Delete per incoming
// event: a flooding QEMU would otherwise make every readLine copy the
// whole queue, pinning CPU in the event pump while the buffer stays full.
func (c *Client) bufferEvent(ev response) {
	c.mu.Lock()
	if len(c.events) >= maxBufferedEvents {
		// A QEMU emitting events faster than they are consumed drops the
		// oldest half once, leaving room for the next half-cap of events
		// before another drop, so the buffer oscillates at half-full
		// under flood instead of shifting a full queue per event. The
		// log escalates on the consecutive-drop count so the overflow
		// stays visible without flooding the job log.
		drop := maxBufferedEvents / 2
		c.dropped += drop
		slog.Log(context.Background(), logging.TransientLevel(c.dropped),
			"QMP event buffer full, dropping oldest events",
			"dropped", c.events[0].Event, "incoming", ev.Event,
			"queued", len(c.events), "dropped_count", drop, "consecutive_drops", c.dropped, "socket", c.socket)
		c.events = slices.Delete(c.events, 0, drop)
	} else {
		c.dropped = 0
	}
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

// readLine reads a complete newline-terminated JSON message.
// It safely accumulates partial reads across errors (e.g., timeouts), preventing data loss.
// The accumulation buffer is capped at maxLineSize to prevent unbounded memory growth
// from a misbehaving QEMU that sends data without newlines.
//
// An oversized line is unrecoverable: the fragment has already been consumed
// from the reader while the rest of that line stays queued, so every later
// read returns its tail. The client is latched into the desynced state and
// subsequent calls fail fast with ErrDesynced instead of looping.
func (c *Client) readLine() ([]byte, error) {
	for {
		if c.isDesynced() {
			return nil, ErrDesynced
		}
		frag, err := c.r.ReadSlice('\n')
		if len(frag) > 0 {
			if len(c.buf)+len(frag) > maxLineSize {
				c.mu.Lock()
				c.desynced = true
				c.buf = nil
				c.mu.Unlock()
				return nil, fmt.Errorf("QMP line exceeds %d bytes, discarding: %w", maxLineSize, ErrDesynced)
			}
			if len(c.buf) == 0 && err == nil {
				// ReadSlice's slice aliases the bufio buffer and the
				// next read overwrites it; copy so the returned line
				// stays valid for callers holding it across reads.
				return append([]byte(nil), frag...), nil
			}
			c.buf = append(c.buf, frag...)
		}
		if err == nil {
			fullLine := c.buf
			c.buf = nil
			return fullLine, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return nil, fmt.Errorf("reading QMP line: %w", err)
	}
}

// ioDeadline returns the earlier of now+budget and the context deadline,
// compared as durations from now, not as wall instants. Taking min() of two
// wall-clock readings breaks when the wall clock steps between context
// creation and this call: a forward step makes the context deadline look
// already-past (instant timeout) and a backward step hides it (IO runs past
// the context budget). time.Until on the monotonic-carrying deadline
// reading yields the true remaining budget in both cases; the result is
// re-anchored at the current wall reading for conn.SetDeadline, whose own
// kernel timer is monotonic. interruptOnCancel still fires at the real
// context expiry, so a step cannot extend the wait past cancellation.
func ioDeadlineAt(now time.Time, ctx context.Context, budget time.Duration) time.Time {
	deadline := now.Add(budget)
	if d, ok := ctx.Deadline(); ok {
		// Remaining is measured from now, never time.Until(d): a
		// scripted replay clock must decide the deadline alone, so the
		// same script replays byte-identically instead of leaking the
		// real remaining budget into a socket deadline anchored at the
		// scripted reading. In production now is time.Now carrying the
		// monotonic reading, so d.Sub(now) keeps the wall-step immunity
		// time.Until gave (both readings carry monotonic).
		if rem := d.Sub(now); rem < budget {
			deadline = now.Add(rem)
		}
	}
	return deadline
}

func ioDeadline(ctx context.Context, budget time.Duration) time.Time {
	return ioDeadlineAt(time.Now(), ctx, budget)
}

// ioDeadline returns the earlier of the client-clock reading plus budget
// and the context deadline, compared as durations from now (see
// ioDeadlineAt). Anchoring at clockOrReal keeps a scripted replay
// clock's socket deadlines real while its elapsed stamps stay scripted.
func (c *Client) ioDeadline(ctx context.Context, budget time.Duration) time.Time {
	return ioDeadlineAt(c.clockOrReal(), ctx, budget)
}

// interruptOnCancel returns a release func that unblocks pending IO
// by collapsing its deadline to now as soon as ctx is cancelled, without
// destroying the connection. The release func must be called before the
// caller clears the deadline itself: it waits for an already-fired callback
// so the two cannot race and undo the shortened deadline.
//
// The release func reports a failed deadline reset: the callback runs
// only on cancel, so its error cannot be returned where it is produced.
// A swallowed failure here would read as a plain ctx cancellation while
// the blocked read/write is still waiting on the IO deadline set before
// the call, i.e. a hang the operator cannot distinguish from a slow QEMU.
func (c *Client) interruptOnCancel(ctx context.Context, setDeadline func(time.Time) error) func() error {
	var setErr error
	callbackDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		setErr = setDeadline(c.clockOrReal())
		close(callbackDone)
	})
	return func() error {
		if !stop() {
			<-callbackDone
			return setErr
		}
		return nil
	}
}

// isDesynced reports whether the stream framing has been lost.
func (c *Client) isDesynced() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.desynced
}

// isTimeout reports whether err is (or wraps) a network timeout.
func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// NewClient connects to a QEMU QMP unix socket, performs the capability
// negotiation handshake, and returns a ready-to-use client.
func NewClient(ctx context.Context, socketPath string) (*Client, error) {
	var d net.Dialer
	d.Timeout = dialTimeout
	conn, err := d.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("dialing QMP socket %s: %w", socketPath, err)
	}

	c := &Client{
		conn:   conn,
		r:      bufio.NewReader(conn),
		socket: socketPath,
		now:    time.Now,
	}

	// If the context is cancelled during the handshake, close the connection
	// to unblock any in-progress reads. context.AfterFunc provides an atomic
	// stop() that guarantees the callback will NOT fire if stop() returns
	// true, preventing a race where ctx cancellation could close a
	// successfully-returned connection.
	stop := context.AfterFunc(ctx, func() {
		if err := conn.Close(); err != nil {
			slog.Warn("Failed to close QMP connection on cancel", "socket", socketPath, "error", err)
		}
	})
	fail := func(err error) (*Client, error) {
		stop()
		_ = conn.Close()
		return nil, err
	}

	if err := conn.SetReadDeadline(c.clockOrReal().Add(greetingTimeout)); err != nil {
		return fail(fmt.Errorf("setting greeting deadline: %w", err))
	}

	// A greeting timeout is not an error: QEMU likely skipped the greeting
	// (wait=off).
	if _, err := c.readLine(); err != nil && !isTimeout(err) {
		return fail(fmt.Errorf("reading QMP greeting: %w", err))
	}

	if err := conn.SetReadDeadline(c.clockOrReal().Add(dialTimeout)); err != nil {
		return fail(fmt.Errorf("setting capabilities deadline: %w", err))
	}

	capReq := request{Execute: "qmp_capabilities"}
	capBytes, err := json.Marshal(capReq)
	if err != nil {
		return fail(fmt.Errorf("marshaling qmp_capabilities: %w", err))
	}
	if _, err = conn.Write(append(capBytes, '\n')); err != nil {
		return fail(fmt.Errorf("sending qmp_capabilities: %w", err))
	}

	capLine, err := c.readLine()
	if err != nil {
		return fail(fmt.Errorf("reading qmp_capabilities response: %w", err))
	}
	var capResp response
	if err = json.Unmarshal(capLine, &capResp); err != nil {
		return fail(fmt.Errorf("unmarshaling qmp_capabilities response: %w", err))
	}
	if capResp.Error != nil {
		return fail(fmt.Errorf("qmp_capabilities rejected: %w", capResp.Error))
	}

	if err = conn.SetReadDeadline(time.Time{}); err != nil {
		return fail(fmt.Errorf("clearing handshake deadline: %w", err))
	}

	// Atomically prevent the AfterFunc from closing the connection.
	// If stop() returns false, the callback already fired, so conn is closed.
	if !stop() {
		return nil, fmt.Errorf("QMP handshake interrupted for %s: %w", socketPath, ctx.Err())
	}

	slog.Debug("QMP client connected", "socket", socketPath)
	return c, nil
}

// Close releases the underlying socket connection. It is safe to call
// multiple times; subsequent calls after the first return nil.
// It is thread-safe.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn = nil
	slog.Debug("QMP client disconnected", "socket", c.socket)
	if err != nil {
		return fmt.Errorf("closing QMP connection: %w", err)
	}
	return nil
}

// Execute sends a synchronous QMP command and returns the raw JSON response.
// Asynchronous events received while waiting for the reply are buffered so
// WaitForEvent can find them later.
//
// A read deadline of executeTimeout (or the context deadline, whichever is
// sooner) is enforced. On context cancellation, the deadline is shortened to
// unblock reads without destroying the connection, preserving it for deferred
// cleanup commands.
//
// Returns an error if the connection has already been closed.
func (c *Client) Execute(ctx context.Context, cmd string, args Args) (json.RawMessage, error) {
	if cmd == "" {
		return nil, errors.New("QMP command is required")
	}
	// The socket path is the VM's identity. It is on every error this call
	// can return, because the errors surface in Job logs where nothing else
	// says which VM failed.
	ret, err := c.executeTyped(ctx, cmd, args, nil)
	if err != nil {
		return nil, fmt.Errorf("qmp %s: %w", c.socket, err)
	}
	return ret, nil
}

// ExecuteInto is Execute for poll loops that decode every reply straight
// into a typed value (query-migrate every 1s, query-block-jobs every 2s):
// the reply's return payload is unmarshaled into out in the same pass that
// reads the envelope, instead of Execute copying it into a RawMessage that
// the caller immediately unmarshals again. A decode failure is returned
// bare so the caller can wrap it in its own sentinel (errQueryDecode), the
// distinction Execute's raw path cannot make.
func (c *Client) ExecuteInto(ctx context.Context, cmd string, args Args, out any) error {
	if cmd == "" {
		return errors.New("QMP command is required")
	}
	if err := c.executeInto(ctx, cmd, args, out); err != nil {
		return fmt.Errorf("qmp %s: %w", c.socket, err)
	}
	return nil
}

// errDecodeReply marks a command reply that arrived but could not be
// decoded into the caller's typed value, distinct from a transport error.
// ExecuteInto wraps decode failures with it so poll-loop callers can tell a
// protocol fault (garbage reply) from a handover stall without string
// matching.
var errDecodeReply = errors.New("decode QMP reply")

// IsDecodeError reports whether err is a reply-decode failure from
// ExecuteInto, as opposed to a transport/protocol failure.
func IsDecodeError(err error) bool { return errors.Is(err, errDecodeReply) }

func (c *Client) executeInto(ctx context.Context, cmd string, args Args, out any) error {
	_, err := c.executeTyped(ctx, cmd, args, out)
	return err
}

func (c *Client) execute(ctx context.Context, cmd string, args Args) (json.RawMessage, error) {
	ret, err := c.executeTyped(ctx, cmd, args, nil)
	return ret, err
}

func (c *Client) executeTyped(ctx context.Context, cmd string, args Args, into any) (json.RawMessage, error) {
	// Hold ioMu for the whole round-trip so concurrent Execute/WaitForEvent
	// callers cannot interleave writes and reads on the shared stream or race
	// on r/buf. Lock order is always ioMu -> mu (bufferEvent/isDesynced); Close
	// takes only mu, so it stays able to unblock a stuck round-trip.
	c.ioMu.Lock()
	defer c.ioMu.Unlock()
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()

	if conn == nil {
		return nil, fmt.Errorf("executing QMP command %q: connection is closed", cmd)
	}

	// Refuse to write into a stream whose framing is already lost: the reply
	// would be read out of the tail of a previous oversized message, and the
	// caller's retry loop would spin for the whole migration budget.
	if c.isDesynced() {
		return nil, fmt.Errorf("executing QMP command %q: %w", cmd, ErrDesynced)
	}

	req := request{
		Execute:   cmd,
		Arguments: args,
	}

	b, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshaling QMP request %q: %w", cmd, err)
	}

	deadline := c.ioDeadline(ctx, executeTimeout)

	if err = conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("setting IO deadline for %q: %w", cmd, err)
	}
	defer func() { _ = conn.SetDeadline(time.Time{}) }()

	release := c.interruptOnCancel(ctx, conn.SetDeadline)
	defer func() {
		if err := release(); err != nil {
			slog.Warn("Failed to set interrupt deadline on cancel", "socket", c.socket, "cmd", cmd, "error", err)
		}
	}()

	cmdStart := c.clockOrReal()
	slog.Debug("QMP execute", "cmd", cmd, "socket", c.socket)
	if _, err = conn.Write(append(b, '\n')); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("QMP command %q interrupted: %w", cmd, ctx.Err())
		}
		return nil, fmt.Errorf("writing QMP command %q: %w", cmd, err)
	}

	for {
		line, err := c.readLine()
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("QMP command %q interrupted: %w", cmd, ctx.Err())
			}
			if isTimeout(err) {
				// Report actual elapsed time, not executeTimeout: the effective
				// deadline may have come from the context instead.
				return nil, fmt.Errorf("timed out waiting for QMP response to %q after %v: %w", cmd, c.clockOrReal().Sub(cmdStart).Round(time.Millisecond), err)
			}
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("QEMU closed the QMP connection unexpectedly during %q (did QEMU crash?): %w", cmd, err)
			}
			return nil, fmt.Errorf("reading QMP response for %q: %w", cmd, err)
		}

		var resp response
		if into != nil {
			// Typed path: one envelope parse, then decode the payload
			// into the caller's value — the parse the raw path paid a
			// second time in the caller (Execute's RawMessage copy plus
			// the caller's Unmarshal).
			if err = json.Unmarshal(line, &resp); err != nil {
				return nil, fmt.Errorf("%w: %v", errDecodeReply, err)
			}
			if resp.Event != "" {
				c.bufferEvent(resp)
				continue
			}
			if resp.Error != nil {
				return nil, fmt.Errorf("QMP command %q failed: %w", cmd, resp.Error)
			}
			if err = json.Unmarshal(resp.Return, into); err != nil {
				return nil, fmt.Errorf("%w: %v", errDecodeReply, err)
			}
			elapsed := c.clockOrReal().Sub(cmdStart)
			if elapsed >= slowCommandThreshold {
				slog.Warn("Slow QMP command", "cmd", cmd, "socket", c.socket, "duration_ms", logging.DurationMS(elapsed))
			} else {
				slog.Debug("QMP command completed", "cmd", cmd, "socket", c.socket, "duration_ms", logging.DurationMS(elapsed))
			}
			return nil, nil
		}
		if err = json.Unmarshal(line, &resp); err != nil {
			return nil, fmt.Errorf("unmarshaling QMP response for %q: %w", cmd, err)
		}

		// Buffer asynchronous events received while waiting for the command response.
		// If we discard them here, WaitForEvent might hang forever waiting for an
		// event that already arrived.
		if resp.Event != "" {
			c.bufferEvent(resp)
			continue
		}

		if resp.Error != nil {
			return nil, fmt.Errorf("QMP command %q failed: %w", cmd, resp.Error)
		}

		elapsed := c.clockOrReal().Sub(cmdStart)
		if elapsed >= slowCommandThreshold {
			slog.Warn("Slow QMP command", "cmd", cmd, "socket", c.socket, "duration_ms", logging.DurationMS(elapsed))
		} else {
			slog.Debug("QMP command completed", "cmd", cmd, "socket", c.socket, "duration_ms", logging.DurationMS(elapsed))
		}
		return resp.Return, nil
	}
}

// WaitForEvent blocks until the named QMP event is received or the timeout
// elapses. Non-matching events are buffered for later retrieval. The buffered
// event queue is checked first to find events that arrived during prior
// Execute or WaitForEvent calls.
//
// On context cancellation, the read deadline is shortened to unblock without
// destroying the connection.
//
// Returns an error if the connection has already been closed and no matching
// event is found in the buffer.
func (c *Client) WaitForEvent(ctx context.Context, eventName string, timeout time.Duration) error {
	err := c.waitForEvent(ctx, eventName, timeout)
	if err != nil {
		return fmt.Errorf("qmp %s: %w", c.socket, err)
	}
	return nil
}

func (c *Client) waitForEvent(ctx context.Context, eventName string, timeout time.Duration) error {
	c.ioMu.Lock()
	defer c.ioMu.Unlock()
	c.mu.Lock()
	conn := c.conn
	// Check the buffered events first: an event might have arrived while we
	// were executing a synchronous command.
	for i, ev := range c.events {
		if ev.Event == eventName {
			c.events = slices.Delete(c.events, i, i+1)
			c.mu.Unlock()
			return nil
		}
	}
	c.mu.Unlock()

	if conn == nil {
		return fmt.Errorf("waiting for QMP event %q: connection is closed", eventName)
	}

	eventDeadline := c.ioDeadline(ctx, timeout)
	if err := conn.SetReadDeadline(eventDeadline); err != nil {
		return fmt.Errorf("setting event read deadline: %w", err)
	}
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	release := c.interruptOnCancel(ctx, conn.SetReadDeadline)
	defer func() {
		if err := release(); err != nil {
			slog.Warn("Failed to set interrupt deadline on cancel", "socket", c.socket, "event", eventName, "error", err)
		}
	}()

	eventWaitStart := c.clockOrReal()
	for {
		line, err := c.readLine()
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("waiting for QMP event %q interrupted: %w", eventName, ctx.Err())
			}
			if isTimeout(err) {
				// Report actual elapsed time, not the timeout argument: the
				// effective deadline may have come from the context instead.
				return fmt.Errorf("timed out waiting for QMP event %q after %v: %w", eventName, c.clockOrReal().Sub(eventWaitStart).Round(time.Millisecond), err)
			}
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("QEMU closed the QMP connection unexpectedly while waiting for %q (did QEMU crash?): %w", eventName, err)
			}
			return fmt.Errorf("reading QMP event stream: %w", err)
		}

		var resp response
		if err = json.Unmarshal(line, &resp); err != nil {
			return fmt.Errorf("unmarshaling QMP event: %w", err)
		}

		if resp.Event == eventName {
			slog.Info("QMP event matched", "event", resp.Event,
				"socket", c.socket,
				"waited", c.clockOrReal().Sub(eventWaitStart).Round(time.Millisecond))
			return nil
		}

		// Buffer non-matching events so they aren't lost. Without this,
		// events arriving between WaitForEvent calls would be silently
		// dropped, causing subsequent WaitForEvent calls to hang. Log
		// at INFO so production dest-job logs surface the events QEMU
		// actually fires during migration, useful when chasing a
		// missing-RESUME hang where you can't enable debug logging
		// on a stuck job.
		if resp.Event != "" {
			slog.Info("QMP event received (non-matching, buffered)", "received", resp.Event, "waiting_for", eventName, "socket", c.socket)
			c.bufferEvent(resp)
		}
	}
}
