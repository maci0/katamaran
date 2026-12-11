package clispec

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"strings"
	"testing"
)

func testDoc() Doc {
	return New("widget", "v0.8.0", "A test command.", []Command{{
		Name:        "run",
		Bare:        true,
		Description: "Do the thing. A retry is not safe.",
		Effects:     "non_idempotent",
		OutputKind:  "opaque",
		MediaType:   "text/plain",
	}}, Errors())
}

func TestSchemaDocument(t *testing.T) {
	var stdout, stderr bytes.Buffer
	mode, _, code, handled := Gate([]string{"schema"}, &stdout, &stderr, "widget", "v0.8.0", testDoc())
	if !handled || code != 0 || mode != "auto" {
		t.Fatalf("schema gate: handled=%v code=%d mode=%s", handled, code, mode)
	}
	if stderr.Len() != 0 {
		t.Fatalf("schema stderr: %s", stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"clispec", "name", "version", "commands", "errors", "output", "global_args"} {
		if _, ok := doc[key]; !ok {
			t.Fatalf("missing %s", key)
		}
	}
	if doc["clispec"] != "0.3" || doc["name"] != "widget" || doc["version"] != "v0.8.0" {
		t.Fatalf("identity: %#v", doc)
	}
	commands, _ := doc["commands"].([]any)
	if len(commands) != 3 {
		t.Fatalf("commands: %d", len(commands))
	}
	// The schema command's declared output_fields must cover every key the
	// document actually carries, or a consumer validating against the
	// declared list rejects a document the binary itself emitted.
	for _, raw := range commands {
		cmd, _ := raw.(map[string]any)
		if cmd["name"] != "schema" {
			continue
		}
		fields, _ := cmd["output_fields"].([]any)
		declared := map[string]bool{}
		for _, f := range fields {
			if m, ok := f.(map[string]any); ok {
				declared[m["name"].(string)] = true
			}
		}
		for key := range doc {
			if !declared[key] {
				t.Fatalf("schema output_fields missing document key %q", key)
			}
		}
	}
	// Exit 2 also covers rejected configuration (a missing required env var
	// or an invalid --log-format value exits 2 everywhere), so the usage
	// kind's description must say so.
	foundUsage := false
	for _, e := range Errors() {
		if e.Kind == "usage" {
			foundUsage = true
			if !strings.Contains(e.Description, "configuration") {
				t.Fatalf("usage description %q does not cover configuration errors that exit 2", e.Description)
			}
		}
	}
	if !foundUsage {
		t.Fatal("no usage error kind")
	}
}

func TestGateBareCommandPrefix(t *testing.T) {
	usage := func(w io.Writer) { _, _ = io.WriteString(w, "full help\n") }
	// "<bin> run --help" is what a schema reader types for the word-less
	// main command; it must show help on stdout with exit 0, not exit 2.
	var stdout, stderr bytes.Buffer
	_, _, code, handled := Gate([]string{"run", "--help"}, &stdout, &stderr, "widget", "v0.8.0", testDoc(), usage)
	if !handled || code != 0 || stdout.String() != "full help\n" || stderr.Len() != 0 {
		t.Fatalf("run --help: handled=%v code=%d stdout=%q stderr=%q", handled, code, stdout.String(), stderr.String())
	}
	// "<bin> run <flags...>" must reach the caller with the word stripped,
	// exactly as the bare invocation's flags would.
	stdout.Reset()
	stderr.Reset()
	_, rest, code, handled := Gate([]string{"run", "--mode", "dest"}, &stdout, &stderr, "widget", "v0.8.0", testDoc(), usage)
	if handled || strings.Join(rest, " ") != "--mode dest" {
		t.Fatalf("run flags: handled=%v code=%d rest=%v stdout=%q stderr=%q", handled, code, rest, stdout.String(), stderr.String())
	}
	// A lone bare word strips to no arguments, matching the bare invocation.
	stdout.Reset()
	stderr.Reset()
	_, rest, _, handled = Gate([]string{"run"}, &stdout, &stderr, "widget", "v0.8.0", testDoc(), usage)
	if handled || len(rest) != 0 {
		t.Fatalf("run alone: handled=%v rest=%v", handled, rest)
	}
	// schema and version are real words and never take the prefix path.
	stdout.Reset()
	stderr.Reset()
	_, _, code, handled = Gate([]string{"version"}, &stdout, &stderr, "widget", "v0.8.0", testDoc(), usage)
	if !handled || code != 0 || stdout.String() != "widget v0.8.0\n" {
		t.Fatalf("version: handled=%v code=%d stdout=%q", handled, code, stdout.String())
	}
}

func TestSchemaFilterAndUsageFailure(t *testing.T) {
	var stdout, stderr bytes.Buffer
	_, _, code, handled := Gate([]string{"-o", "json", "schema", "run"}, &stdout, &stderr, "widget", "v0.8.0", testDoc())
	if !handled || code != 0 {
		t.Fatalf("filter: handled=%v code=%d stderr=%s", handled, code, stderr.String())
	}
	var doc struct {
		Commands []struct {
			Name string `json:"name"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Commands) != 1 || doc.Commands[0].Name != "run" {
		t.Fatalf("filter commands: %+v", doc.Commands)
	}

	stdout.Reset()
	stderr.Reset()
	_, _, code, _ = Gate([]string{"-o", "json", "schema", "nope"}, &stdout, &stderr, "widget", "v0.8.0", testDoc())
	if code != 2 {
		t.Fatalf("unknown path code %d", code)
	}
	Finish(&stderr, "json", code)
	lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
	last := lines[len(lines)-1]
	var env struct {
		Error struct {
			Kind string `json:"kind"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(last), &env); err != nil {
		t.Fatalf("envelope %q: %v", last, err)
	}
	if env.Error.Kind != "usage" {
		t.Fatalf("kind %s", env.Error.Kind)
	}
}

func TestVersionAndTextAreNotJSON(t *testing.T) {
	var stdout, stderr bytes.Buffer
	_, _, code, handled := Gate([]string{"-o", "text", "version"}, &stdout, &stderr, "widget", "v0.8.0", testDoc())
	if !handled || code != 0 {
		t.Fatalf("version: handled=%v code=%d", handled, code)
	}
	if strings.HasPrefix(stdout.String(), "{") || stdout.String() != "widget v0.8.0\n" {
		t.Fatalf("text version: %q", stdout.String())
	}
	stdout.Reset()
	_, _, code, _ = Gate([]string{"-o", "json", "version"}, &stdout, &stderr, "widget", "v0.8.0", testDoc())
	if code != 0 || stdout.String() != "{\"version\":\"v0.8.0\"}\n" {
		t.Fatalf("json version: %q", stdout.String())
	}
}

func TestTakeOutputLeavesTheRest(t *testing.T) {
	mode, rest, bad := takeOutput([]string{"--output=json", "--mode", "source"}, nil)
	if bad != "" || mode != "json" || strings.Join(rest, " ") != "--mode source" {
		t.Fatalf("mode=%s rest=%v bad=%s", mode, rest, bad)
	}
	_, _, bad = takeOutput([]string{"-o"}, nil)
	if bad == "" {
		t.Fatal("missing value")
	}
}

func TestTakeOutputSpellings(t *testing.T) {
	for _, args := range [][]string{
		{"-o=json", "version"},
		{"-oJSON", "version"},
		{"-output", "json", "version"},
		{"-output=json", "version"},
		{"--output", "JSON", "version"},
	} {
		mode, rest, bad := takeOutput(args, nil)
		if bad != "" || mode != "json" || strings.Join(rest, " ") != "version" {
			t.Fatalf("takeOutput(%v) = mode=%s rest=%v bad=%q", args, mode, rest, bad)
		}
	}
	mode, _, bad := takeOutput([]string{"-o", "json", "-o", "bogus"}, nil)
	if bad == "" || mode != "json" {
		t.Fatalf("bad-after-json mode=%s bad=%q", mode, bad)
	}
}

func TestValueFlagsAndGateValueSkip(t *testing.T) {
	fs := flag.NewFlagSet("widget", flag.ContinueOnError)
	fs.String("mode", "", "")
	fs.Bool("force", false, "")
	fs.Int("retries", 0, "")
	got := ValueFlags(fs)
	if strings.Join(got, ",") != "mode,retries" {
		t.Fatalf("ValueFlags = %v, want [mode retries]", got)
	}
	doc := testDoc()
	doc.ValueFlags = got
	var stdout, stderr bytes.Buffer
	mode, rest, code, handled := Gate([]string{"--mode", "-o", "json"}, &stdout, &stderr, "widget", "v0.8.0", doc)
	if handled || mode != "auto" || code != 0 || strings.Join(rest, " ") != "--mode -o json" {
		t.Fatalf("Gate value skip: handled=%v mode=%s code=%d rest=%v stderr=%s", handled, mode, code, rest, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	mode, rest, _, _ = Gate([]string{"--mode", "--output", "-o", "json"}, &stdout, &stderr, "widget", "v0.8.0", doc)
	if mode != "json" || strings.Join(rest, " ") != "--mode --output" {
		t.Fatalf("Gate value skip then output: mode=%s rest=%v stderr=%s", mode, rest, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	mode, rest, _, _ = Gate([]string{"--mode=-o", "-o", "json"}, &stdout, &stderr, "widget", "v0.8.0", doc)
	if mode != "json" || strings.Join(rest, " ") != "--mode=-o" {
		t.Fatalf("Gate inline value: mode=%s rest=%v stderr=%s", mode, rest, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	mode, rest, _, _ = Gate([]string{"--force", "-o", "json"}, &stdout, &stderr, "widget", "v0.8.0", doc)
	if mode != "json" || strings.Join(rest, " ") != "--force" {
		t.Fatalf("Gate bool flag: mode=%s rest=%v stderr=%s", mode, rest, stderr.String())
	}
}

func TestGateHelpWord(t *testing.T) {
	var stdout, stderr bytes.Buffer
	_, _, code, handled := Gate([]string{"help"}, &stdout, &stderr, "widget", "v0.8.0", testDoc(), func(w io.Writer) {
		_, _ = io.WriteString(w, "full help\n")
	})
	if !handled || code != 0 || stdout.String() != "full help\n" {
		t.Fatalf("help handled=%v code=%d stdout=%q stderr=%s", handled, code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	_, _, code, _ = Gate([]string{"help", "bogus"}, &stdout, &stderr, "widget", "v0.8.0", testDoc())
	if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "unknown help topic") {
		t.Fatalf("help bogus code=%d stdout=%q stderr=%s", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	_, _, code, _ = Gate([]string{"version", "extra"}, &stdout, &stderr, "widget", "v0.8.0", testDoc())
	if code != 2 || !strings.Contains(stderr.String(), "unexpected arguments: extra") {
		t.Fatalf("version extra code=%d stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	_, _, code, _ = Gate([]string{"schema", "nope"}, &stdout, &stderr, "widget", "v0.8.0", testDoc())
	if code != 2 || !strings.Contains(stderr.String(), "unknown command: nope") {
		t.Fatalf("schema nope code=%d stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	_, _, code, _ = Gate([]string{"schema", "--bogus"}, &stdout, &stderr, "widget", "v0.8.0", testDoc())
	if code != 2 || !strings.Contains(stderr.String(), "unknown flag: --bogus") {
		t.Fatalf("schema --bogus code=%d stderr=%s", code, stderr.String())
	}
}

// TestGateBadOutputPrintsUsage pins the bad --output path to the same
// shape as every other usage error: the error line, then the binary's
// usage on stderr, exit 2, nothing on stdout.
func TestGateBadOutputPrintsUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	usage := func(w io.Writer) { _, _ = io.WriteString(w, "full help\n") }
	for _, args := range [][]string{{"-o", "bogus"}, {"--output"}, {"-o", "json", "-o", "bogus"}} {
		stdout.Reset()
		stderr.Reset()
		_, _, code, handled := Gate(args, &stdout, &stderr, "widget", "v0.8.0", testDoc(), usage)
		if !handled || code != 2 || stdout.Len() != 0 {
			t.Fatalf("Gate(%v): handled=%v code=%d stdout=%q", args, handled, code, stdout.String())
		}
		if !strings.Contains(stderr.String(), "Error: --output requires auto, text, or json") || !strings.Contains(stderr.String(), "full help") {
			t.Fatalf("Gate(%v): stderr=%q, want error plus usage", args, stderr.String())
		}
	}
}

// TestGateDoesNotStripRealSubcommand pins the Bare contract: only the
// word-less main command is stripped as a no-op prefix. A real
// subcommand word must reach the caller untouched.
func TestGateDoesNotStripRealSubcommand(t *testing.T) {
	doc := testDoc()
	doc.Commands = append(doc.Commands, Command{Name: "probe", Description: "Check health.", Effects: "read_only"})
	var stdout, stderr bytes.Buffer
	_, rest, code, handled := Gate([]string{"-o", "json", "probe", "--listen", "/tmp/x.sock"}, &stdout, &stderr, "widget", "v0.8.0", doc)
	if handled || code != 0 || strings.Join(rest, " ") != "probe --listen /tmp/x.sock" {
		t.Fatalf("probe rest: handled=%v code=%d rest=%v stdout=%q stderr=%q", handled, code, rest, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	_, rest, _, handled = Gate([]string{"-o", "json", "run", "--force"}, &stdout, &stderr, "widget", "v0.8.0", doc)
	if handled || strings.Join(rest, " ") != "--force" {
		t.Fatalf("bare rest: handled=%v rest=%v", handled, rest)
	}
	stdout.Reset()
	stderr.Reset()
	_, rest, _, handled = Gate([]string{"probe", "--help"}, &stdout, &stderr, "widget", "v0.8.0", doc)
	if handled || strings.Join(rest, " ") != "probe --help" {
		t.Fatalf("probe --help rest: handled=%v rest=%v stdout=%q stderr=%q", handled, rest, stdout.String(), stderr.String())
	}
}
