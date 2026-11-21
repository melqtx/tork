package aggregator

import (
	"errors"
	"sync"
	"time"

	"github.com/melqtx/tork/internal/provider"
)

// CircuitState represents the 3-state circuit breaker for a provider.
type CircuitState int

const (
	CircuitClosed CircuitState = iota
	CircuitOpen
	CircuitHalfOpen
)

const (
	// consecutiveFailureTrip is the number of consecutive retryable/network
	// failures (timeouts, DNS, dial errors) required to trip the circuit open.
	consecutiveFailureTrip = 3
)

// circuitCooldowns defines exponential backoff tiers: 2m -> 10m -> 30m.
// Explicit anti-bot ErrBlocked starts at tier 1 (10m -> 30m).
var circuitCooldowns = []time.Duration{
	2 * time.Minute,
	10 * time.Minute,
	30 * time.Minute,
}

type circuitEntry struct {
	state       CircuitState
	failures    int       // consecutive failures while Closed
	tier        int       // index into circuitCooldowns
	openUntil   time.Time // non-zero when Open
	probeActive bool      // true while a Half-Open probe is in flight
	lastErr     error
}

// circuitBreaker manages per-provider 3-state circuits (Closed / Open /
// Half-Open) with exponential cooldowns. Preserved across WithProviders.
type circuitBreaker struct {
	mu      sync.Mutex
	entries map[string]*circuitEntry
	now     func() time.Time // injectable clock for tests
}

func newCircuitBreaker() *circuitBreaker {
	return &circuitBreaker{
		entries: make(map[string]*circuitEntry),
		now:     time.Now,
	}
}

func (cb *circuitBreaker) currentTime() time.Time {
	if cb.now != nil {
		return cb.now()
	}
	return time.Now()
}

// allow checks whether a search may run for name. Returns:
//   - allowed == true if Closed or transitioning to Half-Open for a probe
//   - allowed == false with openUntil and lastErr if Open (or probe already running)
func (cb *circuitBreaker) allow(name string) (allowed bool, openUntil time.Time, lastErr error) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	ent, ok := cb.entries[name]
	if !ok || ent.state == CircuitClosed {
		return true, time.Time{}, nil
	}
	now := cb.currentTime()
	if ent.state == CircuitOpen {
		if now.Before(ent.openUntil) {
			err := ent.lastErr
			if err == nil {
				err = provider.ErrBlocked
			}
			return false, ent.openUntil, err
		}
		// Cooldown expired: transition to Half-Open and allow one probe.
		ent.state = CircuitHalfOpen
		ent.probeActive = true
		return true, time.Time{}, nil
	}
	// CircuitHalfOpen
	if ent.probeActive {
		err := ent.lastErr
		if err == nil {
			err = provider.ErrBlocked
		}
		// Another probe is already in flight; report brief retry time.
		return false, now.Add(5 * time.Second), err
	}
	ent.probeActive = true
	return true, time.Time{}, nil
}

// stateOf returns the current circuit state for name.
func (cb *circuitBreaker) stateOf(name string) CircuitState {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	ent, ok := cb.entries[name]
	if !ok {
		return CircuitClosed
	}
	if ent.state == CircuitOpen && !cb.currentTime().Before(ent.openUntil) {
		return CircuitHalfOpen
	}
	return ent.state
}

// blockedUntil returns the open-circuit expiry time if currently open, or zero.
func (cb *circuitBreaker) blockedUntil(name string) time.Time {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	ent, ok := cb.entries[name]
	if !ok || ent.state != CircuitOpen {
		return time.Time{}
	}
	if !ent.openUntil.After(cb.currentTime()) {
		return time.Time{}
	}
	return ent.openUntil
}

// recordSuccess closes the circuit and resets failure/backoff state.
func (cb *circuitBreaker) recordSuccess(name string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	delete(cb.entries, name)
}

// recordBlocked immediately trips the circuit open for site-protection blocks.
// Starts at 10m (tier 1) and escalates to 30m on subsequent blocks.
func (cb *circuitBreaker) recordBlocked(name string) time.Time {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	ent := cb.entries[name]
	if ent == nil {
		ent = &circuitEntry{tier: 1}
		cb.entries[name] = ent
	} else {
		if ent.state == CircuitHalfOpen || ent.state == CircuitOpen {
			ent.tier = min(ent.tier+1, len(circuitCooldowns)-1)
		} else if ent.tier < 1 {
			ent.tier = 1
		}
	}
	cooldown := circuitCooldowns[ent.tier]
	ent.state = CircuitOpen
	ent.probeActive = false
	ent.failures = consecutiveFailureTrip
	ent.lastErr = provider.ErrBlocked
	ent.openUntil = cb.currentTime().Add(cooldown)
	return ent.openUntil
}

// recordFailure records a provider failure.
//   - ErrBlocked trips open immediately (10m -> 30m).
//   - Repeated timeouts/DNS/dial/network failures trip open after 3 consecutive
//     failures (or immediately if a Half-Open probe failed), with exponential
//     cooldown 2m -> 10m -> 30m.
//
// Returns the openUntil timestamp if the circuit is now Open, else zero.
func (cb *circuitBreaker) recordFailure(name string, err error) time.Time {
	if errors.Is(err, provider.ErrBlocked) {
		return cb.recordBlocked(name)
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	ent := cb.entries[name]
	if ent == nil {
		ent = &circuitEntry{}
		cb.entries[name] = ent
	}
	ent.lastErr = err
	if ent.state == CircuitHalfOpen {
		// Half-Open probe failed: re-open with escalated cooldown.
		ent.tier = min(ent.tier+1, len(circuitCooldowns)-1)
		ent.state = CircuitOpen
		ent.probeActive = false
		ent.openUntil = cb.currentTime().Add(circuitCooldowns[ent.tier])
		return ent.openUntil
	}
	ent.failures++
	if ent.failures >= consecutiveFailureTrip {
		ent.state = CircuitOpen
		ent.probeActive = false
		cooldown := circuitCooldowns[ent.tier]
		ent.openUntil = cb.currentTime().Add(cooldown)
		return ent.openUntil
	}
	return time.Time{}
}

// CircuitState returns the current 3-state circuit breaker state for name.
func (a *Aggregator) CircuitState(name string) CircuitState {
	if a == nil || a.blocks == nil {
		return CircuitClosed
	}
	return a.blocks.stateOf(name)
}

func (a *Aggregator) BlockedUntil(name string) time.Time {
	if a == nil || a.blocks == nil {
		return time.Time{}
	}
	return a.blocks.blockedUntil(name)
}

func (a *Aggregator) RecordBlocked(name string) time.Time {
	if a == nil || a.blocks == nil {
		return time.Time{}
	}
	return a.blocks.recordBlocked(name)
}

func (a *Aggregator) ClearBlocked(name string) {
	if a == nil || a.blocks == nil {
		return
	}
	a.blocks.recordSuccess(name)
	// Clearing a block (e.g. after explicit recovery probe) should let the next
	// search query the recovered provider instead of serving a cached result.
	if a.cache != nil {
		a.cache.clear()
	}
}
