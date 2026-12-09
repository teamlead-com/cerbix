// Package mailer sends plain-text email via SMTP for status-page subscriptions
// (confirmation and incident notifications).
package mailer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"
)

// dialTimeout bounds the TCP connect to the SMTP server; sessionDeadline bounds
// the whole conversation. Without these, an unreachable/misconfigured SMTP host
// makes net/smtp's Dial block on the OS TCP timeout (minutes), hanging the HTTP
// request that triggered the send (e.g. a status-page subscription).
const (
	dialTimeout     = 10 * time.Second
	sessionDeadline = 30 * time.Second
)

// sendMailFunc is the SMTP sender, a var so tests capture messages without a
// live server. The default is a timeout-bounded reimplementation of
// smtp.SendMail (which itself has no dial timeout).
var sendMailFunc = sendMailTimeout

// egressDial, when installed by the composition root at startup, replaces the raw
// net.DialTimeout for SMTP so connections go through the SSRF egress guard. nil
// (default) keeps the plain dialer.
var egressDial func(ctx context.Context, network, addr string) (net.Conn, error)

// SetEgressDial installs the guarded dialer used for all SMTP connections. Call
// once at boot before any mail is sent.
func SetEgressDial(d func(ctx context.Context, network, addr string) (net.Conn, error)) {
	egressDial = d
}

// SendMailTimeout is the exported form of the timeout-bounded SMTP send, reused
// by internal/notify so email notification channels get the same dial/session
// deadlines instead of stdlib smtp.SendMail's unbounded blocking (which would
// stall the single outbox worker on a dead SMTP host).
func SendMailTimeout(addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
	return sendMailTimeout(context.Background(), addr, auth, from, to, msg)
}

// SendMailContext is the same send bounded by the CALLER's deadline as well as its own (D-0186).
//
// The outbox gives a delivery a budget derived from the claim's lease, and a branch that ignores it
// is a branch where a deposed worker is still holding an SMTP session while the row's new owner
// sends the same mail. `sessionDeadline` alone cannot express that: it is a fixed span from now, and
// the budget is a point in time that may be nearer.
func SendMailContext(
	ctx context.Context, addr string, auth smtp.Auth, from string, to []string, msg []byte,
) error {
	return sendMailTimeout(ctx, addr, auth, from, to, msg)
}

// sessionTLS is how a session secures its connection: implicitPort is the port that speaks TLS from
// its first byte (SMTPS, 465) and roots the pool a server's certificate is verified against (nil: the
// host's). The product never changes it; an internal test points both at a server of its own, so
// implicit TLS is exercised on a port the test chose rather than on the literal 465 (iter-0232 round 4).
var sessionTLS = struct {
	implicitPort string
	roots        *x509.CertPool
}{implicitPort: "465"}

// tlsConfig is the client's TLS configuration for host.
func tlsConfig(host string) *tls.Config {
	return &tls.Config{ServerName: host, RootCAs: sessionTLS.roots}
}

// ErrNotAccepted marks a send the server certainly did not accept: it failed before the end of the
// message was written whole, or the server answered that end with a refusal (iter-0232 round 3,
// P2-3). A send that failed WITHOUT this mark broke after the end was written and before its answer
// was read: the server may hold the mail, and sending it again may deliver it twice. A send whose end
// the server answered 250 is a mail sent — the session breaking afterwards (QUIT unanswered) is no
// error: the server has taken the mail, and a caller that retried it would deliver it twice.
var ErrNotAccepted = errors.New("mailer: the server did not accept the message")

// notAccepted carries ErrNotAccepted beside the send's own error and reads as that error alone, so a
// logged or stored error text is what it always was.
type notAccepted struct{ err error }

func (e *notAccepted) Error() string { return e.err.Error() }
func (e *notAccepted) Unwrap() []error {
	return []error{e.err, ErrNotAccepted}
}

// refusedBeforeAcceptance marks err as a send the server certainly did not accept (nil stays nil).
func refusedBeforeAcceptance(err error) error {
	if err == nil {
		return nil
	}
	return &notAccepted{err: err}
}

// sendMailTimeout mirrors smtp.SendMail (EHLO → STARTTLS if offered → AUTH →
// MAIL/RCPT/DATA) but dials with a timeout and sets a session deadline so a
// dead SMTP endpoint fails fast instead of hanging the caller. Port 465 (sessionTLS) is
// treated as implicit TLS (SMTPS): the connection is wrapped in TLS before the
// SMTP greeting, since the server never speaks plaintext there (STARTTLS on 465
// deadlocks — client waits for a greeting, server waits for a TLS handshake).
//
// Its error says what the server did with the mail (ErrNotAccepted): every step up to writing the
// message's end, and a refusal of that end, is marked; a failure to read the end's answer is not;
// once the end is answered 250 the send succeeded, whatever QUIT does.
func sendMailTimeout(
	ctx context.Context, addr string, auth smtp.Auth, from string, to []string, msg []byte,
) error {
	accepted, err := sendMailSession(ctx, addr, auth, from, to, msg)
	if accepted {
		return nil
	}
	if err != nil && ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		// The context ended the session (its cancellation closed the connection, or its deadline
		// passed): say so beside the connection's own error, keeping the ErrNotAccepted mark or its
		// absence exactly as the session decided it.
		err = fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return err
}

