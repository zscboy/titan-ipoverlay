package ws

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestReceiveBufferReuse(t *testing.T) {
	var b receiveBuffer
	first := bytes.Repeat([]byte{0x5a}, 32*1024+64)
	got, err := b.read(bytes.NewReader(first))
	if err != nil || !bytes.Equal(got, first) {
		t.Fatalf("first message: len=%d err=%v", len(got), err)
	}
	ptr := &got[0]
	b.release()
	second := []byte("second message")
	got, err = b.read(bytes.NewReader(second))
	if err != nil || !bytes.Equal(got, second) || &got[0] != ptr {
		t.Fatalf("second message not correct/reused: %q err=%v", got, err)
	}
	b.release()
	got, err = b.read(bytes.NewReader(nil))
	if err != nil || len(got) != 0 {
		t.Fatalf("empty message: len=%d err=%v", len(got), err)
	}
}

func TestReceiveBufferLargeMessage(t *testing.T) {
	var b receiveBuffer
	want := bytes.Repeat([]byte{0x91}, maxRetainedReceiveCapacity*3+13)
	got, err := b.read(bytes.NewReader(want))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("large message: len=%d err=%v", len(got), err)
	}
	b.release()
	if b.buf.Cap() != 0 {
		t.Fatalf("retained oversized buffer: %d", b.buf.Cap())
	}
	got, err = b.read(bytes.NewReader([]byte("ok")))
	if err != nil || string(got) != "ok" {
		t.Fatalf("message after large message: %q err=%v", got, err)
	}
}

type receiveErrorReader struct{ err error }

func (r receiveErrorReader) Read([]byte) (int, error) { return 0, r.err }

func TestReceiveBufferError(t *testing.T) {
	var b receiveBuffer
	want := errors.New("broken message")
	got, err := b.read(io.MultiReader(bytes.NewReader([]byte("partial")), receiveErrorReader{want}))
	if !errors.Is(err, want) || got != nil {
		t.Fatalf("partial message should not be dispatched: %q, %v", got, err)
	}
	b.release()
	got, err = b.read(bytes.NewReader([]byte("next")))
	if err != nil || string(got) != "next" {
		t.Fatalf("message after error: %q, %v", got, err)
	}
}

func BenchmarkReceiveBuffer(b *testing.B) {
	data := bytes.Repeat([]byte{0x5a}, 32*1024+64)
	b.Run("ReadAll", func(b *testing.B) {
		var r bytes.Reader
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			r.Reset(data)
			got, err := io.ReadAll(&r)
			if err != nil || len(got) != len(data) {
				b.Fatal("read failed")
			}
		}
	})
	b.Run("Reuse", func(b *testing.B) {
		var receive receiveBuffer
		var r bytes.Reader
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			r.Reset(data)
			got, err := receive.read(&r)
			if err != nil || len(got) != len(data) {
				b.Fatal("read failed")
			}
			receive.release()
		}
	})
}
