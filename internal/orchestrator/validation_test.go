package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
)

func TestValidateAcceptsAutoSelectedDestForSourcePod(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.SourceQMP = ""
	req.VMIP = ""
	req.SourcePod = &PodRef{Namespace: "default", Name: "kata-vm"}
	req.DestNode = ""
	req.DestIP = ""

	if err := Validate(req); err != nil {
		t.Fatalf("Validate auto-selected destination: %v", err)
	}
}

func TestValidateRejectsReplayCmdlineWithAutoSelectedDest(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.SourceQMP = ""
	req.VMIP = ""
	req.SourcePod = &PodRef{Namespace: "default", Name: "kata-vm"}
	req.DestNode = ""
	req.DestIP = ""
	req.ReplayCmdline = true

	err := Validate(req)
	if err == nil {
		t.Fatal("expected error for replayCmdline with auto-selected destination, got nil")
	}
	if !strings.Contains(err.Error(), "replayCmdline requires destNode") {
		t.Fatalf("expected replayCmdline/destNode error, got: %v", err)
	}
}

func TestValidateAcceptsReplayCmdlineWithExplicitDest(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.SourceQMP = ""
	req.VMIP = ""
	req.SourcePod = &PodRef{Namespace: "default", Name: "kata-vm"}
	req.ReplayCmdline = true

	if err := Validate(req); err != nil {
		t.Fatalf("Validate replayCmdline with explicit destNode: %v", err)
	}
}

func TestValidateRejectsReplayCmdlineWithoutSourcePod(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.ReplayCmdline = true

	err := Validate(req)
	if err == nil {
		t.Fatal("expected error for replayCmdline in legacy mode, got nil")
	}
	if !strings.Contains(err.Error(), "replayCmdline requires sourcePod") {
		t.Fatalf("expected replayCmdline/sourcePod error, got: %v", err)
	}
}

