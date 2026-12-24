package engine

import (
	"encoding/binary"
	"errors"
	"io"
	"iter"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"github.com/anacrolix/torrent/types/infohash"
)

const (
	bitsetMagic   = "TPBC"
	bitsetVersion = 1
	flushInterval = 2 * time.Second
)

type pieceBitset struct {
	known       []byte
	complete    []byte
	probed      []byte // pieces already checked in legacy BoltDB fallback
	dirty       bool
	useFallback bool
}

func (b *pieceBitset) hasBit(bits []byte, idx int) bool {
	if idx < 0 {
		return false
	}
	byteIdx := idx >> 3
	if byteIdx >= len(bits) {
		return false
	}
	return bits[byteIdx]&(1<<(uint(idx)&7)) != 0
}

func (b *pieceBitset) setBit(bits *[]byte, idx int, val bool) {
	if idx < 0 {
		return
	}
	byteIdx := idx >> 3
	if byteIdx >= len(*bits) {
		if !val {
			return
		}
		grown := make([]byte, byteIdx+1)
		copy(grown, *bits)
		*bits = grown
	}
	mask := byte(1 << (uint(idx) & 7))
	if val {
		(*bits)[byteIdx] |= mask
	} else {
		(*bits)[byteIdx] &^= mask
	}
}

func (b *pieceBitset) encode() []byte {
	out := make([]byte, 4+1+4+len(b.known)+4+len(b.complete))
	copy(out[0:4], bitsetMagic)
	out[4] = bitsetVersion
	binary.BigEndian.PutUint32(out[5:9], uint32(len(b.known)))
	off := 9
	copy(out[off:off+len(b.known)], b.known)
	off += len(b.known)
	binary.BigEndian.PutUint32(out[off:off+4], uint32(len(b.complete)))
	off += 4
	copy(out[off:off+len(b.complete)], b.complete)
	return out
}

func decodePieceBitset(data []byte) (*pieceBitset, bool) {
	if len(data) < 13 || string(data[0:4]) != bitsetMagic || data[4] != bitsetVersion {
		return nil, false
	}
	total := uint64(len(data))
	knownLen := uint64(binary.BigEndian.Uint32(data[5:9]))
	const headerLen = uint64(9)
	if knownLen > total || headerLen+knownLen+4 > total {
		return nil, false
	}
	off := int(headerLen)
	known := make([]byte, int(knownLen))
	copy(known, data[off:off+int(knownLen)])
	off += int(knownLen)
	compLen := uint64(binary.BigEndian.Uint32(data[off : off+4]))
	off += 4
	if compLen > total || uint64(off)+compLen != total {
		return nil, false
	}
	comp := make([]byte, int(compLen))
	copy(comp, data[off:off+int(compLen)])
	return &pieceBitset{known: known, complete: comp}, true
}

// CachedPieceCompletion keeps per-infohash piece completion bitsets in memory,
// implements O(1) range iteration via storage.PieceCompletionGetRanger, returns
// Persistent() == false so anacrolix skips per-piece msync() storms, and
// coalesces dirty writes asynchronously every 2s + synchronously on Close().
type CachedPieceCompletion struct {
	bitsDir       string
	fallback      storage.PieceCompletion
	hasLegacyBolt bool

	mu      sync.RWMutex
	entries map[metainfo.Hash]*pieceBitset

	flushMu   sync.Mutex
	dirtyCh   chan struct{}
	closeOnce sync.Once
	closeCh   chan struct{}
	wg        sync.WaitGroup
}

var (
	_ storage.PieceCompletion             = (*CachedPieceCompletion)(nil)
	_ storage.PieceCompletionGetRanger    = (*CachedPieceCompletion)(nil)
	_ storage.PieceCompletionPersistenter = (*CachedPieceCompletion)(nil)
)

// NewCachedPieceCompletion creates a memory-backed, bitset-persisted piece
// completion store under dir/piece-completion, optionally migrating legacy
// records lazily from fallback (e.g. an existing .torrent.bolt.db).
func NewCachedPieceCompletion(dir string, fallback storage.PieceCompletion, hasLegacyBolt bool) *CachedPieceCompletion {
	c := &CachedPieceCompletion{
		bitsDir:       filepath.Join(dir, "piece-completion"),
		fallback:      fallback,
		hasLegacyBolt: hasLegacyBolt && fallback != nil,
		entries:       make(map[metainfo.Hash]*pieceBitset),
		dirtyCh:       make(chan struct{}, 1),
		closeCh:       make(chan struct{}),
	}
	c.wg.Add(1)
	go c.flushLoop()
	return c
}

// Persistent returns false so anacrolix's filePieceImpl.MarkComplete() does not
// call msync() on every single completed piece. Completed files are still
// flushed on file promotion, and dirty bitsets are flushed every 2s and on Close.
func (c *CachedPieceCompletion) Persistent() bool {
	return false
}

