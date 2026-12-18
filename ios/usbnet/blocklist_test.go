package usbnet

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

// clientHello returns the first bytes a real TLS client sends for serverName.
func clientHello(t *testing.T, serverName string) []byte {
	t.Helper()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() {
		_ = tls.Client(a, &tls.Config{ServerName: serverName, InsecureSkipVerify: true}).Handshake()
	}()
	buf := make([]byte, 16384)
	require.NoError(t, b.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, err := b.Read(buf)
	require.NoError(t, err)
	return buf[:n]
}

func dnsQuery(t *testing.T, id uint16, name string) []byte {
	t.Helper()
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: id, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name + "."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}},
	}
	b, err := m.Pack()
	require.NoError(t, err)
	return b
}

func testBlockList() *BlockList {
	return NewBlockList([]string{"updates.cdn-apple.com", "mesu.apple.com"}, true)
}

func blockingRelay(t *testing.T, h *fakeHost, block *BlockList) (*Relay, *blockCounts) {
	r := newTestRelay(t, h)
	r.udid, r.counts = "00008130-001608993C13803A", &blockCounts{}
	r.block.Store(block)
	return r, r.counts
}

func TestBlockListNormalisesAndMatchesNamesAndSubdomains(t *testing.T) {
	b := NewBlockList([]string{" Updates.CDN-Apple.com. ", "", "mesu.apple.com", "mesu.apple.com"}, false)
	assert.Equal(t, []string{"updates.cdn-apple.com", "mesu.apple.com"}, b.Hosts())
	assert.True(t, b.Blocks("updates.cdn-apple.com"))
	assert.True(t, b.Blocks("UPDATES.cdn-apple.com."), "case and trailing dot ignored")
	assert.True(t, b.Blocks("a.b.updates.cdn-apple.com"), "subdomains are blocked")
	assert.False(t, b.Blocks("xupdates.cdn-apple.com"), "a suffix that is not a label boundary is not")
	assert.False(t, b.Blocks("cdn-apple.com"), "the parent domain is not")
	assert.False(t, b.Blocks(""))
	assert.False(t, b.BlocksQUIC())

	assert.Nil(t, NewBlockList(nil, false), "nothing to block")
	assert.Nil(t, NewBlockList([]string{" ", "."}, false))
	var none *BlockList
	assert.False(t, none.Blocks("mesu.apple.com"), "a nil list blocks nothing")
	assert.False(t, none.BlocksQUIC())
	quicOnly := NewBlockList(nil, true)
	require.NotNil(t, quicOnly)
	assert.True(t, quicOnly.BlocksQUIC())
	assert.False(t, quicOnly.hasHosts())
}

func TestBlockListKeepsAtMostMaxBlockedHosts(t *testing.T) {
	hosts := make([]string, MaxBlockedHosts+10)
	for i := range hosts {
		hosts[i] = "h" + string(rune('a'+i%26)) + "-" + time.Duration(i).String() + ".example"
	}
	assert.Len(t, NewBlockList(hosts, false).Hosts(), MaxBlockedHosts)
}

func TestClientHelloServerNameReadsARealHello(t *testing.T) {
	hello := clientHello(t, "updates.cdn-apple.com")
	name, complete := clientHelloServerName(hello)
	assert.True(t, complete)
	assert.Equal(t, "updates.cdn-apple.com", name)

	_, complete = clientHelloServerName(hello[:10])
	assert.False(t, complete, "more bytes needed")
	_, complete = clientHelloServerName(nil)
	assert.False(t, complete)

	name, complete = clientHelloServerName([]byte("GET / HTTP/1.1\r\n"))
	assert.True(t, complete, "not TLS: decided at once")
	assert.Empty(t, name)

	name, complete = clientHelloServerName([]byte{0x16, 3, 1, 0, 4, 2, 0, 0, 0})
	assert.True(t, complete, "a handshake record that is not a ClientHello")
	assert.Empty(t, name)
}

func TestBlockCountsReportMostRefusedFirstAndCapNames(t *testing.T) {
	var c blockCounts
	assert.True(t, c.add("mesu.apple.com"))
	assert.False(t, c.add("MESU.apple.com."), "same name")
	assert.True(t, c.add("gdmf.apple.com"))
	assert.True(t, c.addQUIC())
	assert.False(t, c.addQUIC())
	r := c.report()
	assert.Equal(t, []BlockedHost{{"mesu.apple.com", 2}, {"gdmf.apple.com", 1}}, r.Blocked)
	assert.Equal(t, 2, r.QUICDropped)

	var many blockCounts
	for i := 0; i < maxCountedHosts+5; i++ {
		many.add(time.Duration(i).String() + ".example")
	}
	r = many.report()
	assert.Len(t, r.Blocked, maxCountedHosts+1, "names past the cap count under *")
	assert.Equal(t, BlockedHost{"*", 5}, r.Blocked[0])
}

