package qmp

import (
	"context"
	"testing"
	"time"
)

// TestIODeadline_ContextShorterThanBudget pins ioDeadline: the context
// remaining budget wins when it is below the per-call budget.
func TestIODeadline_ContextShorterThanBudget(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	before := time.Now()
	got := ioDeadline(ctx, time.Minute)
	after := time.Now()
	if got.Before(before.Add(4*time.Second)) || got.After(after.Add(6*time.Second)) {
		t.Fatalf("ioDeadline = %v, want ~now+5s in [%v,%v]", got, before.Add(4*time.Second), after.Add(6*time.Second))
	}
}

// TestIODeadline_BudgetShorterThanContext pins ioDeadline: the per-call
// budget wins when the context has more time left.
func TestIODeadline_BudgetShorterThanContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	before := time.Now()
	got := ioDeadline(ctx, 5*time.Second)
	after := time.Now()
	if got.Before(before.Add(4*time.Second)) || got.After(after.Add(6*time.Second)) {
		t.Fatalf("ioDeadline = %v, want ~now+5s in [%v,%v]", got, before.Add(4*time.Second), after.Add(6*time.Second))
	}
}

// TestIODeadline_NoContextDeadline pins ioDeadline without a deadline.
func TestIODeadline_NoContextDeadline(t *testing.T) {
	t.Parallel()
	before := time.Now()
	got := ioDeadline(context.Background(), 7*time.Second)
	after := time.Now()
	if got.Before(before.Add(6*time.Second)) || got.After(after.Add(8*time.Second)) {
		t.Fatalf("ioDeadline = %v, want ~now+7s in [%v,%v]", got, before.Add(6*time.Second), after.Add(8*time.Second))
	}
}

// TestIODeadline_ExpiredContext pins ioDeadline: an already-expired context
// yields a deadline at or before now so IO fails fast instead of running
// for the full budget.
func TestIODeadline_ExpiredContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	got := ioDeadline(ctx, time.Minute)
	if got.After(time.Now()) {
		t.Fatalf("ioDeadline = %v, want at-or-before now for expired context", got)
	}
}