func (c *CachedPieceCompletion) bitsetPath(ih metainfo.Hash) string {
	return filepath.Join(c.bitsDir, ih.HexString()+".bits")
}

// loadEntryLocked hydrates ih from disk if not already present. Caller holds c.mu.Lock.
func (c *CachedPieceCompletion) loadEntryLocked(ih metainfo.Hash) *pieceBitset {
	if b, ok := c.entries[ih]; ok {
		return b
	}
	if data, err := os.ReadFile(c.bitsetPath(ih)); err == nil {
		if b, ok := decodePieceBitset(data); ok {
			c.entries[ih] = b
			return b
		}
	}
	b := &pieceBitset{useFallback: c.hasLegacyBolt}
	c.entries[ih] = b
	return b
}

func (c *CachedPieceCompletion) Get(pk metainfo.PieceKey) (storage.Completion, error) {
	if pk.Index < 0 {
		return storage.Completion{}, nil
	}
	c.mu.RLock()
	if b, ok := c.entries[pk.InfoHash]; ok {
		if !b.useFallback || b.hasBit(b.known, pk.Index) || b.hasBit(b.probed, pk.Index) {
			cn := storage.Completion{
				Ok:       b.hasBit(b.known, pk.Index),
				Complete: b.hasBit(b.complete, pk.Index),
			}
			c.mu.RUnlock()
			return cn, nil
		}
	}
	c.mu.RUnlock()

	c.mu.Lock()
	b := c.loadEntryLocked(pk.InfoHash)
	if !b.useFallback || b.hasBit(b.known, pk.Index) || b.hasBit(b.probed, pk.Index) {
		cn := storage.Completion{
			Ok:       b.hasBit(b.known, pk.Index),
			Complete: b.hasBit(b.complete, pk.Index),
		}
		c.mu.Unlock()
		return cn, nil
	}
	// Lazy migration from legacy BoltDB: query once and cache in memory.
	fb := c.fallback
	c.mu.Unlock()

	cn, err := fb.Get(pk)

	c.mu.Lock()
	b = c.loadEntryLocked(pk.InfoHash)
	if b.hasBit(b.probed, pk.Index) {
		cn = storage.Completion{Ok: b.hasBit(b.known, pk.Index), Complete: b.hasBit(b.complete, pk.Index)}
		c.mu.Unlock()
		return cn, nil
	}
	b.setBit(&b.probed, pk.Index, true)
	if err == nil && cn.Ok && !b.hasBit(b.known, pk.Index) {
		b.setBit(&b.known, pk.Index, true)
		b.setBit(&b.complete, pk.Index, cn.Complete)
		b.dirty = true
		c.signalDirty()
	}
	c.mu.Unlock()
	return cn, err
}

func (c *CachedPieceCompletion) signalDirty() {
	select {
	case c.dirtyCh <- struct{}{}:
	default:
	}
}

// Delete evicts an infohash's piece completion bitset from memory and disk
// when a torrent's data is deleted, preventing stale completion state on re-add.
func (c *CachedPieceCompletion) Delete(ih metainfo.Hash) {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	c.mu.Lock()
	delete(c.entries, ih)
	c.mu.Unlock()
	_ = os.Remove(c.bitsetPath(ih))
}

func (c *CachedPieceCompletion) GetRange(ih infohash.T, begin, end int) iter.Seq[storage.Completion] {
	if end <= begin {
		return func(func(storage.Completion) bool) {}
	}
	count := end - begin
	snapshot := make([]storage.Completion, count)

	c.mu.RLock()
	b, ok := c.entries[ih]
	if ok && !b.useFallback {
		for i := range count {
			idx := begin + i
			if b.hasBit(b.known, idx) {
				snapshot[i] = storage.Completion{Ok: true, Complete: b.hasBit(b.complete, idx)}
			}
		}
		c.mu.RUnlock()
		return yieldSlice(snapshot)
	}
	c.mu.RUnlock()

	c.mu.Lock()
	b = c.loadEntryLocked(ih)
	if !b.useFallback {
		for i := range count {
			idx := begin + i
			if b.hasBit(b.known, idx) {
				snapshot[i] = storage.Completion{Ok: true, Complete: b.hasBit(b.complete, idx)}
			}
		}
		c.mu.Unlock()
		return yieldSlice(snapshot)
	}
	// Legacy migration path: collect any unprobed indices.
	var unprobed []int
	for i := range count {
		idx := begin + i
		if b.hasBit(b.known, idx) {
			snapshot[i] = storage.Completion{Ok: true, Complete: b.hasBit(b.complete, idx)}
		} else if !b.hasBit(b.probed, idx) {
			unprobed = append(unprobed, idx)
		}
	}
	fb := c.fallback
	c.mu.Unlock()

	if len(unprobed) > 0 && fb != nil {
		type fbRes struct {
			idx int
			cn  storage.Completion
			err error
		}
		results := make([]fbRes, len(unprobed))
		for i, idx := range unprobed {
			cn, err := fb.Get(metainfo.PieceKey{InfoHash: ih, Index: idx})
			results[i] = fbRes{idx: idx, cn: cn, err: err}
		}
		c.mu.Lock()
		b = c.loadEntryLocked(ih)
		for _, r := range results {
			if b.hasBit(b.probed, r.idx) {
				snapshot[r.idx-begin] = storage.Completion{Ok: b.hasBit(b.known, r.idx), Complete: b.hasBit(b.complete, r.idx)}
				continue
			}
			b.setBit(&b.probed, r.idx, true)
			if r.err != nil {
				snapshot[r.idx-begin] = storage.Completion{Err: r.err}
				continue
			}
			if r.cn.Ok && !b.hasBit(b.known, r.idx) {
				b.setBit(&b.known, r.idx, true)
				b.setBit(&b.complete, r.idx, r.cn.Complete)
				b.dirty = true
			}
			snapshot[r.idx-begin] = storage.Completion{
				Ok:       b.hasBit(b.known, r.idx),
				Complete: b.hasBit(b.complete, r.idx),
			}
		}
		c.mu.Unlock()
	}
	return yieldSlice(snapshot)
}

