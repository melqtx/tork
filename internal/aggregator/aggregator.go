// Package aggregator fans a search out to all providers concurrently and
// fans results back into a single stream.
package aggregator

import (
	"container/list"
	"context"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/melqtx/tork/internal/provider"
)

type ProviderState int

const (
	StateSearching ProviderState = iota
	StateDone
	StateFailed
)

type StatusEvent struct {
	Provider string
	State    ProviderState
	Err      error     // set when StateFailed
	Count    int       // results emitted so far by this provider
	Hidden   int       // results this provider dropped via the content filter
	RetryAt  time.Time // site protection / circuit breaker pauses subsequent searches until this time
}

const (
	searchCacheFreshTTL = 2 * time.Minute
	searchCacheStaleTTL = 15 * time.Minute
	searchCacheMaxItems = 64
)

type bypassCacheCtxKey struct{}

// WithBypassCache returns a context that skips reading from the in-memory SWR
// search cache (the fresh response still updates the cache).
func WithBypassCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassCacheCtxKey{}, true)
}

func shouldBypassCache(ctx context.Context) bool {
	v, _ := ctx.Value(bypassCacheCtxKey{}).(bool)
	return v
}

type searchCacheEntry struct {
	key        string
	results    []provider.Result
	statuses   []StatusEvent
	storedAt   time.Time
	revaliding bool
}

type searchCache struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	order   *list.List
	now     func() time.Time
}

func newSearchCache() *searchCache {
	return &searchCache{
		entries: make(map[string]*list.Element, searchCacheMaxItems),
		order:   list.New(),
		now:     time.Now,
	}
}

func (c *searchCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

type cacheLookupKind int

const (
	cacheMiss cacheLookupKind = iota
	cacheFresh
	cacheStale
)

func (c *searchCache) get(key string) (results []provider.Result, statuses []StatusEvent, kind cacheLookupKind, needRevalidate bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return nil, nil, cacheMiss, false
	}
	ent := el.Value.(*searchCacheEntry)
	age := c.currentTime().Sub(ent.storedAt)
	if age > searchCacheStaleTTL {
		c.order.Remove(el)
		delete(c.entries, key)
		return nil, nil, cacheMiss, false
	}
	c.order.MoveToFront(el)
	resCopy := append([]provider.Result(nil), ent.results...)
	stCopy := append([]StatusEvent(nil), ent.statuses...)
	if age <= searchCacheFreshTTL {
		return resCopy, stCopy, cacheFresh, false
	}
	trigger := false
	if !ent.revaliding {
		ent.revaliding = true
		trigger = true
	}
	return resCopy, stCopy, cacheStale, trigger
}

func (c *searchCache) put(key string, results []provider.Result, statuses []StatusEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.currentTime()
	resCopy := append([]provider.Result(nil), results...)
	stCopy := append([]StatusEvent(nil), statuses...)
	if el, ok := c.entries[key]; ok {
		ent := el.Value.(*searchCacheEntry)
		ent.results = resCopy
		ent.statuses = stCopy
		ent.storedAt = now
		ent.revaliding = false
		c.order.MoveToFront(el)
		return
	}
	if c.order.Len() >= searchCacheMaxItems {
		if oldest := c.order.Back(); oldest != nil {
			c.order.Remove(oldest)
			delete(c.entries, oldest.Value.(*searchCacheEntry).key)
		}
	}
	el := c.order.PushFront(&searchCacheEntry{
		key:      key,
		results:  resCopy,
		statuses: stCopy,
		storedAt: now,
	})
	c.entries[key] = el
}

func (c *searchCache) doneRevalidate(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		el.Value.(*searchCacheEntry).revaliding = false
	}
}

func (c *searchCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]*list.Element, searchCacheMaxItems)
	c.order.Init()
}

type Aggregator struct {
	providers []provider.Provider
	timeout   time.Duration // per attempt
	retries   int
	filter    provider.ContentFilter
	blocks    *circuitBreaker
	cache     *searchCache
}

func New(providers []provider.Provider, timeout time.Duration, retries int) *Aggregator {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &Aggregator{
		providers: providers,
		timeout:   timeout,
		retries:   retries,
		blocks:    newCircuitBreaker(),
		cache:     newSearchCache(),
	}
}

// WithFilter attaches a content filter applied to every result before it
// reaches the stream, so the TUI and autopilot share one choke point. Returns
// the aggregator for chaining.
func (a *Aggregator) WithFilter(f provider.ContentFilter) *Aggregator {
	a.filter = f
	return a
}

