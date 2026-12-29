package main

// DESK-2615: `ios server` — a single long-lived go-ios instance that exposes the
// device operations PDD needs over a small stdlib net/http REST API, instead of
// the app spawning a fresh `ios <cmd>` subprocess per call. One process, one
// usbmux/lockdown context, no per-call cold start.
//
// Deliberately stdlib-only (no gin/router dep): the heavier restapi/ module is a
// separate go module aimed at WDA automation; this server lives in the main
// binary so there is exactly one `ios` executable to ship.
//
// Devices are selected with a `udid` query parameter; an empty/absent udid uses
// the single attached device (ios.GetDevice("")). Every response is JSON:
// success returns the payload, failure returns {"error": "..."} with HTTP 4xx/5xx.

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/diagnostics"
	"github.com/danielpaulus/go-ios/ios/installationproxy"
	"github.com/danielpaulus/go-ios/ios/mcinstall"
	"github.com/danielpaulus/go-ios/ios/mobileactivation"
	"github.com/danielpaulus/go-ios/ios/usbnet"
	"github.com/danielpaulus/go-ios/ios/zipconduit"
	log "github.com/sirupsen/logrus"
)

// runServer starts the REST daemon and blocks until the process is killed.
// When parentPid > 0, a watchdog exits the process as soon as that parent
// process is gone, so the server never outlives the app that launched it
// (covers crash/kill, not just a clean shutdown request).
func runServer(address string, parentPid int) {
	if address == "" {
		address = "127.0.0.1:8080"
	}

	if parentPid > 0 {
		go func() {
			for {
				time.Sleep(2 * time.Second)
				if !processAlive(parentPid) {
					log.WithField("parentPid", parentPid).Info("parent process gone; shutting down go-ios server")
					os.Exit(0)
				}
			}
		}()
	}

	srv := &http.Server{
		Addr:              address,
		Handler:           newServerHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.WithFields(log.Fields{"address": address}).Info("go-ios server listening")
	if err := srv.ListenAndServe(); err != nil {
		log.WithError(err).Fatal("go-ios server failed")
	}
}

// newServeMux wires every REST route. It is separated from runServer so the
// routing (method checks, JSON shape, device-independent endpoints like
// /health) is exercisable from tests without binding a socket.
func newServeMux() *http.ServeMux {
	mux := http.NewServeMux()

	// --- liveness ---
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "version": GetVersionFallback()})
	})

	// --- device discovery (no udid required) ---
	mux.HandleFunc("/list", func(w http.ResponseWriter, r *http.Request) {
		list, err := ios.ListDevices()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		udids := make([]string, 0, len(list.DeviceList))
		for _, d := range list.DeviceList {
			udids = append(udids, d.Properties.SerialNumber)
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"deviceList": udids})
	})

	// --- read-only device queries ---
	mux.HandleFunc("/info", deviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		values, err := ios.GetValues(d)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, values.Value)
	}))

	mux.HandleFunc("/pair/check", deviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		paired, err := ios.IsPaired(d)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"Paired": paired})
	}))

	mux.HandleFunc("/apps", deviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		svc, err := installationproxy.New(d)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		defer svc.Close()
		var apps []installationproxy.AppInfo
		if r.URL.Query().Get("all") == "true" {
			apps, err = svc.BrowseAllApps()
		} else {
			apps, err = svc.BrowseUserApps()
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, apps)
	}))

	mux.HandleFunc("/profiles", deviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		conn, err := mcinstall.New(d)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		profiles, err := conn.HandleList()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, profiles)
	}))

	mux.HandleFunc("/batterycheck", deviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		battery, err := ios.GetBatteryDiagnostics(d)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, battery)
	}))

	// --- device actions (POST) ---
	mux.HandleFunc("/reboot", postDeviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		if err := diagnostics.Reboot(d); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeOK(w)
	}))

	mux.HandleFunc("/install", postDeviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		path := r.URL.Query().Get("path")
		if path == "" {
			writeErr(w, http.StatusBadRequest, errBadRequest("missing 'path' (ipa or .app folder)"))
			return
		}
		conn, err := zipconduit.New(d)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if err := conn.SendFile(path); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeOK(w)
	}))

	mux.HandleFunc("/uninstall", postDeviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		bundleID := r.URL.Query().Get("bundleId")
		if bundleID == "" {
			writeErr(w, http.StatusBadRequest, errBadRequest("missing 'bundleId'"))
			return
		}
		svc, err := installationproxy.New(d)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		defer svc.Close()
		if err := svc.Uninstall(bundleID); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeOK(w)
	}))

	mux.HandleFunc("/activate", postDeviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		if err := mobileactivation.Activate(d); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeOK(w)
	}))

	// DESK-3471: the connect phase before anything is sent is bounded; see erase_presend.go.
	mux.HandleFunc("/erase", eraseHandler)

	// prepare (supervised cloud-config + skip-setup). chooseLocationServices is
	// implicit in the skip list; pass certfile (DER or p12) + orgname to supervise.
	mux.HandleFunc("/prepare", postDeviceHandler(func(w http.ResponseWriter, r *http.Request, d ios.DeviceEntry) {
		q := r.URL.Query()
		// chooseLocation=true shows the Location pane (skip everything else);
		// otherwise skip every setup pane. Mirrors the PDD cfgutil behavior.
		skip := prepareSkipOptions(q.Get("chooseLocation") == "true")
		var certBytes []byte
		certfile := q.Get("certfile")
		orgname := q.Get("orgname")
		if certfile != "" {
			raw, err := os.ReadFile(certfile)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
			certBytes, err = extractDERCertificate(raw, q.Get("p12password"))
			if err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
		}
		// timezone was added to mcinstall.Prepare upstream (matching `ios prepare
		// --timezone=<tz>`); forwarded from the query string like locale/lang.
		//
		// NOTE: an empty value is NOT a no-op — Prepare falls back to
		// ios.SystemTimezone(), i.e. the HOST's timezone, and writes it to the
		// device during setup-assistant. Before this upstream change /prepare wrote
		// no timezone at all, so callers that omit the param now get the station's
		// timezone pushed to the device. Pass an explicit IANA name (e.g.
		// "America/Chicago") when the device's timezone matters.
		if err := mcinstall.Prepare(d, skip, certBytes, orgname, q.Get("locale"), q.Get("lang"), q.Get("timezone")); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeOK(w)
	}))

	// DESK-4038: share the station's network with a phone over its USB network (NCM) link —
	// Windows only. The phone must already be in network mode with the WinUSB package bound to
	// its NCM function; these routes run the link and the userspace NAT, nothing more.
	// DESK-5498: the start body may carry the names to refuse the phone; /stop and /status report
	// what was refused since the share started.
	mux.HandleFunc("/usbshare/start", usbShareHandler(http.MethodPost, func(w http.ResponseWriter, r *http.Request, udid string) {
		block, err := readUsbShareBlockList(w, r)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := usbShares.StartBlocking(udid, block); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeOK(w)
	}))
	mux.HandleFunc("/usbshare/stop", usbShareHandler(http.MethodPost, func(w http.ResponseWriter, _ *http.Request, udid string) {
		stopped, report := usbShares.StopReport(udid)
		writeJSON(w, http.StatusOK, map[string]interface{}{"stopped": stopped, "blocked": report.Blocked, "quic_dropped": report.QUICDropped})
	}))
	mux.HandleFunc("/usbshare/status", usbShareHandler(http.MethodGet, func(w http.ResponseWriter, _ *http.Request, udid string) {
		status, ok := usbShares.Status(udid)
		if !ok {
			writeErr(w, http.StatusNotFound, errBadRequest("not shared"))
			return
		}
		writeJSON(w, http.StatusOK, status)
	}))

	return mux
}

