// Package metacache persists validated torrent metainfo by infohash. It is a
// derived, bounded cache: corrupt entries may always be discarded safely.
package metacache

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/intake"
)

const (
	defaultMaxMB      = 256
	defaultMaxEntries = 512
	memLRUCap         = 64
	chtimesRefreshAge = 24 * time.Hour
)

type memEntry struct {
	mi         *metainfo.MetaInfo
	lastAccess atomic.Int64 // unix nanos, updated on Store and Load (for in-memory LRU)
	lastLoad   atomic.Int64 // unix nanos, updated only on Load (for disk prune recency)
}

type Cache struct {
	mu         sync.RWMutex
	dir        string
	enabled    bool
	maxBytes   int64
	maxEntries int

	mem        map[metainfo.Hash]*memEntry
	loadAccess map[metainfo.Hash]int64 // unix nanos for hashes loaded then evicted from 64-slot mem LRU

	diskKnown   bool
	diskSizes   map[metainfo.Hash]int64
	diskEntries int
	diskBytes   int64
}

type Report struct {
	Enabled  bool
	Exists   bool
	Entries  int
	Bytes    int64
	Invalid  int
	Insecure int
	Err      error
}

func New(cfg *config.Config) *Cache {
	maxMB := cfg.MetadataCache.MaxMB
	if maxMB < 1 || int64(maxMB) > int64(^uint64(0)>>1)>>20 {
		maxMB = defaultMaxMB
	}
	maxEntries := cfg.MetadataCache.MaxEntries
	if maxEntries < 1 {
		maxEntries = defaultMaxEntries
	}
	return &Cache{
		dir: cfg.MetadataCacheDir(), enabled: cfg.MetadataCache.Enabled,
		maxBytes: int64(maxMB) << 20, maxEntries: maxEntries,
		mem:        make(map[metainfo.Hash]*memEntry, memLRUCap),
		loadAccess: make(map[metainfo.Hash]int64),
		diskSizes:  make(map[metainfo.Hash]int64),
	}
}

func (c *Cache) Enabled() bool { return c != nil && c.enabled }

func (c *Cache) Discard(hash metainfo.Hash) {
	if !c.Enabled() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.mem, hash)
	delete(c.loadAccess, hash)
	if sz, ok := c.diskSizes[hash]; ok {
		delete(c.diskSizes, hash)
		c.diskEntries--
		c.diskBytes -= sz
	}
	_ = os.Remove(c.path(hash))
}

