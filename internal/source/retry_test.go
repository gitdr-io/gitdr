package source

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"gitdr.io/gitdr/internal/memnet"
)

// protocols are HTTP/2 or HTTP/1 alone, and neither needs TLS.
func protocols(http2 bool) *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(!http2)
	p.SetUnencryptedHTTP2(http2)
	return p
}

// servedBy is Go's own client, and Go's own server that answers it with h, on a network in memory.
func servedBy(t *testing.T, http2 bool, h http.HandlerFunc) (*http.Client, *http.Server) {
	t.Helper()
	network := memnet.New()
	srv := &http.Server{Handler: h, Protocols: protocols(http2)}
	tr := &http.Transport{DialContext: network.DialContext, Protocols: srv.Protocols}
	go func() { _ = srv.Serve(network) }()
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = srv.Close()
	})
	return &http.Client{Transport: tr}, srv
}

// playedBy is Go's own client, and play for a server, which is given the connection when it has heard the
// first thing that the client says.
func playedBy(http2 bool, play func(net.Conn)) *http.Client {
	network := memnet.New()
	go func() {
		conn, err := network.Accept()
		if err != nil {
			return
		}
		_, _ = conn.Read(make([]byte, 16<<10))
		play(conn)
	}()
	return &http.Client{Transport: &http.Transport{
		DialContext: network.DialContext, Protocols: protocols(http2), TLSHandshakeTimeout: 10 * time.Second,
	}}
}

// answeredWith is a client that is answered with these bytes and then hung up on.
func answeredWith(answer string) *http.Client {
	return playedBy(false, func(conn net.Conn) {
		_, _ = io.WriteString(conn, answer)
		_ = conn.Close()
	})
}

// half is half an answer, and nothing more until the client is gone.
func half(w http.ResponseWriter, r *http.Request) {
	_, _ = io.WriteString(w, `[{"nu`)
	_ = http.NewResponseController(w).Flush()
	<-r.Context().Done()
}

// whenQuiet does do once the client and the server have nothing left to do but wait.
func whenQuiet(do func()) {
	go func() {
		synctest.Wait()
		do()
	}()
}

// heldBack is a request that has a connection and is not yet on it while do is done, and all that comes of
// it.
func heldBack(do func()) *http.Request {
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		synctest.Wait()
		do()
		synctest.Wait()
	}}
	req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodGet, "http://x", nil)
	return req
}

// ask is what goes wrong with a request whose answer is read to its end and then parsed, as go-github does.
func ask(client *http.Client, req *http.Request) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, new([]any))
}

// get is ask for what is at url.
func get(client *http.Client, url string) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	return ask(client, req)
}

// transport is an http.RoundTripper that is one function.
type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// body is a request's that is made as it is sent.
type body func([]byte) (int, error)

func (f body) Read(p []byte) (int, error) { return f(p) }

// deaf is a connection that takes nothing more once it is dead, and does not tell who reads from it.
type deaf struct {
	net.Conn
	dead *atomic.Bool
}

func (c deaf) Write(p []byte) (int, error) {
	if c.dead.Load() {
		return 0, syscall.EPIPE
	}
	return c.Conn.Write(p)
}