func TestValidateRejectsInvalidIPFields(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		mutate  func(*Request)
		wantErr string
	}{
		{
			name: "dest ip hostname",
			mutate: func(req *Request) {
				req.DestIP = "node-a"
			},
			wantErr: "destIP",
		},
		{
			name: "dest ip command injection",
			mutate: func(req *Request) {
				req.DestIP = "10.0.0.20;id"
			},
			wantErr: "DestIP contains invalid characters",
		},
		{
			name: "vm ip hostname",
			mutate: func(req *Request) {
				req.VMIP = "vm-a"
			},
			wantErr: "vmIP",
		},
		{
			name: "vm ip command injection",
			mutate: func(req *Request) {
				req.VMIP = "10.244.1.5$(id)"
			},
			wantErr: "VMIP contains invalid characters",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := validRequestForValidation()
			tt.mutate(&req)

			err := Validate(req)
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

func TestValidateRejectsUnsafeRequestArgValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		mutate  func(*Request)
		wantErr string
	}{
		{
			name: "source node shell metacharacter",
			mutate: func(req *Request) {
				req.SourceNode = "worker-a;id"
			},
			wantErr: "SourceNode contains invalid characters",
		},
		{
			name: "image path traversal",
			mutate: func(req *Request) {
				req.Image = "../katamaran:dev"
			},
			wantErr: "Image contains invalid path traversal",
		},
		{
			name: "source pod namespace shell metacharacter",
			mutate: func(req *Request) {
				req.SourceQMP = ""
				req.VMIP = ""
				req.SourcePod = &PodRef{Namespace: "default;id", Name: "kata-vm"}
			},
			wantErr: "SourcePod.Namespace contains invalid characters",
		},
		{
			name: "dest pod name whitespace",
			mutate: func(req *Request) {
				req.DestPod = &PodRef{Namespace: "default", Name: "dest vm"}
			},
			wantErr: "DestPod.Name contains invalid characters",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := validRequestForValidation()
			tt.mutate(&req)

			err := Validate(req)
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

func TestValidateSafeArgValueBoundaries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		value   string
		wantErr string
	}{
		{name: "empty"},
		{name: "safe chars", value: "registry.example.com/katamaran:dev@sha256=abc-123_ABC"},
		{name: "at length limit", value: strings.Repeat("a", MaxSafeArgValueLen)},
		{name: "over length limit", value: strings.Repeat("a", MaxSafeArgValueLen+1), wantErr: "too long"},
		{name: "path traversal", value: "/run/vc/../qmp.sock", wantErr: "path traversal"},
		{name: "space", value: "worker a", wantErr: "invalid characters"},
		{name: "newline", value: "worker-a\nid", wantErr: "invalid characters"},
		{name: "null byte", value: "worker-a\x00id", wantErr: "invalid characters"},
		{name: "command substitution", value: "worker-a$(id)", wantErr: "invalid characters"},
		{name: "option injection", value: "--emit-cmdline-to=/etc/passwd", wantErr: "must not start"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateSafeArgValue("field", tt.value)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateSafeArgValue(%q): %v", tt.value, err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

func TestValidateRejectsNegativeAutoDowntimeFloor(t *testing.T) {
	t.Parallel()
	req := Request{
		SourceNode:          "worker-a",
		DestNode:            "worker-b",
		DestIP:              "10.0.0.20",
		Image:               "localhost/katamaran:dev",
		SourceQMP:           "/run/vc/vm/source/extra-monitor.sock",
		VMIP:                "10.244.1.5",
		AutoDowntime:        true,
		AutoDowntimeFloorMS: -1,
		MultifdChannels:     4,
	}
	err := Validate(req)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "autoDowntimeFloorMS") {
		t.Fatalf("expected autoDowntimeFloorMS error, got: %v", err)
	}
}

func TestValidateRejectsOversizedAutoDowntimeFloor(t *testing.T) {
	t.Parallel()
	req := Request{
		SourceNode:          "worker-a",
		DestNode:            "worker-b",
		DestIP:              "10.0.0.20",
		Image:               "localhost/katamaran:dev",
		SourceQMP:           "/run/vc/vm/source/extra-monitor.sock",
		VMIP:                "10.244.1.5",
		AutoDowntime:        true,
		AutoDowntimeFloorMS: 60001,
		MultifdChannels:     4,
	}
	err := Validate(req)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "autoDowntimeFloorMS") {
		t.Fatalf("expected autoDowntimeFloorMS error, got: %v", err)
	}
}

func TestValidateRejectsNegativeCNIConvergenceDelay(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.CNIConvergenceDelaySeconds = -1

	err := Validate(req)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "cniConvergenceDelaySeconds") {
		t.Fatalf("expected cniConvergenceDelaySeconds error, got: %v", err)
	}
}

// A cniConvergenceDelaySeconds past 9223372036 is rendered into the source
// Job as --cni-convergence-delay <N>s, which time.ParseDuration rejects
// ("invalid duration"), so the flag fails to parse and the Job dies on
// startup. Validate must reject the request instead, before the Job is
// submitted.
func TestValidateRejectsOverflowingCNIConvergenceDelay(t *testing.T) {
	t.Parallel()
	for _, seconds := range []int64{10000000000, 1 << 40} {
		if int64(int(seconds)) != seconds {
			// 32-bit GOARCH: the value does not fit int, so it cannot
			// be stored in the field at all (nestedSpecInt rejects
			// out-of-int-range CR values before Validate). The
			// overflow this test pins is a 64-bit int concern.
			continue
		}
		req := validRequestForValidation()
		req.CNIConvergenceDelaySeconds = int(seconds)

		err := Validate(req)
		if err == nil {
			t.Fatalf("cniConvergenceDelaySeconds=%d: expected validation error", seconds)
		}
		if !strings.Contains(err.Error(), "cniConvergenceDelaySeconds") {
			t.Fatalf("cniConvergenceDelaySeconds=%d: expected cniConvergenceDelaySeconds error, got: %v", seconds, err)
		}
	}
}

// The bound must agree with the CRD schema's maximum, or a value the apiserver
// accepts is rejected by the orchestrator (or the reverse).
func TestValidateAcceptsCRDMaximumCNIConvergenceDelay(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.CNIConvergenceDelaySeconds = maxCNIConvergenceDelaySeconds

	if err := Validate(req); err != nil {
		t.Fatalf("cniConvergenceDelaySeconds=%d must be accepted: %v", maxCNIConvergenceDelaySeconds, err)
	}
}

func TestValidateRejectsNegativePodWaitTimeout(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.PodWaitTimeoutSeconds = -1

	err := Validate(req)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "podWaitTimeoutSeconds") {
		t.Fatalf("expected podWaitTimeoutSeconds error, got: %v", err)
	}
}

// TestValidateRejectsOversizedPodWaitTimeout pins the overflow guard: values
// above maxPodWaitTimeoutSeconds would wrap negative in the
// time.Duration(x) * time.Second computation inside waitForJobPod and make
// the pod-wait context expire instantly.
func TestValidateRejectsOversizedPodWaitTimeout(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.PodWaitTimeoutSeconds = maxPodWaitTimeoutSeconds + 1

	err := Validate(req)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "podWaitTimeoutSeconds") {
		t.Fatalf("expected podWaitTimeoutSeconds error, got: %v", err)
	}

	req.PodWaitTimeoutSeconds = maxPodWaitTimeoutSeconds
	if err := Validate(req); err != nil {
		t.Fatalf("Validate at upper bound %d: %v", maxPodWaitTimeoutSeconds, err)
	}
}

