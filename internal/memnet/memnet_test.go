package memnet

import (
	"context"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
)

// A test on this network takes for granted that a connection fails as a socket does.
func TestAConnectionFailsAsASocketDoes(t *testing.T) {
	read := func(c net.Conn) error { _, err := c.Read(make([]byte, 1)); return err }
	write := func(c net.Conn) error { _, err := c.Write([]byte("x")); return err }
	for _, tc := range []struct {
		name string
		end  func(here, there *Conn)
		then func(here net.Conn) error
		want error
	}{
		{"read, closed over there", func(_, there *Conn) { _ = there.Close() }, read, io.EOF},
		{"read, reset over there", func(_, there *Conn) { _ = there.Reset() }, read, syscall.ECONNRESET},
		{"write, closed over there", func(_, there *Conn) { _ = there.Close() }, write, syscall.EPIPE},
		{"read, closed here", func(here, _ *Conn) { _ = here.Close() }, read, net.ErrClosed},
		{"write, closed here", func(here, _ *Conn) { _ = here.Close() }, write, net.ErrClosed},
	} {
		Run(t, tc.name, func(t *testing.T) {
			network, accepted := New(), make(chan net.Conn, 1)
			go func() {
				conn, _ := network.Accept()
				accepted <- conn
			}()
			here, err := network.DialContext(context.Background(), "tcp", "anywhere")
			if err != nil {
				t.Fatal(err)
			}
			tc.end(here.(*Conn), (<-accepted).(*Conn))
			if err := tc.then(here); !errors.Is(err, tc.want) {
				t.Errorf("%v, want %v", err, tc.want)
			}
		})
	}
	t.Run("nobody listens any more", func(t *testing.T) {
		network := New()
		_ = network.Close()
		if _, err := network.DialContext(context.Background(), "tcp", "anywhere"); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("%v, want %v", err, syscall.ECONNREFUSED)
		}
	})
}
