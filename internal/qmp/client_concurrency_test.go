package qmp

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/qmptest"
)

// TestConcurrentExecuteAndCloseRace: Execute/WaitForEvent must serialize
// round-trips on the shared stream (ioMu) and Close must stay safe against
// in-flight calls. Under -race this caught unsynchronized bufio.Reader/buf
// access from concurrent Execute calls before ioMu existed.
func TestConcurrentExecuteAndCloseRace(t *testing.T) {
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if err != nil || n == 0 {
				return
			}
			// Delay reply so Execute blocks in readResponse while Close runs.
			time.Sleep(100 * time.Millisecond)
			conn.Write([]byte("{\"return\":{}}\n"))
		}
	})
	c, err := NewClient(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Execute(context.Background(), "query-status", nil)
		}()
	}
	time.Sleep(30 * time.Millisecond)
	_ = c.Close()
	wg.Wait()
}