// usbShares runs one USB network link per phone for the life of the server.
var usbShares = usbnet.NewManager()

// usbShareHandler requires the method and an explicit udid: unlike the device routes there is no
// "the single attached device" default, because sharing acts on one specific phone's USB link.
func usbShareHandler(method string, fn func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			writeErr(w, http.StatusMethodNotAllowed, errBadRequest(method+" required"))
			return
		}
		udid := r.URL.Query().Get("udid")
		if udid == "" {
			writeErr(w, http.StatusBadRequest, errBadRequest("udid required"))
			return
		}
		fn(w, r, udid)
	}
}

// usbShareStartBody is the optional JSON body of /usbshare/start.
type usbShareStartBody struct {
	BlockedHosts []string `json:"blockedHosts"`
	BlockQUIC    bool     `json:"blockQuic"`
}

// maxUsbShareStartBody bounds the start body: MaxBlockedHosts names of up to 253 bytes, each
// quoted and comma-separated (~128 KB), plus room for the rest.
const maxUsbShareStartBody = 160 * 1024

// readUsbShareBlockList reads the start body's block list; an empty body blocks nothing.
func readUsbShareBlockList(w http.ResponseWriter, r *http.Request) (*usbnet.BlockList, error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxUsbShareStartBody))
	if err != nil {
		return nil, errBadRequest("start body too large or unreadable")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var body usbShareStartBody
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, errBadRequest("start body is not valid JSON: " + err.Error())
	}
	if len(body.BlockedHosts) > usbnet.MaxBlockedHosts {
		return nil, errBadRequest("too many blockedHosts")
	}
	for i, h := range body.BlockedHosts {
		if !usbnet.ValidBlockedHost(h) {
			return nil, errBadRequest(fmt.Sprintf("blockedHosts[%d] is not a host name", i))
		}
	}
	return usbnet.NewBlockList(body.BlockedHosts, body.BlockQUIC), nil
}