func (a *Aggregator) Providers() []provider.Provider { return a.providers }

// ClearCache drops all cached search entries.
func (a *Aggregator) ClearCache() {
	if a != nil && a.cache != nil {
		a.cache.clear()
	}
}

// WithProviders returns a new search pipeline with the same retry, timeout,
// filtering policy, circuit breaker state, and SWR cache. Existing searches
// and their lazy resolvers keep the old provider slice.
func (a *Aggregator) WithProviders(providers []provider.Provider) *Aggregator {
	next := *a
	next.providers = providers
	// Preserve circuit breaker state across provider list updates so tripped
	// providers do not immediately get hammered again.
	if next.blocks == nil {
		next.blocks = newCircuitBreaker()
	}
	if next.cache == nil {
		next.cache = newSearchCache()
	}
	return &next
}

func (a *Aggregator) cacheKey(query string) string {
	normQ := strings.ToLower(strings.Join(strings.Fields(query), " "))
	names := make([]string, len(a.providers))
	for i, p := range a.providers {
		names[i] = provider.DisplayName(p)
	}
	sort.Strings(names)
	nsfwFlag := "0"
	if a.filter.HideNSFW {
		nsfwFlag = "1"
	}
	return normQ + "\x00" + nsfwFlag + "\x00" + strings.Join(names, ",")
}

// Search fans out to all providers, serving fresh (<2m) and stale-while-
// revalidate (2m..15m) cache hits in <1ms. Both returned channels are closed
// by the aggregator once every provider has finished or ctx is cancelled.
func (a *Aggregator) Search(ctx context.Context, query string) (<-chan provider.Result, <-chan StatusEvent) {
	key := a.cacheKey(query)
	if a.cache != nil && len(a.providers) > 0 && !shouldBypassCache(ctx) {
		if cachedRes, cachedSt, kind, revalidate := a.cache.get(key); kind != cacheMiss {
			if kind == cacheStale && revalidate {
				go a.revalidateInBackground(query, key)
			}
			return serveCached(ctx, cachedRes, cachedSt)
		}
	}

	results := make(chan provider.Result, 64)
	status := make(chan StatusEvent, max(1, len(a.providers)*2))

	var (
		recMu        sync.Mutex
		recResults   []provider.Result
		recFinalEv   []StatusEvent
		succeededCnt int
		wg           sync.WaitGroup
	)
	recordResult := func(r provider.Result) {
		recMu.Lock()
		recResults = append(recResults, r)
		recMu.Unlock()
	}
	recordFinalStatus := func(ev StatusEvent) {
		recMu.Lock()
		recFinalEv = append(recFinalEv, ev)
		if ev.State == StateDone {
			succeededCnt++
		}
		recMu.Unlock()
	}

	for _, p := range a.providers {
		wg.Add(1)
		go func(prov provider.Provider) {
			defer wg.Done()
			a.searchOne(ctx, prov, query, results, status, recordResult, recordFinalStatus)
		}(p)
	}
	go func() {
		wg.Wait()
		if a.cache != nil && ctx.Err() == nil && succeededCnt > 0 {
			a.cache.put(key, recResults, recFinalEv)
		}
		close(results)
		close(status)
	}()
	return results, status
}

func (a *Aggregator) revalidateInBackground(query, key string) {
	defer a.cache.doneRevalidate(key)
	bgCtx, cancel := context.WithTimeout(context.Background(), a.timeout*time.Duration(a.retries+1)+5*time.Second)
	defer cancel()

	results := make(chan provider.Result, 64)
	status := make(chan StatusEvent, max(1, len(a.providers)*2))
	var (
		recMu        sync.Mutex
		recResults   []provider.Result
		recFinalEv   []StatusEvent
		succeededCnt int
		wg           sync.WaitGroup
	)
	recordResult := func(r provider.Result) {
		recMu.Lock()
		recResults = append(recResults, r)
		recMu.Unlock()
	}
	recordFinalStatus := func(ev StatusEvent) {
		recMu.Lock()
		recFinalEv = append(recFinalEv, ev)
		if ev.State == StateDone {
			succeededCnt++
		}
		recMu.Unlock()
	}

	// Drain internal channels so searchOne never blocks.
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for results != nil || status != nil {
			select {
			case _, ok := <-results:
				if !ok {
					results = nil
				}
			case _, ok := <-status:
				if !ok {
					status = nil
				}
			}
		}
	}()

	for _, p := range a.providers {
		wg.Add(1)
		go func(prov provider.Provider) {
			defer wg.Done()
			a.searchOne(bgCtx, prov, query, results, status, recordResult, recordFinalStatus)
		}(p)
	}
	wg.Wait()
	close(results)
	close(status)
	<-drainDone

	if succeededCnt > 0 {
		a.cache.put(key, recResults, recFinalEv)
	}
}

