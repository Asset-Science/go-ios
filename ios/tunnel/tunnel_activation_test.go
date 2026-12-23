package tunnel

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios"
	plist "howett.net/plist"
)

// fakeUsbmuxd plays usbmuxd and the phones behind it, so the real lockdown and
// service code runs against it.
type fakeUsbmuxd struct {
	mu     sync.Mutex
	phones map[int]*fakeMuxPhone
	open   map[net.Conn]bool
}

type fakeMuxPhone struct {
	id   int
	udid string
	// refusal is the lockdown error answered to StartService; empty accepts.
	refusal string
	// silentAt names the request that never gets an answer.
	silentAt string
	tries    int
}

const fakeServicePort = 1234

func startFakeUsbmuxd(t *testing.T, phones ...*fakeMuxPhone) *fakeUsbmuxd {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	f := &fakeUsbmuxd{phones: map[int]*fakeMuxPhone{}, open: map[net.Conn]bool{}}
	for _, p := range phones {
		f.phones[p.id] = p
	}
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "tcp://"+l.Addr().String())
	t.Cleanup(func() {
		l.Close()
		f.hangUp()
	})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.open[c] = true
			f.mu.Unlock()
			go func() {
				defer func() {
					c.Close()
					f.mu.Lock()
					delete(f.open, c)
					f.mu.Unlock()
				}()
				f.serve(c)
			}()
		}
	}()
	return f
}

func (f *fakeUsbmuxd) hangUp() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c := range f.open {
		c.Close()
	}
}

func (f *fakeUsbmuxd) openConnections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.open)
}

func (f *fakeUsbmuxd) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeUsbmuxd) triesOf(p *fakeMuxPhone) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return p.tries
}

// silent reports whether the phone ignores this request; if so it then waits
// for the other side to give up.
func (f *fakeUsbmuxd) silent(c net.Conn, p *fakeMuxPhone, request string) bool {
	f.mu.Lock()
	silent := p != nil && p.silentAt == request
	f.mu.Unlock()
	if silent {
		_, _ = io.Copy(io.Discard, c)
	}
	return silent
}

func (f *fakeUsbmuxd) byUdid(udid string) *fakeMuxPhone {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.phones {
		if p.udid == udid {
			return p
		}
	}
	return nil
}

func (f *fakeUsbmuxd) serve(c net.Conn) {
	for {
		var header ios.UsbMuxHeader
		if binary.Read(c, binary.LittleEndian, &header) != nil {
			return
		}
		payload := make([]byte, header.Length-16)
		if _, err := io.ReadFull(c, payload); err != nil {
			return
		}
		var msg struct {
			MessageType  string
			PairRecordID string
			DeviceID     int
			PortNumber   uint16
		}
		if _, err := plist.Unmarshal(payload, &msg); err != nil {
			return
		}
		reply := func(v interface{}) bool {
			body := ios.ToPlistBytes(v)
			var out bytes.Buffer
			_ = binary.Write(&out, binary.LittleEndian, ios.UsbMuxHeader{Length: uint32(16 + len(body)), Version: 1, Request: 8, Tag: header.Tag})
			out.Write(body)
			_, err := c.Write(out.Bytes())
			return err == nil
		}
		switch msg.MessageType {
		case "ReadPairRecord":
			if f.silent(c, f.byUdid(msg.PairRecordID), "ReadPairRecord") {
				return
			}
			record := ios.ToPlistBytes(ios.PairRecord{HostID: "host", SystemBUID: "buid"})
			if !reply(map[string]interface{}{"PairRecordData": record}) {
				return
			}
		case "Connect":
			f.mu.Lock()
			p := f.phones[msg.DeviceID]
			f.mu.Unlock()
			toService := msg.PortNumber != uint16(ios.Lockdownport)
			if toService && f.silent(c, p, "ConnectService") {
				return
			}
			if !reply(map[string]interface{}{"MessageType": "Result", "Number": 0}) {
				return
			}
			if toService {
				f.serveTunnel(c)
			} else {
				f.serveLockdown(c, p)
			}
			return
		default:
			return
		}
	}
}

