package hotplug

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"

	"github.com/maci0/katamaran/internal/qmp"
	"github.com/maci0/katamaran/internal/testutil"
)

// FuzzHasBlockdev drives arbitrary query-blockdev return bytes through the
// real hasBlockdev decode plus matching path over a QMP socket. QEMU is
// untrusted here: a buggy or hostile QMP server could send oversized,
// wrong-typed, deeply nested, or near-matching entries. Invariants:
// (1) never panics; (2) a return that fails json.Unmarshal into
// []qmp.BlockdevInfo yields an error and false, never a match; (3) a
// decodable return matches only when an entry's NodeName and File are
// byte-identical to the queried pair — an exact-file-less or node-only
// prefix must not count, because that would reuse the wrong disk.
func FuzzHasBlockdev(f *testing.F) {
	seeds := [][]byte{
		[]byte(`[{"node-name":"drive-virtio-disk0","file":"/disks/data.img"}]`),
		[]byte(`[]`),
		[]byte(`[{"node-name":"drive-virtio-disk0","file":"/disks/other.img"}]`),
		[]byte(`[{"node-name":"","file":"/disks/data.img"}]`),
		[]byte(`[{"node-name":"drive-virtio-disk0"}]`),
		[]byte(`null`),
		[]byte(`{}`),
		[]byte(`[{"node-name":123,"file":"/disks/data.img"}]`),
		[]byte(`[{"node-name":"drive-virtio-disk0","file":{"filename":"/disks/data.img"}}]`),
		[]byte(`not json`),
		[]byte(``),
	}
	for _, s := range seeds {
		f.Add(s, diskNodeName, "/disks/data.img")
	}
	f.Add(seeds[0], "", "")

	f.Fuzz(func(t *testing.T, ret []byte, nodeName, file string) {
		sock := filepath.Join(testutil.ShortTempDir(t), "qmp.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Skipf("cannot create socket at %s: %v", sock, err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = conn.Write([]byte(`{"QMP":{"version":{"qemu":{"major":9,"minor":0}}}}` + "\n"))
			dec := json.NewDecoder(conn)
			for {
				var req struct {
					Execute string `json:"execute"`
				}
				if err := dec.Decode(&req); err != nil {
					return
				}
				if req.Execute == "qmp_capabilities" {
					_, _ = conn.Write([]byte(`{"return":{}}` + "\n"))
					continue
				}
				// req.Execute is query-blockdev; answer with the fuzzed raw return.
				var buf bytes.Buffer
				buf.WriteString(`{"return":`)
				buf.Write(ret)
				buf.WriteString("}\n")
				_, _ = conn.Write(buf.Bytes())
				return
			}
		}()

		client, err := qmp.NewClient(context.Background(), sock)
		if err != nil {
			return
		}
		defer client.Close()

		got, herr := hasBlockdev(context.Background(), client, nodeName, file)

		var infos []qmp.BlockdevInfo
		if jerr := json.Unmarshal(ret, &infos); jerr != nil {
			if herr == nil {
				t.Fatalf("undecodable query-blockdev return %q reported no error (got=%v)", ret, got)
			}
			if got {
				t.Fatalf("undecodable query-blockdev return %q reported a match", ret)
			}
			return
		}
		if herr != nil {
			t.Fatalf("decodable query-blockdev return %q: hasBlockdev error %v", ret, herr)
		}
		want := false
		for _, info := range infos {
			if info.NodeName == nodeName && info.File == file {
				want = true
				break
			}
		}
		if got != want {
			t.Fatalf("hasBlockdev(%q,%q) on %q = %v, want %v (infos %+v)", nodeName, file, ret, got, want, infos)
		}
	})
}
