package mailer

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/mailer/smtpstub"
)

// iter-0232 round 4 (P1-2): a session's cancellation closes the raw TCP connection it dialled — a
// reference fixed before TLS wraps it, so nothing reassigns what the cancellation reads — and never
// waits for a TLS close_notify, which a peer that stopped reading would hold for seconds; a message
// whose writing failed is cut there, its end never written. Implicit TLS is exercised on a port the
// test chose: sessionTLS, not the literal 465, says which port speaks TLS from its first byte.

// useImplicitTLS makes port the session's implicit-TLS port and trusts srv's certificate (srv nil:
// nothing to verify, the server never answers).
func useImplicitTLS(t *testing.T, port int, srv *smtpstub.Server) {
	t.Helper()
	old := sessionTLS
	sessionTLS.implicitPort = strconv.Itoa(port)
	if srv != nil {
		sessionTLS.roots = srv.Roots
	}
	t.Cleanup(func() { sessionTLS = old })
}

// useDial installs d as the session's dialer for the test.
func useDial(t *testing.T, d func(ctx context.Context, network, addr string) (net.Conn, error)) {
	t.Helper()
	old := egressDial
	egressDial = d
	t.Cleanup(func() { egressDial = old })
}

// stallingConn is a TCP connection whose writes, once stalled, hang as on a peer that stopped reading
// with the send buffer full: until the connection is closed, or its write deadline passes. blocked
// receives when a write begins to hang; writesAfterFailure counts the writes after failAfter cut one.
type stallingConn struct {
	net.Conn
	mu        sync.Mutex
	stall     bool
	wdl       time.Time
	blocked   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once

	// failOn, when set, cuts the first write that contains it: half of it is written, then an error.
	failOn             []byte
	failed             bool
	writesAfterFailure int
}

func newStallingConn(c net.Conn) *stallingConn {
	return &stallingConn{Conn: c, blocked: make(chan struct{}, 1), closed: make(chan struct{})}
}

func (c *stallingConn) setStall() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stall = true
}

func (c *stallingConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	stall, wdl := c.stall, c.wdl
	if c.failed {
		c.writesAfterFailure++
	}
	cut := !c.failed && c.failOn != nil && bytes.Contains(p, c.failOn)
	if cut {
		c.failed = true
	}
	c.mu.Unlock()
	if cut {
		n, _ := c.Conn.Write(p[:len(p)/2])
		return n, errors.New("stallingConn: the write was cut")
	}
	if !stall {
		return c.Conn.Write(p)
	}
	select {
	case c.blocked <- struct{}{}:
	default:
	}
	var timeout <-chan time.Time
	if !wdl.IsZero() {
		tm := time.NewTimer(time.Until(wdl))
		defer tm.Stop()
		timeout = tm.C
	}
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	case <-timeout:
		return 0, os.ErrDeadlineExceeded
	}
}

func (c *stallingConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.wdl = t
	c.mu.Unlock()
	return c.Conn.SetDeadline(t)
}

func (c *stallingConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.wdl = t
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

func (c *stallingConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *stallingConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// dialStalling dials as the session would and hands the wrapped connection to got.
func dialStalling(got chan<- *stallingConn) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		sc := newStallingConn(c)
		got <- sc
		return sc, nil
	}
}

// awaitSend waits up to 3 s for a cancelled send's answer; release frees the server if it does not come.
func awaitSend(t *testing.T, done <-chan error, release func()) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		release()
		<-done
		t.Fatal("a cancelled send did not end within 3 s")
		return nil
	}
}

