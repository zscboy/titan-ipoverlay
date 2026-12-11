package ws

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
	"titan-ipoverlay/ippop/socks5"
	"titan-ipoverlay/ippop/ws/pb"
)

// Exercises the real Gorilla reader, production message parser, traffic
// accounting and the legacy channel ownership boundary. No Redis needed.
func TestReceiveBufferWebSocket(t *testing.T) {
	payload := bytes.Repeat([]byte{0x6a}, 32*1024)
	large := bytes.Repeat([]byte{0xb3}, maxRetainedReceiveCapacity+17)
	legacyReply := []byte{0x08, 0x01}
	const sessionID = "legacy-session"
	messages := []*pb.Message{
		{Type: pb.MessageType_UPLOAD_TEST_DATA, SessionId: "upload", Payload: payload},
		{Type: pb.MessageType_PROXY_SESSION_CREATE, SessionId: sessionID, Payload: legacyReply},
		{Type: pb.MessageType_UPLOAD_TEST_DATA, SessionId: "upload", Payload: large},
		{Type: pb.MessageType_UPLOAD_TEST_DATA, SessionId: "upload", Payload: payload},
	}
	var encoded [][]byte
	var rawBytes int64
	for _, msg := range messages {
		wire, err := proto.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		encoded = append(encoded, wire)
		rawBytes += int64(len(wire))
	}

	result := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result <- func() error {
			u := websocket.Upgrader{ReadBufferSize: 64 * 1024}
			conn, err := u.Upgrade(w, r, nil)
			if err != nil {
				return err
			}
			defer conn.Close()
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			tun := &Tunnel{
				conn: conn, opts: &TunOptions{Version: "1.0.0"},
				trafficStats: &TrafficStats{}, uploadTester: &UploadTester{},
			}
			reply := make(chan []byte, 1)
			tun.waitList.Store(sessionID, reply)
			var receive receiveBuffer
			for i, want := range encoded {
				typ, got, start, end, err := tun.readMessageWithLimitRate(&receive)
				if err != nil || typ != websocket.BinaryMessage || !bytes.Equal(got, want) {
					return fmt.Errorf("message %d: type=%d len=%d err=%v", i, typ, len(got), err)
				}
				if err := tun.onMessage(got, start, end, int64(len(got))); err != nil {
					return fmt.Errorf("dispatch %d: %w", i, err)
				}
				// Simulate overwriting borrowed memory immediately after dispatch.
				clear(got)
				receive.release()
			}
			select {
			case got := <-reply:
				if !bytes.Equal(got, legacyReply) {
					return fmt.Errorf("legacy reply corrupted: %x", got)
				}
			default:
				return fmt.Errorf("legacy reply not delivered")
			}
			if got, want := tun.uploadTester.TotalBytes.Load(), uint64(2*len(payload)+len(large)); got != want {
				return fmt.Errorf("upload byte count: got %d want %d", got, want)
			}
			if got := tun.trafficStats.ReadBytes.Load(); got != rawBytes {
				return fmt.Errorf("raw byte count: got %d want %d", got, rawBytes)
			}
			return nil
		}()
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, wire := range encoded {
		if err := conn.WriteMessage(websocket.BinaryMessage, wire); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("WebSocket test timed out")
	}
}

func TestReceiveBufferMalformedMessage(t *testing.T) {
	tun := &Tunnel{uploadTester: &UploadTester{}}
	// Upload-test type followed by a truncated length-delimited payload.
	wire := []byte{0x08, 0x0b, 0x1a, 0x08, 0xff}
	if err := tun.onMessage(wire, time.Time{}, time.Time{}, int64(len(wire))); err == nil {
		t.Fatal("malformed message accepted")
	}
	if got := tun.uploadTester.TotalBytes.Load(); got != 0 {
		t.Fatalf("malformed message changed byte count: %d", got)
	}
}

// Normal TCP payloads must be fully written before the borrowed receive
// buffer can be reused. Exercise this with a synchronous in-memory conn.
func TestReceiveBufferTCPProxy(t *testing.T) {
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	deadline := time.Now().Add(5 * time.Second)
	if err := left.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := right.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	tun := &Tunnel{trafficStats: &TrafficStats{}, uploadTester: &UploadTester{}}
	proxy := &TCPProxy{conn: left, tunnel: tun}
	tun.proxys.Store("tcp", proxy)
	payload := bytes.Repeat([]byte{0x41, 0x27, 0xfd}, 1024)
	msg, err := proto.Marshal(&pb.Message{Type: pb.MessageType_PROXY_SESSION_DATA, SessionId: "tcp", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	var receive receiveBuffer
	got, err := receive.read(bytes.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	readDone := make(chan error, 1)
	go func() {
		out := make([]byte, len(payload))
		_, err := io.ReadFull(right, out)
		if err == nil && !bytes.Equal(out, payload) {
			err = fmt.Errorf("TCP payload mismatch")
		}
		readDone <- err
	}()
	now := time.Now()
	if err := tun.onMessage(got, now, now, int64(len(got))); err != nil {
		t.Fatal(err)
	}
	clear(got)
	receive.release()
	if err := <-readDone; err != nil {
		t.Fatal(err)
	}
	if proxy.uploadTraffic != int64(len(payload)) {
		t.Fatal("TCP payload accounting mismatch")
	}
}

// Normal UDP traffic still has its SOCKS5 datagram header and payload.
func TestReceiveBufferUDPProxy(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	if err := receiver.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	tun := &Tunnel{trafficStats: &TrafficStats{}, uploadTester: &UploadTester{}}
	proxy := &UDPProxy{conn: sender, tunnel: tun, udpInfo: &socks5.Socks5UDPInfo{Src: receiver.LocalAddr().String(), Dest: "127.0.0.1:8080"}}
	tun.proxys.Store("udp", proxy)
	payload := []byte{0x41, 0x42, 0x43, 0x44}
	msg, err := proto.Marshal(&pb.Message{Type: pb.MessageType_PROXY_UDP_DATA, SessionId: "udp", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	var receive receiveBuffer
	got, err := receive.read(bytes.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := tun.onMessage(got, now, now, int64(len(got))); err != nil {
		t.Fatal(err)
	}
	clear(got)
	receive.release()
	out := make([]byte, 1024)
	n, _, err := receiver.ReadFromUDP(out)
	if err != nil {
		t.Fatal(err)
	}
	want := append([]byte{0, 0, 0, 1, 127, 0, 0, 1, 0x1f, 0x90}, payload...)
	if !bytes.Equal(out[:n], want) {
		t.Fatalf("UDP datagram: got %x want %x", out[:n], want)
	}
}
