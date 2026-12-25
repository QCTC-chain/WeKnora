package limiter

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWaitRPMDisablesWhenNonPositive(t *testing.T) {
	start := time.Now()
	for i := 0; i < 50; i++ {
		if err := WaitRPM(context.Background(), "rpm-disabled", 0); err != nil {
			t.Fatalf("WaitRPM returned error: %v", err)
		}
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("disabled limiter waited %v", elapsed)
	}
}

func TestWaitRPMFirstCallImmediateThenPaced(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	// 600 RPM = one request every 100ms.
	if err := WaitRPM(ctx, "rpm-paced", 600); err != nil {
		t.Fatal(err)
	}
	if first := time.Since(start); first > 50*time.Millisecond {
		t.Fatalf("first call waited %v", first)
	}
	if err := WaitRPM(ctx, "rpm-paced", 600); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 90*time.Millisecond {
		t.Fatalf("second call returned after %v, want >= 90ms", elapsed)
	}
}

func TestWaitRPMStopsOnContextCancel(t *testing.T) {
	if err := WaitRPM(context.Background(), "rpm-cancel", 60); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := WaitRPM(ctx, "rpm-cancel", 60)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
}
