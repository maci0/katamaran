package orchestrator

import (
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/migcontract"
	"golang.org/x/text/unicode/norm"

	batchv1 "k8s.io/api/batch/v1"
)

// FuzzRenderJobs drives fuzzed request fields through the real Job-template
// renderers — the sink where dashboard/CR values land, unquoted, in a
// privileged hostPID/hostNetwork Job's YAML scalars (image:, nodeName:,
// label values) and inside its /bin/sh -c commands (source --dest-ip and
// ${EXTRA_ARGS}; dest --qmp and ${EXTRA_ARGS}). Validate and
// ValidateSafeArgValue are fuzzed at the gate; this covers the sink itself:
// the forbidden-character screen in renderJob, expandShellVars, the YAML
// decode of the rendered template, and the extraArgs substitution.
//
// Invariants: never panics; a rejected render returns no Job at all, so
// nothing half-substituted can be submitted (Apply's fail-before-create
// contract); a value carrying a YAML/shell-significant byte
// (\n\r\0"'`$;|&<>\(){}[]!#*?~) is always refused by the renderer that
// substitutes it; an accepted Job carries the node name NFC-canonicalized
// and the image verbatim, and its command contains the fuzzed dest IP / QMP
// socket only inside the template's own double quotes and extraArgs only
// as the literal substitution — so no accepted value can smuggle a second
// shell word or a YAML comment/quote into the spec (renderJob refuses
// those bytes outright; a space in extraArgs is template word separation,
// checked never to introduce a command separator the screen would have
// refused).
func FuzzRenderJobs(f *testing.F) {
	// (sourceNode, destNode, image, destIP, destQMP, extraArgs, podNamespace, podName)
	seeds := [][8]string{
		{"n1", "n2", "katamaran:dev", "10.0.0.20", "", "--multifd-channels 4", "default", "vm-a"},
		{"n1", "n2", "ghcr.io/x/katamaran:v1@sha256:abc123", "2001:db8::20", "/run/vc/vm/q.sock", "--shared-storage --tap tap0", "default", "vm-a"},
		{"", "", "", "", "", "", "", ""},
		{"n1", "n2", "katamaran:dev\ninjected: true", "10.0.0.20", "", "", "default", "vm-a"},
		{"n1", "n2", "katamaran:dev; rm -rf /", "10.0.0.20", "", "", "default", "vm-a"},
		{"n1", "n2", "$(id)", "10.0.0.20", "", "", "default", "vm-a"},
		{"n1", "n2", "katamaran:dev", "10.0.0.20", "", "--tap x; id", "default", "vm-a"},
		{"n1", "n2", "katamaran:dev", "10.0.0.20\";id", "", "", "default", "vm-a"},
		{"n1\nevil: 1", "n2", "katamaran:dev", "10.0.0.20", "", "", "default", "vm-a"},
		{"n1", "n2", "katamaran:dev", "10.0.0.20", "/sock with space.sock", "", "default", "vm-a"},
		{"n1", "n2", "katamaran:dev", "10.0.0.20", "", "`id`", "default", "vm-a"},
		{"n1", "n2", "katamaran:dev", "10.0.0.20", "", "", "default", "vm a"},
		{"n1", "n2", "katamaran:dev\x00x", "10.0.0.20", "", "", "default", "vm-a"},
		{"n1", "n2", "katamaran:dev", "10.0.0.20", "${IMAGE}", "${NODE_NAME}", "default", "vm-a"},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7])
	}
	// NFD node/pod spellings: NFC canonicalization must make the rendered
	// nodeName/args byte-equal to the apiserver's NFC form.
	f.Add("node\u0301-1", "n2", "katamaran:dev", "10.0.0.20", "", "", "default", "vm-a")
	f.Add("n1", "n2", "katamaran:dev", "10.0.0.20", "", "", "de\u0301fault", "vm-a")

	f.Fuzz(func(t *testing.T, sourceNode, destNode, image, destIP, destQMP, extraArgs, podNS, podName string) {
		req := validRequest()
		req.SourceNode, req.DestNode, req.Image = sourceNode, destNode, image
		req.DestIP, req.DestQMP = destIP, destQMP
		req.SourcePod = &PodRef{Namespace: podNS, Name: podName}

		// Mirror of renderJob's sink screen (native_jobs.go). extraArgs is
		// fuzzed directly here; in production it is assembled from the
		// request by buildExtraArgs/sourceExtraArgs, so pod values reach the
		// command via that assembly too — both routes pass through this
		// screen before substitution. Each renderer screens only the vars
		// it substitutes: source takes NODE_NAME/Image/DestIP/extraArgs/id,
		// dest takes NODE_NAME/Image/QMP_SOCKET/extraArgs/id. A value the
		// other renderer screens can never reach this one's template, so
		// per-renderer sets.
		screened := func(v string) bool {
			return !strings.ContainsAny(v, "\n\r\x00\"'`$;|&<>\\(){}[]!#*?~")
		}
		srcScreened := screened(sourceNode) && screened(image) && screened(destIP) && screened(extraArgs)
		dstScreened := screened(destNode) && screened(image) && screened(destQMP) && screened(extraArgs)

		src, srcErr := renderSourceJob(req, MigrationID("test"), extraArgs)
		dst, dstErr := renderDestJob(req, MigrationID("test"), extraArgs)
		if srcErr != nil && src != nil {
			t.Fatalf("source: rejected render returned a job (err %v)", srcErr)
		}
		if dstErr != nil && dst != nil {
			t.Fatalf("dest: rejected render returned a job (err %v)", dstErr)
		}
		if !srcScreened && srcErr == nil {
			t.Fatalf("source accepted unscreened input (srcErr=%v)", srcErr)
		}
		if !dstScreened && dstErr == nil {
			t.Fatalf("dest accepted unscreened input (dstErr=%v)", dstErr)
		}
		// Screened inputs may still fail YAML decode (a ':' or ' ' can make
		// nodeName: a nested mapping) — safe, and out of scope here. On
		// success the substituted values must have landed verbatim.
		if srcErr == nil {
			assertRenderedJob(t, "source", src, norm.NFC.String(sourceNode), image, "--dest-ip \""+destIP+"\"", extraArgs)
		}
		if dstErr == nil {
			qmp := destQMP
			if qmp == "" {
				qmp = migcontract.DestDefaultQMPSocket
			}
			assertRenderedJob(t, "dest", dst, norm.NFC.String(destNode), image, "--qmp \""+qmp+"\"", extraArgs)
		}
	})
}

