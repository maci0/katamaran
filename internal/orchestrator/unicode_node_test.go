package orchestrator

import "testing"

// NFD SourceNode ("café" as e + combining acute) must canonicalize to
// the apiserver's NFC hostname label value in the auto-select
// anti-affinity, or the scheduler never matches it and can place the
// dest Job back on the source node.
func TestRenderDestJobAutoSelectAffinityNFCEqual(t *testing.T) {
	t.Parallel()
	req := validRequest()
	req.SourceNode = "cafe\u0301-node" // NFD
	req.DestNode = ""
	req.DestIP = ""
	dest, err := renderDestJob(req, MigrationID("test"), "")
	if err != nil {
		t.Fatalf("renderDestJob: %v", err)
	}
	aff := dest.Spec.Template.Spec.Affinity
	if aff == nil || aff.NodeAffinity == nil ||
		aff.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		t.Fatalf("auto-select dest Job missing required node affinity: %+v", aff)
	}
	terms := aff.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || len(terms[0].MatchExpressions) != 1 {
		t.Fatalf("unexpected affinity terms: %+v", terms)
	}
	got := terms[0].MatchExpressions[0].Values
	if len(got) != 1 || got[0] != "caf\u00e9-node" {
		t.Fatalf("anti-affinity values = %q, want NFC caf\u00e9-node", got)
	}
}
