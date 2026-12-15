package engine

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	directManifestVersion       = 1
	directManifestFlushInterval = 3 * time.Second
	directMaxWorkerRetries      = 4
)

type byteRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"` // inclusive
}

type directManifest struct {
	Version   int         `json:"version"`
	URL       string      `json:"url"`
	Total     int64       `json:"total"`
	Validator string      `json:"validator,omitempty"`
	Completed []byteRange `json:"completed,omitempty"`
}

type directProtocolError struct{ error }

type directTransientError struct{ error }

func (e *Engine) runDirectParallel(ctx context.Context, it *directItem, dest string) (bool, error) {
	total, validator, ok := e.discoverDirectRanges(ctx, it)
	if !ok || total < 2*e.directMinChunkSize || (it.checksum.Empty() && validator == "") {
		return false, nil
	}
	if it.expectedSize > 0 && total != it.expectedSize {
		return true, fmt.Errorf("server reported %d bytes, expected %d", total, it.expectedSize)
	}
	part, meta := dest+".part", dest+".part.meta"
	if fi, err := os.Lstat(part); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
		return true, errors.New("partial download path is not a regular file; refusing to write")
	}
	if fi, err := os.Lstat(meta); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
		return true, errors.New("direct-download metadata path is not a regular file; refusing to read it")
	} else if err != nil && !os.IsNotExist(err) {
		return true, fmt.Errorf("inspect direct-download metadata: %w", err)
	}
	manifest, err := loadDirectManifest(meta, it.url, total, validator)
	if err != nil {
		_ = os.Remove(meta)
		_ = os.Remove(part)
		manifest = directManifest{Version: directManifestVersion, URL: it.url, Total: total, Validator: validator}
	}
	if manifest.Version == 0 {
		manifest = directManifest{Version: directManifestVersion, URL: it.url, Total: total, Validator: validator}
		if fi, statErr := os.Stat(part); statErr == nil && fi.Size() > 0 && fi.Size() < total {
			manifest.Completed = []byteRange{{Start: 0, End: fi.Size() - 1}}
		}
	}
	if err := saveDirectManifest(meta, manifest); err != nil {
		return true, err
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return true, err
	}
	if err := f.Truncate(total); err != nil {
		f.Close()
		return true, err
	}

	scheduler := newDirectRangeScheduler(total, manifest.Completed)
	completedBytes := rangeBytes(manifest.Completed)
	it.done.Store(completedBytes)
	e.mu.Lock()
	it.length = total
	e.mu.Unlock()

	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var manifestMu sync.Mutex
	lastManifestFlush := time.Now()
	manifestDirty := false

	// Streaming in-flight prefix hasher: when a checksum is configured, hash
	// contiguous completed prefixes from offset 0 while pages are still hot in RAM.
	var (
		prefixHasher hash.Hash
		hashedUpTo   int64
		hashErr      error
		hashTrigger  chan struct{}
		hashStop     chan struct{}
		hashWG       sync.WaitGroup
	)
	if !it.checksum.Empty() {
		prefixHasher, err = it.checksum.newHash()
		if err != nil {
			f.Close()
			return true, err
		}
		hashTrigger = make(chan struct{}, 1)
		hashStop = make(chan struct{})
		hashWG.Add(1)
		go func() {
			defer hashWG.Done()
			bufPtr := directCopyBufPool.Get().(*[]byte)
			defer directCopyBufPool.Put(bufPtr)
			buf := *bufPtr
			drain := func() bool {
				for {
					if workCtx.Err() != nil {
						return false
					}
					manifestMu.Lock()
					avail := contiguousPrefixLen(manifest.Completed)
					manifestMu.Unlock()
					if avail <= hashedUpTo {
						return true
					}
					for hashedUpTo < avail {
						if workCtx.Err() != nil {
							return false
						}
						toRead := min(int64(len(buf)), avail-hashedUpTo)
						n, rerr := f.ReadAt(buf[:toRead], hashedUpTo)
						if n > 0 {
							prefixHasher.Write(buf[:n])
							hashedUpTo += int64(n)
						}
						if rerr != nil {
							if rerr == io.EOF && hashedUpTo >= avail {
								break
							}
							hashErr = rerr
							return false
						}
					}
				}
			}
			// Initial drain for resumed prefix.
			if !drain() {
				return
			}
			for {
				select {
				case <-workCtx.Done():
					return
				case <-hashTrigger:
					if !drain() {
						return
					}
				case <-hashStop:
					_ = drain()
					return
				}
			}
		}()
	}

	recordCompleted := func(r byteRange) error {
		if r.End < r.Start {
			return nil
		}
		manifestMu.Lock()
		manifest.Completed = normalizeRanges(append(manifest.Completed, r))
		manifestDirty = true
		var flushCopy directManifest
		doFlush := time.Since(lastManifestFlush) >= directManifestFlushInterval
		if doFlush {
			flushCopy = manifest
			flushCopy.Completed = append([]byteRange(nil), manifest.Completed...)
			lastManifestFlush = time.Now()
			manifestDirty = false
		}
		manifestMu.Unlock()

		if hashTrigger != nil {
			select {
			case hashTrigger <- struct{}{}:
			default:
			}
		}
		if doFlush {
			return saveDirectManifest(meta, flushCopy)
		}
		return nil
	}

	var workers sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	setErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}

	worker := func() {
		defer workers.Done()
		for {
			if workCtx.Err() != nil {
				return
			}
			lease, ok := scheduler.claimLease(e.directMinChunkSize)
			if !ok {
				return
			}
			err := e.fetchLeaseWithRetry(workCtx, it, f, lease, total, validator, recordCompleted)
			scheduler.finishLease(lease)
			if err != nil {
				setErr(err)
				return
			}
		}
	}

	count := e.directMaxConnections
	if !scheduler.hasWork() {
		count = 0
	}
	workers.Add(count)
	for range count {
		go worker()
	}
	workers.Wait()

	// Stop the prefix hasher cleanly before closing f.
	if hashStop != nil {
		close(hashStop)
		hashWG.Wait()
	}

	// Flush latest manifest & sync .part once on pause/error or completion.
	if firstErr != nil || ctx.Err() != nil {
		manifestMu.Lock()
		dirty := manifestDirty
		flushCopy := manifest
		flushCopy.Completed = append([]byteRange(nil), manifest.Completed...)
		manifestMu.Unlock()
		if dirty {
			_ = f.Sync()
			_ = saveDirectManifest(meta, flushCopy)
		}
		_ = f.Close()
		if firstErr != nil {
			var protocol directProtocolError
			if errors.As(firstErr, &protocol) {
				_ = os.Remove(part)
				_ = os.Remove(meta)
				return false, nil
			}
			return true, firstErr
		}
		return true, ctx.Err()
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		return true, err
	}

	// Verify checksum using the streaming prefix hasher (only reading any tiny
	// tail that was not yet hashed, or skipping completely when no checksum).
	var checksumErr error
	if !it.checksum.Empty() && prefixHasher != nil {
		if hashErr != nil {
			checksumErr = hashErr
		} else {
			if hashedUpTo < total {
				bufPtr := directCopyBufPool.Get().(*[]byte)
				buf := *bufPtr
				for hashedUpTo < total {
					toRead := min(int64(len(buf)), total-hashedUpTo)
					n, rerr := f.ReadAt(buf[:toRead], hashedUpTo)
					if n > 0 {
						prefixHasher.Write(buf[:n])
						hashedUpTo += int64(n)
					}
					if rerr != nil {
						if rerr == io.EOF && hashedUpTo >= total {
							break
						}
						checksumErr = rerr
						break
					}
				}
				directCopyBufPool.Put(bufPtr)
			}
			if checksumErr == nil && hex.EncodeToString(prefixHasher.Sum(nil)) != it.checksum.Hex {
				checksumErr = fmt.Errorf("%s checksum mismatch - data discarded, press p to retry", it.checksum.Label())
			}
		}
	}

	if closeErr := f.Close(); checksumErr == nil && closeErr != nil {
		checksumErr = closeErr
	}
	if checksumErr != nil {
		if strings.Contains(checksumErr.Error(), "checksum mismatch") {
			_ = os.Remove(part)
		}
		_ = os.Remove(meta)
		it.done.Store(0)
		return true, checksumErr
	}

	if err := os.Rename(part, dest); err != nil {
		_ = os.Remove(meta)
		it.done.Store(0)
		return true, err
	}
	_ = os.Remove(meta)
	it.done.Store(total)
	e.mu.Lock()
	it.length, it.state, it.cancel = total, StateDone, nil
	e.mu.Unlock()
	return true, nil
}

