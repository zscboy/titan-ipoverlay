package ws

import (
	"net"
	"titan-ipoverlay/ippop/ws/pb"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

// Retention limit, not a wire-message limit. Both buffers are allocated lazily.
const maxRetainedTransmitCapacity = 256 * 1024

// A tunnel has one writer at a time. The existing writeLock protects these
// buffers from every concurrent TCP/UDP sender. No borrowed data escapes the
// synchronous WriteMessage call. The RX buffer has separate ownership.
type transmitBuffers struct {
	message      []byte
	udpPayload   []byte
	messageProto pb.Message
	udpProto     pb.UDPData
}

func (b *transmitBuffers) encodeTCP(sessionID string, data []byte) ([]byte, error) {
	return b.encodeMessage(pb.MessageType_PROXY_SESSION_DATA, sessionID, data)
}

func (b *transmitBuffers) encodeUDP(sessionID, addr string, data []byte) ([]byte, error) {
	var err error
	b.udpProto.Addr = addr
	b.udpProto.Data = data
	b.udpPayload, err = (proto.MarshalOptions{}).MarshalAppend(b.udpPayload[:0], &b.udpProto)
	// Do not retain caller-owned payloads or strings.
	b.udpProto.Addr = ""
	b.udpProto.Data = nil
	if err != nil {
		return nil, err
	}
	return b.encodeMessage(pb.MessageType_PROXY_UDP_DATA, sessionID, b.udpPayload)
}

func (b *transmitBuffers) encodeMessage(typ pb.MessageType, sessionID string, data []byte) ([]byte, error) {
	var err error
	b.messageProto.Type = typ
	b.messageProto.SessionId = sessionID
	b.messageProto.Payload = data
	b.message, err = (proto.MarshalOptions{}).MarshalAppend(b.message[:0], &b.messageProto)
	b.messageProto.SessionId = ""
	b.messageProto.Payload = nil
	return b.message, err
}

func (b *transmitBuffers) release() {
	b.message = retainTransmitBuffer(b.message)
	b.udpPayload = retainTransmitBuffer(b.udpPayload)
}

func retainTransmitBuffer(buf []byte) []byte {
	if cap(buf) > maxRetainedTransmitCapacity {
		return nil
	}
	return buf[:0]
}

func (t *Tunnel) writeProxyData(sessionID string, data []byte) error {
	if t.closed.Load() {
		return net.ErrClosed
	}
	// Rate-limit outside writeLock so stalled/throttled writers never block keepalive.
	t.waitWriteLimit(len(data))

	t.writeLock.Lock()
	defer t.writeLock.Unlock()
	if t.closed.Load() {
		return net.ErrClosed
	}
	defer t.transmit.release()
	wire, err := t.transmit.encodeTCP(sessionID, data)
	if err != nil {
		return err
	}
	return t.writeMessageLocked(websocket.BinaryMessage, wire)
}

func (t *Tunnel) writeProxyUDPData(sessionID, addr string, data []byte) error {
	if t.closed.Load() {
		return net.ErrClosed
	}
	t.waitWriteLimit(len(data))

	t.writeLock.Lock()
	defer t.writeLock.Unlock()
	if t.closed.Load() {
		return net.ErrClosed
	}
	defer t.transmit.release()
	wire, err := t.transmit.encodeUDP(sessionID, addr, data)
	if err != nil {
		return err
	}
	return t.writeMessageLocked(websocket.BinaryMessage, wire)
}