// crdIntegerMaximum reads the schema maximum of a spec integer field from the
// Migration CRD, the document the apiserver enforces. The Go caps exist so a
// caller that bypasses admission (the dashboard, deploy/migrate.sh) rejects
// exactly what the schema rejects; a constant that drifts from the schema
// accepts a Migration the apiserver refuses, or refuses one it accepts.
func crdIntegerMaximum(t *testing.T, field string) int64 {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	var crdPath string
	for {
		candidate := filepath.Join(dir, "config", "crd", "migration.yaml")
		if _, statErr := os.Stat(candidate); statErr == nil {
			crdPath = candidate
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find config/crd/migration.yaml above the working directory")
		}
		dir = parent
	}
	data, err := os.ReadFile(crdPath)
	if err != nil {
		t.Fatalf("read %s: %v", crdPath, err)
	}
	obj := map[string]any{}
	if err := k8syaml.Unmarshal(data, &obj); err != nil {
		t.Fatalf("decode %s: %v", crdPath, err)
	}
	versions, _, _ := unstructured.NestedSlice(obj, "spec", "versions")
	for _, v := range versions {
		maximum, found, err := unstructured.NestedInt64(v.(map[string]any),
			"schema", "openAPIV3Schema", "properties", "spec", "properties", field, "maximum")
		if err != nil {
			t.Fatalf("read spec.%s maximum: %v", field, err)
		}
		if found {
			return maximum
		}
	}
	t.Fatalf("spec.%s has no maximum in %s", field, crdPath)
	return 0
}

// TestDurationCapsMatchCRDSchema pins both duration caps to the CRD schema.
// maxPodWaitTimeoutSeconds used to be 86400 while the schema's maximum was
// 3600, so a 2h pod wait the apiserver rejects was accepted by Validate.
func TestDurationCapsMatchCRDSchema(t *testing.T) {
	t.Parallel()
	if got, want := int64(maxPodWaitTimeoutSeconds), crdIntegerMaximum(t, "podWaitTimeoutSeconds"); got != want {
		t.Errorf("maxPodWaitTimeoutSeconds = %d, CRD schema maximum = %d", got, want)
	}
	if got, want := int64(maxCNIConvergenceDelaySeconds), crdIntegerMaximum(t, "cniConvergenceDelaySeconds"); got != want {
		t.Errorf("maxCNIConvergenceDelaySeconds = %d, CRD schema maximum = %d", got, want)
	}
}

func TestValidateRejectsInvalidSourceCleanup(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.SourceCleanup = "remove"

	err := Validate(req)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "sourceCleanup") {
		t.Fatalf("expected sourceCleanup error, got: %v", err)
	}
}

// TestValidateRejectsUppercaseEnums pins the case-sensitive enum contract:
// Validate only accepts canonical lowercase values, keeping submitted
// requests canonical even though the katamaran CLI normalizes enum flag
// case at runtime.
func TestValidateRejectsUppercaseEnums(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(*Request)
		field  string
	}{
		{"tunnelMode", func(r *Request) { r.TunnelMode = "IPIP" }, "tunnelMode"},
		{"logLevel", func(r *Request) { r.LogLevel = "DEBUG" }, "logLevel"},
		{"logFormat", func(r *Request) { r.LogFormat = "JSON" }, "logFormat"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := validRequestForValidation()
			tc.mutate(&req)
			err := Validate(req)
			if err == nil {
				t.Fatalf("expected validation error for uppercase %s", tc.field)
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("expected %s error, got: %v", tc.field, err)
			}
		})
	}
}

func TestValidateRejectsAddressFamilyMismatch(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.DestIP = "2001:db8::1"
	req.VMIP = "10.244.1.5"
	if err := Validate(req); err == nil || !strings.Contains(err.Error(), "address family mismatch") {
		t.Fatalf("mixed families: err = %v", err)
	}
	req.DestIP = "::ffff:10.0.0.20"
	if err := Validate(req); err != nil {
		t.Fatalf("v4-mapped dest with v4 vm: %v", err)
	}
}

func TestValidateRejectsInvalidTapValues(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*Request){
		"tap too long":  func(r *Request) { r.TapIface = strings.Repeat("a", 16) },
		"tap lead dash": func(r *Request) { r.TapIface = "-tap" },
		"tap netns rel": func(r *Request) { r.TapNetns = "relative/path" },
	} {
		req := validRequestForValidation()
		mutate(&req)
		if err := Validate(req); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
	req := validRequestForValidation()
	req.TapIface = "tap0_kata"
	req.TapNetns = "/proc/123/ns/net"
	if err := Validate(req); err != nil {
		t.Fatalf("valid tap values: %v", err)
	}
}

func TestValidateRejectsOversizedMultifdChannels(t *testing.T) {
	t.Parallel()
	req := validRequestForValidation()
	req.MultifdChannels = 257
	if err := Validate(req); err == nil || !strings.Contains(err.Error(), "multifdChannels") {
		t.Fatalf("expected multifdChannels error, got: %v", err)
	}
}

func validRequestForValidation() Request {
	return Request{
		SourceNode:      "worker-a",
		DestNode:        "worker-b",
		DestIP:          "10.0.0.20",
		Image:           "localhost/katamaran:dev",
		SourceQMP:       "/run/vc/vm/source/extra-monitor.sock",
		VMIP:            "10.244.1.5",
		MultifdChannels: 4,
	}
}