func (f *fakeUsbmuxd) serveLockdown(c net.Conn, p *fakeMuxPhone) {
	codec := ios.NewPlistCodec()
	for {
		payload, err := codec.Decode(c)
		if err != nil {
			return
		}
		var msg struct{ Request string }
		if _, err := plist.Unmarshal(payload, &msg); err != nil {
			return
		}
		if f.silent(c, p, msg.Request) {
			return
		}
		reply := map[string]interface{}{"Request": msg.Request}
		switch msg.Request {
		case "StartSession":
			reply["SessionID"] = "session"
		case "GetValue":
			reply["Value"] = "18.7.12"
		case "StartService":
			f.mu.Lock()
			p.tries++
			refusal := p.refusal
			f.mu.Unlock()
			if refusal != "" {
				reply["Error"] = refusal
			} else {
				reply["Port"] = fakeServicePort
			}
		}
		body, err := codec.Encode(reply)
		if err != nil {
			return
		}
		if _, err := c.Write(body); err != nil {
			return
		}
	}
}

func (f *fakeUsbmuxd) serveTunnel(c net.Conn) {
	if readHandshakeRequest(c) != nil {
		return
	}
	if _, err := c.Write(handshakeReply()); err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, c)
}

// muxTestManager is a manager running the real start code for the fake phones.
func muxTestManager(t *testing.T, phones ...*fakeMuxPhone) *TunnelManager {
	t.Helper()
	free, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()

	var entries []ios.DeviceEntry
	for _, p := range phones {
		e := devEntry(p.udid, "USB")
		e.DeviceID = p.id
		entries = append(entries, e)
	}
	tm := leakTestManager(entries...)
	tm.ts = manualPairingTunnelStart{}
	tm.userspaceTUN = true
	tm.basePort = port - 1
	tm.portOffset = 1
	t.Cleanup(func() { _ = tm.Close() })
	return tm
}

// age makes every failed try look d older.
func age(tm *TunnelManager, d time.Duration) {
	tm.mux.Lock()
	defer tm.mux.Unlock()
	for udid, f := range tm.failedDevices {
		f.lastAttempt = f.lastAttempt.Add(-d)
		tm.failedDevices[udid] = f
	}
}

func hasTunnel(t *testing.T, tm *TunnelManager, udid string) bool {
	t.Helper()
	tun, err := tm.FindTunnel(udid)
	if err != nil {
		t.Fatalf("FindTunnel: %v", err)
	}
	return tun.Udid == udid
}

// refuseFor runs passes during which the phone keeps refusing, each one long
// enough after the last for any wait to be over.
func refuseFor(t *testing.T, tm *TunnelManager, passes int) {
	t.Helper()
	for i := 0; i < passes; i++ {
		update(t, tm)
		age(tm, time.Hour)
	}
	update(t, tm)
}

func TestActivatedPhoneGetsItsTunnelWithinTheShortWait(t *testing.T) {
	captureLogs(t)
	phone := &fakeMuxPhone{id: 1, udid: "xr", refusal: "ServiceProhibited"}
	mux := startFakeUsbmuxd(t, phone)
	tm := muxTestManager(t, phone)
	refuseFor(t, tm, 5)
	tries := mux.triesOf(phone)

	// Steady, not every pass of the one-second loop.
	age(tm, 9*time.Second)
	update(t, tm)
	if got := mux.triesOf(phone); got != tries {
		t.Fatalf("tried again %d times only 9s after the last refusal, want to wait 10s", got-tries)
	}

	mux.set(func() { phone.refusal = "" })
	age(tm, time.Second)
	update(t, tm)
	if !hasTunnel(t, tm, "xr") {
		t.Fatal("no tunnel 10s after activation: the next try is still waiting out the growing wait")
	}
}

