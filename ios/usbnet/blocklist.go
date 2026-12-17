package usbnet

import (
	"net"
	"sort"
	"strings"
	"sync"

	"golang.org/x/net/dns/dnsmessage"
)

// DESK-5498: hosts a shared phone is refused. The phone's USB internet share carries whatever the
// phone asks for, and an idle iPhone asks for iOS updates and background downloads: 3.9 GB from 4
// phones in 9 minutes on the DESK-5306 bench, 92% of it updates. The station that starts the share
// sends the list (PDD keeps it in a JSON file it downloads), so it changes without a go-ios release.
//
// A blocked name is refused three ways:
//   - DNS: a query for it is answered "no such host" (NXDOMAIN) by the relay and never sent upstream;
//   - TLS: a TCP flow whose ClientHello names it is closed before any of the phone's bytes are
//     forwarded (the host's TCP handshake has happened by then; no payload reaches it);
//   - QUIC: UDP 443 is dropped when BlockQUIC is set, since its server name can't be read, so the
//     phone falls back to TCP where the TLS check applies.
//
// Known limits (each fails open, never closes an allowed flow): a ClientHello split over several
// TLS records is read from the first only; with Encrypted Client Hello only the outer name is seen;
// only a DNS message's first question is checked; DNS sent to a resolver other than the gateway,
// and plain (non-TLS) TCP such as HTTP, are not checked, so DNS is the only barrier there.

const (
	// MaxBlockedHosts caps the list a station can send.
	MaxBlockedHosts = 500
	// maxCountedHosts caps the distinct names counted per phone; further names count under "*".
	maxCountedHosts = 200
	// sniffLimit is how much of a flow's opening the relay holds back looking for a server name.
	sniffLimit = 16 * 1024
)

// BlockList is the set of names refused to one phone. A nil *BlockList blocks nothing.
type BlockList struct {
	hosts     []string
	blockQUIC bool
}

// NewBlockList normalises hosts (lower case, no trailing dot, no blanks or duplicates, at most
// MaxBlockedHosts) and returns nil when there is nothing to block.
func NewBlockList(hosts []string, blockQUIC bool) *BlockList {
	seen := map[string]bool{}
	b := &BlockList{blockQUIC: blockQUIC}
	for _, h := range hosts {
		h = normaliseName(h)
		if h == "" || seen[h] || len(b.hosts) == MaxBlockedHosts {
			continue
		}
		seen[h] = true
		b.hosts = append(b.hosts, h)
	}
	if len(b.hosts) == 0 && !blockQUIC {
		return nil
	}
	return b
}

func normaliseName(s string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
}

// ValidBlockedHost reports whether s, once normalised, is a name the list can match: DNS labels of
// letters, digits and '-', at most 253 characters. A wildcard, scheme, path or port never matches
// anything, so a station sending one has made a mistake worth refusing.
func ValidBlockedHost(s string) bool {
	h := normaliseName(s)
	if h == "" || len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// Blocks reports whether name is a listed host or a subdomain of one.
func (b *BlockList) Blocks(name string) bool {
	if b == nil {
		return false
	}
	name = normaliseName(name)
	if name == "" {
		return false
	}
	for _, h := range b.hosts {
		if name == h || strings.HasSuffix(name, "."+h) {
			return true
		}
	}
	return false
}

func (b *BlockList) hasHosts() bool { return b != nil && len(b.hosts) > 0 }

// BlocksQUIC reports whether UDP 443 is dropped.
func (b *BlockList) BlocksQUIC() bool { return b != nil && b.blockQUIC }

// Hosts returns the normalised list.
func (b *BlockList) Hosts() []string {
	if b == nil {
		return nil
	}
	return append([]string(nil), b.hosts...)
}

// BlockedHost is one refused name and how often it was refused.
type BlockedHost struct {
	Host  string `json:"host"`
	Count int    `json:"count"`
}

// BlockReport is what was refused to one phone since its share started.
type BlockReport struct {
	Blocked     []BlockedHost `json:"blocked"`
	QUICDropped int           `json:"quic_dropped"`
}

// blockCounts counts refusals for one phone across its links (a reboot re-shares it).
type blockCounts struct {
	mu   sync.Mutex
	m    map[string]int
	quic int
}

// add counts one refusal of name and reports whether it is the first for that name.
func (c *blockCounts) add(name string) bool {
	name = normaliseName(name)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]int{}
	}
	if _, ok := c.m[name]; !ok && len(c.m) >= maxCountedHosts {
		name = "*"
	}
	c.m[name]++
	return c.m[name] == 1
}

