package clock

import (
	"context"
	"testing"
	"time"
)

func TestFakeClockAfterAndSleep(t *testing.T) {
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := NewFake(start)

	ch := clk.After(30 * time.Second)
	select {
	case <-ch:
		t.Fatal("After fired prematurely")
	default:
	}

	clk.Advance(29 * time.Second)
	select {
	case <-ch:
		t.Fatal("After fired at 29s, want 30s")
	default:
	}

	clk.Advance(1 * time.Second)
	select {
	case got := <-ch:
		if !got.Equal(start.Add(30 * time.Second)) {
			t.Fatalf("got %s, want %s", got, start.Add(30*time.Second))
		}
	default:
		t.Fatal("After did not fire at 30s")
	}
}

func TestFakeClockSleepCancellation(t *testing.T) {
	clk := NewFake(time.Now())
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- clk.Sleep(ctx, time.Minute)
	}()

	// Wait until Sleep registers its waiter.
	for clk.WaiterCount() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()

	if err := <-done; err != context.Canceled {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestFakeClockTicker(t *testing.T) {
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := NewFake(start)
	tk := clk.NewTicker(5 * time.Second)
	defer tk.Stop()

	clk.Advance(5 * time.Second)
	select {
	case ts := <-tk.C():
		if !ts.Equal(start.Add(5 * time.Second)) {
			t.Fatalf("tick=%s, want +5s", ts)
		}
	default:
		t.Fatal("expected tick at +5s")
	}
}