func dialPhoneTCP(t *testing.T, r *Relay, h *fakeHost, ip [4]byte, port uint16) (net.Conn, net.Conn) {
	t.Helper()
	phone := phoneStack(t, r)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := gonet.DialContextTCP(ctx, phone, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(ip), Port: port}, ipv4.ProtocolNumber)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	select {
	case host := <-h.conns:
		t.Cleanup(func() { _ = host.Close() })
		return conn, host
	case <-ctx.Done():
		t.Fatal("the relay never dialed the host")
	}
	return nil, nil
}

// readAll reads from c until it ends or 2 s pass.
func readAll(c net.Conn) ([]byte, error) {
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	return io.ReadAll(c)
}

func TestRelayClosesATLSFlowToABlockedNameBeforeForwardingAnything(t *testing.T) {
	h := &fakeHost{conns: make(chan net.Conn, 4)}
	r, counts := blockingRelay(t, h, testBlockList())
	conn, host := dialPhoneTCP(t, r, h, [4]byte{17, 253, 24, 195}, 443)

	hello := clientHello(t, "a.updates.cdn-apple.com")
	// The hello arrives in two pieces: the first must not be forwarded while the name is unknown.
	_, err := conn.Write(hello[:20])
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	_, err = conn.Write(hello[20:])
	require.NoError(t, err)

	got, err := readAll(host)
	assert.NoError(t, err, "the host side is closed, not left hanging")
	assert.Empty(t, got, "no byte of the phone's reached the host")
	_, err = readAll(conn)
	assert.NoError(t, err, "the phone's flow ends")
	assert.Equal(t, []BlockedHost{{"a.updates.cdn-apple.com", 1}}, counts.report().Blocked)
}

