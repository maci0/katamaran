package controller

// withoutNilSpecFields returns obj with nil-valued .spec entries removed
// (shallow copy; the spec map is copied, nested maps are shared). Only
// top-level spec keys are stripped: that is where kubectl/apiserver
// round-trips surface explicit nulls, and where deletion is unambiguous.
func withoutNilSpecFields(obj map[string]any) map[string]any {
	spec, ok := obj["spec"].(map[string]any)
	if !ok {
		return obj
	}
	hasNil := false
	for _, v := range spec {
		if v == nil {
			hasNil = true
			break
		}
	}
	if !hasNil {
		return obj
	}
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		out[k] = v
	}
	clean := make(map[string]any, len(spec))
	for k, v := range spec {
		if v != nil {
			clean[k] = v
		}
	}
	out["spec"] = clean
	return out
}
