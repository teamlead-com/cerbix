// Package smtpstub is an SMTP server for tests: it speaks just enough of the protocol for
// internal/mailer (no STARTTLS, no AUTH; implicit TLS with StartImplicitTLS) and breaks the session where the test says, so a test can
// tell a mail the server never accepted from one it accepted before the session broke.
package smtpstub

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// Fault is where a session breaks.
type Fault int

const (
	// None: the server accepts the mail and answers QUIT.
	None Fault = iota
	// CutAtRcpt: the connection is closed when RCPT arrives, unanswered — the mail is certainly not
	// accepted.
	CutAtRcpt
	// RefuseData: the whole message is read and its end is answered 554 — refused.
	RefuseData
	// CutAfterData: the whole message is read and the connection closed without answering its end —
	// whether the mail was accepted is not known to the client.
	CutAfterData
	// CutAtQuit: the message's end is answered 250 — accepted — and the connection is closed when QUIT
	// arrives, unanswered.
	CutAtQuit
	// StallAtRcpt, StallAtEnd and StallAtQuit break nothing themselves: with Hold set the session waits
	// on Resume at RCPT, after reading the whole message (before answering its end), or at QUIT (the end
	// answered 250), and then goes on as None — so whatever ends the session there is the client.
	StallAtRcpt
	StallAtEnd
	StallAtQuit
	// StallAtData: with Hold set the session waits on Resume when DATA arrives, before answering 354,
	// and then goes on as None.
	StallAtData
)

// Server is one listening stub. FaultFor picks each session's fault from its recipient and that
// recipient's attempt (1-based); nil is None for every session. When Hold is set, a session with a
// fault sends its recipient on Reached at its fault point — RCPT for CutAtRcpt and StallAtRcpt, DATA
// for StallAtData, QUIT for StallAtQuit, the message's end for the others — and waits on Resume before
// it acts; a session without one never waits.
type Server struct {
	FaultFor func(to string, attempt int) Fault
	Hold     bool
	Reached  chan string
	Resume   chan struct{}

	// Roots verifies the certificate of a stub started by StartImplicitTLS; nil for a plain one.
	Roots *x509.CertPool
	// AfterHandshake, when set on a stub started by StartImplicitTLS, runs in the session once the TLS
	// handshake completed, before the greeting is written.
	AfterHandshake func()

	ln       net.Listener
	mu       sync.Mutex
	attempts map[string]int
	received []string
	accepted []string
	wg       sync.WaitGroup
}

// Start listens on 127.0.0.1 and serves until the test ends.
func Start(t testing.TB, faultFor func(to string, attempt int) Fault) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return serve(t, ln, faultFor)
}

// StartImplicitTLS is Start on a listener that speaks TLS from its first byte (SMTPS), on a port the
// system picks, with a certificate for 127.0.0.1 made for this test; Roots verifies it.
func StartImplicitTLS(t testing.TB, faultFor func(to string, attempt int) Fault) *Server {
	t.Helper()
	cert, roots := selfSigned(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := serve(t, tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}), faultFor)
	s.Roots = roots
	return s
}

// selfSigned is a certificate for 127.0.0.1 and the pool that trusts it.
func selfSigned(t testing.TB) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "smtpstub"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:         true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, roots
}

func serve(t testing.TB, ln net.Listener, faultFor func(to string, attempt int) Fault) *Server {
	s := &Server{FaultFor: faultFor, ln: ln, attempts: map[string]int{},
		Reached: make(chan string, 16), Resume: make(chan struct{}, 16)}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		close(s.Resume)
		s.wg.Wait()
	})
	return s
}

// Close stops listening; sessions in progress go on. Idempotent with the test's cleanup.
func (s *Server) Close() { _ = s.ln.Close() }

// Port is the port the stub listens on.
func (s *Server) Port() int { return s.ln.Addr().(*net.TCPAddr).Port }

// Addr is host:port.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Received is every recipient whose whole message the server read, in order, one entry per mail.
func (s *Server) Received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.received...)
}

// Accepted is every recipient whose message's end the server answered 250.
func (s *Server) Accepted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.accepted...)
}

func (s *Server) serve() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() { _ = c.Close() }()
			s.session(c)
		}()
	}
}

func (s *Server) hold(to string, fault Fault) {
	if !s.Hold || fault == None {
		return
	}
	s.Reached <- to
	<-s.Resume
}

func (s *Server) session(c net.Conn) {
	if tc, ok := c.(*tls.Conn); ok {
		if err := tc.Handshake(); err != nil {
			return
		}
		if s.AfterHandshake != nil {
			s.AfterHandshake()
		}
	}
	r := bufio.NewReader(c)
	say := func(line string) bool {
		_, err := c.Write([]byte(line + "\r\n"))
		return err == nil
	}
	if !say("220 stub ESMTP") {
		return
	}
	var to string
	fault := None
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250 stub")
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			to = strings.Trim(strings.TrimSpace(line)[len("RCPT TO:"):], "<> ")
			s.mu.Lock()
			s.attempts[to]++
			n := s.attempts[to]
			s.mu.Unlock()
			if s.FaultFor != nil {
				fault = s.FaultFor(to, n)
			}
			if fault == CutAtRcpt {
				s.hold(to, fault)
				return
			}
			if fault == StallAtRcpt {
				s.hold(to, fault)
			}
			say("250 ok")
		case cmd == "DATA":
			if fault == StallAtData {
				s.hold(to, fault)
			}
			say("354 go ahead")
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
			}
			s.mu.Lock()
			s.received = append(s.received, to)
			s.mu.Unlock()
			if fault != StallAtRcpt && fault != StallAtQuit && fault != StallAtData {
				s.hold(to, fault)
			}
			switch fault {
			case CutAfterData:
				return
			case RefuseData:
				say("554 refused")
				continue
			}
			s.mu.Lock()
			s.accepted = append(s.accepted, to)
			s.mu.Unlock()
			say("250 queued")
		case cmd == "QUIT":
			if fault == CutAtQuit {
				return
			}
			if fault == StallAtQuit {
				s.hold(to, fault)
			}
			say("221 bye")
			return
		case cmd == "RSET", cmd == "NOOP":
			say("250 ok")
		default:
			say("502 unknown")
		}
	}
}