func serveCached(ctx context.Context, cachedRes []provider.Result, cachedSt []StatusEvent) (<-chan provider.Result, <-chan StatusEvent) {
	results := make(chan provider.Result, len(cachedRes))
	status := make(chan StatusEvent, len(cachedSt))
	if ctx.Err() == nil {
		for _, r := range cachedRes {
			results <- r
		}
		for _, ev := range cachedSt {
			status <- ev
		}
	}
	close(results)
	close(status)
	return results, status
}

func (a *Aggregator) searchOne(
	ctx context.Context,
	p provider.Provider,
	query string,
	results chan<- provider.Result,
	status chan<- StatusEvent,
	onResult func(provider.Result),
	onFinal func(StatusEvent),
) {
	providerName := provider.DisplayName(p)
	sendStatus := func(ev StatusEvent) {
		select {
		case status <- ev:
		case <-ctx.Done():
		}
	}
	if a.blocks != nil {
		allowed, until, lastErr := a.blocks.allow(providerName)
		if !allowed {
			ev := StatusEvent{Provider: providerName, State: StateFailed, Err: lastErr, RetryAt: until}
			if onFinal != nil {
				onFinal(ev)
			}
			sendStatus(ev)
			return
		}
	}
	sendStatus(StatusEvent{Provider: providerName, State: StateSearching})

	// The provider writes into a proxy channel; a forwarder counts rows and
	// pushes them onto the shared results channel. The count feeds the
	// StateDone/StateFailed events shown in the UI.
	count := 0
	hidden := 0
	allow := func(r provider.Result) bool { return a.filter.Allow(query, r) }
	var err error
	for attempt := 0; attempt <= a.retries; attempt++ {
		attemptEmitted := 0
		proxy := make(chan provider.Result, 16)
		forwarded := make(chan struct{})
		go func() {
			defer close(forwarded)
			for r := range proxy {
				r = provider.SanitizeResult(r)
				r = r.WithObservation(time.Now())
				if r.Title == "" {
					hidden++
					continue
				}
				if !allow(r) {
					hidden++
					continue
				}
				select {
				case results <- r:
					count++
					attemptEmitted++
					if onResult != nil {
						onResult(r)
					}
				case <-ctx.Done():
					// keep draining so the provider's sends never block
				}
			}
		}()

		attemptCtx, cancel := context.WithTimeout(ctx, a.timeout)
		err = safeSearch(attemptCtx, p, query, proxy)
		cancel()
		close(proxy)
		<-forwarded

		if err == nil {
			if a.blocks != nil {
				a.blocks.recordSuccess(providerName)
			}
			ev := StatusEvent{Provider: providerName, State: StateDone, Count: count, Hidden: hidden}
			if onFinal != nil {
				onFinal(ev)
			}
			sendStatus(ev)
			return
		}
		// Never retry if cancelled, permanent error, or results were already
		// emitted (retrying from scratch would flood duplicate results).
		if ctx.Err() != nil || provider.PermanentSearchError(err) || attemptEmitted > 0 {
			break
		}
		if attempt < a.retries {
			backoff := time.Duration(1<<attempt)*500*time.Millisecond +
				time.Duration(rand.IntN(200))*time.Millisecond
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
		}
	}
	if ctx.Err() != nil {
		return // cancelled searches report nothing
	}
	var retryAt time.Time
	if a.blocks != nil {
		retryAt = a.blocks.recordFailure(providerName, err)
	}
	ev := StatusEvent{Provider: providerName, State: StateFailed, Err: err, Count: count, Hidden: hidden, RetryAt: retryAt}
	if onFinal != nil {
		onFinal(ev)
	}
	sendStatus(ev)
}

// safeSearch runs a provider search, converting any panic into an error so a
// single misbehaving provider can never crash the program.
func safeSearch(ctx context.Context, p provider.Provider, query string, out chan<- provider.Result) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s panicked: %v", provider.DisplayName(p), r)
		}
	}()
	return p.Search(ctx, query, out)
}