func TestAnotherErrorAfterRefusalsStartsTheGrowingWaitAgain(t *testing.T) {
	captureLogs(t)
	phone := &fakeMuxPhone{id: 1, udid: "xr", refusal: "ServiceProhibited"}
	mux := startFakeUsbmuxd(t, phone)
	tm := muxTestManager(t, phone)
	refuseFor(t, tm, 5)

	mux.set(func() { phone.refusal = "PasswordProtected" })
	age(tm, time.Hour)
	update(t, tm)
	tries := mux.triesOf(phone)

	age(tm, 29*time.Second)
	update(t, tm)
	if got := mux.triesOf(phone); got != tries {
		t.Fatalf("another error still uses the short wait: tried %d times within 29s", got-tries)
	}
	age(tm, time.Second)
	update(t, tm)
	if got := mux.triesOf(phone); got != tries+1 {
		t.Fatal("the growing wait did not start from its beginning: not tried 30s after the first other error")
	}
}

// A reboot that the busy manager never saw still starts clean: no wait and no
// quiet log carried over from the old connection.
func TestNewConnectionDoesNotInheritTheWait(t *testing.T) {
	for _, refusal := range []string{"PasswordProtected", "ServiceProhibited"} {
		t.Run(refusal, func(t *testing.T) {
			logs := captureLogs(t)
			phone := &fakeMuxPhone{id: 1, udid: "xr", refusal: refusal}
			mux := startFakeUsbmuxd(t, phone)
			tm := muxTestManager(t, phone)
			refuseFor(t, tm, 5)
			tries := mux.triesOf(phone)
			warned := len(logs.lines("WARN", "failed to start tunnel"))

			mux.set(func() {
				phone.id = 2
				mux.phones = map[int]*fakeMuxPhone{2: phone}
			})
			again := devEntry("xr", "USB")
			again.DeviceID = 2
			tm.dl = stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{again}}}
			update(t, tm)

			if got := mux.triesOf(phone); got != tries+1 {
				t.Fatal("the new connection was not tried at once: it waits out the old connection's failures")
			}
			if got := len(logs.lines("WARN", "failed to start tunnel")); got != warned+1 {
				t.Fatalf("the first refusal of the new connection was not logged (%d WARN lines, want %d)", got, warned+1)
			}
		})
	}
}

// usbmux lists a phone with Wi-Fi sync twice, under one udid and two ids.
func TestWiFiEntryDoesNotEndTheUSBWait(t *testing.T) {
	usb := ios.DeviceEntry{DeviceID: 1, Properties: ios.DeviceProperties{SerialNumber: "xr", ConnectionType: "USB"}}
	wifi := ios.DeviceEntry{DeviceID: 2, Properties: ios.DeviceProperties{SerialNumber: "xr", ConnectionType: "Network"}}
	for name, entries := range map[string][]ios.DeviceEntry{"USB first": {usb, wifi}, "Wi-Fi first": {wifi, usb}} {
		t.Run(name, func(t *testing.T) {
			captureLogs(t)
			phone := &fakeMuxPhone{id: 1, udid: "xr", refusal: "PasswordProtected"}
			mux := startFakeUsbmuxd(t, phone)
			tm := muxTestManager(t, phone)
			tm.dl = stubDeviceLister{list: ios.DeviceList{DeviceList: entries}}

			for i := 0; i < 5; i++ {
				update(t, tm)
			}

			if got := mux.triesOf(phone); got != 1 {
				t.Fatalf("tried %d times in 5 passes, want 1: the Wi-Fi entry ends the USB wait", got)
			}
		})
	}
}

func TestRepeatedRefusalIsLoggedOnce(t *testing.T) {
	logs := captureLogs(t)
	phone := &fakeMuxPhone{id: 1, udid: "xr", refusal: "ServiceProhibited"}
	startFakeUsbmuxd(t, phone)
	tm := muxTestManager(t, phone)
	refuseFor(t, tm, 5)

	if lines := logs.lines("WARN", "failed to start tunnel"); len(lines) != 1 {
		t.Fatalf("a phone waiting for activation was logged %d times, want 1", len(lines))
	}
	if lines := logs.lines("INFO", `msg="start tunnel"`); len(lines) != 1 {
		t.Fatalf("%d start lines for a phone waiting for activation, want 1", len(lines))
	}
}