func assertRenderedJob(t *testing.T, kind string, job *batchv1.Job, wantNode, wantImage, wantCmdFrag, extraArgs string) {
	t.Helper()
	if job.Spec.Template.Spec.NodeName != wantNode {
		t.Fatalf("%s nodeName = %q, want NFC %q", kind, job.Spec.Template.Spec.NodeName, wantNode)
	}
	if len(job.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("%s containers = %d, want 1", kind, len(job.Spec.Template.Spec.Containers))
	}
	c := job.Spec.Template.Spec.Containers[0]
	if c.Image != wantImage {
		t.Fatalf("%s image = %q, want verbatim %q", kind, c.Image, wantImage)
	}
	cmd := strings.Join(append(append([]string{}, c.Command...), c.Args...), " ")
	if !strings.Contains(cmd, wantCmdFrag) {
		t.Fatalf("%s command %q missing %q", kind, cmd, wantCmdFrag)
	}
	if extraArgs != "" && !strings.Contains(cmd, extraArgs) {
		t.Fatalf("%s command %q missing extraArgs %q verbatim", kind, cmd, extraArgs)
	}
	// No accepted value may introduce a shell separator or comment into the
	// rendered command beyond the template's fixed text: extraArgs reaching
	// the command verbatim was already screened above, so a separator here
	// can only come from the fixed template (none carries one outside the
	// dest template's quoted $(dirname ...) — dest only).
	if kind == "source" && strings.ContainsAny(cmd, ";|&`$(){}") {
		t.Fatalf("source command carries shell separator from a value: %q", cmd)
	}
}