// Load returns a validated entry. Repeat loads hit the 64-entry in-memory LRU
// with zero syscalls. Invalid derived files on disk are removed and treated as
// misses so peer discovery can continue normally.
func (c *Cache) Load(hash metainfo.Hash) (*metainfo.MetaInfo, bool) {
	if !c.Enabled() {
		return nil, false
	}
	// Fast path: O(1) in-memory LRU hit under RLock, zero syscalls.
	c.mu.RLock()
	if entry, ok := c.mem[hash]; ok {
		now := time.Now().UnixNano()
		entry.lastAccess.Store(now)
		entry.lastLoad.Store(now)
		cp := *entry.mi
		c.mu.RUnlock()
		return &cp, true
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	// Re-check under write lock in case another goroutine populated it.
	if entry, ok := c.mem[hash]; ok {
		now := time.Now().UnixNano()
		entry.lastAccess.Store(now)
		entry.lastLoad.Store(now)
		cp := *entry.mi
		return &cp, true
	}
	if err := validateCacheDirPrivate(c.dir); err != nil {
		return nil, false
	}
	path := c.path(hash)
	mi, modTime, err := readValidated(path, hash)
	if err != nil {
		if !os.IsNotExist(err) && isInvalid(err) {
			_ = os.Remove(path)
		}
		return nil, false
	}
	now := time.Now()
	if now.Sub(modTime) > chtimesRefreshAge {
		_ = os.Chtimes(path, now, now)
	}
	c.putMemLocked(hash, mi, now.UnixNano(), true)
	cp := *mi
	return &cp, true
}

// Store validates and atomically writes one entry, then lazily enforces cache
// caps when the tracked count or byte total exceeds configured limits.
func (c *Cache) Store(mi metainfo.MetaInfo) error {
	if !c.Enabled() {
		return nil
	}
	if len(mi.InfoBytes) == 0 {
		return fmt.Errorf("metainfo has no info dictionary")
	}
	if _, err := mi.UnmarshalInfo(); err != nil {
		return fmt.Errorf("invalid info dictionary: %w", err)
	}
	var data bytes.Buffer
	if err := mi.Write(&data); err != nil {
		return err
	}
	if int64(data.Len()) > intake.MaxTorrentBytes {
		return fmt.Errorf("metainfo exceeds 16 MiB")
	}
	hash := mi.HashInfoBytes()

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ensureCacheDir(c.dir); err != nil {
		return err
	}
	path := c.path(hash)
	tmp, err := os.CreateTemp(c.dir, ".metainfo-*.torrent")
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
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(data.Bytes()); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	closed = true
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	ok = true

	stored := mi
	c.putMemLocked(hash, &stored, time.Now().UnixNano(), false)

	entrySize := int64(data.Len())
	if prevSize, existed := c.diskSizes[hash]; existed {
		c.diskBytes += entrySize - prevSize
		c.diskSizes[hash] = entrySize
	} else {
		c.diskSizes[hash] = entrySize
		c.diskEntries++
		c.diskBytes += entrySize
	}
	if !c.diskKnown || c.diskEntries > c.maxEntries || c.diskBytes > c.maxBytes {
		return c.pruneLocked()
	}
	return nil
}

// putMemLocked inserts or updates hash in the 64-entry in-memory LRU.
// Caller holds c.mu.
func (c *Cache) putMemLocked(hash metainfo.Hash, mi *metainfo.MetaInfo, nowNano int64, isLoad bool) {
	if existing, ok := c.mem[hash]; ok {
		existing.mi = mi
		existing.lastAccess.Store(nowNano)
		if isLoad {
			existing.lastLoad.Store(nowNano)
		}
		return
	}
	if len(c.mem) >= memLRUCap {
		var oldestHash metainfo.Hash
		var oldestTime int64 = 1<<63 - 1
		first := true
		for h, e := range c.mem {
			t := e.lastAccess.Load()
			if first || t < oldestTime {
				oldestHash = h
				oldestTime = t
				first = false
			}
		}
		if !first {
			if ll := c.mem[oldestHash].lastLoad.Load(); ll > 0 {
				c.loadAccess[oldestHash] = ll
			}
			delete(c.mem, oldestHash)
		}
	}
	e := &memEntry{mi: mi}
	e.lastAccess.Store(nowNano)
	if isLoad {
		e.lastLoad.Store(nowNano)
	} else if prev, ok := c.loadAccess[hash]; ok {
		e.lastLoad.Store(prev)
	}
	c.mem[hash] = e
}

func (c *Cache) path(hash metainfo.Hash) string {
	return filepath.Join(c.dir, strings.ToLower(hash.HexString())+".torrent")
}

type invalidError struct{ error }

func isInvalid(err error) bool {
	_, ok := err.(invalidError)
	return ok
}

func readValidated(path string, want metainfo.Hash) (*metainfo.MetaInfo, time.Time, error) {
	linkInfo, err := os.Lstat(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 || !linkInfo.Mode().IsRegular() {
		return nil, time.Time{}, invalidError{fmt.Errorf("cache entry is not a regular file")}
	}
	if runtime.GOOS != "windows" && linkInfo.Mode().Perm()&0o077 != 0 {
		return nil, time.Time{}, invalidError{fmt.Errorf("cache entry permissions are not private")}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > intake.MaxTorrentBytes {
		return nil, time.Time{}, invalidError{fmt.Errorf("invalid cache entry size or type")}
	}
	mi, err := metainfo.Load(io.LimitReader(f, intake.MaxTorrentBytes+1))
	if err != nil {
		return nil, time.Time{}, invalidError{err}
	}
	if len(mi.InfoBytes) == 0 || mi.HashInfoBytes() != want {
		return nil, time.Time{}, invalidError{fmt.Errorf("cache infohash mismatch")}
	}
	if _, err := mi.UnmarshalInfo(); err != nil {
		return nil, time.Time{}, invalidError{err}
	}
	return mi, info.ModTime(), nil
}

type cacheFile struct {
	path    string
	hash    metainfo.Hash
	hasHash bool
	size    int64
	mod     time.Time
}

func (c *Cache) prune() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pruneLocked()
}

func (c *Cache) pruneLocked() error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	var files []cacheFile
	var total int64
	clear(c.diskSizes)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".torrent") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		mod := info.ModTime()
		var h metainfo.Hash
		hasHash := h.FromHexString(strings.TrimSuffix(strings.ToLower(entry.Name()), ".torrent")) == nil
		if hasHash {
			c.diskSizes[h] = info.Size()
			if mem, ok := c.mem[h]; ok {
				if ll := mem.lastLoad.Load(); ll > 0 {
					if lt := time.Unix(0, ll); lt.After(mod) {
						mod = lt
					}
				}
			} else if ll, ok := c.loadAccess[h]; ok && ll > 0 {
				if lt := time.Unix(0, ll); lt.After(mod) {
					mod = lt
				}
			}
		}
		f := cacheFile{path: filepath.Join(c.dir, entry.Name()), hash: h, hasHash: hasHash, size: info.Size(), mod: mod}
		files = append(files, f)
		total += f.size
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for len(files) > c.maxEntries || total > c.maxBytes {
		victim := files[0]
		files = files[1:]
		if err := os.Remove(victim.path); err != nil && !os.IsNotExist(err) {
			return err
		}
		if victim.hasHash {
			delete(c.mem, victim.hash)
			delete(c.loadAccess, victim.hash)
			delete(c.diskSizes, victim.hash)
		}
		total -= victim.size
	}
	c.diskEntries = len(files)
	c.diskBytes = total
	c.diskKnown = true
	return nil
}