// sendMailSession is one SMTP session. accepted reports that the server answered the message's end
// 250; err, when accepted is false, is marked ErrNotAccepted unless the end was written whole and its
// answer could not be read.
func sendMailSession(
	ctx context.Context, addr string, auth smtp.Auth, from string, to []string, msg []byte,
) (accepted bool, err error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return false, refusedBeforeAcceptance(err)
	}
	// The caller's deadline caps the dial and the session both. Without a deadline of its own the
	// context contributes nothing and the fixed spans below govern, which is the previous behaviour.
	if err := ctx.Err(); err != nil {
		return false, refusedBeforeAcceptance(err)
	}
	// Route the TCP connect through the SSRF egress guard when installed (resolve →
	// policy check → pinned IP), so a malicious smtp_host can't reach loopback/
	// link-local/metadata/(disallowed) private addresses. TLS ServerName below stays
	// the configured host, so cert validation is unaffected by the pinned dial.
	dialCtx, cancelDial := context.WithTimeout(ctx, dialTimeout)
	defer cancelDial()
	var raw net.Conn
	if egressDial != nil {
		raw, err = egressDial(dialCtx, "tcp", addr)
	} else {
		var d net.Dialer
		raw, err = d.DialContext(dialCtx, "tcp", addr)
	}
	if err != nil {
		return false, refusedBeforeAcceptance(err)
	}
	// raw is the TCP connection as dialled, never reassigned: TLS wraps it in a variable of its own.
	// Every way out of the session ends by closing raw itself — never the TLS connection over it, whose
	// Close first writes a close_notify and waits up to five seconds for a peer that stopped reading
	// (iter-0232 round 4, P1-2). A session that ends well has already closed it with QUIT.
	defer func() { _ = raw.Close() }()
	// The caller's CANCELLATION ends the session at once (iter-0232 round 3): the raw connection is
	// closed, and whatever step was in flight fails — which step, and so what the server holds, is
	// decided below as for any other cut. Without this only the context's deadline reached the
	// connection, and a stopping leader waited for a hung server up to the mail's whole bound. The
	// function reads only raw, fixed before it is registered, so it races with no reassignment.
	stopWatch := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stopWatch()
	// The EARLIER of the session span and the caller's deadline. Taking the minimum rather than one
	// or the other is the point: a long budget must not extend a session past its own limit, and a
	// short one must not be ignored because the session limit happens to be generous.
	deadline := time.Now().Add(sessionDeadline)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = raw.SetDeadline(deadline)

	conn := raw
	implicitTLS := portStr == sessionTLS.implicitPort
	if implicitTLS {
		tlsConn := tls.Client(raw, tlsConfig(host))
		if err := tlsConn.Handshake(); err != nil {
			return false, refusedBeforeAcceptance(err)
		}
		conn = tlsConn
	}

	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return false, refusedBeforeAcceptance(err)
	}

	if err := c.Hello("localhost"); err != nil {
		return false, refusedBeforeAcceptance(err)
	}
	if ok, _ := c.Extension("STARTTLS"); ok && !implicitTLS {
		if err := c.StartTLS(tlsConfig(host)); err != nil {
			return false, refusedBeforeAcceptance(err)
		}
	}
	if auth != nil {
		if ok, _ := c.Extension("AUTH"); ok {
			if err := c.Auth(auth); err != nil {
				return false, refusedBeforeAcceptance(err)
			}
		}
	}
	if err := mailFrom(c, from); err != nil {
		return false, refusedBeforeAcceptance(err)
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return false, refusedBeforeAcceptance(err)
		}
	}
	if accepted, err := data(c, msg); !accepted {
		return false, err
	}
	// The server has taken the mail. QUIT is courtesy: its failure changes nothing the caller can act
	// on, and the deferred close of raw ends the connection either way.
	_ = c.Quit()
	return true, nil
}

