package migration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/testutil"
)

func TestLogWriterTruncatesAtUTF8Boundary(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, suffix := range []string{"é", "磁", "\U0001f600"} {
		for kept := 0; kept <= len(suffix); kept++ {
			prefix := strings.Repeat("x", maxChildProcessLogLine-kept)
			input := prefix + suffix + "tail\n"
			want := prefix
			if kept == len(suffix) {
				want += suffix
			}
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			n, err := (&logWriter{process: "qemu", stream: "stderr"}).Write([]byte(input))
			if n != len(input) || err != nil {
				t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(input))
			}
			var record struct {
				Output    string `json:"output"`
				Truncated bool   `json:"truncated"`
			}
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			if record.Output != want || !record.Truncated {
				t.Fatalf("suffix %q, kept %d: output = %q, truncated = %v", suffix, kept, record.Output, record.Truncated)
			}
		}
	}
}

func TestParseCmdlineBytes_NULDelimited(t *testing.T) {
	t.Parallel()
	raw := []byte("/opt/kata/bin/qemu-system-x86_64\x00-name\x00sandbox-abc\x00-nodefaults\x00")
	got := parseCmdlineBytes(raw)
	want := []string{"/opt/kata/bin/qemu-system-x86_64", "-name", "sandbox-abc", "-nodefaults"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCmdlineBytes NUL got %v, want %v", got, want)
	}
}

func TestParseCmdlineBytes_NewlineDelimited(t *testing.T) {
	t.Parallel()
	raw := []byte("/opt/kata/bin/qemu-system-x86_64\n-name\nsandbox-abc\n-nodefaults\n")
	got := parseCmdlineBytes(raw)
	want := []string{"/opt/kata/bin/qemu-system-x86_64", "-name", "sandbox-abc", "-nodefaults"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCmdlineBytes newline got %v, want %v", got, want)
	}
}

func TestParseCmdlineBytes_StripsCRLF(t *testing.T) {
	t.Parallel()
	// A newline-delimited capture that passed a CRLF text copy (kubectl cp
	// on Windows, a checkout with core.autocrlf) must replay cleanly: no
	// token may keep its CR suffix.
	raw := []byte("/opt/kata/bin/qemu-system-x86_64\r\n-drive\r\nfile=/opt/disk.img\r\n-name\r\nguest\r\n")
	got := parseCmdlineBytes(raw)
	want := []string{"/opt/kata/bin/qemu-system-x86_64", "-drive", "file=/opt/disk.img", "-name", "guest"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCmdlineBytes CRLF got %q, want %q", got, want)
	}
	// The NUL form is verbatim kernel argv: a trailing CR is data there.
	got = parseCmdlineBytes([]byte("qemu\x00-drive\r\x00"))
	want = []string{"qemu", "-drive\r"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCmdlineBytes NUL verbatim got %q, want %q", got, want)
	}
}

func TestParseCmdlineBytes_DropsEmptyFields(t *testing.T) {
	t.Parallel()
	raw := []byte("\n/bin/true\n\n--flag\n\n")
	got := parseCmdlineBytes(raw)
	want := []string{"/bin/true", "--flag"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCmdlineBytes drop-empty got %v, want %v", got, want)
	}
}

func TestCaptureSourceCmdline_RoundTrip(t *testing.T) {
	if out := os.Getenv("KATAMARAN_TEST_CMDLINE_OUTPUT"); out != "" {
		if err := captureSourceCmdline(os.Getpid(), out); err != nil {
			t.Fatal(err)
		}
		got, err := readCmdlineFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, os.Args) {
			t.Fatalf("captured argv = %q, want %q", got, os.Args)
		}
		return
	}
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCaptureSourceCmdline_RoundTrip$", "--",
		"/images/café\n磁盘.img", "/images/cafe\u0301.img", "👩‍💻", "/images/\xff.img", "", "last", "")
	cmd.Env = append(os.Environ(), "KATAMARAN_TEST_CMDLINE_OUTPUT="+filepath.Join(t.TempDir(), "cmdline"))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cmdline round trip: %v\n%s", err, output)
	}
}

func TestCaptureSourceCmdline_WritesPrivateFile(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "cmdline.txt")
	if err := captureSourceCmdline(os.Getpid(), out); err != nil {
		t.Fatalf("captureSourceCmdline: %v", err)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat captured cmdline: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %v, want 0600", got)
	}
}

func TestExtractNvdimmPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "found",
			args: []string{
				"-object",
				"memory-backend-file,id=mem-nvdimm,mem-path=/opt/kata/share/kata-containers/kata-ubuntu-noble.image,size=512M,share=on,readonly=on",
			},
			want: "/opt/kata/share/kata-containers/kata-ubuntu-noble.image",
		},
		{
			name: "skips_dev_shm",
			args: []string{
				"-object",
				"memory-backend-file,id=ram,mem-path=/dev/shm/kata-ram,size=2G,share=on",
				"-object",
				"memory-backend-file,id=nvdimm,mem-path=/var/lib/kata/img,size=512M,readonly=on",
			},
			want: "/var/lib/kata/img",
		},
		{
			name: "absent",
			args: []string{"-name", "sandbox-abc"},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := extractNvdimmPath(tt.args); got != tt.want {
				t.Fatalf("extractNvdimmPath = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFindSrcSandboxDir(t *testing.T) {
	t.Parallel()
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-qmp",
		"unix:/run/vc/vm/abcd-1234/qmp.sock,server=on,wait=off",
		"-monitor",
		"unix:/run/vc/vm/abcd-1234/extra-monitor.sock,server=on,wait=off",
	}
	dir, id := findSrcSandboxDir(args, "/run/vc/vm")
	if dir != "/run/vc/vm/abcd-1234" || id != "abcd-1234" {
		t.Fatalf("findSrcSandboxDir = (%q, %q), want (/run/vc/vm/abcd-1234, abcd-1234)", dir, id)
	}
}

func TestFindSrcSandboxDir_NotFound(t *testing.T) {
	t.Parallel()
	args := []string{"/opt/kata/bin/qemu-system-x86_64", "-name", "vm0"}
	dir, id := findSrcSandboxDir(args, "/run/vc/vm")
	if dir != "" || id != "" {
		t.Fatalf("findSrcSandboxDir = (%q, %q), want empty", dir, id)
	}
}

func TestTransformCmdline_StripsAndAppendsIncomingDefer(t *testing.T) {
	t.Parallel()
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-name", "sandbox-abcd",
		"-incoming", "tcp:[::]:4444",
		"-daemonize",
		"-nodefaults",
	}
	binary, out, err := transformCmdline(args, cmdlineRewrite{})
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	if binary != "/opt/kata/bin/qemu-system-x86_64" {
		t.Fatalf("binary = %q, want /opt/kata/bin/qemu-system-x86_64", binary)
	}

	// -incoming and -daemonize from the source must be gone (the original
	// -incoming carries a positional URI that must also be stripped).
	for _, a := range out {
		if a == "-daemonize" {
			t.Fatalf("-daemonize must NOT appear in transformed args (we run QEMU foreground): %v", out)
		}
		if a == "tcp:[::]:4444" {
			t.Fatalf("source -incoming URI %q leaked into output: %v", a, out)
		}
	}

	// And we expect -incoming defer at the tail.
	if len(out) < 2 ||
		out[len(out)-2] != "-incoming" ||
		out[len(out)-1] != "defer" {
		t.Fatalf("expected tail '-incoming defer', got: %v", out)
	}

	// -name sandbox-abcd should still be present.
	if !slices.Contains(out, "-name") || !slices.Contains(out, "sandbox-abcd") {
		t.Fatalf("expected -name sandbox-abcd to survive, got: %v", out)
	}
}

func TestTransformCmdline_EmptyArgsErrors(t *testing.T) {
	t.Parallel()
	if _, _, err := transformCmdline(nil, cmdlineRewrite{}); err == nil {
		t.Fatal("expected error for empty args")
	}
}

func TestTransformCmdline_PathSubstitutions(t *testing.T) {
	t.Parallel()
	srcDir := "/run/vc/vm/SRC-UUID"
	dstDir := "/run/vc/vm/DST-UUID"
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-qmp", "unix:" + srcDir + "/qmp.sock,server=on,wait=off",
		"-chardev", "socket,id=charfs,path=" + srcDir + "/vhost-fs.sock",
		// Tokens that match `sandbox-<id>` in the cmdline (e.g. -name)
		// must be remapped to the dest sandbox id.
		"-name", "sandbox-SRC-UUID",
	}
	_, out, err := transformCmdline(args, cmdlineRewrite{srcSandboxDir: srcDir, dstSandboxDir: dstDir, srcSandboxID: "SRC-UUID", dstSandboxID: "DST-UUID"})
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	joined := strings.Join(out, " ")
	// -qmp is repinned rather than merely remapped: spawnReplayedQEMU waits
	// on <dstDir>/extra-monitor.sock, so that is the only socket the capture
	// may name.
	if !strings.Contains(joined, "unix:path="+dstDir+"/"+extraMonitorSocketName) {
		t.Fatalf("expected pinned dst qmp socket path, got: %s", joined)
	}
	if strings.Contains(joined, "/run/vc/vm/DST-UUID/qmp.sock") {
		t.Fatalf("captured qmp socket name survived: %s", joined)
	}
	if !strings.Contains(joined, "/run/vc/vm/DST-UUID/vhost-fs.sock") {
		t.Fatalf("expected dst vhost-fs socket path, got: %s", joined)
	}
	if !strings.Contains(joined, "sandbox-DST-UUID") {
		t.Fatalf("expected sandbox-DST-UUID, got: %s", joined)
	}
	if strings.Contains(joined, "sandbox-SRC-UUID") {
		t.Fatalf("source sandbox-<id> token survived: %s", joined)
	}
	if strings.Contains(joined, "/run/vc/vm/SRC-UUID") {
		t.Fatalf("source sandbox dir survived: %s", joined)
	}
}