// newServerHandler is the handler runServer serves: every route, behind the auth
// middleware. Tests drive this, not newServeMux, so a route that ends up outside
// the auth path fails them.
func newServerHandler() http.Handler {
	return authMiddleware(newServeMux())
}

// authMiddleware hardens the loopback REST API against local abuse (DESK-3119
// review item 2 — the endpoints below include destructive ops: /erase, /reboot,
// /install, /activate, /prepare). It enforces two controls whenever the launcher
// sets GO_IOS_AUTH_TOKEN (the PDD app always does; a bare manual `ios server`
// leaves it unset, so auth is disabled for dev convenience):
//
//  1. Shared secret: the per-launch token must be presented in X-Go-Ios-Auth, so
//     only the process that launched the server (and knows the token) can drive
//     it — not some other local process that merely knows the fixed port.
//  2. Anti-CSRF: any request carrying an Origin header is rejected. Our own client
//     never sets one; a browser ALWAYS sets Origin on a cross-origin POST, so this
//     blocks a drive-by web page from firing a "simple" POST at 127.0.0.1 to erase
//     an attached device.
//
// /health is exempt (liveness only, touches no device) so the launcher can poll it
// to detect readiness.
func authMiddleware(next http.Handler) http.Handler {
	token := os.Getenv("GO_IOS_AUTH_TOKEN")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Origin") != "" {
			writeErr(w, http.StatusForbidden, errBadRequest("cross-origin requests are not allowed"))
			return
		}
		if token != "" {
			got := r.Header.Get("X-Go-Ios-Auth")
			if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				writeErr(w, http.StatusUnauthorized, errBadRequest("missing or invalid auth token"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// deviceHandler resolves the device from the `udid` query param (empty => the
// single attached device) and passes it to fn. Used for GET endpoints.
func deviceHandler(fn func(http.ResponseWriter, *http.Request, ios.DeviceEntry)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		device, err := ios.GetDevice(r.URL.Query().Get("udid"))
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		fn(w, r, device)
	}
}

// postDeviceHandler is deviceHandler that additionally rejects non-POST methods.
func postDeviceHandler(fn func(http.ResponseWriter, *http.Request, ios.DeviceEntry)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, errBadRequest("POST required"))
			return
		}
		device, err := ios.GetDevice(r.URL.Query().Get("udid"))
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		fn(w, r, device)
	}
}

// prepareSkipOptions returns the setup panes to skip during `/prepare`. When
// chooseLocation is true the Location pane is left in (shown to the user) and
// everything else is skipped; otherwise every pane is skipped. Mirrors the PDD
// cfgutil behavior. Kept as a pure function so the filtering is unit-testable.
func prepareSkipOptions(chooseLocation bool) []string {
	skip := mcinstall.GetAllSetupSkipOptions()
	if !chooseLocation {
		return skip
	}
	filtered := skip[:0:0]
	for _, k := range skip {
		if k != "Location" {
			filtered = append(filtered, k)
		}
	}
	return filtered
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]interface{}{"error": err.Error()})
}

func writeOK(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

type simpleError string

func (e simpleError) Error() string { return string(e) }

func errBadRequest(msg string) error { return simpleError(msg) }

// GetVersionFallback returns the build version if available, else "dev".
func GetVersionFallback() string {
	if v := os.Getenv("GO_IOS_VERSION"); v != "" {
		return v
	}
	return "dev"
}
