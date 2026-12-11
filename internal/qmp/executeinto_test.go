package qmp

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/qmptest"
)

// TestExecuteIntoDecodesAndClassifies pins the typed poll path: a good
// reply decodes into the caller's value, a garbage payload is a decode
// error (IsDecodeError), and a QMP error reply is not.
func TestExecuteIntoDecodesAndClassifies(t *testing.T) {
	t.Parallel()
	sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
		qmptest.QMPHandshake(conn)
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			switch {
			case strings.Contains(string(line), "good"):
				conn.Write([]byte(`{"return":{"status":"active","total":5}}` + "\n"))
			case strings.Contains(string(line), "bad"):
				conn.Write([]byte(`{"return":"not-an-object"}` + "\n"))
			case strings.Contains(string(line), "err"):
				conn.Write([]byte(`{"error":{"class":"GenericError","desc":"boom"}}` + "\n"))
			}
		}
	})
	c, err := NewClient(context.Background(), sock)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	var good struct {
		Status string `json:"status"`
		Total  int    `json:"total"`
	}
	if err := c.ExecuteInto(context.Background(), "good", nil, &good); err != nil {
		t.Fatalf("ExecuteInto good: %v", err)
	}
	if good.Status != "active" || good.Total != 5 {
		t.Fatalf("decoded %+v, want active/5", good)
	}
	var bad struct {
		Status string `json:"status"`
	}
	if err := c.ExecuteInto(context.Background(), "bad", nil, &bad); !IsDecodeError(err) {
		t.Fatalf("ExecuteInto bad err = %v, want decode error", err)
	}
	if err := c.ExecuteInto(context.Background(), "err", nil, &bad); err == nil || IsDecodeError(err) {
		t.Fatalf("ExecuteInto err-reply err = %v, want non-decode transport error", err)
	}
}