// A session over implicit TLS on a port the test chose: a mail is sent, and a cancellation at RCPT,
// awaiting the end's answer or at QUIT ends the session at once and says what the server took, as
// over plain TCP. Under -race this is also the proof that the cancellation reads no variable the
// session reassigns when TLS wraps the connection.
func TestAnImplicitTLSSessionOnAPortTheTestChose(t *testing.T) {
	t.Run("sent", func(t *testing.T) {
		srv := smtpstub.StartImplicitTLS(t, nil)
		useImplicitTLS(t, srv.Port(), srv)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		m := New("127.0.0.1", srv.Port(), "", "", "cerbix@example.com", "")
		if err := m.SendContext(ctx, "a@example.com", "s", "b"); err != nil {
			t.Fatalf("a send over implicit TLS: %v", err)
		}
		if got := srv.Accepted(); len(got) != 1 || got[0] != "a@example.com" {
			t.Fatalf("the server accepted %v; want a@example.com once", got)
		}
	})
	// The cancellation comes the moment the server finished the handshake, while the session sets up
	// its client over the TLS connection; nothing orders the two but the cancellation itself.
	t.Run("cancelled right after the handshake", func(t *testing.T) {
		srv := smtpstub.StartImplicitTLS(t, nil)
		useImplicitTLS(t, srv.Port(), srv)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv.AfterHandshake = cancel
		m := New("127.0.0.1", srv.Port(), "", "", "cerbix@example.com", "")
		done := make(chan error, 1)
		go func() { done <- m.SendContext(ctx, "a@example.com", "s", "b") }()
		err := awaitSend(t, done, func() {})
		if !errors.Is(err, ErrNotAccepted) || !errors.Is(err, context.Canceled) {
			t.Fatalf("a send cancelled after the handshake: %v; want ErrNotAccepted and context.Canceled", err)
		}
	})
	for _, tc := range []struct {
		name        string
		fault       smtpstub.Fault
		sent        bool
		notAccepted bool
	}{
		{"cancelled at RCPT", smtpstub.StallAtRcpt, false, true},
		{"cancelled awaiting the end's answer", smtpstub.StallAtEnd, false, false},
		{"cancelled at QUIT, the end answered 250", smtpstub.StallAtQuit, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := smtpstub.StartImplicitTLS(t, func(string, int) smtpstub.Fault { return tc.fault })
			srv.Hold = true
			useImplicitTLS(t, srv.Port(), srv)
			m := New("127.0.0.1", srv.Port(), "", "", "cerbix@example.com", "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- m.SendContext(ctx, "a@example.com", "s", "b") }()
			select {
			case <-srv.Reached:
			case <-time.After(10 * time.Second):
				t.Fatal("the server never held the session")
			}
			cancel()
			err := awaitSend(t, done, func() { srv.Resume <- struct{}{} })
			srv.Resume <- struct{}{}
			if tc.sent {
				if err != nil {
					t.Fatalf("a mail answered 250 before the cancel: %v; want it sent", err)
				}
				return
			}
			if err == nil {
				t.Fatal("the cancelled send succeeded; want an error")
			}
			if got := errors.Is(err, ErrNotAccepted); got != tc.notAccepted {
				t.Fatalf("errors.Is(%v, ErrNotAccepted) = %v; want %v", err, got, tc.notAccepted)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the cancelled send's error %v does not carry context.Canceled", err)
			}
		})
	}
}