func yieldSlice(items []storage.Completion) iter.Seq[storage.Completion] {
	return func(yield func(storage.Completion) bool) {
		for _, item := range items {
			if !yield(item) {
				return
			}
		}
	}
}

func (c *CachedPieceCompletion) Set(pk metainfo.PieceKey, complete generics.Option[bool]) error {
	if pk.Index < 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.loadEntryLocked(pk.InfoHash)
	// An unknown piece must not be restored by a pending legacy lookup.
	if b.useFallback {
		b.setBit(&b.probed, pk.Index, true)
	} else if b.hasBit(b.known, pk.Index) == complete.Ok && b.hasBit(b.complete, pk.Index) == complete.Value {
		return nil
	}
	b.setBit(&b.known, pk.Index, complete.Ok)
	b.setBit(&b.complete, pk.Index, complete.Ok && complete.Value)
	b.dirty = true
	c.signalDirty()
	return nil
}

// flushLoop sleeps with zero wakeups while no bitsets are dirty. Once a write
// arrives it coalesces updates for flushInterval before persisting atomically.
func (c *CachedPieceCompletion) flushLoop() {
	defer c.wg.Done()
	for {
		select {
		case <-c.dirtyCh:
			timer := time.NewTimer(flushInterval)
			select {
			case <-timer.C:
				_ = c.flush(false)
			case <-c.closeCh:
				timer.Stop()
				return
			}
		case <-c.closeCh:
			return
		}
	}
}

type pendingBitsetWrite struct {
	ih   metainfo.Hash
	data []byte
}

func (c *CachedPieceCompletion) flush(syncFiles bool) error {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()

	var dirty []pendingBitsetWrite

	c.mu.Lock()
	for ih, b := range c.entries {
		if !b.dirty {
			continue
		}
		dirty = append(dirty, pendingBitsetWrite{ih: ih, data: b.encode()})
		b.dirty = false
	}
	c.mu.Unlock()

	if len(dirty) == 0 {
		return nil
	}
	if err := os.MkdirAll(c.bitsDir, 0o700); err != nil {
		c.markDirtyAgain(dirty)
		return err
	}
	var firstErr error
	for _, w := range dirty {
		if err := writeAtomicFile(c.bitsetPath(w.ih), w.data, 0o600, syncFiles); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			c.mu.Lock()
			if b, ok := c.entries[w.ih]; ok {
				b.dirty = true
			}
			c.mu.Unlock()
			c.signalDirty()
		}
	}
	return firstErr
}

func (c *CachedPieceCompletion) markDirtyAgain(items []pendingBitsetWrite) {
	c.mu.Lock()
	for _, w := range items {
		if b, ok := c.entries[w.ih]; ok {
			b.dirty = true
		}
	}
	c.mu.Unlock()
	c.signalDirty()
}

func writeAtomicFile(path string, data []byte, perm os.FileMode, doSync bool) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tork-pc-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if doSync {
		if err := tmp.Sync(); err != nil {
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	closed = true
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	ok = true
	return nil
}

func (c *CachedPieceCompletion) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		close(c.closeCh)
		c.wg.Wait()
		flushErr := c.flush(true)
		var fbErr error
		if c.fallback != nil {
			fbErr = c.fallback.Close()
		}
		closeErr = errors.Join(flushErr, fbErr)
	})
	return closeErr
}

// Keep io imported check clean if needed in future.
var _ = io.EOF