// Every try takes a new listener port, so frequent tries must not run past the
// last port there is.
func TestPortsDoNotRunOutAfterManyTries(t *testing.T) {
	logs := captureLogs(t)
	phone := &fakeMuxPhone{id: 1, udid: "xr", refusal: "ServiceProhibited"}
	mux := startFakeUsbmuxd(t, phone)
	tm := muxTestManager(t, phone)
	tm.portOffset = 65535 - tm.basePort
	refuseFor(t, tm, 2)

	mux.set(func() { phone.refusal = "" })
	age(tm, time.Hour)
	update(t, tm)

	if !hasTunnel(t, tm, "xr") {
		t.Fatalf("no tunnel once the port numbers passed 65535, log:\n%s", logs.String())
	}
}

// After the last port the numbers start over, where earlier tunnels still listen.
func TestStartingOverSkipsAPortInUse(t *testing.T) {
	captureLogs(t)
	first := &fakeMuxPhone{id: 1, udid: "first"}
	second := &fakeMuxPhone{id: 2, udid: "second"}
	startFakeUsbmuxd(t, first, second)
	tm := muxTestManager(t, first, second)
	tm.dl = stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{{DeviceID: 1, Properties: ios.DeviceProperties{SerialNumber: "first"}}}}}
	update(t, tm)

	tm.dl = stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{
		{DeviceID: 1, Properties: ios.DeviceProperties{SerialNumber: "first"}},
		{DeviceID: 2, Properties: ios.DeviceProperties{SerialNumber: "second"}},
	}}}
	tm.portOffset = 65535 - tm.basePort + 1
	update(t, tm)

	if !hasTunnel(t, tm, "second") {
		t.Fatal("no tunnel for the second phone: it was given the port the first one is using")
	}
}

func TestHungPhoneDoesNotHoldUpTheOthers(t *testing.T) {
	for _, stage := range []string{"ReadPairRecord", "StartSession", "GetValue", "StartService", "ConnectService"} {
		t.Run(stage, func(t *testing.T) {
			old := tunnelReplyTimeout
			tunnelReplyTimeout = 200 * time.Millisecond
			t.Cleanup(func() { tunnelReplyTimeout = old })
			captureLogs(t)

			hung := &fakeMuxPhone{id: 1, udid: "hung", silentAt: stage}
			healthy := &fakeMuxPhone{id: 2, udid: "healthy"}
			mux := startFakeUsbmuxd(t, hung, healthy)
			tm := muxTestManager(t, hung, healthy)

			done := make(chan struct{})
			go func() {
				defer close(done)
				update(t, tm)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				mux.hangUp()
				<-done
				t.Fatalf("a phone silent at %s held up the others for over 3s", stage)
			}

			if !hasTunnel(t, tm, "healthy") || hasTunnel(t, tm, "hung") {
				t.Fatalf("want a tunnel for the healthy phone only, have %v", tm.tunnels)
			}
			// Only the healthy tunnel's service connection stays.
			waitFor(t, "the hung phone's connections to be closed", func() bool {
				return mux.openConnections() == 1
			})
		})
	}
}

// The limit is on setting the tunnel up, not on the tunnel.
func TestTimeLimitsDoNotCutAGoodTunnel(t *testing.T) {
	old := tunnelReplyTimeout
	tunnelReplyTimeout = 200 * time.Millisecond
	t.Cleanup(func() { tunnelReplyTimeout = old })
	logs := captureLogs(t)

	phone := &fakeMuxPhone{id: 1, udid: "good"}
	startFakeUsbmuxd(t, phone)
	tm := muxTestManager(t, phone)
	update(t, tm)
	time.Sleep(3 * tunnelReplyTimeout)

	if !hasTunnel(t, tm, "good") || strings.Contains(logs.String(), "data plane stopped") {
		t.Fatalf("the tunnel was cut by a setup time limit, log:\n%s", logs.String())
	}
}

func TestRefusedTriesLeaveNoConnectionOpen(t *testing.T) {
	captureLogs(t)
	phone := &fakeMuxPhone{id: 1, udid: "xr", refusal: "ServiceProhibited"}
	mux := startFakeUsbmuxd(t, phone)
	tm := muxTestManager(t, phone)
	refuseFor(t, tm, 20)

	waitFor(t, "every connection of the refused tries to be closed", func() bool {
		return mux.openConnections() == 0
	})
}