// addQUIC counts one dropped QUIC flow and reports whether it is the first.
func (c *blockCounts) addQUIC() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.quic++
	return c.quic == 1
}

// report returns the counts, most-refused first (then by name).
func (c *blockCounts) report() BlockReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := BlockReport{Blocked: []BlockedHost{}, QUICDropped: c.quic}
	for h, n := range c.m {
		r.Blocked = append(r.Blocked, BlockedHost{Host: h, Count: n})
	}
	sort.Slice(r.Blocked, func(i, j int) bool {
		if r.Blocked[i].Count != r.Blocked[j].Count {
			return r.Blocked[i].Count > r.Blocked[j].Count
		}
		return r.Blocked[i].Host < r.Blocked[j].Host
	})
	return r
}

// blockedQuery returns the name a DNS query asks for when the list refuses it.
func (b *BlockList) blockedQuery(p []byte) (dnsmessage.Message, string, bool) {
	var m dnsmessage.Message
	if !b.hasHosts() {
		return m, "", false
	}
	if err := m.Unpack(p); err != nil || m.Response || len(m.Questions) == 0 {
		return m, "", false
	}
	name := normaliseName(m.Questions[0].Name.String())
	if !b.Blocks(name) {
		return m, "", false
	}
	return m, name, true
}

// nxdomain is the "no such host" answer to query.
func nxdomain(query dnsmessage.Message) ([]byte, error) {
	resp := dnsmessage.Message{
		Header: dnsmessage.Header{
			ID: query.ID, Response: true, RecursionDesired: query.RecursionDesired,
			RecursionAvailable: true, RCode: dnsmessage.RCodeNameError,
		},
		Questions: query.Questions,
	}
	return resp.Pack()
}

// dnsGuard sits on the host side of a DNS flow: a query for a blocked name is answered NXDOMAIN
// straight back to the phone and never sent upstream.
type dnsGuard struct {
	net.Conn          // the upstream resolver
	phone    net.Conn // where the refusal goes
	block    *BlockList
	refused  func(name string)
}

func (g *dnsGuard) Write(p []byte) (int, error) {
	query, name, blocked := g.block.blockedQuery(p)
	if !blocked {
		return g.Conn.Write(p)
	}
	if b, err := nxdomain(query); err == nil {
		_, _ = g.phone.Write(b)
	}
	g.refused(name)
	return len(p), nil
}

// sniGate wraps the phone side of a TCP flow. Its first reads hold the phone's bytes back until the
// TLS ClientHello's server name can be read (or the flow is clearly not TLS, or sniffLimit bytes
// have gone by), so a blocked name is refused before anything is forwarded. Reads after that pass
// straight through. Writes (host to phone) are never held.
type sniGate struct {
	net.Conn
	block   *BlockList
	refused func(name string) // called once, before Read reports the refusal

	decided bool
	pending []byte
}

// errBlockedName ends the phone-to-host copy of a refused flow.
var errBlockedName = &net.OpError{Op: "read", Net: "tcp", Err: errBlocked{}}

type errBlocked struct{}

func (errBlocked) Error() string { return "usbnet: server name is blocked" }

func (g *sniGate) Read(p []byte) (int, error) {
	for !g.decided {
		buf := make([]byte, 4096)
		n, err := g.Conn.Read(buf)
		g.pending = append(g.pending, buf[:n]...)
		if len(g.pending) > 0 {
			name, complete := clientHelloServerName(g.pending)
			switch {
			case complete && name != "" && g.block.Blocks(name):
				g.refused(normaliseName(name))
				g.pending = nil
				return 0, errBlockedName
			case complete || len(g.pending) >= sniffLimit:
				g.decided = true
			}
		}
		if err != nil {
			g.decided = true
			if len(g.pending) == 0 {
				return 0, err
			}
		}
	}
	if len(g.pending) > 0 {
		n := copy(p, g.pending)
		g.pending = g.pending[n:]
		return n, nil
	}
	return g.Conn.Read(p)
}

// CloseWrite passes pipeTCP's half-close through to the phone.
func (g *sniGate) CloseWrite() error {
	if cw, ok := g.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return g.Conn.Close()
}

