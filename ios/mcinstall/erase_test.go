package mcinstall

import (
	"bytes"
	"io"
	"testing"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingConn is a MCInstall service connection that answers every request with
// "Acknowledged" and keeps each decoded request, so a test can read what Erase put
// on the wire. Methods the erase path does not call fall through to the embedded
// nil interface and would panic, which is the right failure for an unexpected call.
type recordingConn struct {
	ios.DeviceConnectionInterface
	responses *bytes.Reader
	sent      []map[string]interface{}
}

func newRecordingConn(t *testing.T, acknowledgements int) *recordingConn {
	t.Helper()
	codec := ios.NewPlistCodec()
	var frames []byte
	for i := 0; i < acknowledgements; i++ {
		frame, err := codec.Encode(map[string]interface{}{"Status": "Acknowledged"})
		require.NoError(t, err)
		frames = append(frames, frame...)
	}
	return &recordingConn{responses: bytes.NewReader(frames)}
}

func (c *recordingConn) Reader() io.Reader { return c.responses }

func (c *recordingConn) Send(message []byte) error {
	// strip the 4 byte length prefix the plist codec adds
	request, err := ios.ParsePlist(message[4:])
	if err != nil {
		return err
	}
	c.sent = append(c.sent, request)
	return nil
}

func (c *recordingConn) Close() error { return nil }

// DESK-5256: an erase that sends PreserveDataPlan true keeps the eSIM, so an RTF
// leaves the line on the phone. libimobiledevice sends false and the eSIM goes.
func TestEraseWithConnectionDoesNotPreserveDataPlan(t *testing.T) {
	conn := newRecordingConn(t, 3)
	connection := &Connection{deviceConn: conn, plistCodec: ios.NewPlistCodec()}

	err := EraseWithConnection(connection, ios.DeviceEntry{})
	require.NoError(t, err)

	require.Len(t, conn.sent, 3, "Flush, GetCloudConfiguration, EraseDevice")
	assert.Equal(t, "Flush", conn.sent[0]["RequestType"])
	assert.Equal(t, "GetCloudConfiguration", conn.sent[1]["RequestType"])

	erase := conn.sent[2]
	assert.Equal(t, "EraseDevice", erase["RequestType"])
	assert.Equal(t, false, erase["PreserveDataPlan"], "PreserveDataPlan must be sent and false")
	assert.Len(t, erase, 2, "EraseDevice carries RequestType and PreserveDataPlan only")
}