func TestRelayForwardsATLSFlowToAnAllowedNameWhole(t *testing.T) {
	h := &fakeHost{conns: make(chan net.Conn, 4)}
	r, counts := blockingRelay(t, h, testBlockList())
	conn, host := dialPhoneTCP(t, r, h, [4]byte{17, 253, 24, 195}, 443)

	hello := clientHello(t, "ppq.apple.com")
	_, err := conn.Write(hello[:20])
	require.NoError(t, err)
	_, err = conn.Write(hello[20:])
	require.NoError(t, err)
	got := make([]byte, len(hello))
	require.NoError(t, host.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(host, got)
	require.NoError(t, err)
	assert.Equal(t, hello, got)

	_, err = host.Write([]byte("server hello"))
	require.NoError(t, err)
	back := make([]byte, 12)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(conn, back)
	require.NoError(t, err)
	assert.Equal(t, "server hello", string(back))
	assert.Empty(t, counts.report().Blocked)
}

func TestRelayPassesAServerFirstFlowThroughTheGate(t *testing.T) {
	h := &fakeHost{conns: make(chan net.Conn, 4)}
	r, _ := blockingRelay(t, h, testBlockList())
	conn, host := dialPhoneTCP(t, r, h, [4]byte{17, 253, 24, 195}, 25)

	_, err := host.Write([]byte("220 ready"))
	require.NoError(t, err, "the host speaks first; nothing waits on the phone")
	back := make([]byte, 9)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(conn, back)
	require.NoError(t, err)
	assert.Equal(t, "220 ready", string(back))

	_, err = conn.Write([]byte("EHLO x"))
	require.NoError(t, err)
	got := make([]byte, 6)
	require.NoError(t, host.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(host, got)
	require.NoError(t, err)
	assert.Equal(t, "EHLO x", string(got), "not TLS: forwarded at once")
}

func udpToGateway(t *testing.T, r *Relay, port uint16) net.Conn {
	t.Helper()
	phone := phoneStack(t, r)
	gateway := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{192, 168, 77, 1}), Port: port}
	conn, err := gonet.DialUDP(phone, nil, &gateway, ipv4.ProtocolNumber)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestRelayAnswersNoSuchHostForABlockedNameAndForwardsOthers(t *testing.T) {
	h := &fakeHost{conns: make(chan net.Conn, 4)}
	r, counts := blockingRelay(t, h, testBlockList())
	conn := udpToGateway(t, r, 53)

	_, err := conn.Write(dnsQuery(t, 0x1234, "mesu.apple.com"))
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	var resp dnsmessage.Message
	require.NoError(t, resp.Unpack(buf[:n]))
	assert.True(t, resp.Response)
	assert.Equal(t, uint16(0x1234), resp.ID)
	assert.Equal(t, dnsmessage.RCodeNameError, resp.RCode)

	host := <-h.conns
	defer host.Close()
	allowed := dnsQuery(t, 0x2222, "ppq.apple.com")
	_, err = conn.Write(allowed)
	require.NoError(t, err)
	require.NoError(t, host.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, err = host.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, allowed, buf[:n], "the first thing the resolver sees is the allowed query")
	assert.Equal(t, []BlockedHost{{"mesu.apple.com", 1}}, counts.report().Blocked)
}

func TestRelayAnswersNoSuchHostOverTCPDNS(t *testing.T) {
	h := &fakeHost{conns: make(chan net.Conn, 4)}
	r, counts := blockingRelay(t, h, testBlockList())
	conn, host := dialPhoneTCP(t, r, h, [4]byte{192, 168, 77, 1}, 53)

	frame := func(m []byte) []byte { return append(binary.BigEndian.AppendUint16(nil, uint16(len(m))), m...) }
	blocked, allowed := dnsQuery(t, 7, "gdmf.updates.cdn-apple.com"), dnsQuery(t, 8, "ppq.apple.com")
	_, err := conn.Write(append(frame(blocked), frame(allowed)...))
	require.NoError(t, err)

	got := make([]byte, len(allowed)+2)
	require.NoError(t, host.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(host, got)
	require.NoError(t, err)
	assert.Equal(t, frame(allowed), got, "only the allowed query is forwarded")

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	lenBuf := make([]byte, 2)
	_, err = io.ReadFull(conn, lenBuf)
	require.NoError(t, err)
	msg := make([]byte, binary.BigEndian.Uint16(lenBuf))
	_, err = io.ReadFull(conn, msg)
	require.NoError(t, err)
	var resp dnsmessage.Message
	require.NoError(t, resp.Unpack(msg))
	assert.Equal(t, uint16(7), resp.ID)
	assert.Equal(t, dnsmessage.RCodeNameError, resp.RCode)
	assert.Equal(t, []BlockedHost{{"gdmf.updates.cdn-apple.com", 1}}, counts.report().Blocked)
}

func udpToInternet(t *testing.T, r *Relay, port uint16) net.Conn {
	t.Helper()
	phone := phoneStack(t, r)
	dst := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{17, 253, 24, 195}), Port: port}
	conn, err := gonet.DialUDP(phone, nil, &dst, ipv4.ProtocolNumber)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestRelayDropsQUICWhenAsked(t *testing.T) {
	h := &fakeHost{conns: make(chan net.Conn, 4)}
	r, counts := blockingRelay(t, h, testBlockList())
	conn := udpToInternet(t, r, 443)
	_, err := conn.Write([]byte("quic initial"))
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond)
	assert.Empty(t, h.dials(), "UDP 443 is never dialed")
	assert.Equal(t, 1, counts.report().QUICDropped)

	h2 := &fakeHost{conns: make(chan net.Conn, 4)}
	r2, _ := blockingRelay(t, h2, NewBlockList([]string{"mesu.apple.com"}, false))
	conn2 := udpToInternet(t, r2, 443)
	_, err = conn2.Write([]byte("quic initial"))
	require.NoError(t, err)
	select {
	case host := <-h2.conns:
		_ = host.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("QUIC allowed but never dialed")
	}
}

func TestValidBlockedHostAcceptsOnlyNamesTheListCanMatch(t *testing.T) {
	for _, ok := range []string{"mesu.apple.com", "Mesu.Apple.com.", " ls.apple.com ", "cl2.apple.com", "a-b.example"} {
		assert.True(t, ValidBlockedHost(ok), ok)
	}
	for _, bad := range []string{"", ".", "*.apple.com", "https://mesu.apple.com", "mesu.apple.com:443", "mesu.apple.com/x",
		".apple.com", "a..apple.com", "a b.com", strings.Repeat("a", 64) + ".com", strings.Repeat("a.", 127) + "com"} {
		assert.False(t, ValidBlockedHost(bad), bad)
	}
}

