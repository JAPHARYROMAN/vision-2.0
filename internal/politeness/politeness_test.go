package politeness

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSpacesRequestsPerDomain(t *testing.T) {
	l := New()
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	var waits []time.Duration
	l.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		now = now.Add(max(d, 0))
		return nil
	}

	for i := 0; i < 3; i++ {
		rel, err := l.Acquire(context.Background(), "a.example", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		rel()
	}
	if waits[0] > 0 || waits[1] != time.Second || waits[2] != time.Second {
		t.Fatalf("waits = %v", waits)
	}

	// A different domain is not delayed by a.example.
	rel, _ := l.Acquire(context.Background(), "b.example", time.Second)
	rel()
	if waits[3] > 0 {
		t.Fatalf("b.example waited %v", waits[3])
	}
}

func TestOneInFlightPerDomain(t *testing.T) {
	l := New()
	var inFlight, peak atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := l.Acquire(context.Background(), "same.example", 0)
			if err != nil {
				t.Error(err)
				return
			}
			n := inFlight.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			inFlight.Add(-1)
			rel()
		}()
	}
	wg.Wait()
	if peak.Load() != 1 {
		t.Fatalf("peak concurrency = %d, want 1", peak.Load())
	}
}

func TestAcquireHonoursCancellation(t *testing.T) {
	l := New()
	rel, _ := l.Acquire(context.Background(), "x.example", 0)
	defer rel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := l.Acquire(ctx, "x.example", 0); err == nil {
		t.Fatal("expected cancellation while the domain is busy")
	}
}

func TestReleaseIsIdempotentAndEvict(t *testing.T) {
	l := New()
	rel, _ := l.Acquire(context.Background(), "x.example", 0)
	rel()
	rel() // must not block or panic
	if n := l.Evict(-time.Second); n != 1 {
		t.Fatalf("evicted %d", n)
	}
}
