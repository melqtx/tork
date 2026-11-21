package provider

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	mirrorHedgeMinDelay = 400 * time.Millisecond
	mirrorHedgeMaxDelay = 2500 * time.Millisecond
	mirrorEWMAAlpha     = 0.3
	mirrorHintSaveDelay = 2 * time.Second
)

// mirrorStat tracks health and latency for a single mirror URL.
type mirrorStat struct {
	EWMAMS       float64   `json:"ewma_ms"`
	Successes    int       `json:"successes"`
	Failures     int       `json:"failures"`
	LastFailure  time.Time `json:"last_failure,omitempty"`
	LastSuccess  time.Time `json:"last_success,omitempty"`
	SessionOrder int       `json:"-"`
}

// providerHintsFile is persisted at ~/.tork/provider_hints.json.
type providerHintsFile struct {
	Mirrors map[string]map[string]mirrorStat `json:"mirrors"`
}

type hintsStore struct {
	mu       sync.Mutex
	loaded   bool
	path     string
	data     map[string]map[string]mirrorStat
	saveOnce *time.Timer
}

var globalHints = &hintsStore{}

func (h *hintsStore) defaultPath() string {
	if h.path != "" {
		return h.path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".tork", "provider_hints.json")
}

func (h *hintsStore) ensureLoadedLocked() {
	if h.loaded {
		return
	}
	h.loaded = true
	h.data = make(map[string]map[string]mirrorStat)
	p := h.defaultPath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var file providerHintsFile
	if err := json.Unmarshal(raw, &file); err != nil || file.Mirrors == nil {
		return
	}
	h.data = file.Mirrors
}

func (h *hintsStore) get(providerName string) map[string]mirrorStat {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureLoadedLocked()
	src := h.data[providerName]
	if len(src) == 0 {
		return nil
	}
	cp := make(map[string]mirrorStat, len(src))
	for k, v := range src {
		cp[k] = v
	}
	return cp
}

func (h *hintsStore) update(providerName, mirror string, st mirrorStat) {
	if isLoopbackURL(mirror) {
		return // never persist ephemeral test server hints
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureLoadedLocked()
	if h.data[providerName] == nil {
		h.data[providerName] = make(map[string]mirrorStat)
	}
	h.data[providerName][mirror] = st
	h.scheduleSaveLocked()
}

func (h *hintsStore) scheduleSaveLocked() {
	p := h.defaultPath()
	if p == "" {
		return
	}
	if h.saveOnce != nil {
		h.saveOnce.Reset(mirrorHintSaveDelay)
		return
	}
	h.saveOnce = time.AfterFunc(mirrorHintSaveDelay, func() {
		h.flush()
	})
}

func (h *hintsStore) flush() {
	h.mu.Lock()
	p := h.defaultPath()
	if p == "" || !h.loaded {
		h.mu.Unlock()
		return
	}
	snap := providerHintsFile{Mirrors: make(map[string]map[string]mirrorStat, len(h.data))}
	for prov, mirrors := range h.data {
		cp := make(map[string]mirrorStat, len(mirrors))
		for m, st := range mirrors {
			cp[m] = st
		}
		snap.Mirrors[prov] = cp
	}
	h.mu.Unlock()

	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, p)
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// MirrorPool ranks a provider's mirrors by EWMA latency and recent failure
// rate, persists health hints across runs, and supports hedged racing so a
// stalled primary mirror does not hold up search results.
type MirrorPool struct {
	providerName string
	mu           sync.Mutex
	stats        map[string]mirrorStat
	active       string
	persist      bool
	hedgeMin     time.Duration
}

// NewMirrorPool creates a MirrorPool initialized from persisted hints (for
// non-loopback mirrors).
func NewMirrorPool(providerName string) *MirrorPool {
	p := &MirrorPool{
		providerName: providerName,
		stats:        make(map[string]mirrorStat),
		persist:      true,
		hedgeMin:     mirrorHedgeMinDelay,
	}
	if persisted := globalHints.get(providerName); persisted != nil {
		for k, v := range persisted {
			p.stats[k] = v
		}
	}
	return p
}

// Ordered returns mirrors ranked by health (healthy first, session-active
// preferred, then lowest EWMA latency, then original declaration order).
func (p *MirrorPool) Ordered(mirrors []string) []string {
	if len(mirrors) <= 1 {
		return mirrors
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	type candidate struct {
		url  string
		idx  int
		stat mirrorStat
		has  bool
	}
	now := time.Now()
	cands := make([]candidate, len(mirrors))
	for i, m := range mirrors {
		st, ok := p.stats[m]
		cands[i] = candidate{url: m, idx: i, stat: st, has: ok}
	}

	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		aActive := a.url == p.active && p.active != ""
		bActive := b.url == p.active && p.active != ""
		if aActive != bActive {
			return aActive
		}
		aFailed := a.stat.Failures > 0 && now.Sub(a.stat.LastFailure) < 15*time.Minute
		bFailed := b.stat.Failures > 0 && now.Sub(b.stat.LastFailure) < 15*time.Minute
		if aFailed != bFailed {
			return !aFailed
		}
		if aFailed && bFailed && a.stat.Failures != b.stat.Failures {
			return a.stat.Failures < b.stat.Failures
		}
		aHasEWMA := a.has && a.stat.EWMAMS > 0 && a.stat.Successes > 0
		bHasEWMA := b.has && b.stat.EWMAMS > 0 && b.stat.Successes > 0
		if aHasEWMA && bHasEWMA && math.Abs(a.stat.EWMAMS-b.stat.EWMAMS) > 10 {
			return a.stat.EWMAMS < b.stat.EWMAMS
		}
		return a.idx < b.idx
	})

	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.url
	}
	return out
}