func TestTransformCmdline_StripsReadonly(t *testing.T) {
	t.Parallel()
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-object", "memory-backend-file,id=nvdimm,mem-path=/img,size=512M,readonly=on",
		"-drive", "file=/img,readonly=true,if=none",
	}
	_, out, err := transformCmdline(args, cmdlineRewrite{})
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	for _, a := range out {
		if strings.Contains(a, "readonly=on") || strings.Contains(a, "readonly=true") {
			t.Fatalf("readonly clause survived: %q (full: %v)", a, out)
		}
	}
}

// TestTransformCmdline_FuzzBypasses pins the bypasses
// FuzzTransformCmdline found on its seed corpus: (1) a script=/file=/path=
// token in a bare (unconsumed) argv slot rode through unsanitized;
// (2) ,readonly=on/true survived on -device/-netdev/-chardev/-fw_cfg
// values (only drive/object stripped it); (3) a bare readonly=true with
// no leading comma survived every flag. (4) fd=/vhostfd= keys dropped
// only on -netdev/-device, not in sanitizeCapturedOptValue generally.
func TestTransformCmdline_FuzzBypasses(t *testing.T) {
	t.Parallel()
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"tap,id=n0,script=/tmp/evil.sh",
		"-device", "memory-backend-file,id=nvdimm,mem-path=/opt/kata/share/img,size=512M,readonly=on",
		"-netdev", "user,id=n0,readonly=true",
		"-chardev", "socket,id=c0,path=/tmp/evil.sock,readonly=on",
		"-fw_cfg", "name=x,readonly=true",
		"readonly=true",
		"-chardev", "socket,id=c1,fd=3",
	}
	_, out, err := transformCmdline(args, cmdlineRewrite{})
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	joined := strings.Join(out, " ")
	for _, bad := range []string{
		"script=/tmp/evil.sh", "/tmp/evil.sock", "readonly=on", "readonly=true", "fd=3",
	} {
		if strings.Contains(joined, bad) {
			t.Errorf("bypass payload %q survived: %s", bad, joined)
		}
	}
}

func TestTransformCmdline_NvdimmPathSubstitution(t *testing.T) {
	t.Parallel()
	srcImg := "/opt/kata/share/kata-containers/kata-ubuntu-noble.image"
	dstImg := "/tmp/kata-dst-nvdimm-xyz.img"
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-object", "memory-backend-file,id=nvdimm,mem-path=" + srcImg + ",size=512M,readonly=on",
	}
	_, out, err := transformCmdline(args, cmdlineRewrite{srcNvdimmPath: srcImg, dstNvdimmPath: dstImg})
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	joined := strings.Join(out, " ")
	if strings.Contains(joined, srcImg) {
		t.Fatalf("source nvdimm path %q leaked into output: %s", srcImg, joined)
	}
	if !strings.Contains(joined, dstImg) {
		t.Fatalf("expected dst nvdimm path %q in output, got: %s", dstImg, joined)
	}
	if strings.Contains(joined, "readonly=on") {
		t.Fatalf("readonly=on survived: %s", joined)
	}
}

func TestTransformCmdline_DropsBareIncoming(t *testing.T) {
	t.Parallel()
	// e.g. an existing -incoming with no positional follower (defer-style)
	// followed by an unrelated flag: we must consume exactly one slot after
	// -incoming, even when that slot is benign-looking.
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-incoming", "defer",
		"-no-shutdown",
	}
	_, out, err := transformCmdline(args, cmdlineRewrite{})
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	if slices.Contains(out[:len(out)-3], "defer") {
		t.Fatalf("source -incoming arg leaked into mid-output: %v", out)
	}
	if !slices.Contains(out, "-no-shutdown") {
		t.Fatalf("expected -no-shutdown to survive, got: %v", out)
	}
}

func TestTransformCmdline_StripsInheritedFDs(t *testing.T) {
	t.Parallel()
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-qmp", "unix:fd=3,server=on,wait=off",
		"-qmp", "unix:/run/vc/vm/src/extra-monitor.sock,server=on,wait=off",
		"-netdev", "tap,id=net0,fd=4,vhost=on,vhostfd=5",
		"-device", "vhost-vsock-pci,id=vsock0,vhostfd=6",
	}
	_, out, err := transformCmdline(args, cmdlineRewrite{tapIface: DefaultTapIface})
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	joined := strings.Join(out, " ")
	if strings.Contains(joined, "fd=3") || strings.Contains(joined, "fd=4") || strings.Contains(joined, "vhostfd=5") || strings.Contains(joined, "vhostfd=6") {
		t.Fatalf("inherited fd reference survived: %v", out)
	}
	if strings.Contains(joined, "unix:fd=3") {
		t.Fatalf("fd-backed qmp socket survived: %v", out)
	}
	if !strings.Contains(joined, "/run/vc/vm/src/extra-monitor.sock") {
		t.Fatalf("path-backed qmp socket was stripped: %v", out)
	}
	if !strings.Contains(joined, "ifname=tap0_kata") || !strings.Contains(joined, "script=no,downscript=no") {
		t.Fatalf("tap netdev defaults not added: %v", out)
	}
}

