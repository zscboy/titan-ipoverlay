package ws

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"titan-ipoverlay/ippop/ws/pb"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

func originalTransmitWire(udp bool, session, addr string, data []byte) ([]byte, error) {
	typ := pb.MessageType_PROXY_SESSION_DATA
	if udp {
		typ = pb.MessageType_PROXY_UDP_DATA
		var err error
		data, err = proto.Marshal(&pb.UDPData{Addr: addr, Data: data})
		if err != nil {
			return nil, err
		}
	}
	return proto.Marshal(&pb.Message{Type: typ, SessionId: session, Payload: data})
}

func TestTransmitBufferWireCompatibility(t *testing.T) {
	var b transmitBuffers
	for _, n := range []int{0, 1, 125, 126, 127, 128, 16383, 16384, 32768, 65507, maxRetainedTransmitCapacity + 1, 17} {
		for _, udp := range []bool{false, true} {
			for _, session := range []string{"", "session-123", "sessie-é"} {
				data := bytes.Repeat([]byte{0xa5}, n)
				addr := "[2001:db8::1]:53"
				want, err := originalTransmitWire(udp, session, addr, data)
				if err != nil {
					t.Fatal(err)
				}
				var got []byte
				if udp {
					got, err = b.encodeUDP(session, addr, data)
				} else {
					got, err = b.encodeTCP(session, data)
				}
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("wire mismatch udp=%v n=%d session=%q err=%v", udp, n, session, err)
				}
				if b.messageProto.Payload != nil || b.udpProto.Data != nil || b.messageProto.SessionId != "" || b.udpProto.Addr != "" {
					t.Fatal("borrowed caller data retained")
				}
				b.release()
				if cap(b.message) > maxRetainedTransmitCapacity || cap(b.udpPayload) > maxRetainedTransmitCapacity {
					t.Fatal("oversized buffer retained")
				}
			}
		}
	}
}

func TestTransmitBufferReuseAndErrors(t *testing.T) {
	var b transmitBuffers
	data := make([]byte, 32768)
	wire, err := b.encodeTCP("session", data)
	if err != nil {
		t.Fatal(err)
	}
	first := &wire[0]
	b.release()
	wire, err = b.encodeTCP("session", data)
	if err != nil || &wire[0] != first {
		t.Fatalf("TCP backing array not reused: %v", err)
	}
	b.release()
	if _, err := b.encodeTCP("\xff", data); err == nil {
		t.Fatal("invalid UTF-8 session accepted")
	}
	b.release()
	if _, err := b.encodeUDP("session", "\xff", data); err == nil {
		t.Fatal("invalid UTF-8 address accepted")
	}
	b.release()
	want, err := originalTransmitWire(true, "session", "127.0.0.1:53", data)
	if err != nil {
		t.Fatal(err)
	}
	wire, err = b.encodeUDP("session", "127.0.0.1:53", data)
	if err != nil || !bytes.Equal(wire, want) {
		t.Fatalf("could not recover after invalid message: %v", err)
	}
	outer, inner := &wire[0], &b.udpPayload[0]
	b.release()
	wire, err = b.encodeUDP("session", "127.0.0.1:53", data)
	if err != nil || &wire[0] != outer || &b.udpPayload[0] != inner {
		t.Fatalf("UDP buffers not reused: %v", err)
	}
}

func TestTransmitBufferClosedTunnel(t *testing.T) {
	tun := &Tunnel{}
	tun.closed.Store(true)
	if err := tun.writeProxyData("a", []byte{1}); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
	if err := tun.writeProxyUDPData("a", "127.0.0.1:53", []byte{1}); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
}

// A real server-side Gorilla connection, with simultaneous writers sharing
// one tunnel. Verify complete messages on the client and no buffer aliasing.
func TestTransmitBufferWebSocket(t *testing.T) {
	const writers, perWriter = 8, 8
	const addr = "127.0.0.1:53"
	result := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := websocket.Upgrader{WriteBufferSize: 16 * 1024}
		conn, err := u.Upgrade(w, r, nil)
		if err != nil {
			result <- err
			return
		}
		defer conn.Close()
		if err := conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
			result <- err
			return
		}
		tun := &Tunnel{conn: conn}
		var wg sync.WaitGroup
		errs := make(chan error, writers)
		for i := 0; i < writers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				data := make([]byte, 32768)
				for j := 0; j < perWriter; j++ {
					for k := range data {
						data[k] = byte(i*perWriter + j)
					}
					session := fmt.Sprintf("%d/%d", i, j)
					var err error
					if i%2 == 0 {
						err = tun.writeProxyData(session, data)
					} else {
						err = tun.writeProxyUDPData(session, addr, data)
					}
					if err != nil {
						errs <- err
						return
					}
					clear(data)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			result <- err
			return
		}
		result <- nil
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for k := 0; k < writers*perWriter; k++ {
		typ, wire, err := conn.ReadMessage()
		if err != nil || typ != websocket.BinaryMessage {
			t.Fatalf("read type=%d err=%v", typ, err)
		}
		var msg pb.Message
		if err := proto.Unmarshal(wire, &msg); err != nil {
			t.Fatal(err)
		}
		var i, j int
		if n, err := fmt.Sscanf(msg.SessionId, "%d/%d", &i, &j); n != 2 || err != nil || i < 0 || i >= writers || j < 0 || j >= perWriter || seen[msg.SessionId] {
			t.Fatalf("unexpected session %q", msg.SessionId)
		}
		seen[msg.SessionId] = true
		want, err := originalTransmitWire(i%2 != 0, msg.SessionId, addr, bytes.Repeat([]byte{byte(i*perWriter + j)}, 32768))
		if err != nil || !bytes.Equal(wire, want) {
			t.Fatalf("wire corruption for %s: %v", msg.SessionId, err)
		}
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("writer timeout")
	}
}

var transmitBenchmarkSink int

func BenchmarkTransmitBuffer(b *testing.B) {
	for _, udp := range []bool{false, true} {
		for _, size := range []int{1500, 32768} {
			for _, reuse := range []bool{false, true} {
				b.Run(fmt.Sprintf("udp=%v/size=%d/reuse=%v", udp, size, reuse), func(b *testing.B) {
					data := make([]byte, size)
					var buf transmitBuffers
					encode := func() ([]byte, error) {
						if !reuse {
							return originalTransmitWire(udp, "session-0123456789", "127.0.0.1:53", data)
						}
						if udp {
							return buf.encodeUDP("session-0123456789", "127.0.0.1:53", data)
						}
						return buf.encodeTCP("session-0123456789", data)
					}
					if _, err := encode(); err != nil {
						b.Fatal(err)
					}
					buf.release()
					b.ReportAllocs()
					b.SetBytes(int64(size))
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						wire, err := encode()
						if err != nil {
							b.Fatal(err)
						}
						transmitBenchmarkSink = len(wire)
						buf.release()
					}
				})
			}
		}
	}
}

