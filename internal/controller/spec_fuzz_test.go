package controller

import (
	"encoding/json"
	"strings"
	"testing"
)

// FuzzSpecToRequest hammers specToRequest, the Migration CR -> orchestrator
// Request conversion. The CR object is untrusted input (any principal who
// can create Migrations in a namespace controls its .spec): wrong-typed
// fields must fail dispatch with a named error rather than silently
// defaulting, and pod references must stay pinned to the CR's own
// namespace. The input arrives as raw JSON bytes exactly as the dynamic
// client decodes it, then is decoded into the same map[string]any shape
// the reconciler passes in production.
func FuzzSpecToRequest(f *testing.F) {
	seeds := []string{
		`{}`,
		`{"spec":null}`,
		`{"spec":{}}`,
		`{"spec":{"image":"localhost/katamaran:dev"}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"image":"localhost/katamaran:dev"}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"destPod":{"namespace":"default","name":"d"},"destNode":"worker-b","image":"localhost/katamaran:dev","sharedStorage":true,"downtimeMS":50,"multifdChannels":4}}`,
		`{"spec":{"sourcePod":{"namespace":"kube-system","name":"victim"},"image":"x"}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"destPod":{"name":"d"},"image":"x"}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"destPod":{"namespace":"default"},"image":"x"}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"image":"x","downtimeMS":"50"}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"image":"x","downtimeMS":9223372036854775807}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"image":42}}`,
		`{"spec":{"sourcePod":"not-a-map","image":"x"}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"image":"x","destNodeSelector":{"gpu":"true"}}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"image":"x","destNodeSelector":["gpu"]}}`,
		`{"spec":{"sourcePod":{"namespace":"default","name":"p"},"image":"x","destNode":null,"sharedStorage":null}}`,
		`not json at all`,
		`[]`,
		`{"spec":{"sourcePod":{"namespace":"","name":"p"},"image":"x"}}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s), "default")
		f.Add([]byte(s), "kube-system")
	}

	f.Fuzz(func(t *testing.T, data []byte, crNamespace string) {
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil {
			return // not a CR-shaped object; production never reaches specToRequest
		}
		if obj == nil {
			obj = map[string]any{}
		}

		req, err := specToRequest(obj, crNamespace)
		if err != nil {
			return // every rejection path is acceptable; panics are not
		}

		// Accepted: the security invariants specToRequest exists to keep.
		if req.Image == "" {
			t.Fatalf("accepted CR %s (ns=%q) with empty image", data, crNamespace)
		}
		if req.SourcePod == nil || req.SourcePod.Namespace == "" || req.SourcePod.Name == "" {
			t.Fatalf("accepted CR %s (ns=%q) with incomplete SourcePod %+v", data, crNamespace, req.SourcePod)
		}
		if req.SourcePod.Namespace != crNamespace {
			t.Fatalf("accepted cross-namespace source pod %q for CR in %q (input %s)", req.SourcePod.Namespace, crNamespace, data)
		}
		if req.DestPod != nil {
			if req.DestPod.Namespace == "" || req.DestPod.Name == "" {
				t.Fatalf("accepted CR %s with incomplete DestPod %+v", data, req.DestPod)
			}
			if req.DestPod.Namespace != crNamespace {
				t.Fatalf("accepted cross-namespace dest pod %q for CR in %q (input %s)", req.DestPod.Namespace, crNamespace, data)
			}
		}
		if req.SourceNode != "" || req.DestIP != "" {
			t.Fatalf("specToRequest populated Discoverer-owned fields: %+v", req)
		}
		// Every accepted string field must be the verbatim value from the
		// input where present: silently defaulting or dropping a field
		// would migrate with a budget the operator never asked for.
		spec, _ := obj["spec"].(map[string]any)
		if spec != nil {
			verbatim := func(field, got string) {
				v, ok := spec[field].(string)
				if ok && got != v {
					t.Fatalf("%s: got %q, want verbatim %q (input %s)", field, got, v, data)
				}
				if ok && v == "" && got != "" {
					t.Fatalf("%s: empty input became %q", field, got)
				}
			}
			verbatim("destNode", req.DestNode)
			verbatim("image", req.Image)
			verbatim("tunnelMode", string(req.TunnelMode))
			verbatim("sourceCleanup", string(req.SourceCleanup))
			if v, ok := spec["downtimeMS"].(float64); ok && req.DowntimeMS != int(v) {
				// JSON numbers decode as float64 here; production's
				// dynamic client yields int64. Only require threading
				// for values in the exactly-representable range.
				if v == float64(int64(v)) {
					t.Fatalf("downtimeMS: got %d, want %d (input %s)", req.DowntimeMS, int64(v), data)
				}
			}
			if !strings.Contains(string(data), req.Image) && req.Image != "" {
				t.Fatalf("image %q not present verbatim in input %s", req.Image, data)
			}
		}
	})
}
