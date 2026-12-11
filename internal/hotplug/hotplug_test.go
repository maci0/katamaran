package hotplug

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/qmp"
	"github.com/maci0/katamaran/internal/testutil"
)

func TestRunCancelledContextExits130(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr bytes.Buffer
	code := Run(ctx, []string{"-o", "json", "/nonexistent.sock", "/nonexistent.img"}, &stdout, &stderr)
	if code != 130 {
		t.Fatalf("exit %d, want 130; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"kind":"interrupted"`) {
		t.Fatalf("want interrupted envelope; stderr: %s", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout: %q", stdout.String())
	}
}

func TestSchemaDeclaresInterrupted(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"schema"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), `"kind":"interrupted"`) || !strings.Contains(stdout.String(), `"exit_code":130`) {
		t.Fatalf("schema exit %d stdout: %s stderr: %s", code, stdout.String(), stderr.String())
	}
}

func TestRunSchema(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"schema"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), `"clispec":"0.3"`) || !strings.Contains(stdout.String(), buildinfo.Version) {
		t.Fatalf("schema code %d stdout %s stderr %s", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"-o", "json", "--nope"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), `"kind":"usage"`) {
		t.Fatalf("json usage code %d stderr %s", code, stderr.String())
	}
	stdout.Reset()
	code = Run(context.Background(), []string{"-o", "text", "version"}, &stdout, &stderr)
	if code != 0 || strings.HasPrefix(stdout.String(), "{") {
		t.Fatalf("text version %d %q", code, stdout.String())
	}
}

func TestRunHelpGoesToStdout(t *testing.T) {
	for _, flag := range []string{"--help", "-h"} {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), []string{flag}, &stdout, &stderr); code != 0 {
			t.Fatalf("Run(%s) code = %d, want 0", flag, code)
		}
		if stderr.Len() != 0 {
			t.Errorf("Run(%s) wrote to stderr: %q", flag, stderr.String())
		}
		if !strings.Contains(stdout.String(), "<qmp-socket> <disk-image>") {
			t.Errorf("Run(%s) stdout = %q, want the usage line", flag, stdout.String())
		}
	}
}

func TestRunRejectsWrongArgCount(t *testing.T) {
	for _, n := range []int{0, 1, 3} {
		args := make([]string, n)
		for i := range args {
			args[i] = "unused"
		}
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), args, &stdout, &stderr); code != 2 {
			t.Errorf("Run with %d args code = %d, want 2", n, code)
		}
		if stdout.Len() != 0 {
			t.Errorf("Run with %d args wrote to stdout: %q", n, stdout.String())
		}
		if !strings.Contains(stderr.String(), "<qmp-socket> <disk-image>") {
			t.Errorf("Run with %d args stderr = %q, want the usage line", n, stderr.String())
		}
	}
}

func TestRunRejectsUnknownFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"--nope"}, &stdout, &stderr); code != 2 {
		t.Errorf("Run with an unknown flag code = %d, want 2", code)
	}
}

