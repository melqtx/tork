package engine

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/dht/v2"
	"github.com/anacrolix/dht/v2/krpc"
	"github.com/anacrolix/torrent"
)

const (
	dhtStateFilename    = "dht-nodes.json"
	maxSavedDHTNodes    = 512
	dhtSaveInterval     = 2 * time.Minute
	dhtWatchdogInterval = 45 * time.Second
)

type persistedDHTState struct {
	NodeID string   `json:"node_id,omitempty"`
	Nodes  []string `json:"nodes,omitempty"`
}

func dhtStatePath(dir string) string {
	return filepath.Join(dir, dhtStateFilename)
}

func loadDHTState(dir string) (nodeID [20]byte, hasID bool, nodes []string) {
	data, err := os.ReadFile(dhtStatePath(dir))
	if err == nil {
		var st persistedDHTState
		if json.Unmarshal(data, &st) == nil {
			if raw, decErr := hex.DecodeString(st.NodeID); decErr == nil && len(raw) == 20 {
				copy(nodeID[:], raw)
				hasID = true
			}
			if len(st.Nodes) > maxSavedDHTNodes {
				st.Nodes = st.Nodes[:maxSavedDHTNodes]
			}
			nodes = st.Nodes
		}
	}
	if !hasID {
		if _, err := rand.Read(nodeID[:]); err == nil {
			hasID = true
		}
	}
	return nodeID, hasID, nodes
}

func savedDHTAddrs(nodes []string, network string) []dht.Addr {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]dht.Addr, 0, len(nodes))
	for _, raw := range nodes {
		ap, err := netip.ParseAddrPort(raw)
		if err != nil || !ap.IsValid() || ap.Port() == 0 {
			continue
		}
		ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
		switch network {
		case "udp4":
			if !ap.Addr().Is4() {
				continue
			}
		case "udp6":
			if !ap.Addr().Is6() {
				continue
			}
		}
		udpAddr := net.UDPAddrFromAddrPort(ap)
		out = append(out, dht.NewAddr(udpAddr))
	}
	return out
}

func collectDHTState(client *torrent.Client, fallbackID [20]byte, hasFallbackID bool) persistedDHTState {
	var st persistedDHTState
	if hasFallbackID {
		st.NodeID = hex.EncodeToString(fallbackID[:])
	}
	if client == nil {
		return st
	}
	seen := make(map[string]struct{}, maxSavedDHTNodes)
	nodes := make([]string, 0, maxSavedDHTNodes)
	for _, ds := range client.DhtServers() {
		if st.NodeID == "" {
			id := ds.ID()
			st.NodeID = hex.EncodeToString(id[:])
		}
		provider, ok := ds.(interface{ Nodes() []krpc.NodeInfo })
		if !ok {
			continue
		}
		for _, ni := range provider.Nodes() {
			if len(nodes) >= maxSavedDHTNodes {
				break
			}
			if len(ni.Addr.IP) == 0 || ni.Addr.Port <= 0 {
				continue
			}
			addrStr := ni.Addr.String()
			if _, dup := seen[addrStr]; dup {
				continue
			}
			seen[addrStr] = struct{}{}
			nodes = append(nodes, addrStr)
		}
		if len(nodes) >= maxSavedDHTNodes {
			break
		}
	}
	slices.Sort(nodes)
	st.Nodes = nodes
	return st
}

func dhtNodeCount(client *torrent.Client) int {
	if client == nil {
		return 0
	}
	total := 0
	for _, ds := range client.DhtServers() {
		if provider, ok := ds.(interface{ Nodes() []krpc.NodeInfo }); ok {
			total += len(provider.Nodes())
		}
	}
	return total
}

func rebootstrapDHT(client *torrent.Client, wg *sync.WaitGroup, inFlight *atomic.Bool) {
	if client == nil || inFlight == nil || !inFlight.CompareAndSwap(false, true) {
		return
	}
	servers := client.DhtServers()
	if len(servers) == 0 {
		inFlight.Store(false)
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer inFlight.Store(false)
		for _, ds := range servers {
			if b, ok := ds.(interface {
				Bootstrap() (dht.TraversalStats, error)
			}); ok {
				_, _ = b.Bootstrap()
			}
		}
	}()
}

func saveDHTStateIfChanged(dir string, client *torrent.Client, fallbackID [20]byte, hasFallbackID bool, last []byte) []byte {
	if dir == "" {
		return last
	}
	st := collectDHTState(client, fallbackID, hasFallbackID)
	if st.NodeID == "" && len(st.Nodes) == 0 {
		return last
	}
	data, err := json.Marshal(st)
	if err != nil {
		return last
	}
	if len(last) == len(data) && string(last) == string(data) {
		return last
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return last
	}
	if writeAtomicFile(dhtStatePath(dir), data, 0o600, false) == nil {
		return data
	}
	return last
}

func saveDHTState(dir string, client *torrent.Client, fallbackID [20]byte, hasFallbackID bool) {
	_ = saveDHTStateIfChanged(dir, client, fallbackID, hasFallbackID, nil)
}
