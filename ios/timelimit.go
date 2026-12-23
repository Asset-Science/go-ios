package ios

import (
	"fmt"
	"time"

	semver "github.com/Masterminds/semver"
)

// ServiceError is a device's answer when it does not start a service.
type ServiceError struct {
	Service string
	Reason  string
}

// ServiceProhibited is the Reason a device that is not activated yet gives
// (iOS 18 and later).
const ServiceProhibited = "ServiceProhibited"

func (e ServiceError) Error() string {
	return fmt.Sprintf("Could not start service:%s with reason:'%s'. Have you mounted the Developer Image?", e.Service, e.Reason)
}

// GetProductVersionWithin is GetProductVersion with a limit on the whole
// exchange. When it passes, the connection is closed and the call fails.
func GetProductVersionWithin(device DeviceEntry, limit time.Duration) (*semver.Version, error) {
	return getProductVersion(device, time.Now().Add(limit))
}

// ConnectToServiceWithin is ConnectToService with a limit on setting the
// connection up. The returned connection has no limit.
func ConnectToServiceWithin(device DeviceEntry, serviceName string, limit time.Duration) (DeviceConnectionInterface, error) {
	return connectToService(device, serviceName, time.Now().Add(limit))
}

// newUsbMuxConnectionBy opens a usbmux connection on which every read and write
// fails once the deadline has passed. The zero time means no deadline.
func newUsbMuxConnectionBy(deadline time.Time) (*UsbMuxConnection, error) {
	muxConn, err := NewUsbMuxConnectionSimple()
	if err != nil {
		return muxConn, err
	}
	if err := muxConn.deviceConn.Conn().SetDeadline(deadline); err != nil {
		_ = muxConn.Close()
		return muxConn, err
	}
	return muxConn, nil
}