// A TLS socket that hangs: the server never answers the handshake; or the peer stops reading while the
// message is written; or while its end's answer is awaited, so that a TLS close_notify could not be
// written. A cancellation ends the send at once in each, and says what the server took.
func TestACancelledSendOnAHungTLSSocketEndsAtOnce(t *testing.T) {
	t.Run("mid-handshake", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan net.Conn, 1)
		go func() {
			if c, err := ln.Accept(); err == nil {
				accepted <- c // held open, never read, never answered
			}
		}()
		t.Cleanup(func() {
			_ = ln.Close()
			select {
			case c := <-accepted:
				_ = c.Close()
			default:
			}
		})
		port := ln.Addr().(*net.TCPAddr).Port
		useImplicitTLS(t, port, nil)
		m := New("127.0.0.1", port, "", "", "cerbix@example.com", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- m.SendContext(ctx, "a@example.com", "s", "b") }()
		var server net.Conn
		select {
		case server = <-accepted:
		case <-time.After(10 * time.Second):
			t.Fatal("the session never connected")
		}
		defer func() { _ = server.Close() }()
		cancel()
		err = awaitSend(t, done, func() { _ = server.Close() })
		if !errors.Is(err, ErrNotAccepted) || !errors.Is(err, context.Canceled) {
			t.Fatalf("a send cancelled mid-handshake: %v; want ErrNotAccepted and context.Canceled", err)
		}
	})

	for _, tc := range []struct {
		name        string
		fault       smtpstub.Fault
		notAccepted bool
	}{
		// The peer stops reading once DATA is answered: the message's write hangs in flight.
		{"writing the message", smtpstub.StallAtData, true},
		// The peer read the whole message and stops reading: the session awaits the end's answer, and a
		// close_notify written now would hang until its own five-second deadline.
		{"awaiting the end's answer", smtpstub.StallAtEnd, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := smtpstub.StartImplicitTLS(t, func(string, int) smtpstub.Fault { return tc.fault })
			srv.Hold = true
			useImplicitTLS(t, srv.Port(), srv)
			conns := make(chan *stallingConn, 1)
			useDial(t, dialStalling(conns))
			m := New("127.0.0.1", srv.Port(), "", "", "cerbix@example.com", "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- m.SendContext(ctx, "a@example.com", "s", "b") }()
			select {
			case <-srv.Reached:
			case <-time.After(10 * time.Second):
				t.Fatal("the server never held the session")
			}
			conn := <-conns
			conn.setStall()
			resumed := false
			if tc.fault == smtpstub.StallAtData {
				// DATA is answered now; the message's write hangs in flight before the cancel.
				srv.Resume <- struct{}{}
				resumed = true
				select {
				case <-conn.blocked:
				case <-time.After(10 * time.Second):
					t.Fatal("the message's write never hung")
				}
			}
			cancel()
			err := awaitSend(t, done, func() { _ = conn.Close() })
			if !resumed {
				srv.Resume <- struct{}{}
			}
			if err == nil {
				t.Fatal("the cancelled send succeeded; want an error")
			}
			if got := errors.Is(err, ErrNotAccepted); got != tc.notAccepted {
				t.Fatalf("errors.Is(%v, ErrNotAccepted) = %v; want %v", err, got, tc.notAccepted)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the cancelled send's error %v does not carry context.Canceled", err)
			}
			if !conn.isClosed() {
				t.Fatal("the cancelled send returned with its connection still open")
			}
		})
	}
}

// A write of the message that fails cuts the session there: the connection is closed, nothing more is
// written — never the message's end, which would hand the server a truncated mail as a whole one —
// and the server receives no mail. The message is larger than the session's write buffer, so the
// failing write is the message's own, not its end's.
func TestAFailedMessageWriteClosesTheConnectionWithoutItsEnd(t *testing.T) {
	srv := smtpstub.Start(t, nil)
	conns := make(chan *stallingConn, 1)
	useDial(t, func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialStalling(conns)(ctx, network, addr)
		if err == nil {
			c.(*stallingConn).failOn = []byte("Subject:")
		}
		return c, err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body := strings.Repeat("a line of the warning that makes the message longer than one buffer\n", 1024)
	msg, err := BuildMessage("cerbix@example.com", []string{"a@example.com"}, "s", body)
	if err != nil {
		t.Fatal(err)
	}
	err = sendMailTimeout(ctx, srv.Addr(), nil, "cerbix@example.com", []string{"a@example.com"}, msg)
	if !errors.Is(err, ErrNotAccepted) {
		t.Fatalf("a send whose message write failed: %v; want ErrNotAccepted", err)
	}
	conn := <-conns
	conn.mu.Lock()
	failed, after := conn.failed, conn.writesAfterFailure
	conn.mu.Unlock()
	if !failed {
		t.Fatal("the message's write never failed: the test did not reach its point")
	}
	if after != 0 {
		t.Fatalf("%d writes after the message's write failed; want none — the end is not written", after)
	}
	if !conn.isClosed() {
		t.Fatal("the send returned with its connection open")
	}
	if got := srv.Received(); len(got) != 0 {
		t.Fatalf("the server received %v; want no mail", got)
	}
}
