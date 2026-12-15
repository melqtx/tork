package aggregator

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/melqtx/tork/internal/provider"
)

func TestBlockedSourcePausesWithoutDelayingHealthySources(t *testing.T) {
	blocked := &fakeProvider{name: "blocked", failFor: 99, err: provider.ErrBlocked}
	healthy := &fakeProvider{name: "healthy", results: 1}
	a := New([]provider.Provider{blocked, healthy}, time.Second, 2)
	for i := 0; i < 3; i++ {
		q := fmt.Sprintf("query-%d", i)
		rows, events := drain(a.Search(context.Background(), q))
		if len(rows) != 1 || rows[0].Provider != "healthy" {
			t.Fatal("blocked provider disrupted healthy results")
		}
		ev, ok := finalEvent(events, "blocked")
		if !ok || !errors.Is(ev.Err, provider.ErrBlocked) || !ev.RetryAt.After(time.Now()) {
			t.Fatalf("missing block recovery time: %+v", ev)
		}
	}
	if blocked.attempts.Load() != 1 || healthy.attempts.Load() != 3 {
		t.Fatalf("subsequent searches hammered blocked (%d) or skipped healthy (%d)", blocked.attempts.Load(), healthy.attempts.Load())
	}
	// Expire cooldown without sleeping -> Half-Open probe runs automatically.
	a.blocks.mu.Lock()
	a.blocks.entries["blocked"].openUntil = time.Now().Add(-time.Second)
	a.blocks.mu.Unlock()

	if st := a.CircuitState("blocked"); st != CircuitHalfOpen {
		t.Fatalf("state = %v, want CircuitHalfOpen", st)
	}
	drain(a.Search(context.Background(), "query-halfopen"))
	if blocked.attempts.Load() != 2 {
		t.Fatal("expired pause did not retry automatically on the next search")
	}
	a.ClearBlocked("blocked")
	blocked.failFor = 0
	_, events := drain(a.Search(context.Background(), "query-recovered"))
	if ev, _ := finalEvent(events, "blocked"); ev.State != StateDone || !a.BlockedUntil("blocked").IsZero() {
		t.Fatal("manual recovery did not restore searches")
	}
}

func TestCircuitBreakerTripsOnThreeConsecutiveNetworkFailuresAndEscalates(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	flaky := &fakeProvider{name: "flaky", failFor: 99, err: context.DeadlineExceeded}
	a := New([]provider.Provider{flaky}, time.Second, 0)
	a.blocks.now = func() time.Time { return now }

	// First 2 failures stay Closed.
	for i := 0; i < 2; i++ {
		drain(a.Search(context.Background(), fmt.Sprintf("q-%d", i)))
		if a.CircuitState("flaky") != CircuitClosed {
			t.Fatalf("circuit tripped early after %d failures", i+1)
		}
	}
	// 3rd consecutive failure trips Open with 2m cooldown.
	_, evs := drain(a.Search(context.Background(), "q-2"))
	ev, _ := finalEvent(evs, "flaky")
	if a.CircuitState("flaky") != CircuitOpen {
		t.Fatalf("state = %v, want CircuitOpen", a.CircuitState("flaky"))
	}
	if got := ev.RetryAt.Sub(now); got != 2*time.Minute {
		t.Fatalf("tier 0 cooldown = %v, want 2m", got)
	}

	// While Open, provider is not called.
	callsBefore := flaky.attempts.Load()
	drain(a.Search(context.Background(), "q-open"))
	if flaky.attempts.Load() != callsBefore {
		t.Fatal("open circuit still invoked provider")
	}

	// Advance past 2m -> Half-Open probe fails -> escalates to 10m.
	now = now.Add(2*time.Minute + time.Second)
	_, evs = drain(a.Search(context.Background(), "q-probe-1"))
	ev, _ = finalEvent(evs, "flaky")
	if got := ev.RetryAt.Sub(now); got != 10*time.Minute {
		t.Fatalf("tier 1 cooldown = %v, want 10m", got)
	}

	// Advance past 10m -> Half-Open probe fails -> escalates to 30m.
	now = now.Add(10*time.Minute + time.Second)
	_, evs = drain(a.Search(context.Background(), "q-probe-2"))
	ev, _ = finalEvent(evs, "flaky")
	if got := ev.RetryAt.Sub(now); got != 30*time.Minute {
		t.Fatalf("tier 2 cooldown = %v, want 30m", got)
	}

	// Advance past 30m -> Half-Open probe succeeds -> resets to Closed.
	now = now.Add(30*time.Minute + time.Second)
	flaky.failFor = 0
	flaky.results = 1
	_, evs = drain(a.Search(context.Background(), "q-probe-recover"))
	if ev, _ := finalEvent(evs, "flaky"); ev.State != StateDone {
		t.Fatalf("recovery probe failed: %+v", ev)
	}
	if a.CircuitState("flaky") != CircuitClosed {
		t.Fatalf("state after recovery = %v, want CircuitClosed", a.CircuitState("flaky"))
	}
}

