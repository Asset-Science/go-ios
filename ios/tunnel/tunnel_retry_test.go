package tunnel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Masterminds/semver"
	"github.com/danielpaulus/go-ios/ios"
)

// countingStarter counts the attempts that reach the real StartTunnel logic (or
// returns err without touching a device when err is set).
type countingStarter struct {
	calls *int
	err   error
}

func (c countingStarter) StartTunnel(ctx context.Context, device ios.DeviceEntry, p PairRecordManager, version *semver.Version, userspaceTUN bool) (Tunnel, error) {
	*c.calls++
	if c.err != nil {
		return Tunnel{}, c.err
	}
	return manualPairingTunnelStart{}.StartTunnel(ctx, device, p, version, userspaceTUN)
}

func retryTestManager(version string, starter tunnelStarter, lister deviceLister) *TunnelManager {
	tm := leakTestManager()
	tm.dl = lister
	tm.ts = starter
	tm.productVersion = func(ios.DeviceEntry) (*semver.Version, error) {
		return semver.NewVersion(version)
	}
	return tm
}

// elapseBackoff makes every backoff window of a failed device expire.
func elapseBackoff(tm *TunnelManager) {
	tm.mux.Lock()
	defer tm.mux.Unlock()
	for udid, f := range tm.failedDevices {
		f.lastAttempt = time.Now().Add(-time.Hour)
		tm.failedDevices[udid] = f
	}
}

func update(t *testing.T, tm *TunnelManager) {
	t.Helper()
	if err := tm.UpdateTunnels(context.Background()); err != nil {
		t.Fatalf("UpdateTunnels: %v", err)
	}
}

func TestDeviceBelowIOS17IsNotTriedAgainUntilReplugged(t *testing.T) {
	calls := 0
	lister := &stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{devEntry("ios16", "USB")}}}
	tm := retryTestManager("16.7.16", countingStarter{calls: &calls}, lister)

	for i := 0; i < 5; i++ {
		update(t, tm)
		elapseBackoff(tm)
	}
	if calls != 1 {
		t.Fatalf("iOS 16 device was tried %d times on one connection, want 1", calls)
	}

	connected := lister.list
	lister.list = ios.DeviceList{}
	update(t, tm)
	lister.list = connected
	update(t, tm)
	if calls != 2 {
		t.Fatalf("replugged iOS 16 device: %d attempts in total, want 2 (the unsupported mark must go on disconnect)", calls)
	}
}

// A replug that happens while the manager is busy never shows up as a missing
// device, only as a new usbmux connection.
func TestUnsupportedMarkEndsWithTheConnection(t *testing.T) {
	calls := 0
	entry := devEntry("ios16", "USB")
	entry.DeviceID = 1
	lister := &stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{entry}}}
	tm := retryTestManager("16.7.16", countingStarter{calls: &calls}, lister)

	update(t, tm)
	entry.DeviceID = 2
	lister.list = ios.DeviceList{DeviceList: []ios.DeviceEntry{entry}}
	update(t, tm)

	if calls != 2 {
		t.Fatalf("new connection of the same device: %d attempts in total, want 2", calls)
	}
}

// ServiceProhibited is what iOS 18 answers until the device is activated, so it
// must never be remembered.
func TestServiceProhibitedIsTriedAgain(t *testing.T) {
	calls := 0
	lister := &stubDeviceLister{list: ios.DeviceList{DeviceList: []ios.DeviceEntry{devEntry("ios18", "USB")}}}
	prohibited := errors.New("Could not start service:" + coreDeviceProxy + " with reason:'ServiceProhibited'. Have you mounted the Developer Image?")
	tm := retryTestManager("18.7.12", countingStarter{calls: &calls, err: prohibited}, lister)

	for i := 0; i < 3; i++ {
		update(t, tm)
		elapseBackoff(tm)
	}
	if calls != 3 {
		t.Fatalf("ServiceProhibited device was tried %d times over 3 elapsed backoffs, want 3", calls)
	}
}
