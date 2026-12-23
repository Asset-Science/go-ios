package tunnel

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Masterminds/semver"
	"github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/golog"
)

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// lines returns the log lines of one level that contain substr.
func (l *logBuffer) lines(level, substr string) []string {
	var out []string
	for _, line := range strings.Split(l.String(), "\n") {
		if strings.Contains(line, "level="+level) && strings.Contains(line, substr) {
			out = append(out, line)
		}
	}
	return out
}

func captureLogs(t *testing.T) *logBuffer {
	t.Helper()
	logs := &logBuffer{}
	golog.SetLogger(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { golog.SetLogger(nil) })
	return logs
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func readHandshakeRequest(c net.Conn) error {
	header := make([]byte, len("CDTunnel")+2)
	if _, err := io.ReadFull(c, header); err != nil {
		return err
	}
	_, err := io.ReadFull(c, make([]byte, header[len(header)-1]))
	return err
}

func handshakeReply() []byte {
	params := tunnelParameters{ServerAddress: "fd00::1", ServerRSDPort: 1234}
	params.ClientParameters.Address = "fd00::2"
	params.ClientParameters.Mtu = 1280
	body, err := json.Marshal(params)
	if err != nil {
		panic(err)
	}
	return append([]byte{'C', 'D', 'T', 'u', 'n', 'n', 'e', 'l', 0, byte(len(body))}, body...)
}

// fakePhone answers the tunnel handshake and then swallows whatever the tunnel
// sends. Closing it is what an unplugged, rebooted or erased phone looks like.
func fakePhone(t *testing.T) (toTunnel net.Conn, phone net.Conn) {
	t.Helper()
	toTunnel, phone = net.Pipe()
	t.Cleanup(func() { phone.Close() })
	go func() {
		if readHandshakeRequest(phone) != nil {
			return
		}
		if _, err := phone.Write(handshakeReply()); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, phone)
	}()
	return toTunnel, phone
}

type starterFunc func(ctx context.Context, device ios.DeviceEntry) (Tunnel, error)

func (f starterFunc) StartTunnel(ctx context.Context, device ios.DeviceEntry, _ PairRecordManager, _ *semver.Version, _ bool) (Tunnel, error) {
	return f(ctx, device)
}

func TestNormalDisconnectIsNotAnError(t *testing.T) {
	logs := captureLogs(t)
	toTunnel, phone := fakePhone(t)
	lister := &stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{devEntry("gone", "USB")}}}
	tm := retryTestManager("18.0.0", starterFunc(func(ctx context.Context, d ios.DeviceEntry) (Tunnel, error) {
		return connectToUserspaceTunnelLockdown(ctx, d, toTunnel, 0)
	}), lister)
	update(t, tm)
	if len(tm.tunnels) != 1 {
		t.Fatalf("setup: want one tunnel, have %v", tm.tunnels)
	}

	phone.Close()
	waitFor(t, "the tunnel to notice the closed connection", func() bool {
		return strings.Contains(logs.String(), "data plane stopped")
	})
	// usbmux drops the phone from the list a moment later.
	lister.list = ios.DeviceList{}
	update(t, tm)

	if errs := logs.lines("ERROR", ""); len(errs) != 0 {
		t.Fatalf("a normal disconnect was logged as ERROR:\n%s", strings.Join(errs, "\n"))
	}
	if len(logs.lines("INFO", "device disconnected")) != 1 {
		t.Fatalf("want one INFO line saying the device disconnected, log:\n%s", logs.String())
	}
	if len(tm.tunnels) != 0 {
		t.Fatalf("tunnel of the disconnected device is still listed: %v", tm.tunnels)
	}
}

func TestUnexpectedStopStaysAnErrorAndIsRebuilt(t *testing.T) {
	logs := captureLogs(t)
	var phones []net.Conn
	lister := &stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{devEntry("stays", "USB")}}}
	tm := retryTestManager("18.0.0", starterFunc(func(ctx context.Context, d ios.DeviceEntry) (Tunnel, error) {
		toTunnel, phone := fakePhone(t)
		phones = append(phones, phone)
		return connectToUserspaceTunnelLockdown(ctx, d, toTunnel, 0)
	}), lister)
	t.Cleanup(func() { _ = tm.Close() })
	update(t, tm)

	phones[0].Close()
	waitFor(t, "the tunnel to be reported dead", func() bool {
		tunnels, _ := tm.ListTunnels()
		return len(tunnels) == 0
	})

	// The device may only be slow to leave the list: no verdict yet.
	update(t, tm)
	if errs := logs.lines("ERROR", ""); len(errs) != 0 || len(phones) != 1 {
		t.Fatalf("judged before the grace period: %d starts, errors: %v", len(phones), errs)
	}

	death := tm.tunnels["stays"].death
	death.mu.Lock()
	death.at = death.at.Add(-deadTunnelGrace)
	death.mu.Unlock()
	update(t, tm)

	if errs := logs.lines("ERROR", "stopped unexpectedly"); len(errs) != 1 {
		t.Fatalf("want one ERROR for a tunnel that died under a connected device, log:\n%s", logs.String())
	}
	if tunnels, _ := tm.ListTunnels(); len(phones) != 2 || len(tunnels) != 1 {
		t.Fatalf("dead tunnel not rebuilt: %d starts, tunnels %v", len(phones), tunnels)
	}
}

