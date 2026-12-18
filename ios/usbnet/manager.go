package usbnet

import (
	"context"
	"net/netip"
	"strings"
	"sync"

	"github.com/danielpaulus/go-ios/ios/golog"
)

// DeviceTransport is a Transport that can be closed: what OpenTransport returns.
type DeviceTransport interface {
	Transport
	Close()
}

// ShareStatus is what the server reports for one phone.
type ShareStatus struct {
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"` // why the last link ended, if it did
	Stats
	BlockReport // DESK-5498: what was refused since the share started
}

// Manager runs at most one link per phone, keyed by UDID.
type Manager struct {
	open func(udid string) (DeviceTransport, error)
	dns  func() netip.AddrPort
	dial DialFunc

	mu     sync.Mutex
	links  map[string]*share
	counts map[string]*blockCounts // DESK-5498: per phone, kept across re-shares until Stop
}

type share struct {
	cancel   context.CancelFunc
	link     *Link
	done     chan struct{}
	err      error // set before done closes
	stopping bool  // Stop was called; guarded by Manager.mu
}

// NewManager returns a manager that opens phones with the platform transport and relays DNS to
// the station's resolver.
func NewManager() *Manager {
	return newManager(func(udid string) (DeviceTransport, error) { return OpenTransport(udid) }, SystemDNSServer, nil)
}

func newManager(open func(string) (DeviceTransport, error), dns func() netip.AddrPort, dial DialFunc) *Manager {
	return &Manager{open: open, dns: dns, dial: dial, links: map[string]*share{}, counts: map[string]*blockCounts{}}
}

func key(udid string) string { return strings.ToUpper(strings.ReplaceAll(udid, "-", "")) }

// Start opens the phone's NCM function and starts sharing with nothing blocked.
func (m *Manager) Start(udid string) error { return m.StartBlocking(udid, nil) }

// StartBlocking opens the phone's NCM function and starts sharing, refusing what block lists
// (DESK-5498; nil blocks nothing). Starting a phone that is already shared keeps its link and
// swaps in the new list for the flows it opens from now on; a phone whose previous link ended is
// started afresh, and one being stopped is
// started again once its old link has closed (never two links on one device). The lock is held
// while the device is opened, so Status and Stop wait for that.
func (m *Manager) StartBlocking(udid string, block *BlockList) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for {
		s, ok := m.links[key(udid)]
		if !ok {
			break
		}
		select {
		case <-s.done:
		default:
			if !s.stopping {
				s.link.relay.block.Store(block)
				golog.Info("usbnet block list updated", "module", logModule, "udid", udid, "blocked_hosts", len(block.Hosts()), "quic_blocked", block.BlocksQUIC())
				return nil
			}
			m.mu.Unlock()
			<-s.done
			m.mu.Lock()
			continue
		}
		break
	}
	t, err := m.open(udid)
	if err != nil {
		return err
	}
	link, err := NewLink(t, DefaultLease(), m.dns(), m.dial)
	if err != nil {
		t.Close()
		return err
	}
	counts := m.counts[key(udid)]
	if counts == nil {
		counts = &blockCounts{}
		m.counts[key(udid)] = counts
	}
	link.relay.udid, link.relay.counts = udid, counts
	link.relay.block.Store(block)
	ctx, cancel := context.WithCancel(context.Background())
	s := &share{cancel: cancel, link: link, done: make(chan struct{})}
	m.links[key(udid)] = s
	go func() {
		s.err = link.Run(ctx)
		t.Close()
		if s.err != nil {
			golog.Info("usbnet link ended", "module", logModule, "udid", udid, "error", s.err)
		}
		close(s.done)
	}()
	golog.Info("usbnet sharing started", "module", logModule, "udid", udid, "blocked_hosts", len(block.Hosts()), "quic_blocked", block.BlocksQUIC())
	return nil
}

// Stop ends sharing for the phone and waits for its link to close; false if it was not shared.
func (m *Manager) Stop(udid string) bool {
	stopped, _ := m.StopReport(udid)
	return stopped
}

// StopReport is Stop that also returns what was refused to the phone since its share started, and
// clears that count.
func (m *Manager) StopReport(udid string) (bool, BlockReport) {
	m.mu.Lock()
	s, ok := m.links[key(udid)]
	if ok {
		s.stopping = true
	}
	m.mu.Unlock()
	if !ok {
		return false, BlockReport{Blocked: []BlockedHost{}}
	}
	s.cancel()
	<-s.done
	// The entry stays until the device is closed, so a Start meanwhile waits instead of opening it
	// twice; a newer share that replaced it is left alone.
	m.mu.Lock()
	report := BlockReport{Blocked: []BlockedHost{}}
	if m.links[key(udid)] == s {
		delete(m.links, key(udid))
		if c := m.counts[key(udid)]; c != nil {
			report = c.report()
		}
		delete(m.counts, key(udid))
	}
	m.mu.Unlock()
	return true, report
}

// Status reports the phone's link; ok is false if it was never started (or was stopped).
func (m *Manager) Status(udid string) (ShareStatus, bool) {
	m.mu.Lock()
	s, ok := m.links[key(udid)]
	m.mu.Unlock()
	if !ok {
		return ShareStatus{}, false
	}
	st := ShareStatus{Running: true, Stats: s.link.Stats(), BlockReport: BlockReport{Blocked: []BlockedHost{}}}
	m.mu.Lock()
	if c := m.counts[key(udid)]; c != nil {
		st.BlockReport = c.report()
	}
	m.mu.Unlock()
	select {
	case <-s.done:
		st.Running = false
		if s.err != nil {
			st.Error = s.err.Error()
		}
	default:
	}
	return st, true
}
