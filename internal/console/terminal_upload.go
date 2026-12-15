package console

import (
	"bytes"
	"context"
	"strconv"

	"github.com/coder/websocket"
)

// Keep each ASCII line below ttyd's canonical input limit. Wait for the remote
// receiver to acknowledge a full line before sending the next one.
const terminalUploadChunk = 3072

type terminalUpload struct {
	encoded string
	offset  int
	acked   int
	sentEnd bool
	quiet   bool // Secret uploads must never receive echoed bytes.
}

func (u *terminalUpload) chunks() int {
	return (len(u.encoded) + terminalUploadChunk - 1) / terminalUploadChunk
}

func (u *terminalUpload) advance(ctx context.Context, conn *websocket.Conn, nonce string, output []byte) ([]byte, error) {
	marker := []byte("\x1e" + nonce + "-ack:")
	i := bytes.Index(output, marker)
	if i < 0 {
		return output, nil
	}
	tail := output[i+len(marker):]
	end := bytes.IndexByte(tail, '\x1f')
	if end < 0 {
		return output, nil
	}
	if u.quiet && (i != 0 || end+1 != len(tail)) {
		return nil, fail("PROTOCOL", "Unexpected Terminal output during upload. Stopped sending input.")
	}
	if string(tail[:end]) != strconv.Itoa(u.acked) {
		return nil, fail("PROTOCOL", "Terminal returned an unexpected upload chunk acknowledgement. No input was resent.")
	}
	output = tail[end+1:]
	var frame string
	if u.offset == len(u.encoded) {
		frame = "0" + nonce + "-end\r"
		u.sentEnd = true
	} else {
		next := min(u.offset+terminalUploadChunk, len(u.encoded))
		u.acked++
		frame = "0" + strconv.Itoa(u.acked) + ":" + u.encoded[u.offset:next] + "\r"
		u.offset = next
	}
	if err := conn.Write(ctx, websocket.MessageBinary, []byte(frame)); err != nil {
		return nil, fail("WRITE_UNVERIFIED", "Could not send upload input to the Terminal. No input was resent.")
	}
	return output, nil
}
