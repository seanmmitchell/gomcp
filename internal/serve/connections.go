package serve

import (
	"errors"
	"net"
	"sync"
)

// Count sockets from accept until close, including TLS handshakes, reads and
// idle keep-alives. At capacity, close the new socket before HTTP dispatch.
type connectionListener struct {
	net.Listener
	slots chan struct{}
}

func limitConnections(ln net.Listener, max int) net.Listener {
	if max == 0 {
		max = DefaultHTTPMaxConnections
	}
	return &connectionListener{Listener: ln, slots: make(chan struct{}, max)}
}

func (l *connectionListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &countedConn{Conn: conn, release: sync.OnceFunc(func() { <-l.slots })}, nil
		default:
			_ = conn.Close()
		}
	}
}

type countedConn struct {
	net.Conn
	release func()
}

func (c *countedConn) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}

// net/http half-closes a TCP connection after some errors so the client
// can receive the response before the server discards any unread bytes.
func (c *countedConn) CloseWrite() error {
	if tcp, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return tcp.CloseWrite()
	}
	return errors.ErrUnsupported
}
