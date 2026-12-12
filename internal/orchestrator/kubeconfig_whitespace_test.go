package orchestrator

import (
	"strings"
	"testing"
)

// A whitespace-only --kubeconfig must fail fast naming the flag, not fall
// back to in-cluster/default loading rules under different credentials
// than the operator requested.
func TestLoadRESTConfigRejectsWhitespaceOnlyPath(t *testing.T) {
	for _, in := range []string{" ", "   ", "\t\n"} {
		if _, err := LoadRESTConfig(in); err == nil || !strings.Contains(err.Error(), "kubeconfig") {
			t.Errorf("LoadRESTConfig(%q) err = %v, want kubeconfig whitespace error", in, err)
		}
	}
}