// HedgeDelay returns max(hedgeMin, 1.5*EWMA) for mirror, clamped to 2.5s.
func (p *MirrorPool) HedgeDelay(mirror string) time.Duration {
	p.mu.Lock()
	st := p.stats[mirror]
	minDelay := p.hedgeMin
	p.mu.Unlock()
	if minDelay <= 0 {
		minDelay = mirrorHedgeMinDelay
	}
	if st.EWMAMS <= 0 {
		return minDelay
	}
	d := time.Duration(st.EWMAMS*1.5) * time.Millisecond
	if d < minDelay {
		return minDelay
	}
	if d > mirrorHedgeMaxDelay {
		return mirrorHedgeMaxDelay
	}
	return d
}

// RecordSuccess updates EWMA latency, resets failures, and pins active mirror.
func (p *MirrorPool) RecordSuccess(mirror string, latency time.Duration) {
	ms := float64(latency.Microseconds()) / 1000.0
	if ms < 1 {
		ms = 1
	}
	p.mu.Lock()
	st := p.stats[mirror]
	if st.EWMAMS <= 0 {
		st.EWMAMS = ms
	} else {
		st.EWMAMS = mirrorEWMAAlpha*ms + (1-mirrorEWMAAlpha)*st.EWMAMS
	}
	st.Successes++
	st.Failures = 0
	st.LastSuccess = time.Now()
	p.stats[mirror] = st
	p.active = mirror
	persist := p.persist
	prov := p.providerName
	p.mu.Unlock()

	if persist {
		globalHints.update(prov, mirror, st)
	}
}

// RecordFailure increments failure streak for mirror and demotes it if active.
func (p *MirrorPool) RecordFailure(mirror string) {
	p.mu.Lock()
	st := p.stats[mirror]
	st.Failures++
	st.LastFailure = time.Now()
	p.stats[mirror] = st
	if p.active == mirror {
		p.active = ""
	}
	persist := p.persist
	prov := p.providerName
	p.mu.Unlock()

	if persist {
		globalHints.update(prov, mirror, st)
	}
}