// discoverDirectRanges probes range support in a single RTT with GET bytes=0-0.
// It only falls back to HEAD if the 206 response omitted a validator and the
// download has no checksum (rare).
func (e *Engine) discoverDirectRanges(ctx context.Context, it *directItem) (int64, string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, it.url, nil)
	if err != nil {
		return 0, "", false
	}
	req.Header.Set("User-Agent", directUserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", "bytes=0-0")
	resp, err := e.doDirectRequest(req, it)
	if err != nil {
		return 0, "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return 0, "", false
	}
	start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || start != 0 || end != 0 || total <= 0 {
		return 0, "", false
	}
	validator := responseValidator(resp)
	if validator == "" && it.checksum.Empty() {
		if head, headErr := http.NewRequestWithContext(ctx, http.MethodHead, it.url, nil); headErr == nil {
			head.Header.Set("User-Agent", directUserAgent)
			head.Header.Set("Accept-Encoding", "identity")
			if hresp, doErr := e.doDirectRequest(head, it); doErr == nil {
				validator = responseValidator(hresp)
				hresp.Body.Close()
			}
		}
	}
	return total, validator, true
}

func (e *Engine) fetchLeaseWithRetry(
	ctx context.Context,
	it *directItem,
	f *os.File,
	lease *rangeLease,
	total int64,
	validator string,
	recordCompleted func(byteRange) error,
) error {
	for attempt := 0; ; attempt++ {
		completedRange, err := e.fetchDirectRange(ctx, it, f, lease, total, validator)
		if completedRange.End >= completedRange.Start {
			if recErr := recordCompleted(completedRange); recErr != nil {
				return recErr
			}
		}
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var proto directProtocolError
		if errors.As(err, &proto) {
			return err
		}
		var transient directTransientError
		if !errors.As(err, &transient) || attempt >= directMaxWorkerRetries {
			return err
		}
		// Advance lease start past already-written bytes so retry only fetches remainder.
		lease.mu.Lock()
		remaining := lease.end - lease.cur + 1
		lease.start = lease.cur
		lease.mu.Unlock()
		if remaining <= 0 {
			return nil
		}
		backoff := min(250*time.Millisecond<<attempt, 2*time.Second)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (e *Engine) fetchDirectRange(ctx context.Context, it *directItem, f *os.File, lease *rangeLease, total int64, validator string) (byteRange, error) {
	lease.mu.Lock()
	reqStart := lease.cur
	reqEnd := lease.end
	lease.mu.Unlock()
	if reqEnd < reqStart {
		return byteRange{Start: 1, End: 0}, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, it.url, nil)
	if err != nil {
		return byteRange{Start: 1, End: 0}, err
	}
	req.Header.Set("User-Agent", directUserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", reqStart, reqEnd))
	if validator != "" {
		req.Header.Set("If-Range", validator)
	}
	resp, err := e.doDirectRequest(req, it)
	if err != nil {
		if isRetryableDirectError(err) {
			return byteRange{Start: 1, End: 0}, directTransientError{err}
		}
		return byteRange{Start: 1, End: 0}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500 {
		return byteRange{Start: 1, End: 0}, directTransientError{fmt.Errorf("range request returned %d", resp.StatusCode)}
	}
	if resp.StatusCode != http.StatusPartialContent {
		return byteRange{Start: 1, End: 0}, directProtocolError{fmt.Errorf("range request returned %d", resp.StatusCode)}
	}
	start, end, gotTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || start != reqStart || end != reqEnd || gotTotal != total {
		return byteRange{Start: 1, End: 0}, directProtocolError{errors.New("range response did not match request")}
	}
	if got := responseValidator(resp); validator != "" && got != "" && got != validator {
		return byteRange{Start: 1, End: 0}, directProtocolError{errors.New("remote file changed during download")}
	}

	bufPtr := directCopyBufPool.Get().(*[]byte)
	defer directCopyBufPool.Put(bufPtr)
	buf := *bufPtr

	writtenEnd := reqStart - 1
	wasStolen := false

	for {
		lease.mu.Lock()
		cur := lease.cur
		curEnd := lease.end
		wasStolen = lease.stolen
		lease.mu.Unlock()
		remaining := curEnd - cur + 1
		if remaining <= 0 {
			break
		}
		n, readErr := resp.Body.Read(buf[:min(int64(len(buf)), remaining)])
		if n > 0 {
			lease.mu.Lock()
			allowed := lease.end - lease.cur + 1
			if allowed <= 0 {
				wasStolen = lease.stolen
				lease.mu.Unlock()
				break
			}
			toWrite := min(int64(n), allowed)
			writeOff := lease.cur
			lease.cur += toWrite
			if lease.cur > lease.end {
				wasStolen = lease.stolen
			}
			lease.mu.Unlock()

			if _, werr := f.WriteAt(buf[:toWrite], writeOff); werr != nil {
				return byteRange{Start: reqStart, End: writtenEnd}, werr
			}
			writtenEnd = writeOff + toWrite - 1
			it.done.Add(toWrite)
			if toWrite < int64(n) {
				// Remainder of this HTTP stream was stolen by another worker.
				break
			}
		}
		if readErr != nil {
			lease.mu.Lock()
			doneNow := lease.cur > lease.end
			wasStolen = lease.stolen
			lease.mu.Unlock()
			if readErr == io.EOF && doneNow {
				break
			}
			return byteRange{Start: reqStart, End: writtenEnd}, directTransientError{readErr}
		}
	}

	if !wasStolen {
		var extra [1]byte
		if n, err := resp.Body.Read(extra[:]); n != 0 || (err != nil && err != io.EOF) {
			return byteRange{Start: reqStart, End: writtenEnd}, directProtocolError{errors.New("range response exceeded requested length")}
		}
	}
	return byteRange{Start: reqStart, End: writtenEnd}, nil
}

func isRetryableDirectError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	// Never retry explicit redirect refusals (e.g. LockToOrigin).
	if strings.Contains(err.Error(), "trusted origin") || strings.Contains(err.Error(), "redirects") {
		return false
	}
	return true
}

func contiguousPrefixLen(completed []byteRange) int64 {
	if len(completed) == 0 || completed[0].Start != 0 {
		return 0
	}
	return completed[0].End + 1
}

func parseContentRange(raw string) (start, end, total int64, ok bool) {
	if !strings.HasPrefix(raw, "bytes ") {
		return
	}
	parts := strings.Split(strings.TrimPrefix(raw, "bytes "), "/")
	if len(parts) != 2 {
		return
	}
	bounds := strings.Split(parts[0], "-")
	if len(bounds) != 2 {
		return
	}
	start, err1 := strconv.ParseInt(bounds[0], 10, 64)
	end, err2 := strconv.ParseInt(bounds[1], 10, 64)
	total, err3 := strconv.ParseInt(parts[1], 10, 64)
	ok = err1 == nil && err2 == nil && err3 == nil && start >= 0 && end >= start && end < total
	return
}

func responseValidator(resp *http.Response) string {
	if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" && !strings.HasPrefix(etag, "W/") {
		return etag
	}
	return strings.TrimSpace(resp.Header.Get("Last-Modified"))
}

func loadDirectManifest(path, rawURL string, total int64, validator string) (directManifest, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return directManifest{}, nil
	}
	if err != nil {
		return directManifest{}, err
	}
	var m directManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return directManifest{}, err
	}
	if m.Version != directManifestVersion || m.URL != rawURL || m.Total != total || m.Validator != validator {
		return directManifest{}, errors.New("stale direct manifest")
	}
	normal := normalizeRanges(m.Completed)
	if len(normal) != len(m.Completed) {
		return directManifest{}, errors.New("invalid direct manifest ranges")
	}
	for i, r := range normal {
		if r.Start < 0 || r.End < r.Start || r.End >= total || r != m.Completed[i] {
			return directManifest{}, errors.New("invalid direct manifest range")
		}
	}
	return m, nil
}