// data sends DATA, the message and its end, and reads the end's answer. net/smtp's Data cannot be
// used for this: its closer drops the error of writing the end, so a session cut while the end was
// being written and one cut while its answer was awaited would look alike — and only the first is
// certainly not accepted. A write error means the end was not written whole — a network or TLS
// connection fails a write only with some of its bytes unwritten, and the end's bytes are the last
// ones — so the server cannot have seen the end, nor taken the mail.
func data(c *smtp.Client, msg []byte) (accepted bool, err error) {
	id, err := c.Text.Cmd("DATA")
	if err != nil {
		return false, refusedBeforeAcceptance(err)
	}
	c.Text.StartResponse(id)
	_, _, err = c.Text.ReadResponse(354)
	c.Text.EndResponse(id)
	if err != nil {
		return false, refusedBeforeAcceptance(err)
	}
	w := c.Text.DotWriter()
	if _, err := w.Write(msg); err != nil {
		// The message is cut here: its end is not written — the session's caller closes the connection
		// as it returns — so the server holds part of a message, never a whole one (iter-0232 round 4).
		return false, refusedBeforeAcceptance(err)
	}
	if err := w.Close(); err != nil {
		return false, refusedBeforeAcceptance(err)
	}
	if _, _, err := c.Text.ReadResponse(250); err != nil {
		var refused *textproto.Error
		if errors.As(err, &refused) {
			return false, refusedBeforeAcceptance(err) // the server answered, and not 250
		}
		return false, err // the answer was not read: the server may hold the mail
	}
	return true, nil
}

// mailFrom issues MAIL FROM without the SMTPUTF8 parameter. net/smtp's
// Client.Mail appends SMTPUTF8 whenever the server advertises it — even for an
// all-ASCII envelope — and that flag then breaks forwarding through relays that
// don't support SMTPUTF8 (e.g. AWS SES), permanently bouncing the message. Our
// envelope addresses are ASCII, so SMTPUTF8 is never needed here. BODY=8BITMIME
// is kept when offered (widely supported; lets the UTF-8 body pass 8-bit clean).
func mailFrom(c *smtp.Client, from string) error {
	if strings.ContainsAny(from, "\r\n") {
		return errors.New("mailer: invalid from address")
	}
	cmd := "MAIL FROM:<%s>"
	if ok, _ := c.Extension("8BITMIME"); ok {
		cmd += " BODY=8BITMIME"
	}
	id, err := c.Text.Cmd(cmd, from)
	if err != nil {
		return err
	}
	c.Text.StartResponse(id)
	defer c.Text.EndResponse(id)
	_, _, err = c.Text.ReadResponse(250)
	return err
}

// Settings is a resolved SMTP endpoint. Enabled gates whether mail can be sent.
type Settings struct {
	Enabled       bool
	Host          string
	Port          int
	Username      string
	Password      string
	From          string
	PublicBaseURL string
}

func (s Settings) deliverable() bool {
	return s.Enabled && strings.TrimSpace(s.Host) != "" && strings.TrimSpace(s.From) != ""
}

// Mailer sends plain-text email. It resolves its endpoint per send so the SMTP
// configuration can be changed at runtime from the Settings UI.
type Mailer struct {
	resolve func() Settings
}

// New builds a static Mailer from explicit values (used by tests / config-only).
func New(host string, port int, username, password, from, baseURL string) *Mailer {
	s := Settings{Enabled: true, Host: host, Port: port, Username: username, Password: password, From: from, PublicBaseURL: baseURL}
	return &Mailer{resolve: func() Settings { return s }}
}

// NewLive builds a Mailer that resolves its endpoint per send (live-reconfigurable).
func NewLive(resolve func() Settings) *Mailer { return &Mailer{resolve: resolve} }

func (m *Mailer) settings() Settings {
	if m.resolve == nil {
		return Settings{}
	}
	return m.resolve()
}

// Enabled reports whether the mailer can currently deliver.
func (m *Mailer) Enabled() bool { return m.settings().deliverable() }

// BaseURL returns the public origin (no trailing slash).
func (m *Mailer) BaseURL() string { return strings.TrimRight(m.settings().PublicBaseURL, "/") }

// Send delivers a plain-text email to one recipient, on the background context. Kept for callers
// with no deadline to offer; anything running under a lease should use `SendContext` (D-0186).
func (m *Mailer) Send(to, subject, body string) error {
	return m.SendContext(context.Background(), to, subject, body)
}

// SendContext is the same delivery bounded by the caller's deadline.
//
// The outbox gives every delivery a budget derived from its claim's lease, and this branch — the
// status-page subscription confirmation — was the one that still dialled on `context.Background()`.
// A hung SMTP endpoint could therefore outlive the claim that authorised the send, which is exactly
// the overlap the budget exists to bound.
func (m *Mailer) SendContext(ctx context.Context, to, subject, body string) error {
	s := m.settings()
	if !s.deliverable() {
		return refusedBeforeAcceptance(errors.New("mailer: not configured"))
	}
	port := s.Port
	if port == 0 {
		port = 587
	}
	var auth smtp.Auth
	if s.Username != "" {
		auth = smtp.PlainAuth("", s.Username, s.Password, s.Host)
	}
	// One builder for every mail (sec-hardening-3 T-3, S18): it refuses an address it cannot send
	// before any connection, and writes a one-line, encoded Subject that no title can extend.
	msg, err := BuildMessage(s.From, []string{to}, subject, body)
	if err != nil {
		return refusedBeforeAcceptance(err)
	}
	return sendMailFunc(ctx, fmt.Sprintf("%s:%d", s.Host, port), auth, s.From, []string{to}, msg)
}
