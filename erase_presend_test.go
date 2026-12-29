package main

// DESK-3471: the /erase pre-send deadline. The device calls are swapped for fakes, so these
// run without usbmuxd or a device.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios"
)

type fakeServiceConn struct{ closed int32 }

func (c *fakeServiceConn) Close() error { atomic.AddInt32(&c.closed, 1); return nil }

// withEraseSeams swaps the device calls and the timeout for one test and restores them after.
func withEraseSeams(t *testing.T, timeout time.Duration,
	resolve func(string) (ios.DeviceEntry, error),
	open func(ios.DeviceEntry) (eraseServiceConn, error),
	send func(eraseServiceConn, ios.DeviceEntry) error) {
	t.Helper()
	oldTimeout, oldResolve, oldOpen, oldSend := erasePresendTimeout, eraseResolveDevice, eraseOpenService, eraseSend
	erasePresendTimeout, eraseResolveDevice, eraseOpenService, eraseSend = timeout, resolve, open, send
	t.Cleanup(func() {
		erasePresendTimeout, eraseResolveDevice, eraseOpenService, eraseSend = oldTimeout, oldResolve, oldOpen, oldSend
	})
}

func postErase(t *testing.T, udid string) (*httptest.ResponseRecorder, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	eraseHandler(rec, httptest.NewRequest(http.MethodPost, "/erase?udid="+udid, nil))
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v (%q)", err, rec.Body.String())
	}
	return rec, body
}

func okResolve(string) (ios.DeviceEntry, error) { return ios.DeviceEntry{}, nil }

func TestEraseHappyPathSendsAndClosesTheConnection(t *testing.T) {
	conn := &fakeServiceConn{}
	sent := int32(0)
	withEraseSeams(t, time.Second, okResolve,
		func(ios.DeviceEntry) (eraseServiceConn, error) { return conn, nil },
		func(eraseServiceConn, ios.DeviceEntry) error { atomic.AddInt32(&sent, 1); return nil })

	rec, body := postErase(t, "happy")
	if rec.Code != http.StatusOK || body["ok"] != true {
		t.Fatalf("status=%d body=%v, want 200 ok", rec.Code, body)
	}
	if atomic.LoadInt32(&sent) != 1 || atomic.LoadInt32(&conn.closed) != 1 {
		t.Fatalf("sent=%d closed=%d, want 1 and 1", sent, conn.closed)
	}
}

// The DESK-3471 hang: opening the service never returns. The route must answer within the
// deadline with notSent=true and the stage it was stuck in, and must not send anything.
func TestEraseOpenServiceHangIsReportedAsNotSent(t *testing.T) {
	release := make(chan struct{})
	conn := &fakeServiceConn{}
	sent := int32(0)
	withEraseSeams(t, 50*time.Millisecond, okResolve,
		func(ios.DeviceEntry) (eraseServiceConn, error) { <-release; return conn, nil },
		func(eraseServiceConn, ios.DeviceEntry) error { atomic.AddInt32(&sent, 1); return nil })

	start := time.Now()
	rec, body := postErase(t, "hang-open")
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("route took %v; the deadline did not bound it", elapsed)
	}
	if rec.Code != http.StatusServiceUnavailable || body["notSent"] != true || body["stage"] != stageOpenService {
		t.Fatalf("status=%d body=%v, want 503 notSent=true stage=%s", rec.Code, body, stageOpenService)
	}

	// The stuck attempt finishes later: its connection is closed unused and nothing is sent.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&conn.closed) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt32(&conn.closed) != 1 {
		t.Fatal("the late connection was not closed")
	}
	if atomic.LoadInt32(&sent) != 0 {
		t.Fatal("a timed-out attempt must never send the erase")
	}
}

func TestEraseResolveDeviceHangIsReportedAsNotSent(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	withEraseSeams(t, 50*time.Millisecond,
		func(string) (ios.DeviceEntry, error) { <-release; return ios.DeviceEntry{}, nil },
		func(ios.DeviceEntry) (eraseServiceConn, error) { return &fakeServiceConn{}, nil },
		func(eraseServiceConn, ios.DeviceEntry) error { return nil })

	rec, body := postErase(t, "hang-resolve")
	if rec.Code != http.StatusServiceUnavailable || body["notSent"] != true || body["stage"] != stageResolveDevice {
		t.Fatalf("status=%d body=%v, want 503 notSent=true stage=%s", rec.Code, body, stageResolveDevice)
	}
}