// What counts as a broken connection, and what a person then reads.
//
// Some of these errors have no type, only words, and the words are Go's. Go's own client says them here, of
// connections that end in just that way, so this fails when a new version of Go has other words. What a
// socket says is handed to the client instead, because which of these a server that hangs up turns into is
// up to the machine.
func TestWhatCountsAsABrokenConnection(t *testing.T) {
	const http1, http2 = false, true
	const streamReset = "stream error: stream ID 1; INTERNAL_ERROR; received from peer"
	handed := func(err error) func(*testing.T) error {
		return func(*testing.T) error {
			client := &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) { return nil, err })}
			return get(client, "http://x")
		}
	}
	socket := func(op, call string, errno syscall.Errno) error {
		return &net.OpError{Op: op, Net: "tcp", Err: os.NewSyscallError(call, errno)}
	}
	for _, tc := range []struct {
		name  string
		says  string // how the error ends, when Go's client says it
		broke bool
		why   string // what a person reads after the words, empty for nothing
		err   func(t *testing.T) error
	}{
		{"hung up before the request was on the connection", "http: server closed idle connection", true, "", func(t *testing.T) error {
			client, srv := servedBy(t, http1, nil)
			return ask(client, heldBack(func() { _ = srv.Close() }))
		}},
		{"hung up as the request went on it", "", true, "", handed(&net.OpError{Op: "write", Net: "tcp", Err: net.ErrClosed})},
		{"hung up without an answer", ": EOF", true, "", func(*testing.T) error {
			return get(answeredWith(""), "http://x")
		}},
		{"hung up half way", "unexpected EOF", true, "", func(*testing.T) error {
			return get(answeredWith("HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\n[{"), "http://x")
		}},
		{"hung up half way, and never said how much would come", "unexpected end of JSON input", true, "", func(*testing.T) error {
			return get(answeredWith("HTTP/1.1 200 OK\r\n\r\n[{"), "http://x")
		}},
		{"hung up two bytes before the end", "http: unexpected EOF reading trailer", true, "", func(*testing.T) error {
			return get(answeredWith("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n[]\r\n0\r\n"), "http://x")
		}},
		{"no answer for a minute", "context deadline exceeded (Client.Timeout exceeded while awaiting headers)", true, "it took too long", func(*testing.T) error {
			client := &http.Client{Timeout: time.Minute, Transport: transport(func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				synctest.Wait() // until the client knows it too
				return nil, req.Context().Err()
			})}
			return get(client, "http://x")
		}},
		{"half an answer in a minute", "context deadline exceeded", true, "it took too long", func(t *testing.T) error {
			client, _ := servedBy(t, http1, half)
			client.Timeout = time.Minute
			return get(client, "http://x")
		}},

		{"HTTP/2, hung up before the request was on the connection", "http2: client conn could not be established", true, "", func(t *testing.T) error {
			client, srv := servedBy(t, http2, nil)
			return ask(client, heldBack(func() { _ = srv.Close() }))
		}},
		{"HTTP/2, hung up half way", "unexpected EOF", true, "", func(t *testing.T) error {
			client, srv := servedBy(t, http2, half)
			whenQuiet(func() { _ = srv.Close() })
			return get(client, "http://x")
		}},
		{"HTTP/2, hung up half way, with some of the request still to come", "http2: client conn is closed", true, "", func(t *testing.T) error {
			client, srv := servedBy(t, http2, half)
			req, _ := http.NewRequest(http.MethodPost, "http://x", body(func(p []byte) (int, error) {
				synctest.Wait()
				_ = srv.Close()
				synctest.Wait()
				return copy(p, "null"), nil
			}))
			return ask(client, req)
		}},
		{"HTTP/2, another request found the connection dead", "http2: client connection force closed via ClientConn.Close", true, "", func(t *testing.T) error {
			client, _ := servedBy(t, http2, half)
			tr, dead := client.Transport.(*http.Transport), new(atomic.Bool)
			dial := tr.DialContext
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := dial(ctx, network, addr)
				return deaf{conn, dead}, err
			}
			whenQuiet(func() {
				dead.Store(true)
				_ = get(client, "http://x")
			})
			return get(client, "http://x")
		}},
		{"HTTP/2, the request reset", streamReset, true, streamReset, func(t *testing.T) error {
			client, _ := servedBy(t, http2, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
			return get(client, "http://x")
		}},
		{"HTTP/2, the request reset half way", streamReset, true, streamReset, func(t *testing.T) error {
			client, _ := servedBy(t, http2, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `[{"nu`)
				_ = http.NewResponseController(w).Flush()
				panic(http.ErrAbortHandler)
			})
			return get(client, "http://x")
		}},
		{"HTTP/2, told to go away half way", `http2: server sent GOAWAY and closed the connection; LastStreamID=1, ErrCode=NO_ERROR, debug=""`, true, "the server ended it", func(t *testing.T) error {
			client, srv := servedBy(t, http2, half)
			whenQuiet(func() {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				go func() { _ = srv.Shutdown(ctx) }() // says GOAWAY, and waits for the request
				synctest.Wait()
				_ = srv.Close()
			})
			return get(client, "http://x")
		}},
		{"HTTP/2, told to go away at once", "http2: Transport received GOAWAY from server ErrCode:ENHANCE_YOUR_CALM", true, "the server ended it", func(*testing.T) error {
			return get(playedBy(http2, func(conn net.Conn) {
				go func() { _, _ = io.Copy(io.Discard, conn) }()
				synctest.Wait() // for the request
				// Two frames: SETTINGS with none in it, and GOAWAY, which has seen no request and says why.
				_, _ = io.WriteString(conn, "\x00\x00\x00\x04\x00\x00\x00\x00\x00"+
					"\x00\x00\x08\x07\x00\x00\x00\x00\x00"+"\x00\x00\x00\x00"+"\x00\x00\x00\x0b")
			}), "http://x")
		}},

		{"a TLS handshake nobody answers", "net/http: TLS handshake timeout", true, "net/http: TLS handshake timeout", func(*testing.T) error {
			return get(playedBy(http1, func(net.Conn) {}), "https://x")
		}},
		{"a TLS handshake cut off", ": EOF", true, "", func(*testing.T) error {
			return get(answeredWith(""), "https://x")
		}},

		{"reset", "", true, "read tcp: read: connection reset by peer", handed(socket("read", "read", syscall.ECONNRESET))},
		{"aborted", "", true, "read tcp: read: software caused connection abort", handed(socket("read", "read", syscall.ECONNABORTED))},
		{"gone when more was sent", "", true, "write tcp: write: broken pipe", handed(socket("write", "write", syscall.EPIPE))},
		{"refused", "", true, "dial tcp: connect: connection refused", handed(socket("dial", "connect", syscall.ECONNREFUSED))},
		{"no route to the host", "", true, "dial tcp: connect: no route to host", handed(socket("dial", "connect", syscall.EHOSTUNREACH))},
		{"no route to its network", "", true, "dial tcp: connect: network is unreachable", handed(socket("dial", "connect", syscall.ENETUNREACH))},
		{"a dial that took too long", "", true, "dial tcp: i/o timeout", handed(&net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded})},
		{"a lookup that took too long", "", true, "dial tcp: lookup x: i/o timeout", handed(&net.OpError{Op: "dial", Net: "tcp",
			Err: &net.DNSError{Err: "i/o timeout", Name: "x", IsTimeout: true}})},

		{"a name that does not exist, and took its time", "", false, "", handed(&net.OpError{Op: "dial", Net: "tcp",
			Err: &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true, IsTimeout: true}})},
		{"a certificate from nobody gitdr trusts", "x509: certificate signed by unknown authority", false, "", func(t *testing.T) error {
			network := memnet.New()
			srv := &httptest.Server{Listener: network, Config: &http.Server{ErrorLog: log.New(io.Discard, "", 0)}} // it complains of the client that hung up
			srv.StartTLS()
			t.Cleanup(srv.Close)
			tr := &http.Transport{DialContext: network.DialContext, TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}
			return get(&http.Client{Transport: tr}, srv.URL)
		}},
		{"no TLS where there should be", "http: server gave HTTP response to HTTPS client", false, "", func(*testing.T) error {
			return get(answeredWith("HTTP/1.1 400 Bad Request\r\n\r\n"), "https://x")
		}},
		{"no HTTP where there should be", `malformed HTTP response "SSH-2.0-OpenSSH_9.6"`, false, "", func(*testing.T) error {
			return get(answeredWith("SSH-2.0-OpenSSH_9.6\r\n"), "http://x")
		}},
		{"a redirect the source refused", "", false, "", handed(&RedirectError{To: "https://elsewhere", Reason: "it leaves the API"})},
		{"an answer that is a page", "invalid character '<' looking for beginning of value", false, "", func(*testing.T) error {
			return get(answeredWith("HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\n<html>"), "http://x")
		}},
		{"an answer that is empty, as client-go parses it", "EOF", false, "", func(*testing.T) error {
			return json.NewDecoder(strings.NewReader("")).Decode(new([]any))
		}},
		{"no error at all", "", false, "", func(*testing.T) error { return nil }},
	} {
		memnet.Run(t, tc.name, func(t *testing.T) {
			err := tc.err(t)
			if !strings.HasSuffix(fmt.Sprint(err), tc.says) {
				t.Errorf("Go says %q, and not %q any more", err, tc.says)
			}
			got := BrokeOff(context.Background(), "GitHub", err)
			if (got != nil) != tc.broke {
				t.Fatalf("BrokeOff(%v) = %v, want a broken connection: %v", err, got, tc.broke)
			}
			if got == nil {
				return
			}
			want := "the connection to GitHub broke off before the whole answer came"
			if tc.why != "" {
				want += ": " + tc.why
			}
			if got.Error() != want {
				t.Errorf("it says %q, want %q", got, want)
			}
			if !errors.Is(got, err) {
				t.Errorf("%v is no longer in it", err)
			}
			// Once the run is over it is the run that ended the request.
			over, cancel := context.WithCancel(context.Background())
			cancel()
			if got := BrokeOff(over, "GitHub", err); got != nil {
				t.Errorf("after the run ended, BrokeOff = %v, want nil", got)
			}
		})
	}
}