func saveDirectManifest(path string, m directManifest) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".direct-meta-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}

func normalizeRanges(in []byteRange) []byteRange {
	out := append([]byteRange(nil), in...)
	slices.SortFunc(out, func(a, b byteRange) int { return cmp.Compare(a.Start, b.Start) })
	merged := out[:0]
	for _, r := range out {
		if len(merged) == 0 || r.Start > merged[len(merged)-1].End+1 {
			merged = append(merged, r)
			continue
		}
		if r.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = r.End
		}
	}
	return merged
}

type rangeLease struct {
	mu     sync.Mutex
	start  int64
	cur    int64
	end    int64
	stolen bool
}

type directRangeScheduler struct {
	mu       sync.Mutex
	pending  []byteRange
	inFlight []*rangeLease
}

func newDirectRangeScheduler(total int64, complete []byteRange) *directRangeScheduler {
	complete = normalizeRanges(complete)
	var pending []byteRange
	start := int64(0)
	for _, done := range complete {
		if start < done.Start {
			pending = append(pending, byteRange{Start: start, End: done.Start - 1})
		}
		start = max(start, done.End+1)
	}
	if start < total {
		pending = append(pending, byteRange{Start: start, End: total - 1})
	}
	return &directRangeScheduler{pending: pending}
}