// A device that cannot be found keeps its old meaning (404) and is not "notSent": PDD
// already handles it by trying its next backend. (An open-service failure is now marked
// notSent: TestEraseOpenServiceFailureIsMarkedNotSent.)
func TestEraseDeviceNotFoundKeepsItsOldStatus(t *testing.T) {
	withEraseSeams(t, time.Second,
		func(string) (ios.DeviceEntry, error) { return ios.DeviceEntry{}, errors.New("not found") },
		func(ios.DeviceEntry) (eraseServiceConn, error) { return nil, nil },
		func(eraseServiceConn, ios.DeviceEntry) error { return nil })
	rec, body := postErase(t, "missing")
	if rec.Code != http.StatusNotFound || body["notSent"] != nil {
		t.Fatalf("status=%d body=%v, want 404 without notSent", rec.Code, body)
	}
}

// DESK-5254: an open-service failure that is not the timeout fails fast, before anything is
// sent to the device. It answers 500, and marks it notSent with the stage so PDD may retry
// or fall back; without the mark PDD must assume the erase may have executed.
func TestEraseOpenServiceFailureIsMarkedNotSent(t *testing.T) {
	sent := int32(0)
	withEraseSeams(t, time.Second, okResolve,
		func(ios.DeviceEntry) (eraseServiceConn, error) { return nil, errors.New("service refused") },
		func(eraseServiceConn, ios.DeviceEntry) error { atomic.AddInt32(&sent, 1); return nil })

	rec, body := postErase(t, "open-refused")
	if rec.Code != http.StatusInternalServerError || body["notSent"] != true || body["stage"] != stageOpenService {
		t.Fatalf("status=%d body=%v, want 500 notSent=true stage=%s", rec.Code, body, stageOpenService)
	}
	// The caller matches on the bytes, so a change of spacing or field name breaks it too.
	want := `{"error":"service refused","notSent":true,"stage":"open-service"}` + "\n"
	if rec.Body.String() != want {
		t.Fatalf("body=%q, want %q", rec.Body.String(), want)
	}
	if atomic.LoadInt32(&sent) != 0 {
		t.Fatal("the erase was sent although the service never opened")
	}
}

// The command line gives the same failure as a plain one: exit 1 and nothing on stdout. Its
// notSent payload means "try again later" to the caller, which is wrong for a phone that
// refuses the service. The failure exits the process, so it runs in a child process.
func TestEraseCLIOpenServiceFailureIsAPlainFailure(t *testing.T) {
	const childEnv = "GO_IOS_ERASE_CLI_OPEN_FAILURE_CHILD"
	if os.Getenv(childEnv) == "1" {
		eraseResolveDevice = okResolve
		eraseOpenService = func(ios.DeviceEntry) (eraseServiceConn, error) { return nil, errors.New("service refused") }
		eraseSend = func(eraseServiceConn, ios.DeviceEntry) error { fmt.Print("SENT"); return nil }
		runBoundedEraseCLI("cli-open-refused", true)
		os.Exit(0) // runBoundedEraseCLI must have exited
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestEraseCLIOpenServiceFailureIsAPlainFailure$")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()

	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("err=%v, want exit status 1 (stdout %q, stderr %q)", err, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout=%q, want nothing", stdout.String())
	}
	if !strings.Contains(stderr.String(), "failed erasing") || !strings.Contains(stderr.String(), "service refused") {
		t.Fatalf("stderr=%q, want the reason", stderr.String())
	}
}

// A failure of the send itself may have executed on the device: it stays a plain 500,
// never marked notSent.
func TestEraseSendFailureIsNotMarkedNotSent(t *testing.T) {
	conn := &fakeServiceConn{}
	withEraseSeams(t, time.Second, okResolve,
		func(ios.DeviceEntry) (eraseServiceConn, error) { return conn, nil },
		func(eraseServiceConn, ios.DeviceEntry) error { return errors.New("send failed midway") })

	rec, body := postErase(t, "send-failed")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%v, want 500", rec.Code, body)
	}
	if _, marked := body["notSent"]; marked {
		t.Fatalf("body=%v, a send failure must not carry notSent", body)
	}
	if _, staged := body["stage"]; staged {
		t.Fatalf("body=%v, a send failure must not carry a stage", body)
	}
	if atomic.LoadInt32(&conn.closed) != 1 {
		t.Fatalf("closed=%d, want 1", conn.closed)
	}
}

