package clispec

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/maci0/katamaran/internal/buildinfo"
)

// The JSON version/error envelopes must be valid JSON for any version
// string. Hand-rolled %q emits Go escapes (\xNN, \u00e9) that are not
// valid JSON for control/invalid/non-ASCII input.
func TestWriteVersionJSONValidForNonASCII(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"v1.0\x01", "café", "bad\xff", `a"b`} {
		var buf bytes.Buffer
		buildinfo.WriteVersion(&buf, "json", "widget", v)
		var doc map[string]string
		if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
			t.Fatalf("WriteVersion(%q) invalid JSON %q: %v", v, buf.String(), err)
		}
	}
}

func TestFinishJSONValid(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	Finish(&buf, "json", 2)
	var doc map[string]map[string]string
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("Finish invalid JSON %q: %v", buf.String(), err)
	}
	if doc["error"]["kind"] != "usage" {
		t.Fatalf("Finish = %v, want usage", doc)
	}
}