func (s *directRangeScheduler) hasWork() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending) > 0 || len(s.inFlight) > 0
}

// claim dynamically splits the largest pending interval. An idle worker takes
// the upper half while the lower half remains available for another worker;
// once an interval reaches the minimum size it is claimed whole.
func (s *directRangeScheduler) claim(minChunk int64) (byteRange, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claimPendingLocked(minChunk)
}

func (s *directRangeScheduler) claimPendingLocked(minChunk int64) (byteRange, bool) {
	if len(s.pending) == 0 {
		return byteRange{}, false
	}
	largest := 0
	for i := 1; i < len(s.pending); i++ {
		if s.pending[i].End-s.pending[i].Start > s.pending[largest].End-s.pending[largest].Start {
			largest = i
		}
	}
	r := s.pending[largest]
	length := r.End - r.Start + 1
	if length >= 2*minChunk {
		split := r.Start + length/2
		s.pending[largest].End = split - 1
		return byteRange{Start: split, End: r.End}, true
	}
	s.pending = slices.Delete(s.pending, largest, largest+1)
	return r, true
}

// claimLease claims a pending range, or when pending is empty steals the upper
// half of the largest remaining in-flight range (>= 2*minChunk) so a slow
// worker never stalls the tail of a download alone.
func (s *directRangeScheduler) claimLease(minChunk int64) (*rangeLease, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if r, ok := s.claimPendingLocked(minChunk); ok {
		lease := &rangeLease{start: r.Start, cur: r.Start, end: r.End}
		s.inFlight = append(s.inFlight, lease)
		return lease, true
	}

	var victim *rangeLease
	var bestRem int64
	for _, l := range s.inFlight {
		l.mu.Lock()
		rem := l.end - l.cur + 1
		l.mu.Unlock()
		if rem > bestRem {
			bestRem = rem
			victim = l
		}
	}
	if victim == nil || bestRem < 2*minChunk {
		return nil, false
	}

	victim.mu.Lock()
	rem := victim.end - victim.cur + 1
	if rem < 2*minChunk {
		victim.mu.Unlock()
		return nil, false
	}
	split := victim.cur + rem/2
	oldEnd := victim.end
	victim.end = split - 1
	victim.stolen = true
	victim.mu.Unlock()

	stolen := &rangeLease{start: split, cur: split, end: oldEnd}
	s.inFlight = append(s.inFlight, stolen)
	return stolen, true
}

func (s *directRangeScheduler) finishLease(lease *rangeLease) {
	s.mu.Lock()
	for i, l := range s.inFlight {
		if l == lease {
			s.inFlight = slices.Delete(s.inFlight, i, i+1)
			break
		}
	}
	s.mu.Unlock()
}

func missingDirectRanges(total int64, complete []byteRange, chunk int64) []byteRange {
	complete = normalizeRanges(complete)
	var missing []byteRange
	start := int64(0)
	for _, done := range complete {
		for start < done.Start {
			end := min(done.Start-1, start+chunk-1)
			missing = append(missing, byteRange{start, end})
			start = end + 1
		}
		start = max(start, done.End+1)
	}
	for start < total {
		end := min(total-1, start+chunk-1)
		missing = append(missing, byteRange{start, end})
		start = end + 1
	}
	return missing
}

func rangeBytes(ranges []byteRange) int64 {
	var n int64
	for _, r := range normalizeRanges(ranges) {
		n += r.End - r.Start + 1
	}
	return n
}