// A device that keeps hanging must not get an unbounded pile of stuck connections: past the
// limit the route answers notSent at once without opening another one.
func TestEraseStopsOpeningConnectionsToADeviceThatKeepsHanging(t *testing.T) {
	release := make(chan struct{})
	opened := int32(0)
	withEraseSeams(t, 20*time.Millisecond, okResolve,
		func(ios.DeviceEntry) (eraseServiceConn, error) {
			atomic.AddInt32(&opened, 1)
			<-release
			return &fakeServiceConn{}, nil
		},
		func(eraseServiceConn, ios.DeviceEntry) error { return nil })

	udid := "keeps-hanging"
	for i := 0; i < maxStuckErasePresendsPerDevice; i++ {
		if rec, _ := postErase(t, udid); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("attempt %d: status=%d, want 503", i, rec.Code)
		}
	}
	rec, body := postErase(t, udid)
	if rec.Code != http.StatusServiceUnavailable || body["stage"] != "stuck-limit" {
		t.Fatalf("status=%d body=%v, want 503 stage=stuck-limit", rec.Code, body)
	}
	if got := atomic.LoadInt32(&opened); got != maxStuckErasePresendsPerDevice {
		t.Fatalf("opened %d connections, want %d", got, maxStuckErasePresendsPerDevice)
	}

	// Once the stuck attempts finish, the device is tried again.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(stuckCounter(udid)) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt32(stuckCounter(udid)) != 0 {
		t.Fatal("stuck counter did not drain after the attempts finished")
	}
}

func TestEraseRejectsNonPost(t *testing.T) {
	rec := httptest.NewRecorder()
	eraseHandler(rec, httptest.NewRequest(http.MethodGet, "/erase", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status=%d, want 405", rec.Code)
	}
}

// withEraseCLISeams captures `ios erase` stdout and its exit code instead of exiting.
func withEraseCLISeams(t *testing.T) (out *string, exitCode *int) {
	t.Helper()
	var o string
	code := -1
	oldExit, oldStdout := eraseCLIExit, eraseCLIStdout
	eraseCLIExit = func(c int) { code = c }
	eraseCLIStdout = func(s string) { o += s }
	t.Cleanup(func() { eraseCLIExit, eraseCLIStdout = oldExit, oldStdout })
	return &o, &code
}

// PDD falls back to the CLI when its server is not up, so the CLI must report the same
// "nothing was sent" verdict, for either stage, instead of hanging until PDD kills it.
func TestEraseCLIHangIsReportedAsNotSent(t *testing.T) {
	for _, stage := range []string{stageResolveDevice, stageOpenService} {
		t.Run(stage, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			resolve := okResolve
			open := func(ios.DeviceEntry) (eraseServiceConn, error) { <-release; return &fakeServiceConn{}, nil }
			if stage == stageResolveDevice {
				resolve = func(string) (ios.DeviceEntry, error) { <-release; return ios.DeviceEntry{}, nil }
			}
			sent := int32(0)
			withEraseSeams(t, 50*time.Millisecond, resolve, open,
				func(eraseServiceConn, ios.DeviceEntry) error { atomic.AddInt32(&sent, 1); return nil })
			out, code := withEraseCLISeams(t)

			runBoundedEraseCLI("cli-hang-"+stage, true)

			if *code != eraseNotSentExitCode {
				t.Fatalf("exit=%d, want %d", *code, eraseNotSentExitCode)
			}
			var body map[string]interface{}
			if err := json.Unmarshal([]byte(*out), &body); err != nil {
				t.Fatalf("stdout is not JSON: %v (%q)", err, *out)
			}
			if body["notSent"] != true || body["stage"] != stage {
				t.Fatalf("body=%v, want notSent=true stage=%s", body, stage)
			}
			if atomic.LoadInt32(&sent) != 0 {
				t.Fatal("erase was sent after the pre-send deadline")
			}
		})
	}
}

func TestEraseCLIHappyPathSendsAndPrintsOk(t *testing.T) {
	conn := &fakeServiceConn{}
	withEraseSeams(t, time.Second, okResolve,
		func(ios.DeviceEntry) (eraseServiceConn, error) { return conn, nil },
		func(eraseServiceConn, ios.DeviceEntry) error { return nil })
	out, code := withEraseCLISeams(t)

	runBoundedEraseCLI("cli-happy", true)

	if *code != -1 || *out != `"ok"` {
		t.Fatalf("exit=%d out=%q, want no exit and \"ok\"", *code, *out)
	}
	if atomic.LoadInt32(&conn.closed) != 1 {
		t.Fatalf("closed=%d, want 1", conn.closed)
	}
}

func TestOnlyPlainErasesTakeTheBoundedCLI(t *testing.T) {
	cases := []struct {
		args map[string]interface{}
		want bool
	}{
		{map[string]interface{}{"erase": true, "--udid": "x"}, true},
		{map[string]interface{}{"erase": true, "--address": nil, "--rsd-port": nil}, true},
		{map[string]interface{}{"erase": true, "--address": "fd00::1", "--rsd-port": "1234"}, false},
		{map[string]interface{}{"erase": false}, false},
		{map[string]interface{}{"reboot": true}, false},
	}
	for _, c := range cases {
		if got := usesBoundedEraseCLI(c.args); got != c.want {
			t.Errorf("usesBoundedEraseCLI(%v)=%v, want %v", c.args, got, c.want)
		}
	}
}
