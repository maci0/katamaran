package orchestrator

import (
	"github.com/maci0/katamaran/internal/migcontract"
	"testing"
	"time"
)

// The rendered Jobs' activeDeadlineSeconds and the controller's StatusTimeout
// share migcontract.JobActiveDeadline. Kubernetes kills a Job the instant the
// deadline elapses, so a YAML value below the constant silently truncates
// migrations the constant says are allowed to run; the YAML is rendered by
// deploy/migrate.sh too, which cannot import Go, so nothing else keeps the two
// in step.
func TestJobDeadlineAgreesWithTemplates(t *testing.T) {
	t.Parallel()
	want := int64(migcontract.JobActiveDeadline / time.Second)

	src, err := renderSourceJob(validRequest(), MigrationID("test"), "")
	if err != nil {
		t.Fatalf("renderSourceJob: %v", err)
	}
	dest, err := renderDestJob(validRequest(), MigrationID("test"), "")
	if err != nil {
		t.Fatalf("renderDestJob: %v", err)
	}
	if got := src.Spec.ActiveDeadlineSeconds; got == nil {
		t.Error("source Job has no activeDeadlineSeconds; it would run unbounded")
	} else if *got != want {
		t.Errorf("source activeDeadlineSeconds = %d, want %d (migcontract.JobActiveDeadline)", *got, want)
	}
	if got := dest.Spec.ActiveDeadlineSeconds; got == nil {
		t.Error("dest Job has no activeDeadlineSeconds; it would run unbounded")
	} else if *got != want {
		t.Errorf("dest activeDeadlineSeconds = %d, want %d (migcontract.JobActiveDeadline)", *got, want)
	}
}

// TestRenderJobRejectsYAMLInjection: a value carrying a newline or
// shell metacharacter must be refused at render time, before it can
// terminate a YAML scalar (image:) or break out of the /bin/sh -c
// command in a privileged Job.
func TestRenderJobRejectsYAMLInjection(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{
		"img:1\ninjected: true",
		"img; rm -rf /",
		"img$(id)",
		"img`id`",
	} {
		req := validRequest()
		req.Image = bad
		if _, err := renderSourceJob(req, MigrationID("test"), ""); err == nil {
			t.Errorf("renderSourceJob accepted image %q, want error", bad)
		}
		if _, err := renderDestJob(req, MigrationID("test"), ""); err == nil {
			t.Errorf("renderDestJob accepted image %q, want error", bad)
		}
	}
	req := validRequest()
	if _, err := renderSourceJob(req, MigrationID("test"), "--tap x; id"); err == nil {
		t.Error("renderSourceJob accepted shell metacharacter in EXTRA_ARGS, want error")
	}
}