// TestRunSendsBlockdevThenDeviceAdd drives the real QMP wire protocol
// against a stub server and asserts the two commands land in the order QEMU
// requires, with the arguments the migration topology depends on.
func TestRunSendsBlockdevThenDeviceAdd(t *testing.T) {
	var got []string
	sock := serveStubQMP(t, stubOptions{}, func(cmd string, args json.RawMessage) (string, bool) {
		got = append(got, cmd)
		switch cmd {
		case "query-blockdev":
			return `{"return":[]}`, true
		case "blockdev-add":
			var decoded qmp.BlockdevAddArgs
			decode(t, args, &decoded)
			if decoded.Driver != "raw" || decoded.NodeName != "drive-virtio-disk0" {
				t.Errorf("blockdev-add = %+v, want raw block node drive-virtio-disk0", decoded)
			}
			if decoded.File.Driver != "file" || decoded.File.Filename != "/disks/data.img" {
				t.Errorf("blockdev-add file = %+v, want file backend on /disks/data.img", decoded.File)
			}
		case "device_add":
			var decoded qmp.DeviceAddArgs
			decode(t, args, &decoded)
			if decoded.Driver != "virtio-blk-pci" || decoded.Drive != "drive-virtio-disk0" {
				t.Errorf("device_add = %+v, want virtio-blk-pci on drive-virtio-disk0", decoded)
			}
			// These two are the reason the tool exists: a different bus or
			// address on the destination breaks live migration.
			if decoded.Bus != "pci-bridge-0" || decoded.Addr != "0x8" {
				t.Errorf("device_add = %+v, want bus pci-bridge-0 addr 0x8", decoded)
			}
			if decoded.ID != "data-disk0" {
				t.Errorf("device_add id = %q, want data-disk0", decoded.ID)
			}
		default:
			t.Errorf("unexpected QMP command %q", cmd)
		}
		return "", false
	})

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{sock, "/disks/data.img"}, &stdout, &stderr); code != 0 {
		t.Fatalf("Run code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	// The callback only sees commands that arrived. Without this, a Run
	// that exits 0 after sending neither command still passes.
	if strings.Join(got, ",") != "query-blockdev,blockdev-add,device_add" {
		t.Fatalf("QMP commands = %v, want blockdev-add then device_add", got)
	}
	if stdout.Len() != 0 {
		t.Errorf("Run wrote to stdout: %q", stdout.String())
	}
}

func TestRunReportsQEMPErrors(t *testing.T) {
	var got []string
	sock := serveStubQMP(t, stubOptions{failBlockdev: true}, func(cmd string, _ json.RawMessage) (string, bool) {
		got = append(got, cmd)
		if cmd == "query-blockdev" {
			return `{"return":[]}`, true
		}
		return "", false
	})

	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{sock, "/disks/data.img"}, &stdout, &stderr)
	// A failed blockdev-add must stop the sequence: attaching the device
	// anyway leaves a virtio-blk pointing at a node that was never added.
	// The second query-blockdev is the lost-response recheck: the
	// failure was generic (backend still absent), so it must still
	// abort with code 1 below and no device_add.
	// serveStubQMP answers the failing blockdev-add itself, so the
	// callback records only the two query-blockdev calls (pre-check
	// and lost-response recheck); the add itself is absent here.
	if strings.Join(got, ",") != "query-blockdev,query-blockdev" {
		t.Fatalf("commands after a failed blockdev-add = %v, want pre-check and recheck queries only", got)
	}
	if strings.Contains(strings.Join(got, ","), "device_add") {
		t.Fatalf("device_add must not run after a failed blockdev-add: %v", got)
	}
	if code != 1 {
		t.Fatalf("Run code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "blockdev-add") {
		t.Errorf("stderr = %q, want it to name the failing command", stderr.String())
	}
}

func decode(t *testing.T, raw json.RawMessage, into any) {
	t.Helper()
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
}

type stubOptions struct {
	failBlockdev bool
}

// serveStubQMP runs a minimal QMP server: it sends the greeting, answers
// qmp_capabilities, then records the commands handle sees. With
// opts.failBlockdev set, blockdev-add is answered with a QMP error so the
// client's error path is exercised over a real socket rather than a fake
// transport. handle returns an explicit wire response when it wants one
// (query-blockdev), or ("", false) for the default {"return":{}}.
func serveStubQMP(t *testing.T, opts stubOptions, handle func(cmd string, args json.RawMessage) (string, bool)) string {
	t.Helper()

	// testutil.ShortTempDir, not t.TempDir(): Darwin's 104-byte sun_path cap
	// rejects the /var/folders/... path t.TempDir() returns (see testutil).
	path := filepath.Join(testutil.ShortTempDir(t), "qmp.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen %s: %v", path, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		// The client reads the greeting before sending qmp_capabilities.
		if _, err := conn.Write([]byte(`{"QMP":{"version":{"qemu":{"major":9,"minor":0}}}}` + "\n")); err != nil {
			return
		}
		dec := json.NewDecoder(conn)
		for {
			var req struct {
				Execute   string          `json:"execute"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := dec.Decode(&req); err != nil {
				return
			}
			if req.Execute == "qmp_capabilities" {
				if _, err := conn.Write([]byte(`{"return":{}}` + "\n")); err != nil {
					return
				}
				continue
			}

			// blockdev-add fails once, so the client stops before
			// device_add and the ordering assertion still holds.
			if req.Execute == "blockdev-add" && opts.failBlockdev {
				if _, err := conn.Write([]byte(`{"error":{"class":"GenericError","desc":"stubbed failure"}}` + "\n")); err != nil {
					return
				}
				continue
			}

			if resp, custom := handle(req.Execute, req.Arguments); custom {
				if _, err := conn.Write([]byte(resp + "\n")); err != nil {
					return
				}
			} else if _, err := conn.Write([]byte(`{"return":{}}` + "\n")); err != nil {
				return
			}
		}
	}()

	return path
}

// A rerun after a successful attach must converge: query-blockdev shows
// the backend already present for this image, so blockdev-add is skipped
// and a duplicate-id device_add error is success, not a failure. This is
// the e2e retry path, where the first run's response can be lost after
// QEMU applied both commands.
func TestRunBlockdevAddLostResponseRaceConverges(t *testing.T) {
	var got []string
	queries := 0
	sock := serveStubQMP(t, stubOptions{}, func(cmd string, _ json.RawMessage) (string, bool) {
		got = append(got, cmd)
		switch cmd {
		case "query-blockdev":
			queries++
			if queries == 1 {
				return `{"return":[]}`, true
			}
			return `{"return":[{"node-name":"drive-virtio-disk0","file":"/disks/data.img"}]}`, true
		case "blockdev-add":
			return `{"error":{"class":"GenericError","desc":"Duplicate ID 'drive-virtio-disk0' for node-name"}}`, true
		case "device_add":
			return `{"error":{"class":"GenericError","desc":"Device with id 'data-disk0' already exists"}}`, true
		default:
			return "", false
		}
	})
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{sock, "/disks/data.img"}, &stdout, &stderr); code != 0 {
		t.Fatalf("lost-response rerun code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if strings.Join(got, ",") != "query-blockdev,blockdev-add,query-blockdev,device_add" {
		t.Fatalf("commands = %v, want query-blockdev,blockdev-add,query-blockdev,device_add", got)
	}
}

func TestRunRerunIsIdempotent(t *testing.T) {
	var got []string
	sock := serveStubQMP(t, stubOptions{}, func(cmd string, _ json.RawMessage) (string, bool) {
		got = append(got, cmd)
		switch cmd {
		case "query-blockdev":
			return `{"return":[{"node-name":"drive-virtio-disk0","file":"/disks/data.img"}]}`, true
		case "device_add":
			return `{"error":{"class":"GenericError","desc":"Device with id 'data-disk0' already exists"}}`, true
		default:
			return "", false
		}
	})
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{sock, "/disks/data.img"}, &stdout, &stderr); code != 0 {
		t.Fatalf("rerun code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if strings.Join(got, ",") != "query-blockdev,device_add" {
		t.Fatalf("rerun commands = %v, want query-blockdev,device_add (no duplicate blockdev-add)", got)
	}
}

// A rerun where the device is gone but the backend remains (crash between
// blockdev-add and device_add on the first run) must still attach: the
// backend is reused, not re-added.
func TestRunRerunAfterPartialAttach(t *testing.T) {
	var got []string
	sock := serveStubQMP(t, stubOptions{}, func(cmd string, _ json.RawMessage) (string, bool) {
		got = append(got, cmd)
		if cmd == "query-blockdev" {
			return `{"return":[{"node-name":"drive-virtio-disk0","file":"/disks/data.img"}]}`, true
		}
		return "", false
	})
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{sock, "/disks/data.img"}, &stdout, &stderr); code != 0 {
		t.Fatalf("partial rerun code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if strings.Join(got, ",") != "query-blockdev,device_add" {
		t.Fatalf("partial rerun commands = %v, want query-blockdev,device_add", got)
	}
}
