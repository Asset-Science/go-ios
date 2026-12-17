package usbnet

import (
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type closingTransport struct {
	*fakeTransport
	closed atomic.Bool
}

func (c *closingTransport) Close() { c.closed.Store(true) }

func TestManagerRunsOneLinkPerPhone(t *testing.T) {
	var opened atomic.Int32
	var last *closingTransport
	m := newManager(func(udid string) (DeviceTransport, error) {
		opened.Add(1)
		last = &closingTransport{fakeTransport: &fakeTransport{in: make(chan []byte)}}
		return last, nil
	}, func() netip.AddrPort { return netip.AddrPort{} }, nil)

	require.NoError(t, m.Start("00008130-001608993C13803A"))
	require.NoError(t, m.Start("00008130001608993c13803a"), "same phone, either UDID form: no second link")
	assert.Equal(t, int32(1), opened.Load())

	st, ok := m.Status("00008130-001608993C13803A")
	require.True(t, ok)
	assert.True(t, st.Running)
	assert.Equal(t, "192.168.77.2", st.ClientAddr)

	assert.True(t, m.Stop("00008130-001608993C13803A"))
	assert.True(t, last.closed.Load(), "the transport is closed when the link stops")
	_, ok = m.Status("00008130-001608993C13803A")
	assert.False(t, ok)
	assert.False(t, m.Stop("00008130-001608993C13803A"), "stopping twice")
}

func TestManagerReportsAndRestartsAnEndedLink(t *testing.T) {
	gone := errors.New("device gone")
	var opened atomic.Int32
	m := newManager(func(string) (DeviceTransport, error) {
		if opened.Add(1) == 1 {
			return &closingTransport{fakeTransport: &fakeTransport{in: make(chan []byte), fail: gone}}, nil
		}
		return &closingTransport{fakeTransport: &fakeTransport{in: make(chan []byte)}}, nil
	}, func() netip.AddrPort { return netip.AddrPort{} }, nil)

	require.NoError(t, m.Start("A"))
	waitFor(t, func() bool { st, _ := m.Status("A"); return !st.Running })
	st, _ := m.Status("A")
	assert.Equal(t, "device gone", st.Error)

	require.NoError(t, m.Start("A"), "an ended link is started afresh")
	assert.Equal(t, int32(2), opened.Load())
	st, _ = m.Status("A")
	assert.True(t, st.Running)
	assert.True(t, m.Stop("A"))
	_, ok := m.Status("A")
	assert.False(t, ok)
}

func TestManagerSurfacesOpenFailures(t *testing.T) {
	m := newManager(func(string) (DeviceTransport, error) { return nil, errors.New("not in network mode") },
		func() netip.AddrPort { return netip.AddrPort{} }, nil)
	assert.EqualError(t, m.Start("A"), "not in network mode")
	_, ok := m.Status("A")
	assert.False(t, ok)
}

// DESK-5498: refusals are counted per phone across re-shares and handed over (and cleared) at Stop.
func TestManagerKeepsBlockCountsAcrossReSharesUntilStop(t *testing.T) {
	gone := errors.New("device gone")
	var opened atomic.Int32
	m := newManager(func(string) (DeviceTransport, error) {
		if opened.Add(1) == 1 {
			return &closingTransport{fakeTransport: &fakeTransport{in: make(chan []byte), fail: gone}}, nil
		}
		return &closingTransport{fakeTransport: &fakeTransport{in: make(chan []byte)}}, nil
	}, func() netip.AddrPort { return netip.AddrPort{} }, nil)
	block := NewBlockList([]string{"mesu.apple.com"}, true)

	require.NoError(t, m.StartBlocking("A", block))
	m.mu.Lock()
	first := m.links[key("A")]
	m.mu.Unlock()
	assert.Same(t, block, first.link.relay.block.Load(), "the relay refuses what the station sent")
	assert.Equal(t, "A", first.link.relay.udid)
	first.link.relay.counts.add("mesu.apple.com")
	waitFor(t, func() bool { st, _ := m.Status("A"); return !st.Running })

	require.NoError(t, m.StartBlocking("A", block), "re-shared after the phone rebooted")
	m.mu.Lock()
	second := m.links[key("A")]
	m.mu.Unlock()
	second.link.relay.counts.add("mesu.apple.com")
	second.link.relay.counts.addQUIC()

	st, ok := m.Status("A")
	require.True(t, ok)
	assert.Equal(t, []BlockedHost{{"mesu.apple.com", 2}}, st.Blocked, "both links' refusals")
	assert.Equal(t, 1, st.QUICDropped)

	stopped, report := m.StopReport("A")
	assert.True(t, stopped)
	assert.Equal(t, []BlockedHost{{"mesu.apple.com", 2}}, report.Blocked)

	require.NoError(t, m.Start("A"))
	st, _ = m.Status("A")
	assert.Empty(t, st.Blocked, "a new share starts its count from zero")
	assert.Nil(t, func() *BlockList { m.mu.Lock(); defer m.mu.Unlock(); return m.links[key("A")].link.relay.block.Load() }(), "Start blocks nothing")
	stopped, report = m.StopReport("A")
	assert.True(t, stopped)
	assert.NotNil(t, report.Blocked, "the report's list is [] in JSON, never null")
}

func TestManagerSwapsTheListWhenAStartedPhoneIsStartedAgain(t *testing.T) {
	m := newManager(func(string) (DeviceTransport, error) {
		return &closingTransport{fakeTransport: &fakeTransport{in: make(chan []byte)}}, nil
	}, func() netip.AddrPort { return netip.AddrPort{} }, nil)
	t.Cleanup(func() { m.Stop("A") })

	require.NoError(t, m.Start("A"))
	m.mu.Lock()
	first := m.links[key("A")]
	m.mu.Unlock()
	assert.Nil(t, first.link.relay.block.Load())

	block := NewBlockList([]string{"mesu.apple.com"}, true)
	require.NoError(t, m.StartBlocking("A", block))
	m.mu.Lock()
	second := m.links[key("A")]
	m.mu.Unlock()
	assert.Same(t, first, second, "the running link is kept")
	assert.Same(t, block, second.link.relay.block.Load(), "new flows use the list the station sent last")
}
