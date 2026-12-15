package state

import (
	"sync"
	"time"
)

type flushRequest struct {
	targetSeq uint64
	done      chan error
}

// AsyncSaver persists State snapshots off the UI Update() goroutine on a
// single background writer goroutine, coalescing rapid bursts via a debounce
// window while supporting synchronous Flush() for moves and shutdown.
type AsyncSaver struct {
	path     string
	debounce time.Duration

	mu           sync.Mutex
	pending      *State
	seq          uint64
	flushedSeq   uint64
	writing      bool
	lastErr      error
	flushWaiters []flushRequest
	closing      bool
	closed       bool

	wakeCh  chan struct{}
	flushCh chan struct{}
	stopCh  chan struct{}
	doneCh  chan struct{}
}

// NewAsyncSaver starts a single background writer for path with the given
// debounce interval. Call Close() on shutdown to flush and stop the worker.
func NewAsyncSaver(path string, debounce time.Duration) *AsyncSaver {
	if debounce < 0 {
		debounce = 0
	}
	a := &AsyncSaver{
		path:     path,
		debounce: debounce,
		wakeCh:   make(chan struct{}, 1),
		flushCh:  make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	go a.loop()
	return a
}

// Schedule deep-clones snapshot and enqueues it for background persistence,
// replacing any not-yet-written pending snapshot. Safe to call from Update().
func (a *AsyncSaver) Schedule(snapshot *State) {
	if snapshot == nil {
		return
	}
	cp := snapshot.Clone()
	a.mu.Lock()
	if a.closing {
		a.mu.Unlock()
		return
	}
	a.pending = cp
	a.seq++
	a.mu.Unlock()

	select {
	case a.wakeCh <- struct{}{}:
	default:
	}
}

// Flush immediately persists the latest scheduled snapshot (cancelling any
// debounce wait) and blocks until it is written to disk.
func (a *AsyncSaver) Flush() error {
	a.mu.Lock()
	if a.closed {
		err := a.lastErr
		a.mu.Unlock()
		return err
	}
	target := a.seq
	if a.flushedSeq >= target && !a.writing {
		err := a.lastErr
		a.mu.Unlock()
		return err
	}
	ch := make(chan error, 1)
	a.flushWaiters = append(a.flushWaiters, flushRequest{targetSeq: target, done: ch})
	a.mu.Unlock()

	select {
	case a.flushCh <- struct{}{}:
	default:
	}
	return <-ch
}

// SaveNow schedules snapshot and synchronously flushes it to disk.
func (a *AsyncSaver) SaveNow(snapshot *State) error {
	a.Schedule(snapshot)
	return a.Flush()
}

// LastError returns the most recent persistence error, if any.
func (a *AsyncSaver) LastError() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastErr
}

// Close flushes any pending snapshot, terminates the background writer, and
// returns the final save error (if any). Safe to call multiple times.
func (a *AsyncSaver) Close() error {
	a.mu.Lock()
	if !a.closing {
		a.closing = true
		close(a.stopCh)
	}
	a.mu.Unlock()

	<-a.doneCh

	a.mu.Lock()
	err := a.lastErr
	a.mu.Unlock()
	return err
}

func (a *AsyncSaver) loop() {
	var cache saveCache
	defer func() {
		a.mu.Lock()
		a.closed = true
		err := a.lastErr
		for _, w := range a.flushWaiters {
			w.done <- err
		}
		a.flushWaiters = nil
		a.mu.Unlock()
		close(a.doneCh)
	}()

	flushNow := func() {
		for {
			a.mu.Lock()
			snap := a.pending
			snapSeq := a.seq
			if snap == nil {
				err := a.lastErr
				for _, w := range a.flushWaiters {
					w.done <- err
				}
				a.flushWaiters = nil
				a.mu.Unlock()
				return
			}
			a.pending = nil
			a.writing = true
			a.mu.Unlock()

			err := cache.save(a.path, snap)

			a.mu.Lock()
			a.writing = false
			a.flushedSeq = snapSeq
			a.lastErr = err
			remaining := a.flushWaiters[:0]
			for _, w := range a.flushWaiters {
				if w.targetSeq <= a.flushedSeq {
					w.done <- err
				} else {
					remaining = append(remaining, w)
				}
			}
			a.flushWaiters = remaining
			morePending := a.pending != nil
			hasWaiters := len(a.flushWaiters) > 0
			closing := a.closing
			a.mu.Unlock()

			if !morePending {
				return
			}
			if !hasWaiters && !closing && a.debounce > 0 {
				// Let the outer select debounce the newly arrived snapshot.
				select {
				case a.wakeCh <- struct{}{}:
				default:
				}
				return
			}
		}
	}

	for {
		select {
		case <-a.stopCh:
			flushNow()
			return
		case <-a.flushCh:
			flushNow()
		case <-a.wakeCh:
			if a.debounce > 0 {
				timer := time.NewTimer(a.debounce)
				select {
				case <-timer.C:
				case <-a.flushCh:
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
				case <-a.stopCh:
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					flushNow()
					return
				}
			}
			flushNow()
		}
	}
}
