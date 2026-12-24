// Package memnet is a network in memory, for tests of what a network can do to a request.
//
// On sockets the machine has a say in that. A server that hangs up is an end, a reset or a closed connection
// to Go's client, whichever it comes to first, and on a busy machine a time limit runs out on an answer that
// is on its way. In a testing/synctest bubble with this network in it, nothing is left to chance: the clock
// moves only when every goroutine waits, and synctest.Wait returns when both ends have done all they can.
package memnet

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
)

// Run is t.Run with f in a bubble. The network is to be made in there too.
func Run(t *testing.T, name string, f func(t *testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, f) })
}

// Network has one server on it, whose listener it is. That server is what every address leads to.
type Network struct {
	dialled chan net.Conn
	closed  chan struct{}
	once    sync.Once
}

// New returns a network that nobody listens on yet.
func New() *Network {
	return &Network{dialled: make(chan net.Conn), closed: make(chan struct{})}
}

// DialContext connects to the server, as an http.Transport asks for it.
func (n *Network) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	near, far := net.Pipe()
	reset := new(atomic.Bool)
	select {
	case n.dialled <- &Conn{Conn: far, reset: reset}:
		return &Conn{Conn: near, reset: reset}, nil
	case <-n.closed:
		return nil, socketError("dial", "connect", syscall.ECONNREFUSED)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Accept returns the server's end of the next connection.
func (n *Network) Accept() (net.Conn, error) {
	select {
	case conn := <-n.dialled:
		return conn, nil
	case <-n.closed:
		return nil, net.ErrClosed
	}
}

// Close ends the listening. The connections stay.
func (n *Network) Close() error {
	n.once.Do(func() { close(n.closed) })
	return nil
}

// Addr is an address the certificate of an httptest.Server is good for.
func (n *Network) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443} }

// Conn is one end of a connection. It fails as a socket does.
type Conn struct {
	net.Conn
	closed atomic.Bool  // this end
	reset  *atomic.Bool // the connection, by either end
}

// Close closes this end. The other reads the end of what was sent.
func (c *Conn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// Reset closes this end the hard way. The other reads a reset.
func (c *Conn) Reset() error {
	c.reset.Store(true)
	return c.Close()
}

func (c *Conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, c.asSocket("read", err)
}

func (c *Conn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	return n, c.asSocket("write", err)
}

func (c *Conn) asSocket(op string, err error) error {
	switch {
	case errors.Is(err, io.ErrClosedPipe) && c.closed.Load():
		return &net.OpError{Op: op, Net: "tcp", Err: net.ErrClosed}
	case errors.Is(err, io.ErrClosedPipe):
		return socketError(op, op, syscall.EPIPE)
	case errors.Is(err, io.EOF) && c.reset.Load():
		return socketError(op, op, syscall.ECONNRESET)
	}
	return err
}

func socketError(op, call string, errno syscall.Errno) error {
	return &net.OpError{Op: op, Net: "tcp", Err: os.NewSyscallError(call, errno)}
}