func TestClientHelloServerNameNeverPanicsOnTruncatedOrMutatedHellos(t *testing.T) {
	hello := clientHello(t, "updates.cdn-apple.com")
	for n := 0; n <= len(hello); n++ {
		assert.NotPanics(t, func() { clientHelloServerName(hello[:n]) }, "first %d bytes", n)
	}
	name, complete := clientHelloServerName(hello)
	assert.True(t, complete)
	assert.Equal(t, "updates.cdn-apple.com", name)
	for i := range hello {
		for _, flip := range []byte{0xff, 0x80, 0x01} {
			m := append([]byte(nil), hello...)
			m[i] ^= flip
			assert.NotPanics(t, func() { clientHelloServerName(m) }, "byte %d ^ %#x", i, flip)
		}
	}
}

func TestRelayPassesAHelloThatNeverCompletesThroughAfterTheSniffLimit(t *testing.T) {
	h := &fakeHost{conns: make(chan net.Conn, 4)}
	r, counts := blockingRelay(t, h, testBlockList())
	conn, host := dialPhoneTCP(t, r, h, [4]byte{17, 253, 24, 195}, 443)

	// A TLS record header announcing 64 KB that never resolves to a server name.
	data := append([]byte{0x16, 0x03, 0x01, 0xff, 0xff}, make([]byte, sniffLimit+4096)...)
	go func() { _, _ = conn.Write(data) }()

	got := make([]byte, sniffLimit)
	require.NoError(t, host.SetReadDeadline(time.Now().Add(10*time.Second)))
	_, err := io.ReadFull(host, got)
	require.NoError(t, err, "past the sniff limit the flow is forwarded, not held forever")
	assert.Equal(t, data[:sniffLimit], got)
	assert.Empty(t, counts.report().Blocked)
}

func TestRelayFramesTCPDNSSplitAcrossPhoneWrites(t *testing.T) {
	h := &fakeHost{conns: make(chan net.Conn, 4)}
	r, counts := blockingRelay(t, h, testBlockList())
	conn, host := dialPhoneTCP(t, r, h, [4]byte{192, 168, 77, 1}, 53)

	frame := func(m []byte) []byte { return append(binary.BigEndian.AppendUint16(nil, uint16(len(m))), m...) }
	blocked, allowed := frame(dnsQuery(t, 7, "mesu.apple.com")), frame(dnsQuery(t, 8, "ppq.apple.com"))
	for _, piece := range [][]byte{blocked[:2], blocked[2:9], blocked[9:], allowed[:1], allowed[1:]} {
		_, err := conn.Write(piece)
		require.NoError(t, err)
		time.Sleep(30 * time.Millisecond)
	}

	got := make([]byte, len(allowed))
	require.NoError(t, host.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err := io.ReadFull(host, got)
	require.NoError(t, err)
	assert.Equal(t, allowed, got, "the allowed query reaches the resolver whole, the blocked one not at all")

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	lenBuf := make([]byte, 2)
	_, err = io.ReadFull(conn, lenBuf)
	require.NoError(t, err)
	msg := make([]byte, binary.BigEndian.Uint16(lenBuf))
	_, err = io.ReadFull(conn, msg)
	require.NoError(t, err)
	var resp dnsmessage.Message
	require.NoError(t, resp.Unpack(msg))
	assert.Equal(t, dnsmessage.RCodeNameError, resp.RCode)
	assert.Equal(t, []BlockedHost{{"mesu.apple.com", 1}}, counts.report().Blocked)
}

func TestTCPDNSGuardNeverSplitsAReplyAroundAnAnswerItWrites(t *testing.T) {
	phoneEnd, guardEnd := net.Pipe()
	t.Cleanup(func() { _ = phoneEnd.Close(); _ = guardEnd.Close() })
	g := &tcpDNSGuard{Conn: guardEnd, block: testBlockList(), refused: func(string) {}}

	frame := func(m []byte) []byte { return append(binary.BigEndian.AppendUint16(nil, uint16(len(m))), m...) }
	reply := frame(make([]byte, 300))
	answer := frame([]byte("nxdomain-answer"))
	got := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(phoneEnd)
		got <- b
	}()

	// The resolver's reply arrives in two pieces, and an NXDOMAIN answer is written in between.
	n, err := g.Write(reply[:1])
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.NoError(t, g.writeMessage(answer))
	_, err = g.Write(reply[1:])
	require.NoError(t, err)
	_, err = g.Write(frame([]byte("cut"))[:3]) // a reply the resolver never finishes
	require.NoError(t, err)
	_ = guardEnd.Close()

	assert.Equal(t, append(append([]byte(nil), answer...), reply...), <-got, "whole messages only, never interleaved")
}
