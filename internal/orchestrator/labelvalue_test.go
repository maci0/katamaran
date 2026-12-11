package orchestrator

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// A pod name that fits the length budget but is not a valid Kubernetes
// label value (it starts or ends with a non-alphanumeric character, e.g.
// a leading dash) must be left unlabeled like an over-long name. Stamping
// it verbatim makes the apiserver reject the Job create, so the migration
// fails before it starts even though the request is otherwise valid.
func TestUnlabelableSourcePodName(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset()
	n := newFromClient(cs)
	ctx := context.Background()
	req := validRequest()
	req.SourcePod = &PodRef{Namespace: "default", Name: "-vm-a"}
	// A leading-dash pod name is rejected as option injection (it would
	// render as a CLI flag); the label helper below still covers
	// unlabelable-but-admissible spellings such as a trailing dash.
	if _, err := n.Apply(ctx, req); err == nil {
		t.Fatal("Apply: expected rejection of leading-dash pod name")
	}
	req.SourcePod = &PodRef{Namespace: "default", Name: "vm-a-"}
	if _, err := n.Apply(ctx, req); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	jobs, err := cs.BatchV1().Jobs("kube-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 2 {
		t.Fatalf("expected 2 jobs, got %d", len(jobs.Items))
	}
	for _, j := range jobs.Items {
		if got, ok := j.Labels[SourcePodLabel]; ok {
			t.Fatalf("job %s source pod label = %q, want absent for an unlabelable pod name", j.Name, got)
		}
	}
	// The namespace side of the pair must stay labelable, otherwise the
	// dedup selector would need the name it just refused to stamp.
	for _, j := range jobs.Items {
		if got := j.Labels[SourcePodNamespaceLabel]; got != "default" {
			t.Fatalf("job %s source namespace label = %q, want default", j.Name, got)
		}
	}
	// Trailing non-alphanumerics are equally unlabelable.
	for _, name := range []string{"vm-a-", "vm-a.", ".vm-a"} {
		if got := sourcePodLabelValue(Request{SourcePod: &PodRef{Namespace: "default", Name: name}}); got != "" {
			t.Fatalf("sourcePodLabelValue(%q) = %q, want empty", name, got)
		}
	}
	// A normal name stays labeled so duplicate-submission protection holds.
	if got := sourcePodLabelValue(Request{SourcePod: &PodRef{Namespace: "default", Name: "vm-a"}}); got != "vm-a" {
		t.Fatalf("sourcePodLabelValue(vm-a) = %q, want vm-a", got)
	}
}