// RaceMirrors executes attempt against mirrors ranked by pool using hedged
// racing:
//   - For a single mirror (e.g. unit tests or single custom mirror), runs
//     directly on the caller goroutine with zero extra latency or goroutines.
//   - For 2+ mirrors, launches mirror #0 immediately; if no result arrives
//     within HedgeDelay(mirror #0), launches mirror #1 concurrently and cancels
//     losers as soon as the first valid response succeeds. If mirror #0 fails
//     early, the next mirror starts immediately without waiting for the hedge
//     timer.
func RaceMirrors[T any](ctx context.Context, pool *MirrorPool, mirrors []string, attempt func(ctx context.Context, base string) (T, error)) (T, string, error) {
	var zero T
	if len(mirrors) == 0 {
		return zero, "", errors.New("no mirrors configured")
	}
	ordered := mirrors
	if pool != nil {
		ordered = pool.Ordered(mirrors)
	}

	// Single-mirror fast path: zero goroutine/timer overhead.
	if len(ordered) == 1 {
		base := ordered[0]
		start := time.Now()
		val, err := attempt(ctx, base)
		if err != nil {
			if pool != nil && ctx.Err() == nil {
				pool.RecordFailure(base)
			}
			return zero, base, err
		}
		if pool != nil {
			pool.RecordSuccess(base, time.Since(start))
		}
		return val, base, nil
	}

	if ctx.Err() != nil {
		return zero, "", ctx.Err()
	}

	type outcome struct {
		base    string
		val     T
		err     error
		latency time.Duration
	}

	raceCtx, cancelRace := context.WithCancel(ctx)
	defer cancelRace()

	resCh := make(chan outcome, len(ordered))
	launch := func(base string) {
		go func(m string) {
			start := time.Now()
			val, err := attempt(raceCtx, m)
			resCh <- outcome{base: m, val: val, err: err, latency: time.Since(start)}
		}(base)
	}

	nextIdx := 0
	inFlight := 0
	var lastErr error

	// Launch best-ranked mirror immediately.
	firstMirror := ordered[nextIdx]
	launch(firstMirror)
	nextIdx++
	inFlight++

	hedgeDelay := mirrorHedgeMinDelay
	if pool != nil {
		hedgeDelay = pool.HedgeDelay(firstMirror)
	}
	timer := time.NewTimer(hedgeDelay)
	defer timer.Stop()
	hedged := false

	for inFlight > 0 {
		var timerCh <-chan time.Time
		if !hedged && nextIdx < len(ordered) {
			timerCh = timer.C
		}
		select {
		case <-ctx.Done():
			cancelRace()
			return zero, "", ctx.Err()
		case <-timerCh:
			// Primary mirror is slow: hedge by launching the runner-up concurrently.
			hedged = true
			launch(ordered[nextIdx])
			nextIdx++
			inFlight++
		case out := <-resCh:
			inFlight--
			if out.err == nil {
				cancelRace()
				if pool != nil {
					pool.RecordSuccess(out.base, out.latency)
				}
				return out.val, out.base, nil
			}
			lastErr = out.err
			if ctx.Err() != nil {
				cancelRace()
				return zero, "", ctx.Err()
			}
			if pool != nil {
				pool.RecordFailure(out.base)
			}
			// If nothing else is in flight and more mirrors remain, start the next
			// mirror immediately without waiting for the hedge timer.
			if inFlight == 0 && nextIdx < len(ordered) {
				nextMirror := ordered[nextIdx]
				launch(nextMirror)
				nextIdx++
				inFlight++
				if nextIdx < len(ordered) {
					d := mirrorHedgeMinDelay
					if pool != nil {
						d = pool.HedgeDelay(nextMirror)
					}
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(d)
					hedged = false
				}
			}
		}
	}
	return zero, "", lastErr
}
