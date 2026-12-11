package migration

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRunCmdNoDeadlineTimesOut(t *testing.T) {
	start := time.Now()
	err := runCmd(context.Background(), "sleep", "30")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("err=%v", err)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("took %v", elapsed)
	}
}