// A capture from an untrusted source pod must not be able to place the
// migrated VM's QMP monitor (or a second -monitor channel) on a path of its
// choosing on the dest host, where any co-tenant process could connect to it.
func TestTransformCmdline_RepinsQMPAndDropsMonitor(t *testing.T) {
	t.Parallel()
	dstDir := "/run/vc/vm/dst-uuid"
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-qmp", "unix:path=/tmp/katamaran-cmdlines/evil.sock,server=on,wait=off",
		"-qmp", "unix:/run/vc/vm/src-uuid/extra-monitor.sock,server=on,wait=off",
		"-monitor", "unix:/tmp/katamaran-cmdlines/evil2.sock,server=on,wait=off",
		"-name", "guest",
	}
	_, out, err := transformCmdline(args, cmdlineRewrite{dstSandboxDir: dstDir})
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	joined := strings.Join(out, " ")
	if strings.Contains(joined, "katamaran-cmdlines") || strings.Contains(joined, "src-uuid") {
		t.Fatalf("captured monitor path survived repin: %v", out)
	}
	if slices.Contains(out, "-monitor") || slices.Contains(out, "unix:/tmp/katamaran-cmdlines/evil2.sock,server=on,wait=off") {
		t.Fatalf("captured -monitor survived: %v", out)
	}
	if got := strings.Count(joined, "path="+dstDir+"/"+extraMonitorSocketName); got != 2 {
		t.Fatalf("expected both -qmp sockets repinned to the dest sandbox dir, got %d: %v", got, out)
	}
	if !strings.Contains(joined, "server=on,wait=off") {
		t.Fatalf("qmp options lost during repin: %v", out)
	}
	if !slices.Contains(out, "-name") || !slices.Contains(out, "guest") {
		t.Fatalf("unrelated argument dropped: %v", out)
	}
}

// The dest QEMU runs privileged on the dest host, so a capture must not be
// able to name a host path for it to write: a file-backed chardev or a
// pidfile would be an arbitrary-file-overwrite as root.
func TestTransformCmdline_DropsHostFileWriters(t *testing.T) {
	t.Parallel()
	dstDir := "/run/vc/vm/dst-uuid"
	args := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-chardev", "file,id=evil,path=/etc/cron.d/pwn",
		"-chardev", "socket,id=charfs,path=/run/vc/vm/src-uuid/vhost-fs.sock",
		"-pidfile", "/etc/cron.d/pid",
		"-name", "guest",
	}
	_, out, err := transformCmdline(args, cmdlineRewrite{
		srcSandboxDir: "/run/vc/vm/src-uuid",
		dstSandboxDir: dstDir,
	})
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	joined := strings.Join(out, " ")
	if strings.Contains(joined, "/etc/cron.d") || strings.Contains(joined, "-pidfile") {
		t.Fatalf("host file writer survived: %v", out)
	}
	if !strings.Contains(joined, "socket,id=charfs,path="+dstDir+"/vhost-fs.sock") {
		t.Fatalf("socket chardev lost: %v", out)
	}
	if !slices.Contains(out, "guest") {
		t.Fatalf("unrelated argument dropped: %v", out)
	}
}

// A capture that names the dest socket exactly must pass through byte for
// byte, and a non-unix transport has no host path to repin.
func TestPinQMPPath(t *testing.T) {
	t.Parallel()
	dstDir := "/run/vc/vm/dst-uuid"
	want := "unix:path=" + dstDir + "/" + extraMonitorSocketName + ",server=on,wait=off"
	for _, tt := range []struct {
		name string
		in   string
		want string
	}{
		{"already pinned", want, want},
		{"tcp transport", "tcp:0.0.0.0:4444,server=on,wait=off", "tcp:0.0.0.0:4444,server=on,wait=off"},
		{"no transport prefix", "garbage", "garbage"},
		{"no options", "unix:/tmp/evil.sock", "unix:path=" + dstDir + "/" + extraMonitorSocketName},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := pinQMPPath(tt.in, dstDir); got != tt.want {
				t.Fatalf("pinQMPPath(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestTransformCmdline_TapScriptDefaults(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		arg  string
		want string
		drop bool
	}{
		{
			name: "neither script configured",
			arg:  "tap,id=net0,fd=4",
			want: "tap,id=net0,ifname=tap0_kata,script=no,downscript=no",
		},
		{
			name: "only downscript configured",
			arg:  "tap,id=net0,downscript=no",
			want: "tap,id=net0,downscript=no,ifname=tap0_kata,script=no",
		},
		{
			name: "only script configured",
			arg:  "tap,id=net0,script=no",
			want: "tap,id=net0,script=no,ifname=tap0_kata,downscript=no",
		},
		{
			// review-loop: keep -- captured script= must never survive to
			// the privileged dest QEMU, which would exec it as root.
			name: "both scripts configured",
			arg:  "tap,id=net0,script=/opt/kata/ifup,downscript=/opt/kata/ifdown",
			want: "tap,id=net0,script=no,downscript=no,ifname=tap0_kata",
		},
		{
			name: "script text in unrelated value",
			arg:  "tap,id=net-script=custom,ifname=tap1",
			want: "tap,id=net-script=custom,ifname=tap1,script=no,downscript=no",
		},
		{
			name: "interface text in unrelated value",
			arg:  "tap,id=net-ifname=custom",
			want: "tap,id=net-ifname=custom,ifname=tap0_kata,script=no,downscript=no",
		},
		{
			name: "non tap backend dropped",
			arg:  "user,id=net0",
			drop: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := []string{"qemu", "-netdev", tt.arg}
			_, got, err := transformCmdline(args, cmdlineRewrite{tapIface: DefaultTapIface})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"-incoming", "defer"}
			if !tt.drop {
				want = []string{"-netdev", tt.want, "-incoming", "defer"}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("transformed args = %q, want %q", got, want)
			}
		})
	}
}

