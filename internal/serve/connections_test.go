package serve

import (
	"io"
	"net"
	"testing"
	"time"
)

// Serve holds a slot even while a connection is idle. Closing it frees the
// slot exactly once, including when two server paths close the same socket.
func TestConnectionLimit(t *testing.T) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := limitConnections(tcp, 1)
	defer ln.Close()
	dial := func() net.Conn {
		t.Helper()
		c, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	accept := func() net.Conn {
		t.Helper()
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}

	dial()
	first := accept()
	excess := dial()
	// Accept discards the excess connection and waits for the next one.
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	if err := excess.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := excess.Read(b[:]); err != io.EOF {
		t.Fatalf("excess socket read: %v, want EOF", err)
	}
	first.Close()
	first.Close()
	dial()
	select {
	case c := <-accepted:
		if c == nil {
			t.Fatal("listener stopped accepting after reaching capacity")
		}
		c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("closing a socket did not free capacity")
	}
}
