package logging

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
)

func Test_parseLevel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input string
		want  slog.Level
		ok    bool
	}{
		{"debug", slog.LevelDebug, true},
		{"info", slog.LevelInfo, true},
		{"warn", slog.LevelWarn, true},
		{"warning", slog.LevelWarn, true},
		{"error", slog.LevelError, true},
		{"", 0, false},
		{"DEBUG", 0, false},
		{"Info", 0, false},
		{"trace", 0, false},
		{"fatal", 0, false},
	}
	for _, tt := range tests {
		name := tt.input
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseLevel(tt.input)
			if ok != tt.ok {
				t.Fatalf("parseLevel(%q) ok = %v, want %v", tt.input, ok, tt.ok)
			}
			if ok && got != tt.want {
				t.Fatalf("parseLevel(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestTransientLevel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		consecutive int
		want        slog.Level
	}{
		{0, slog.LevelDebug},
		{-3, slog.LevelDebug},
		{1, slog.LevelDebug},
		{9, slog.LevelDebug},
		{10, slog.LevelWarn},
		{11, slog.LevelDebug},
		{29, slog.LevelDebug},
		{30, slog.LevelWarn},
		{31, slog.LevelDebug},
		{60, slog.LevelWarn},
		{90, slog.LevelWarn},
		{91, slog.LevelDebug},
	}
	for _, tt := range tests {
		if got := TransientLevel(tt.consecutive); got != tt.want {
			t.Errorf("TransientLevel(%d) = %v, want %v", tt.consecutive, got, tt.want)
		}
	}
}

func TestSetupLoggerCanonical(t *testing.T) {
	origCanon := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origCanon) })
	var buf bytes.Buffer
	if err := SetupLogger(&buf, "json", "info", "katamaran-mgr"); err != nil {
		t.Fatal(err)
	}
	slog.Info("hello", "k", "v")
	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal %q: %v", buf.String(), err)
	}
	for _, want := range []string{"@timestamp", "log.level", "message", "component"} {
		if _, ok := entry[want]; !ok {
			t.Errorf("entry missing %q: %v", want, entry)
		}
	}
	for _, gone := range []string{"time", "level", "msg"} {
		if _, ok := entry[gone]; ok {
			t.Errorf("entry still carries slog default %q: %v", gone, entry)
		}
	}
	if entry["message"] != "hello" || entry["log.level"] != "INFO" || entry["component"] != "katamaran-mgr" {
		t.Errorf("entry = %v", entry)
	}
	buf.Reset()
	if err := SetupLogger(&buf, "text", "info", "katamaran-mgr"); err != nil {
		t.Fatal(err)
	}
	slog.Info("hello")
	if out := buf.String(); !strings.Contains(out, "@timestamp=") || !strings.Contains(out, "log.level=INFO") || !strings.Contains(out, "message=hello") {
		t.Errorf("text entry = %q, want canonical fields", out)
	}
}

func TestSetupLogger(t *testing.T) {
	// Successful SetupLogger calls mutate slog.Default. Save and restore so
	// subsequent tests in this package see the original logger.
	orig := slog.Default()
	t.Cleanup(func() { slog.SetDefault(orig) })

	tests := []struct {
		format  string
		level   string
		wantErr string
	}{
		{"text", "info", ""},
		{"json", "debug", ""},
		{"text", "warn", ""},
		{"text", "warning", ""},
		{"json", "error", ""},
		{"yaml", "info", "invalid log format"},
		{"text", "trace", "invalid log level \"trace\" (valid: debug, info, warn, warning, error)"},
		{"", "info", "invalid log format"},
		{"text", "", "invalid log level"},
	}
	for _, tt := range tests {
		t.Run(tt.format+"_"+tt.level, func(t *testing.T) {
			err := SetupLogger(io.Discard, tt.format, tt.level, "test")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
			} else {
				if err == nil {
					t.Fatalf("expected error containing %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
				}
			}
		})
	}
}

func TestSetupLoggerCarriesMigrationIDEnv(t *testing.T) {
	origCanon := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origCanon) })
	t.Setenv("KATAMARAN_MIGRATION_ID", "mig-env-1")
	var buf bytes.Buffer
	if err := SetupLogger(&buf, "json", "info", "katamaran"); err != nil {
		t.Fatal(err)
	}
	slog.Info("hello")
	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal %q: %v", buf.String(), err)
	}
	if entry["migration_id"] != "mig-env-1" {
		t.Fatalf("migration_id = %v, want mig-env-1: %v", entry["migration_id"], entry)
	}
	// Whitespace-only and padded values: whitespace stamps nothing, padded
	// trims so the id still joins on the controller/dashboard value. Both
	// match the trim discipline of katamaran-mgr/dashboard env reads.
	for input, want := range map[string]string{"   ": "", "  mig-padded  ": "mig-padded"} {
		t.Setenv("KATAMARAN_MIGRATION_ID", input)
		buf.Reset()
		if err := SetupLogger(&buf, "json", "info", "katamaran"); err != nil {
			t.Fatal(err)
		}
		slog.Info("hello")
		entry = nil
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if _, ok := entry["migration_id"]; ok {
				t.Fatalf("whitespace-only env %q must not stamp migration_id: %v", input, entry)
			}
		} else if entry["migration_id"] != want {
			t.Fatalf("env %q: migration_id = %v, want %v: %v", input, entry["migration_id"], want, entry)
		}
	}
	// Empty env adds no field. SetupLogger installs a fresh default
	// logger, so the previous case's migration_id attr does not leak.
	t.Setenv("KATAMARAN_MIGRATION_ID", "")
	entry = nil
	buf.Reset()
	if err := SetupLogger(&buf, "json", "info", "katamaran"); err != nil {
		t.Fatal(err)
	}
	slog.Info("hello")
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatal(err)
	}
	if _, ok := entry["migration_id"]; ok {
		t.Fatalf("empty env must not stamp migration_id: %v", entry)
	}
}
