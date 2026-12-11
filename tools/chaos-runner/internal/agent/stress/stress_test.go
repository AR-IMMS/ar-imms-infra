package stress

import (
	"context"
	"testing"
	"time"
)

func TestRunCPUAndThermalValidationAndTTL(t *testing.T) {
	if err := RunCPU(context.Background(), 1, 1.5, time.Second); err == nil {
		t.Fatal("expected duty > 1 to fail validation")
	}
	if err := RunCPU(context.Background(), 1, 0.5, 45*time.Minute); err == nil {
		t.Fatal("expected ttl > 30m to fail validation")
	}
	if err := RunThermal(context.Background(), 1, 45*time.Minute); err == nil {
		t.Fatal("expected thermal ttl > 30m to fail validation")
	}

	start := time.Now()
	if err := RunCPU(context.Background(), 1, 0.5, 60*time.Millisecond); err != nil {
		t.Fatalf("RunCPU failed: %v", err)
	}
	if time.Since(start) < 40*time.Millisecond {
		t.Fatalf("RunCPU returned too early")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := RunThermal(ctx, 1, 5*time.Second); err != nil {
		t.Fatalf("RunThermal failed: %v", err)
	}
}
