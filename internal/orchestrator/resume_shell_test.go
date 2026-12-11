package orchestrator

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// TestNative_Resume_RejectsShellInjection locks the gate that keeps
// CR-rebuilt fields out of the rendered /bin/sh -c command: Resume
// re-runs the shell-safety subset Validate runs, so a metacharacter in
// TunnelMode/TapIface/LogLevel never reaches the privileged dest Job.
func TestNative_Resume_RejectsShellInjection(t *testing.T) {
	t.Parallel()
	id := MigrationID("inject-1")
	srcName := SourceJobName(id)
	cs := fake.NewSimpleClientset(
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: srcName, Namespace: "kube-system"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: srcName + "-abc12", Namespace: "kube-system",
			Labels: map[string]string{"batch.kubernetes.io/job-name": srcName},
		}},
	)
	n := newFromClient(cs)
	for _, mutate := range []func(*Request){
		func(r *Request) { r.TunnelMode = "ipip;id" },
		func(r *Request) { r.TapIface = "tap0;id" },
		func(r *Request) { r.LogLevel = "info;id" },
		func(r *Request) { r.LogFormat = "text;id" },
	} {
		req := validRequest()
		req.ReplayCmdline = true
		mutate(&req)
		created, err := n.Resume(context.Background(), id, req)
		if err == nil {
			t.Errorf("Resume with injected field must fail; created=%v req=%+v", created, req)
		}
	}
	if _, err := cs.BatchV1().Jobs("kube-system").Get(context.Background(), DestJobName(id), metav1.GetOptions{}); err == nil {
		t.Error("Resume must not create the dest Job for an injected request")
	}
}