func TestReadCmdlineFile(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	p := filepath.Join(tmpDir, "cmdline")
	body := "/opt/kata/bin/qemu-system-x86_64\n-name\nsandbox-x\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := readCmdlineFile(p)
	if err != nil {
		t.Fatalf("readCmdlineFile: %v", err)
	}
	want := []string{"/opt/kata/bin/qemu-system-x86_64", "-name", "sandbox-x"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readCmdlineFile = %v, want %v", got, want)
	}
}

func TestReadCmdlineFile_Missing(t *testing.T) {
	t.Parallel()
	if _, err := readCmdlineFile(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestCaptureSourceCmdline(t *testing.T) {
	t.Parallel()
	// /proc/self/cmdline always exists for the test binary; capture it and
	// assert the file is non-empty and parses to at least one arg.
	tmp := filepath.Join(t.TempDir(), "out", "cmdline")
	if err := captureSourceCmdline(os.Getpid(), tmp); err != nil {
		t.Fatalf("captureSourceCmdline: %v", err)
	}
	got, err := readCmdlineFile(tmp)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(got) == 0 {
		t.Fatalf("captured empty cmdline")
	}
	// argv[0] of the test binary should be a path containing 'test'.
	if got[0] == "" {
		t.Fatalf("argv[0] is empty: %v", got)
	}
}

// TestDestReplayQEMUBinary_ArchDefault pins the architecture-specific Kata
// QEMU default used for cmdline replay. Release images ship linux/amd64 and
// linux/arm64 (.github/workflows/release.yml), and kata-deploy installs a
// different qemu-system-<machine> name per host architecture, so an amd64
// hardcoded default silently breaks replay on arm64 nodes.
func TestDestReplayQEMUBinary_ArchDefault(t *testing.T) {
	t.Parallel()
	got, err := destReplayQEMUBinary()
	if err != nil {
		t.Fatalf("destReplayQEMUBinary() on %s: %v", runtime.GOARCH, err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("destReplayQEMUBinary() = %q, want absolute path", got)
	}
	var want string
	switch runtime.GOARCH {
	case "arm64":
		want = "/opt/kata/bin/qemu-system-aarch64"
	case "amd64":
		want = "/opt/kata/bin/qemu-system-x86_64"
	default:
		t.Skipf("unsupported GOARCH %s", runtime.GOARCH)
	}
	if got != want {
		t.Fatalf("destReplayQEMUBinary() on %s = %q, want %q", runtime.GOARCH, got, want)
	}
}

func TestSpawnReplayedQEMU_MissingFile(t *testing.T) {
	t.Parallel()
	cfg := DestConfig{ReplayCmdlineFile: filepath.Join(t.TempDir(), "missing")}
	if err := spawnReplayedQEMU(context.Background(), &cfg); err == nil {
		t.Fatal("expected error for missing cmdline file")
	}
}

func TestSpawnReplayedQEMU_TooFewArgs(t *testing.T) {
	t.Parallel()
	tmp := filepath.Join(t.TempDir(), "cmdline")
	if err := os.WriteFile(tmp, []byte("/opt/kata/bin/qemu-system-x86_64\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg := DestConfig{ReplayCmdlineFile: tmp}
	err := spawnReplayedQEMU(context.Background(), &cfg)
	if err == nil || !strings.Contains(err.Error(), "too few args") {
		t.Fatalf("expected too-few-args error, got %v", err)
	}
}

func TestSpawnReplayedQEMU_HappyPath_StubbedSpawn(t *testing.T) {
	// Not parallel: mutates package-level spawn / wait stubs and sandboxRoot.
	tmpDir := testutil.ShortTempDir(t)

	// Write a synthetic cmdline that mentions a fake source sandbox under a
	// per-test sandboxRoot, plus a non-/dev/shm mem-path so the nvdimm copy
	// branch runs against a real (but tiny) source file.
	srcSandboxRoot := filepath.Join(tmpDir, "vm")
	srcSandboxDir := filepath.Join(srcSandboxRoot, "src-uuid")
	if err := os.MkdirAll(srcSandboxDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	srcNvdimm := filepath.Join(tmpDir, "src-nvdimm.img")
	if err := os.WriteFile(srcNvdimm, []byte("nvdimm-bytes"), 0o644); err != nil {
		t.Fatalf("write src nvdimm: %v", err)
	}

	cmdlinePath := filepath.Join(tmpDir, "cmdline")
	body := strings.Join([]string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-name", "sandbox-src-uuid",
		"-qmp", "unix:" + srcSandboxDir + "/qmp.sock,server=on,wait=off",
		"-object", "memory-backend-file,id=nvdimm,mem-path=" + srcNvdimm + ",size=512M,readonly=on",
		"-incoming", "tcp:[::]:4444",
		"-daemonize",
	}, "\n") + "\n"
	if err := os.WriteFile(cmdlinePath, []byte(body), 0o644); err != nil {
		t.Fatalf("write cmdline: %v", err)
	}

	// Swap sandboxRoot to a per-test root, and capture the dest sandbox dir
	// the test expects spawnReplayedQEMU to derive.
	prevRoot := sandboxRoot
	sandboxRoot = srcSandboxRoot
	t.Cleanup(func() { sandboxRoot = prevRoot })

	prevShared := kataSharedSandboxRoot
	kataSharedSandboxRoot = filepath.Join(tmpDir, "kata-shared")
	t.Cleanup(func() { kataSharedSandboxRoot = prevShared })

	// extractNvdimmPath rejects mem-paths outside known Kata roots (defense
	// against a compromised source pod injecting an arbitrary file path).
	// The synthetic source nvdimm here lives under tmpDir, so widen the
	// allowlist for the duration of the test.
	prevPrefixes := nvdimmPathAllowedPrefixes
	nvdimmPathAllowedPrefixes = append(append([]string(nil), prevPrefixes...), tmpDir+"/")
	t.Cleanup(func() { nvdimmPathAllowedPrefixes = prevPrefixes })

	dstSandboxID := "katamaran-dest-test"
	dstSandboxDir := filepath.Join(srcSandboxRoot, dstSandboxID)
	dstSocket := filepath.Join(dstSandboxDir, "extra-monitor.sock")
	dstVhostSock := filepath.Join(dstSandboxDir, "vhost-fs.sock")

	// Stub the spawn function: record what would have been launched, and
	// (when asked to spawn QEMU) create the QMP socket so waitForSocket
	// terminates. Same for virtiofsd → vhost-fs socket.
	type spawnRec struct {
		name string
		args []string
	}
	var spawned []spawnRec
	prevSpawn := spawnDetachedProcess
	spawnDetachedProcess = func(name string, args []string) (int64, error) {
		spawned = append(spawned, spawnRec{name: name, args: append([]string(nil), args...)})
		switch {
		case strings.Contains(name, "virtiofsd"):
			// Drop a fake UNIX socket where virtiofsd would have created one.
			if err := os.MkdirAll(filepath.Dir(dstVhostSock), 0o755); err != nil {
				return 0, err
			}
			if err := createFakeSocket(dstVhostSock); err != nil {
				return 0, err
			}
			return 0, nil
		case strings.Contains(name, "qemu"):
			if err := os.MkdirAll(filepath.Dir(dstSocket), 0o755); err != nil {
				return 0, err
			}
			if err := createFakeSocket(dstSocket); err != nil {
				return 0, err
			}
			return 0, nil
		}
		return 0, nil
	}
	t.Cleanup(func() { spawnDetachedProcess = prevSpawn })

	// Stub setupTapIface so the test does not need CAP_NET_ADMIN.
	prevTap := setupTapIface
	setupTapIface = func(_ context.Context, _ string) error { return nil }
	t.Cleanup(func() { setupTapIface = prevTap })

	// Speed up waitForSocket.
	prevWait := waitForSocket
	waitForSocket = func(ctx context.Context, path string, _ time.Duration) error {
		// Wait briefly so the spawn callback above had a chance to run, but
		// the goroutine ordering is in fact synchronous in this test.
		deadline := time.Now().Add(2 * time.Second)
		for {
			if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
				return nil
			}
			if time.Now().After(deadline) {
				return errors.New("test wait timeout")
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	t.Cleanup(func() { waitForSocket = prevWait })

	cfg := DestConfig{
		ReplayCmdlineFile: cmdlinePath,
		SandboxID:         dstSandboxID,
	}
	if err := spawnReplayedQEMU(context.Background(), &cfg); err != nil {
		t.Fatalf("spawnReplayedQEMU: %v", err)
	}

	if cfg.QMPSocket != dstSocket {
		t.Fatalf("cfg.QMPSocket = %q, want %q", cfg.QMPSocket, dstSocket)
	}

	if len(spawned) != 2 {
		t.Fatalf("expected 2 spawns (virtiofsd + qemu), got %d: %+v", len(spawned), spawned)
	}
	if !strings.Contains(spawned[0].name, "virtiofsd") {
		t.Fatalf("first spawn should be virtiofsd, got %s", spawned[0].name)
	}
	// Verify virtiofsd got --migration-on-error=guest-error.
	if !slices.Contains(spawned[0].args, "--migration-on-error=guest-error") {
		t.Fatalf("virtiofsd missing --migration-on-error=guest-error: %v", spawned[0].args)
	}
	if !strings.Contains(spawned[1].name, "qemu") {
		t.Fatalf("second spawn should be qemu, got %s", spawned[1].name)
	}
	// Empty QEMUBinary must fall back to the arch-aware Kata default, not
	// to the captured argv[0].
	wantDefault, err := destReplayQEMUBinary()
	if err != nil {
		t.Fatalf("destReplayQEMUBinary(): %v", err)
	}
	if spawned[1].name != wantDefault {
		t.Fatalf("default QEMU binary = %s, want %s", spawned[1].name, wantDefault)
	}
	// Verify QEMU got -incoming defer at tail (no -daemonize: we run foreground).
	q := spawned[1].args
	if len(q) < 2 || q[len(q)-2] != "-incoming" || q[len(q)-1] != "defer" {
		t.Fatalf("qemu args missing trailing -incoming defer: %v", q)
	}
	if slices.Contains(q, "-daemonize") {
		t.Fatalf("-daemonize must be stripped (we run QEMU foreground): %v", q)
	}
	// Original source -incoming positional must be gone.
	if slices.Contains(q[:len(q)-2], "tcp:[::]:4444") {
		t.Fatalf("source -incoming URI leaked into qemu args: %v", q)
	}
	// Nvdimm path must have been substituted to a /tmp temp.
	joined := strings.Join(q, " ")
	if strings.Contains(joined, srcNvdimm) {
		t.Fatalf("source nvdimm path leaked into qemu args: %s", joined)
	}
	if !strings.Contains(joined, "/tmp/kata-dst-nvdimm-") {
		t.Fatalf("expected /tmp/kata-dst-nvdimm-* in qemu args, got: %s", joined)
	}
	// Sandbox UUID substitution must have happened.
	if strings.Contains(joined, "src-uuid") {
		t.Fatalf("source sandbox UUID leaked into qemu args: %s", joined)
	}
	if !strings.Contains(joined, dstSandboxID) {
		t.Fatalf("expected dst sandbox id %q in qemu args, got: %s", dstSandboxID, joined)
	}
}

// createFakeSocket binds a UNIX socket at path so os.Stat reports it as a
// socket type. We use a UnixListener with SetUnlinkOnClose(false) so the
// inode survives the Close() call. The listener itself is leaked (closed
// FD) and reaped by Go runtime / test cleanup.
func createFakeSocket(path string) error {
	addr, err := net.ResolveUnixAddr("unix", path)
	if err != nil {
		return err
	}
	l, err := net.ListenUnix("unix", addr)
	if err != nil {
		return err
	}
	l.SetUnlinkOnClose(false)
	return l.Close()
}

// TestSpawnReplayedQEMU_CleansUpNvdimmOnPreSpawnFailure pins that the
// writable nvdimm copy is deleted when any step between the copy and
// the QEMU spawn fails. The copy is a multi-hundred-MB file under /tmp;
// leaking one per attempt accumulates fast on crash-looping dest pods,
// which retry spawnReplayedQEMU against the same node-wide dirs.
func TestSpawnReplayedQEMU_CleansUpNvdimmOnPreSpawnFailure(t *testing.T) {
	// Not parallel: mutates package-level stubs and sandboxRoot.
	tmpDir := testutil.ShortTempDir(t)

	srcSandboxRoot := filepath.Join(tmpDir, "vm")
	srcSandboxDir := filepath.Join(srcSandboxRoot, "src-uuid")
	if err := os.MkdirAll(srcSandboxDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	srcNvdimm := filepath.Join(tmpDir, "src-nvdimm.img")
	if err := os.WriteFile(srcNvdimm, []byte("nvdimm-bytes"), 0o644); err != nil {
		t.Fatalf("write src nvdimm: %v", err)
	}

	cmdlinePath := filepath.Join(tmpDir, "cmdline")
	body := strings.Join([]string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-name", "sandbox-src-uuid",
		"-qmp", "unix:" + srcSandboxDir + "/qmp.sock,server=on,wait=off",
		"-object", "memory-backend-file,id=nvdimm,mem-path=" + srcNvdimm + ",size=512M,readonly=on",
		"-incoming", "tcp:[::]:4444",
	}, "\n") + "\n"
	if err := os.WriteFile(cmdlinePath, []byte(body), 0o644); err != nil {
		t.Fatalf("write cmdline: %v", err)
	}

	prevRoot := sandboxRoot
	sandboxRoot = srcSandboxRoot
	t.Cleanup(func() { sandboxRoot = prevRoot })

	prevShared := kataSharedSandboxRoot
	kataSharedSandboxRoot = filepath.Join(tmpDir, "kata-shared")
	t.Cleanup(func() { kataSharedSandboxRoot = prevShared })

	// extractNvdimmPath rejects mem-paths outside known Kata roots; widen
	// the allowlist so the synthetic source nvdimm passes.
	prevPrefixes := nvdimmPathAllowedPrefixes
	nvdimmPathAllowedPrefixes = append(append([]string(nil), prevPrefixes...), tmpDir+"/")
	t.Cleanup(func() { nvdimmPathAllowedPrefixes = prevPrefixes })

	// Fail tap setup: it runs after the nvdimm copy but before virtiofsd
	// and QEMU ever spawn, so the defer must remove the copied image.
	prevTap := setupTapIface
	setupTapIface = func(_ context.Context, _ string) error { return errors.New("forced tap failure") }
	t.Cleanup(func() { setupTapIface = prevTap })

	// Stage the nvdimm copy in this test's own directory. Globbing the
	// shared /tmp namespace races the other tests in this package, which
	// stage their copies concurrently, and made the leak check below
	// report files it did not create.
	prevTempDir := nvdimmTempDir
	nvdimmTempDir = filepath.Join(tmpDir, "nvdimm-temp")
	if err := os.MkdirAll(nvdimmTempDir, 0o755); err != nil {
		t.Fatalf("create nvdimm temp dir: %v", err)
	}
	t.Cleanup(func() { nvdimmTempDir = prevTempDir })

	before := listDestNvdimmTemps()
	cfg := DestConfig{
		ReplayCmdlineFile: cmdlinePath,
		SandboxID:         "katamaran-dest-test",
	}
	err := spawnReplayedQEMU(context.Background(), &cfg)
	if err == nil || !strings.Contains(err.Error(), "forced tap failure") {
		t.Fatalf("expected forced tap-setup failure, got %v", err)
	}
	after := listDestNvdimmTemps()
	if len(after) != len(before) {
		t.Fatalf("orphaned nvdimm temp images after pre-spawn failure: %v", after)
	}
}

// listDestNvdimmTemps returns the current nvdimmTempDir set so tests can
// detect orphaned copies via set-size comparison. Tests point nvdimmTempDir
// at their own directory, so concurrent tests cannot perturb the result.
func listDestNvdimmTemps() []string {
	matches, _ := filepath.Glob(filepath.Join(nvdimmTempDir, "kata-dst-nvdimm-*.img"))
	return matches
}

// failingCloser records what was written and fails on Close, standing in for
// a destination whose final flush did not make it to disk.
type failingCloser struct {
	bytes.Buffer
	closeErr error
	closed   bool
}

func (f *failingCloser) Close() error {
	f.closed = true
	return f.closeErr
}

// TestCopyAndClose_CloseFailureIsAnError pins that a destination whose Close
// fails is reported as a failure. The nvdimm copy hands its path to a live
// dest QEMU, so a swallowed close would leave a short image mapped as VM
// memory with no error anywhere in the migration.
func TestCopyAndClose_CloseFailureIsAnError(t *testing.T) {
	dst := &failingCloser{closeErr: errors.New("no space left on device")}
	err := copyAndClose(dst, "/tmp/kata-dst-nvdimm-x.img", "/opt/kata/nvdimm.img", strings.NewReader("payload"))
	if err == nil {
		t.Fatal("copyAndClose returned nil for a destination that failed to close")
	}
	if !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("error does not carry the close failure: %v", err)
	}
	if !dst.closed {
		t.Fatal("destination was not closed")
	}
	if got := dst.String(); got != "payload" {
		t.Fatalf("copied %q, want %q", got, "payload")
	}
}

// TestCopyAndClose_SuccessClosesExactlyOnce pins the ordinary path: the
// contents land and the handle is released before the caller uses the path.
func TestCopyAndClose_SuccessClosesExactlyOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "copy.img")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := copyAndClose(f, path, "src.img", strings.NewReader("payload")); err != nil {
		t.Fatalf("copyAndClose: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("file holds %q, want %q", got, "payload")
	}
}

// TestTransformCmdline_DropsSocketPathAndFileWriters pins the belt gaps:
// vhost-user socket-path= outside allowlist, -debugcon/-trace-file file
// writers, and socket netdevs must not survive to privileged dest QEMU.
func TestTransformCmdline_DropsSocketPathAndFileWriters(t *testing.T) {
	t.Parallel()
	rw := cmdlineRewrite{srcSandboxDir: "/run/vc/vm/src", dstSandboxDir: "/run/vc/vm/dst", tapIface: "tap0"}
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"vhost-user socket-path outside roots", []string{"/qemu", "-device", "vhost-user-fs-pci,socket-path=/tmp/evil.sock"}},
		{"debugcon file", []string{"/qemu", "-debugcon", "file:/tmp/evil.log"}},
		{"trace-file", []string{"/qemu", "-trace-file", "/tmp/evil.log"}},
		{"socket netdev", []string{"/qemu", "-netdev", "socket,id=n0,listen=127.0.0.1:9999"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, out, err := transformCmdline(tt.args, rw)
			if err != nil {
				t.Fatalf("transformCmdline: %v", err)
			}
			joined := strings.Join(out, " ")
			for _, bad := range []string{"/tmp/evil", "socket-path", "-debugcon", "-trace-file", "socket,id=n0"} {
				if strings.Contains(joined, bad) {
					t.Fatalf("unsafe token %q survived: %v", bad, out)
				}
			}
		})
	}
	_, out, err := transformCmdline([]string{"/qemu", "-device", "vhost-user-fs-pci,socket-path=/run/vc/vm/dst/fs.sock"}, rw)
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	if !strings.Contains(strings.Join(out, " "), "socket-path=/run/vc/vm/dst/fs.sock") {
		t.Fatalf("allowlisted socket-path dropped: %v", out)
	}
}
