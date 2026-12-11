package ws

import (
	"bytes"
	"io"
)

// Keep a bounded amount of reusable memory per tunnel. This is a retention
// limit, not a message-size limit: larger valid messages are still accepted.
const maxRetainedReceiveCapacity = 256 * 1024

// receiveBuffer is owned exclusively by the tunnel's read loop. Its returned
// bytes are borrowed until release or the next read. Callers must copy any
// data they hand to another goroutine or otherwise keep beyond that point.
type receiveBuffer struct {
	buf bytes.Buffer
}

func (b *receiveBuffer) read(r io.Reader) ([]byte, error) {
	b.buf.Reset()
	if _, err := b.buf.ReadFrom(r); err != nil {
		return nil, err
	}
	return b.buf.Bytes(), nil
}

// Call after dispatch, before waiting for another message. Retain the usual
// buffer capacity but drop exceptional large buffers even on idle tunnels.
func (b *receiveBuffer) release() {
	if b.buf.Cap() > maxRetainedReceiveCapacity {
		b.buf = bytes.Buffer{}
		return
	}
	b.buf.Reset()
}
