package provider

import (
	"net/url"
	"strings"
)

// DefaultTrackers is a curated set of fast public UDP and reliable HTTPS
// trackers injected into magnets built from bare infohashes. Including HTTPS
// trackers also ensures strict SOCKS5/Tor proxy users (who cannot use UDP)
// still get fast peer discovery.
var DefaultTrackers = []string{
	// Fast public UDP trackers
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.demonii.com:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://tracker.torrent.eu.org:451/announce",
	"udp://exodus.desync.com:6969/announce",
	"udp://explodie.org:6969/announce",
	"udp://tracker.dler.org:6969/announce",
	"udp://open.tracker.cl:1337/announce",
	"udp://tracker1.bt.moack.co.kr:80/announce",
	"udp://p4p.arenabg.com:1337/announce",
	"udp://tracker.tiny-vps.com:6969/announce",
	"udp://tracker.bittor.pw:1337/announce",
	// Reliable HTTPS trackers (also proxy/Tor-safe)
	"https://tracker.tamersunion.org:443/announce",
	"https://tracker.gbitt.info:443/announce",
	"https://tracker.loligirl.cn:443/announce",
	"https://tracker.yemekyedim.com:443/announce",
	"https://tracker.renfei.net:443/announce",
	"https://tracker.bt4g.com:443/announce",
	"https://tracker.imgoingbig.com:443/announce",
}

// BuildMagnet assembles a magnet URI from an info hash (hex), display name,
// and tracker list.
func BuildMagnet(infoHash, displayName string, trackers []string) string {
	var b strings.Builder
	b.Grow(24 + len(infoHash) + len(displayName)*2 + len(trackers)*48)
	b.WriteString("magnet:?xt=urn:btih:")
	writeLowerASCII(&b, infoHash)
	if displayName != "" {
		b.WriteString("&dn=")
		b.WriteString(url.QueryEscape(displayName))
	}
	for _, tr := range trackers {
		b.WriteString("&tr=")
		b.WriteString(url.QueryEscape(tr))
	}
	return b.String()
}

func writeLowerASCII(b *strings.Builder, s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
}

// IsValidInfoHashHex reports whether s is a valid non-zero 40-char (v1) or
// 64-char (v2) hexadecimal BitTorrent infohash. Zero allocations.
func IsValidInfoHashHex(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	nonZero := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '0':
			continue
		case c >= '1' && c <= '9':
			nonZero = true
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			nonZero = true
		default:
			return false
		}
	}
	return nonZero
}

// NormalizeInfoHashHex validates s as a 40-char (v1) or 64-char (v2) non-zero
// hex infohash and returns its lowercase form. Zero allocations when s is
// already lowercase.
func NormalizeInfoHashHex(s string) string {
	if len(s) != 40 && len(s) != 64 {
		return ""
	}
	nonZero := false
	hasUpper := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '0':
			continue
		case c >= '1' && c <= '9':
			nonZero = true
		case c >= 'a' && c <= 'f':
			nonZero = true
		case c >= 'A' && c <= 'F':
			nonZero = true
			hasUpper = true
		default:
			return ""
		}
	}
	if !nonZero {
		return ""
	}
	if !hasUpper {
		return s
	}
	var buf [64]byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'F' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return string(buf[:len(s)])
}

// ExtractInfoHashHex parses the lowercase hex infohash from a magnet URI
// without url.Parse or metainfo.ParseMagnetUri. Handles 40-char hex v1,
// 32-char RFC 4648 base32 v1, and 64-char hex v2 (urn:btmh:1220).
// Zero allocations for already-lowercase hex magnets.
func ExtractInfoHashHex(magnet string) string {
	if !hasMagnetPrefix(magnet) {
		return ""
	}
	rest := magnet[8:]
	v2Fallback := ""
	for rest != "" {
		var param string
		if idx := strings.IndexByte(rest, '&'); idx >= 0 {
			param = rest[:idx]
			rest = rest[idx+1:]
		} else {
			param = rest
			rest = ""
		}
		if len(param) < 3 || !eqFold2(param[0], param[1], 'x', 't') || param[2] != '=' {
			continue
		}
		val := param[3:]
		if hash, ok := extractBTIHValue(val); ok {
			return hash
		}
		if v2Fallback == "" {
			if hash, ok := extractBTMHValue(val); ok {
				v2Fallback = hash
			}
		}
	}
	return v2Fallback
}

func extractBTIHValue(val string) (string, bool) {
	var raw string
	switch {
	case len(val) >= 9 && hasPrefixFold(val, "urn:btih:"):
		raw = val[9:]
	case len(val) >= 13 && hasPrefixFold(val, "urn%3abtih%3a"):
		raw = val[13:]
	default:
		return "", false
	}
	switch len(raw) {
	case 40:
		if h := NormalizeInfoHashHex(raw); h != "" {
			return h, true
		}
	case 32:
		if h, ok := decodeBase32InfoHash(raw); ok {
			return h, true
		}
	}
	return "", false
}

