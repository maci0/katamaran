package main

import (
	"strings"
	"testing"
)

// A request file saved with a UTF-8 BOM (Windows editors) must decode:
// bytes.TrimSpace does not strip U+FEFF, so without the explicit strip
// the JSON decoder rejects an otherwise valid body.
func TestReadRequestAcceptsBOMPrefixedJSON(t *testing.T) {
	t.Parallel()
	req, err := readRequest(strings.NewReader("\ufeff{\"SourceNode\":\"worker-a\"}"))
	if err != nil {
		t.Fatalf("readRequest(BOM JSON) = %v, want success", err)
	}
	if req.SourceNode != "worker-a" {
		t.Fatalf("SourceNode = %q, want worker-a", req.SourceNode)
	}
	// Exactly one BOM: a doubled BOM is not an encoding marker and the
	// second one must still fail decoding.
	if _, err := readRequest(strings.NewReader("\ufeff\ufeff{\"SourceNode\":\"worker-a\"}")); err == nil {
		t.Fatal("readRequest(double BOM) succeeded, want decode error")
	}
}