// clientHelloServerName reads the server_name of a TLS ClientHello carried in the first record of
// b. complete is false while more bytes are needed; it is true with an empty name when b is not a
// ClientHello or names no server.
func clientHelloServerName(b []byte) (string, bool) {
	if len(b) == 0 {
		return "", false
	}
	if b[0] != 0x16 { // not a TLS handshake record
		return "", true
	}
	if len(b) < 5 {
		return "", false
	}
	recLen := int(b[3])<<8 | int(b[4])
	if len(b) < 5+recLen {
		return "", false
	}
	h := b[5 : 5+recLen]
	if len(h) < 4 || h[0] != 1 { // handshake type 1: ClientHello
		return "", true
	}
	h = h[4:]
	skip := func(n int) bool {
		if n < 0 || len(h) < n {
			return false
		}
		h = h[n:]
		return true
	}
	vec := func(lenBytes int) bool {
		if len(h) < lenBytes {
			return false
		}
		n := 0
		for i := 0; i < lenBytes; i++ {
			n = n<<8 | int(h[i])
		}
		return skip(lenBytes + n)
	}
	// version, random, session id, cipher suites, compression methods
	if !skip(2+32) || !vec(1) || !vec(2) || !vec(1) || len(h) < 2 {
		return "", true
	}
	h = h[2:] // extensions length
	for len(h) >= 4 {
		typ := int(h[0])<<8 | int(h[1])
		n := int(h[2])<<8 | int(h[3])
		if len(h) < 4+n {
			return "", true
		}
		ext := h[4 : 4+n]
		h = h[4+n:]
		if typ != 0 || len(ext) < 5 { // extension 0: server_name
			continue
		}
		l := int(ext[3])<<8 | int(ext[4])
		if ext[2] == 0 && len(ext) >= 5+l { // name type 0: host_name
			return string(ext[5 : 5+l]), true
		}
	}
	return "", true
}

// tcpDNSGuard wraps the phone side of a DNS-over-TCP flow to the gateway (RFC 7766: each message
// carries a two-byte length). A query for a blocked name is answered NXDOMAIN on the same stream
// and never forwarded; other messages pass through whole.
type tcpDNSGuard struct {
	net.Conn
	block   *BlockList
	refused func(name string)

	// wmu serialises writes to the phone: the NXDOMAIN answers written from the reading side and
	// the resolver's replies the other half of pipeTCP writes must not interleave mid-message, so
	// the replies are buffered into whole length-framed messages (reply) and each is written whole.
	// A writer can wait behind a slow phone; nothing holds wmu across a read.
	wmu   sync.Mutex
	reply []byte

	in  []byte // bytes read from the phone not yet framed
	out []byte // framed messages ready to forward
}

// Write takes the resolver's replies (pipeTCP's host-to-phone copy, the only caller) and sends
// each length-framed message to the phone once it is whole. A reply cut off when the resolver
// closes is never sent: half a message would only confuse the phone.
func (g *tcpDNSGuard) Write(p []byte) (int, error) {
	g.reply = append(g.reply, p...)
	for len(g.reply) >= 2 {
		n := 2 + (int(g.reply[0])<<8 | int(g.reply[1]))
		if len(g.reply) < n {
			break
		}
		if err := g.writeMessage(g.reply[:n]); err != nil {
			return 0, err
		}
		g.reply = g.reply[n:]
	}
	return len(p), nil
}

// writeMessage writes one whole length-framed DNS message to the phone.
func (g *tcpDNSGuard) writeMessage(m []byte) error {
	g.wmu.Lock()
	defer g.wmu.Unlock()
	_, err := g.Conn.Write(m)
	return err
}

func (g *tcpDNSGuard) Read(p []byte) (int, error) {
	for len(g.out) == 0 {
		for len(g.in) >= 2 {
			n := int(g.in[0])<<8 | int(g.in[1])
			if len(g.in) < 2+n {
				break
			}
			msg := g.in[:2+n]
			g.in = g.in[2+n:]
			if query, name, blocked := g.block.blockedQuery(msg[2:]); blocked {
				if b, err := nxdomain(query); err == nil {
					_ = g.writeMessage(append([]byte{byte(len(b) >> 8), byte(len(b))}, b...))
				}
				g.refused(name)
				continue
			}
			g.out = append(g.out, msg...)
		}
		if len(g.out) > 0 {
			break
		}
		buf := make([]byte, 4096)
		k, err := g.Conn.Read(buf)
		g.in = append(g.in, buf[:k]...)
		if err != nil {
			if len(g.in) > 0 && len(g.out) == 0 {
				g.out, g.in = g.in, nil // a partial message: pass it on as it is
			}
			if len(g.out) == 0 {
				return 0, err
			}
		}
	}
	n := copy(p, g.out)
	g.out = g.out[n:]
	return n, nil
}

// CloseWrite passes pipeTCP's half-close through to the phone.
func (g *tcpDNSGuard) CloseWrite() error {
	if cw, ok := g.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return g.Conn.Close()
}