// A request is sent four times, with about one, two and four seconds in between, and what comes back
// after the last of them, or when the run ends during a wait, is marked as a failure that will pass.
func TestWaitToRetry(t *testing.T) {
	cause := errors.New("502")
	log := slog.New(slog.DiscardHandler)
	var slept []time.Duration
	sleep := func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	for failed := 1; failed <= 4; failed++ {
		err := WaitToRetry(context.Background(), failed, cause, sleep, log)
		if last := failed == 4; (err != nil) != last {
			t.Fatalf("after %d failures: %v", failed, err)
		} else if last && (!errors.Is(err, ErrTransient) || !errors.Is(err, cause) || err.Error() != "after 4 tries: 502") {
			t.Errorf("gave up with %v; want what failed, how often it was tried, and the mark", err)
		}
	}
	if len(slept) != 3 {
		t.Fatalf("waited %v, want three waits", slept)
	}
	for i, floor := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		if slept[i] < floor || slept[i] >= floor+time.Second {
			t.Errorf("wait %d = %s, want at least %s and under a second more", i+1, slept[i], floor)
		}
	}

	stopped := func(context.Context, time.Duration) error { return context.Canceled }
	err := WaitToRetry(context.Background(), 1, cause, stopped, log)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) || !errors.Is(err, ErrTransient) {
		t.Errorf("a wait that was stopped = %v; want why, what had failed, and the mark", err)
	}
}

// The real wait ends when its context does. A run stopped during an hour's wait for a rate limit
// stops now, not when the hour is up.
func TestTheWaitEndsWithTheContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
			t.Fatalf("Sleep = %v, want the context's error", err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Errorf("a cancelled wait took %s", waited)
		}
		if err := Sleep(context.Background(), time.Hour); err != nil || time.Since(start) != time.Hour {
			t.Errorf("a wait of an hour = %v after %s, want nil", err, time.Since(start))
		}
	})
}