func extractBTMHValue(val string) (string, bool) {
	var raw string
	switch {
	case len(val) >= 13 && hasPrefixFold(val, "urn:btmh:1220"):
		raw = val[13:]
	case len(val) >= 17 && hasPrefixFold(val, "urn%3abtmh%3a1220"):
		raw = val[17:]
	default:
		return "", false
	}
	if len(raw) == 64 {
		if h := NormalizeInfoHashHex(raw); h != "" {
			return h, true
		}
	}
	return "", false
}

// decodeBase32InfoHash decodes a 32-character RFC 4648 base32 v1 infohash into
// a 40-character lowercase hex string using stack buffers only.
func decodeBase32InfoHash(s string) (string, bool) {
	if len(s) != 32 {
		return "", false
	}
	var raw [20]byte
	// 32 base32 chars = 4 groups of 8 chars -> 4 groups of 5 bytes = 20 bytes.
	nonZero := false
	for g := 0; g < 4; g++ {
		var v [8]byte
		for j := 0; j < 8; j++ {
			c := s[g*8+j]
			switch {
			case c >= 'A' && c <= 'Z':
				v[j] = c - 'A'
			case c >= 'a' && c <= 'z':
				v[j] = c - 'a'
			case c >= '2' && c <= '7':
				v[j] = c - '2' + 26
			default:
				return "", false
			}
		}
		b0 := (v[0] << 3) | (v[1] >> 2)
		b1 := (v[1] << 6) | (v[2] << 1) | (v[3] >> 4)
		b2 := (v[3] << 4) | (v[4] >> 1)
		b3 := (v[4] << 7) | (v[5] << 2) | (v[6] >> 3)
		b4 := (v[6] << 5) | v[7]
		raw[g*5+0] = b0
		raw[g*5+1] = b1
		raw[g*5+2] = b2
		raw[g*5+3] = b3
		raw[g*5+4] = b4
		if (b0 | b1 | b2 | b3 | b4) != 0 {
			nonZero = true
		}
	}
	if !nonZero {
		return "", false
	}
	const hexDigits = "0123456789abcdef"
	var out [40]byte
	for i, b := range raw {
		out[i*2] = hexDigits[b>>4]
		out[i*2+1] = hexDigits[b&0x0f]
	}
	return string(out[:]), true
}

// ParseInfoHash20 decodes a 40-char hex v1 infohash into a 20-byte array.
func ParseInfoHash20(hexHash string) ([20]byte, bool) {
	var out [20]byte
	if len(hexHash) != 40 {
		return out, false
	}
	nonZero := false
	for i := 0; i < 20; i++ {
		hi, ok1 := hexNibble(hexHash[i*2])
		lo, ok2 := hexNibble(hexHash[i*2+1])
		if !ok1 || !ok2 {
			return [20]byte{}, false
		}
		b := (hi << 4) | lo
		out[i] = b
		if b != 0 {
			nonZero = true
		}
	}
	if !nonZero {
		return [20]byte{}, false
	}
	return out, true
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// ExtractMagnetTrackers extracts all tr= announce URLs from a magnet URI
// without url.Parse or metainfo.ParseMagnetUri.
func ExtractMagnetTrackers(magnet string) []string {
	if !hasMagnetPrefix(magnet) {
		return nil
	}
	n := CountMagnetTrackers(magnet)
	if n == 0 {
		return nil
	}
	out := make([]string, 0, n)
	rest := magnet[8:]
	for rest != "" {
		var param string
		if idx := strings.IndexByte(rest, '&'); idx >= 0 {
			param = rest[:idx]
			rest = rest[idx+1:]
		} else {
			param = rest
			rest = ""
		}
		if len(param) <= 3 || !eqFold2(param[0], param[1], 't', 'r') || param[2] != '=' {
			continue
		}
		val := param[3:]
		if strings.IndexAny(val, "%+") >= 0 {
			unescaped, err := url.QueryUnescape(val)
			if err != nil {
				continue
			}
			val = unescaped
		}
		if val != "" {
			out = append(out, val)
		}
	}
	return out
}

// CountMagnetTrackers counts tr= announce parameters in a magnet URI with zero
// allocations.
func CountMagnetTrackers(magnet string) int {
	if !hasMagnetPrefix(magnet) {
		return 0
	}
	count := 0
	rest := magnet[8:]
	for rest != "" {
		var param string
		if idx := strings.IndexByte(rest, '&'); idx >= 0 {
			param = rest[:idx]
			rest = rest[idx+1:]
		} else {
			param = rest
			rest = ""
		}
		if len(param) > 3 && eqFold2(param[0], param[1], 't', 'r') && param[2] == '=' {
			count++
		}
	}
	return count
}

func hasMagnetPrefix(s string) bool {
	return len(s) >= 8 && hasPrefixFold(s, "magnet:?")
}

func eqFold2(a, b, la, lb byte) bool {
	if a >= 'A' && a <= 'Z' {
		a += 'a' - 'A'
	}
	if b >= 'A' && b <= 'Z' {
		b += 'a' - 'A'
	}
	return a == la && b == lb
}

func hasPrefixFold(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	for i := 0; i < len(lowerPrefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerPrefix[i] {
			return false
		}
	}
	return true
}
