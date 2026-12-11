package qmptest

import (
	"bufio"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

// TestStartFakeQMPSocketPathFitsSunPath pins the socket path budget. Darwin
// caps sockaddr_un.sun_path at 104 bytes, so a fake QMP server bound under
// testing.T.TempDir's long /var/folders/... path fails with a bare
// "bind: invalid argument" and takes the test with it.
func TestStartFakeQMPSocketPathFitsSunPath(t *testing.T) {
	t.Parallel()
	sock := StartFakeQMP(t, func(conn net.Conn) { holdUntilClosed(conn) })

	if len(sock) >= maxSocketPathLen {
		t.Fatalf("socket path is %d bytes, over the %d-byte sun_path limit: %s",
			len(sock), maxSocketPathLen, sock)
	}
	if got := filepath.Base(sock); got != socketName {
		t.Fatalf("socket file name = %q, want %q", got, socketName)
	}
}

// TestIsMigrateCommand pins the fake's command discrimination: only the bare
// "migrate" execute counts. A loose match (migrate-set-capabilities etc.)
// would make the non-shared happy-path fake answer STOP to a capabilities
// command and let a broken source sequence pass.
func TestIsMigrateCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		line string
		want bool
	}{
		{`{"execute":"migrate","arguments":{}}`, true},
		{`{"execute":"migrate-set-capabilities"}`, false},
		{`{"execute":"migrate-set-parameters"}`, false},
		{`{"execute":"migrate-incoming"}`, false},
		{`{"execute":"query-migrate"}`, false},
		{`{"execute":"migrate-cancel"}`, false},
		{`{"execute":"query-status"}`, false},
		{"", false},
	} {
		if got := IsMigrateCommand(tc.line); got != tc.want {
			t.Errorf("IsMigrateCommand(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

// TestStartScriptedQMPLongestKeyWins pins determinism: a line matching two
// keys ("migrate" inside "query-migrate") must get the longest key's
// response every run, not whichever map iteration lands first.
func TestStartScriptedQMPLongestKeyWins(t *testing.T) {
	t.Parallel()
	sock := StartScriptedQMP(t, map[string][]string{
		"migrate":       {`{"return":{"via":"short"}}`},
		"query-migrate": {`{"return":{"via":"long"}}`},
	})
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	readLine := func() string {
		t.Helper()
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return line
	}
	_ = readLine() // greeting
	if _, err := conn.Write([]byte("{\"execute\":\"qmp_capabilities\"}\n")); err != nil {
		t.Fatal(err)
	}
	_ = readLine() // handshake return
	for i := 0; i < 5; i++ {
		if _, err := conn.Write([]byte("{\"execute\":\"query-migrate\"}\n")); err != nil {
			t.Fatal(err)
		}
		if got := readLine(); !strings.Contains(got, `"via":"long"`) {
			t.Fatalf("replay %d: got %q, want longest-key response", i, got)
		}
	}
}

func holdUntilClosed(conn net.Conn) {
	buf := make([]byte, 1024)
	for {
		if _, err := conn.Read(buf); err != nil {
			return
		}
	}
}