func TestWithProvidersPreservesCircuitBreakerState(t *testing.T) {
	p := &fakeProvider{name: "same-name"}
	a := New([]provider.Provider{p}, time.Second, 0)
	a.RecordBlocked(p.Name())
	next := a.WithProviders([]provider.Provider{p})
	if next.BlockedUntil(p.Name()).IsZero() {
		t.Fatal("WithProviders wiped circuit breaker state")
	}
}

type partialFailProvider struct {
	name     string
	attempts atomic.Int32
}

func (p *partialFailProvider) Name() string { return p.name }
func (p *partialFailProvider) Search(ctx context.Context, _ string, out chan<- provider.Result) error {
	p.attempts.Add(1)
	out <- provider.Result{Title: "First Result", Provider: p.name}
	return errors.New("mid-stream EOF")
}

func TestNoRetryAfterEmittingResults(t *testing.T) {
	p := &partialFailProvider{name: "partial"}
	a := New([]provider.Provider{p}, time.Second, 2)
	rows, _ := drain(a.Search(context.Background(), "ubuntu"))
	if p.attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 (must not retry after emitting results)", p.attempts.Load())
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
}

func TestSearchCacheFreshHitSWRAndBypass(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	p := &fakeProvider{name: "fast", results: 3}
	a := New([]provider.Provider{p}, time.Second, 0)
	a.cache.now = func() time.Time { return now }

	// 1. Cold miss -> invokes provider.
	rs1, _ := drain(a.Search(context.Background(), "  Ubuntu   Linux "))
	if len(rs1) != 3 || p.attempts.Load() != 1 {
		t.Fatalf("cold miss: len=%d attempts=%d", len(rs1), p.attempts.Load())
	}

	// 2. Normalized fresh hit within 2m -> <1ms, zero provider calls!
	start := time.Now()
	rs2, evs2 := drain(a.Search(context.Background(), "ubuntu linux"))
	elapsed := time.Since(start)
	if len(rs2) != 3 || p.attempts.Load() != 1 {
		t.Fatalf("fresh hit: len=%d attempts=%d", len(rs2), p.attempts.Load())
	}
	if ev, ok := finalEvent(evs2, "fast"); !ok || ev.State != StateDone || ev.Count != 3 {
		t.Fatalf("fresh hit status = %+v", ev)
	}
	if elapsed > 10*time.Millisecond {
		t.Errorf("fresh cache hit took %v, expected <1ms", elapsed)
	}

	// 3. BypassCache skips reading cache and hits provider.
	drain(a.Search(WithBypassCache(context.Background()), "ubuntu linux"))
	if p.attempts.Load() != 2 {
		t.Fatalf("bypass cache attempts = %d, want 2", p.attempts.Load())
	}

	// 4. Stale hit (between 2m and 15m) serves immediately and revalidates in background.
	now = now.Add(5 * time.Minute)
	rs3, _ := drain(a.Search(context.Background(), "ubuntu linux"))
	if len(rs3) != 3 {
		t.Fatalf("stale hit len = %d, want 3", len(rs3))
	}
	deadline := time.Now().Add(time.Second)
	for p.attempts.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p.attempts.Load() != 3 {
		t.Fatalf("background revalidation did not fire: attempts = %d", p.attempts.Load())
	}

	// 5. Provider set change uses distinct cache key.
	p2 := &fakeProvider{name: "other", results: 1}
	next := a.WithProviders([]provider.Provider{p, p2})
	rs4, _ := drain(next.Search(context.Background(), "ubuntu linux"))
	if len(rs4) != 4 || p2.attempts.Load() != 1 {
		t.Fatalf("different provider set hit stale key: len=%d p2=%d", len(rs4), p2.attempts.Load())
	}
}