// A device that rebooted while the manager was busy is listed again under the
// same udid, as a new usbmux connection.
func TestDeviceBackAsANewConnectionIsNotAnError(t *testing.T) {
	logs := captureLogs(t)
	var phones []net.Conn
	entry := devEntry("rebooted", "USB")
	entry.DeviceID = 1
	lister := &stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{entry}}}
	tm := retryTestManager("18.0.0", starterFunc(func(ctx context.Context, d ios.DeviceEntry) (Tunnel, error) {
		toTunnel, phone := fakePhone(t)
		phones = append(phones, phone)
		return connectToUserspaceTunnelLockdown(ctx, d, toTunnel, 0)
	}), lister)
	t.Cleanup(func() { _ = tm.Close() })
	update(t, tm)

	phones[0].Close()
	waitFor(t, "the tunnel to be reported dead", func() bool {
		tunnels, _ := tm.ListTunnels()
		return len(tunnels) == 0
	})
	entry.DeviceID = 2
	lister.list = ios.DeviceList{DeviceList: []ios.DeviceEntry{entry}}
	update(t, tm)

	if errs := logs.lines("ERROR", ""); len(errs) != 0 {
		t.Fatalf("a reboot was logged as ERROR: %v", errs)
	}
	if tunnels, _ := tm.ListTunnels(); len(phones) != 2 || len(tunnels) != 1 {
		t.Fatalf("no new tunnel for the new connection: %d starts, tunnels %v", len(phones), tunnels)
	}
}

// A host process is usually connected through the tunnel when the phone goes.
func TestDisconnectWithAnOpenConnectionIsNotAnError(t *testing.T) {
	t.Run("the connection to the phone ends", func(t *testing.T) {
		endWithOpenConnection(t, func(_ Tunnel, phone net.Conn) { phone.Close() })
	})
	// The manager, a DELETE or a shutdown closes the tunnel first.
	t.Run("the tunnel is closed", func(t *testing.T) {
		endWithOpenConnection(t, func(tun Tunnel, _ net.Conn) { _ = tun.Close() })
	})
}

func endWithOpenConnection(t *testing.T, end func(Tunnel, net.Conn)) {
	logs := captureLogs(t)
	toTunnel, phone := net.Pipe()
	t.Cleanup(func() { phone.Close() })
	connecting := make(chan struct{})
	go func() {
		if readHandshakeRequest(phone) != nil {
			return
		}
		if _, err := phone.Write(handshakeReply()); err != nil {
			return
		}
		packet := make([]byte, 2000)
		var once sync.Once
		for {
			n, err := phone.Read(packet)
			if err != nil {
				return
			}
			// The IPv6 next header of the client's connection attempt is TCP.
			if n > 6 && packet[6] == 6 {
				once.Do(func() { close(connecting) })
			}
		}
	}()

	free, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()

	tun, err := connectToUserspaceTunnelLockdown(context.Background(), devEntry("busy", "USB"), toTunnel, port)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = tun.Close() })
	client, err := net.Dial("tcp", net.JoinHostPort("localhost", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	preamble := make([]byte, 20)
	copy(preamble, net.ParseIP("fd00::1"))
	binary.LittleEndian.PutUint32(preamble[16:], 1234)
	if _, err := client.Write(preamble); err != nil {
		t.Fatalf("Write preamble: %v", err)
	}
	select {
	case <-connecting:
	case <-time.After(2 * time.Second):
		t.Fatal("setup: the client's connection never reached the phone")
	}

	end(tun, phone)
	waitFor(t, "the client's connection to end", func() bool {
		return strings.Contains(logs.String(), "userspace tunnel connection")
	})

	if errs := logs.lines("ERROR", ""); len(errs) != 0 {
		t.Fatalf("a disconnect with an open connection was logged as ERROR:\n%s", strings.Join(errs, "\n"))
	}
}

func TestSilentPhoneDoesNotStallTheOthers(t *testing.T) {
	old := tunnelReplyTimeout
	tunnelReplyTimeout = 200 * time.Millisecond
	t.Cleanup(func() { tunnelReplyTimeout = old })
	captureLogs(t)

	silentToTunnel, silent := net.Pipe()
	t.Cleanup(func() { silent.Close() })
	lateWrite := make(chan error, 1)
	release := make(chan struct{})
	go func() {
		if err := readHandshakeRequest(silent); err != nil {
			lateWrite <- err
			return
		}
		// Reply only after the manager has moved on.
		<-release
		_, err := silent.Write(handshakeReply())
		lateWrite <- err
	}()
	healthyToTunnel, _ := fakePhone(t)

	lister := &stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{devEntry("silent", "USB"), devEntry("healthy", "USB")}}}
	tm := retryTestManager("18.0.0", starterFunc(func(ctx context.Context, d ios.DeviceEntry) (Tunnel, error) {
		conn := healthyToTunnel
		if d.Properties.SerialNumber == "silent" {
			conn = silentToTunnel
		}
		return connectToUserspaceTunnelLockdown(ctx, d, conn, 0)
	}), lister)
	t.Cleanup(func() { _ = tm.Close() })

	done := make(chan error, 1)
	go func() { done <- tm.UpdateTunnels(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("UpdateTunnels: %v", err)
		}
	case <-time.After(2 * time.Second):
		silent.Close()
		<-done
		t.Fatal("no time limit on the tunnel reply: a silent phone stalled the others for over 2s")
	}

	// Outlive the limit: it must not close a tunnel whose reply was in time.
	time.Sleep(2 * tunnelReplyTimeout)
	tunnels, _ := tm.ListTunnels()
	if len(tunnels) != 1 || tunnels[0].Udid != "healthy" {
		t.Fatalf("want only the healthy phone's tunnel, have %+v", tunnels)
	}
	close(release)
	if err := <-lateWrite; err == nil {
		t.Fatal("the connection of the timed-out phone was left open: its late reply was accepted")
	}
}
