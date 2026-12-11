package controller

import (
	"strings"
	"testing"
)

// TestSpecToRequest_WrongTypeFields pins the no-silent-default contract:
// a field present with the wrong type must fail dispatch with a named
// field, not silently become the zero value. The CRD schema normally
// rejects these at admission, but the controller must not depend on
// admission having run (tests, dry-run, schema drift).
func TestSpecToRequest_WrongTypeFields(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{"spec": map[string]any{
			"sourcePod": map[string]any{"namespace": "default", "name": "p"},
			"image":     "localhost/katamaran:dev",
		}}
	}
	cases := []struct {
		name   string
		mutate func(spec map[string]any)
		want   string
	}{
		{"downtimeMS string", func(s map[string]any) { s["downtimeMS"] = "50" }, "spec.downtimeMS"},
		{"sharedStorage string", func(s map[string]any) { s["sharedStorage"] = "yes" }, "spec.sharedStorage"},
		{"image int", func(s map[string]any) { s["image"] = int64(42) }, "spec.image"},
		{"destPod name without namespace", func(s map[string]any) {
			s["destPod"] = map[string]any{"name": "kata-dest"}
		}, "spec.destPod.namespace is required"},
		{"destPod namespace without name", func(s map[string]any) {
			s["destPod"] = map[string]any{"namespace": "default"}
		}, "spec.destPod.name is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := base()
			tc.mutate(obj["spec"].(map[string]any))
			_, err := specToRequest(obj, "default")
			if err == nil {
				t.Fatal("expected error for wrong-typed field, got nil (silent default)")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}