// Inspect validates the cache without touching timestamps or deleting files.
func (c *Cache) Inspect() Report {
	if c != nil {
		c.mu.RLock()
		defer c.mu.RUnlock()
	}
	rep := Report{Enabled: c.Enabled()}
	if !rep.Enabled {
		return rep
	}
	dirInfo, err := os.Lstat(c.dir)
	if os.IsNotExist(err) {
		return rep
	}
	if err != nil {
		rep.Err = err
		return rep
	}
	rep.Exists = true
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		rep.Err = fmt.Errorf("cache path is not a directory")
		return rep
	}
	if runtime.GOOS != "windows" && dirInfo.Mode().Perm()&0o077 != 0 {
		rep.Insecure++
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		rep.Err = err
		return rep
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".torrent") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			rep.Invalid++
			continue
		}
		rep.Entries++
		rep.Bytes += info.Size()
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			rep.Insecure++
		}
		hashHex := strings.TrimSuffix(strings.ToLower(entry.Name()), ".torrent")
		var hash metainfo.Hash
		if err := hash.FromHexString(hashHex); err != nil {
			rep.Invalid++
			continue
		}
		if _, _, err := readValidated(filepath.Join(c.dir, entry.Name()), hash); err != nil {
			rep.Invalid++
		}
	}
	return rep
}

func ensureCacheDir(dir string) error {
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("metadata cache path is not a regular directory")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

func validateCacheDirPrivate(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("metadata cache path is not a regular directory")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("metadata cache directory permissions are not private")
	}
	return nil
}
