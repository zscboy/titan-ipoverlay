package main

import (
	"io"
	"net"
	"sync"
	"time"
)

type bufferedConn struct {
	net.Conn
	reader io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

const halfCloseTimeout = 1 * time.Second

// relayTCP relays data between client and backend.
// When one side finishes writing, it propagates half-close with a 1s deadline on the other side,
// and ensures both connections are closed upon exit.
func relayTCP(client, backend net.Conn, clientReader io.Reader, backendStream net.Conn) {
	var once sync.Once
	closeBoth := func() {
		_ = client.Close()
		_ = backend.Close()
	}

	var wg sync.WaitGroup
	wg.Add(2)

	// client -> backend
	go func() {
		defer wg.Done()
		_, err := io.Copy(backendStream, clientReader)
		if err == nil {
			_ = closeWrite(backend)
			_ = backendStream.SetReadDeadline(time.Now().Add(halfCloseTimeout))
		} else {
			once.Do(closeBoth)
		}
	}()

	// backend -> client
	go func() {
		defer wg.Done()
		_, err := io.Copy(client, backendStream)
		if err == nil {
			_ = closeWrite(client)
			_ = client.SetReadDeadline(time.Now().Add(halfCloseTimeout))
		} else {
			once.Do(closeBoth)
		}
	}()

	wg.Wait()
	closeBoth()
}

func closeWrite(conn net.Conn) error {
	if writer, ok := conn.(interface{ CloseWrite() error }); ok {
		return writer.CloseWrite()
	}
	return conn.Close()
}
