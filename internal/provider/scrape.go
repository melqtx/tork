package provider

import (
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	bep15ProtocolID     uint64 = 0x41727101980
	bep15ActionConnect  uint32 = 0
	bep15ActionScrape   uint32 = 2
	bep15ActionError    uint32 = 3
	bep15MaxScrapeBatch        = 74
	bep15MaxTrackers           = 3
	bep15DefaultTimeout        = 1800 * time.Millisecond
)

// DefaultScrapeTrackers are fast public UDP trackers used when ScrapeTrackers
// is called without an explicit tracker list.
var DefaultScrapeTrackers = []string{
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://tracker.torrent.eu.org:451/announce",
}

// ScrapeResult holds live swarm counts returned by a BEP 15 UDP tracker scrape.
type ScrapeResult struct {
	Seeders   int
	Leechers  int
	Completed int
}

// ScrapeTrackers performs a batched BEP 15 UDP tracker scrape across up to 3
// UDP trackers concurrently, packing up to 74 infohashes per UDP datagram with
// a tight 1.8s timeout. Returns the best live (Seeders, Leechers, Completed)
// counts observed per infohash.
func ScrapeTrackers(ctx context.Context, hashes [][20]byte, trackers []string) map[[20]byte]ScrapeResult {
	out := make(map[[20]byte]ScrapeResult)
	if len(hashes) == 0 || ctx.Err() != nil {
		return out
	}

	unique := dedupeHashes20(hashes)
	endpoints := selectUDPScrapeEndpoints(trackers, bep15MaxTrackers)
	if len(endpoints) == 0 {
		return out
	}

	scrapeCtx, cancel := withTightTimeout(ctx, bep15DefaultTimeout)
	defer cancel()

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for _, ep := range endpoints {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			res := scrapeSingleTracker(scrapeCtx, addr, unique)
			if len(res) == 0 {
				return
			}
			mu.Lock()
			for h, sr := range res {
				prev, ok := out[h]
				if !ok || scrapeBetter(sr, prev) {
					out[h] = sr
				}
			}
			mu.Unlock()
		}(ep)
	}
	wg.Wait()
	return out
}

func scrapeBetter(a, b ScrapeResult) bool {
	if a.Seeders != b.Seeders {
		return a.Seeders > b.Seeders
	}
	if a.Leechers != b.Leechers {
		return a.Leechers > b.Leechers
	}
	return a.Completed > b.Completed
}

func dedupeHashes20(in [][20]byte) [][20]byte {
	seen := make(map[[20]byte]struct{}, len(in))
	out := make([][20]byte, 0, len(in))
	var zero [20]byte
	for _, h := range in {
		if h == zero {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out
}

func selectUDPScrapeEndpoints(trackers []string, limit int) []string {
	if len(trackers) == 0 {
		trackers = DefaultScrapeTrackers
	}
	seen := make(map[string]struct{}, limit)
	out := make([]string, 0, limit)
	for _, raw := range trackers {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || !strings.EqualFold(u.Scheme, "udp") || u.Host == "" {
			continue
		}
		hostPort := u.Host
		if _, _, err := net.SplitHostPort(hostPort); err != nil {
			continue
		}
		key := strings.ToLower(hostPort)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, hostPort)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func withTightTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= d {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

func scrapeSingleTracker(ctx context.Context, addr string, hashes [][20]byte) map[[20]byte]ScrapeResult {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "udp", addr)
	if err != nil {
		return nil
	}
	defer conn.Close()

	dl, ok := ctx.Deadline()
	if !ok {
		dl = time.Now().Add(bep15DefaultTimeout)
	}
	_ = conn.SetDeadline(dl)

	// Cancel blocked reads promptly if ctx is cancelled.
	stopWatch := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopWatch()

	connID, err := bep15Connect(conn)
	if err != nil {
		return nil
	}

	out := make(map[[20]byte]ScrapeResult, len(hashes))
	for start := 0; start < len(hashes); start += bep15MaxScrapeBatch {
		if ctx.Err() != nil {
			break
		}
		end := min(start+bep15MaxScrapeBatch, len(hashes))
		batch := hashes[start:end]
		if err := bep15ScrapeBatch(conn, connID, batch, out); err != nil {
			break
		}
	}
	return out
}

func bep15Connect(conn net.Conn) (uint64, error) {
	txID := rand.Uint32()
	var req [16]byte
	binary.BigEndian.PutUint64(req[0:8], bep15ProtocolID)
	binary.BigEndian.PutUint32(req[8:12], bep15ActionConnect)
	binary.BigEndian.PutUint32(req[12:16], txID)

	if _, err := conn.Write(req[:]); err != nil {
		return 0, err
	}

	var resp [64]byte
	for attempts := 0; attempts < 4; attempts++ {
		n, err := conn.Read(resp[:])
		if err != nil {
			return 0, err
		}
		if n < 16 {
			continue
		}
		action := binary.BigEndian.Uint32(resp[0:4])
		respTx := binary.BigEndian.Uint32(resp[4:8])
		if respTx != txID {
			continue // ignore stale/mismatched packet
		}
		if action == bep15ActionError {
			return 0, errors.New("bep15 tracker connect error")
		}
		if action != bep15ActionConnect {
			return 0, errors.New("bep15 unexpected connect action")
		}
		return binary.BigEndian.Uint64(resp[8:16]), nil
	}
	return 0, errors.New("bep15 connect failed")
}

func bep15ScrapeBatch(conn net.Conn, connID uint64, batch [][20]byte, out map[[20]byte]ScrapeResult) error {
	txID := rand.Uint32()
	req := make([]byte, 16+20*len(batch))
	binary.BigEndian.PutUint64(req[0:8], connID)
	binary.BigEndian.PutUint32(req[8:12], bep15ActionScrape)
	binary.BigEndian.PutUint32(req[12:16], txID)
	for i, h := range batch {
		copy(req[16+i*20:16+(i+1)*20], h[:])
	}

	if _, err := conn.Write(req); err != nil {
		return err
	}

	buf := make([]byte, 8+12*len(batch)+64)
	for attempts := 0; attempts < 4; attempts++ {
		n, err := conn.Read(buf)
		if err != nil {
			return err
		}
		if n < 8 {
			continue
		}
		action := binary.BigEndian.Uint32(buf[0:4])
		respTx := binary.BigEndian.Uint32(buf[4:8])
		if respTx != txID {
			continue
		}
		if action == bep15ActionError {
			return errors.New("bep15 tracker scrape error")
		}
		if action != bep15ActionScrape {
			return errors.New("bep15 unexpected scrape action")
		}
		entries := (n - 8) / 12
		if entries > len(batch) {
			entries = len(batch)
		}
		for i := 0; i < entries; i++ {
			off := 8 + i*12
			seeders := int(binary.BigEndian.Uint32(buf[off : off+4]))
			completed := int(binary.BigEndian.Uint32(buf[off+4 : off+8]))
			leechers := int(binary.BigEndian.Uint32(buf[off+8 : off+12]))
			out[batch[i]] = ScrapeResult{
				Seeders:   seeders,
				Leechers:  leechers,
				Completed: completed,
			}
		}
		return nil
	}
	return errors.New("bep15 scrape failed")
}
