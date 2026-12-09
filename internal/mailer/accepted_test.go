package mailer_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/mailer"
	"github.com/teamlead-com/cerbix/internal/mailer/smtpstub"
)

// iter-0232 round 3 (P2-3): once the server answered the message's end 250 it has taken the mail; a
// session that breaks after that — QUIT unanswered — is a mail sent, not a failure a caller retries.
func TestAMailTheServerAcceptedIsSentThoughTheSessionBrokeAfter(t *testing.T) {
	srv := smtpstub.Start(t, func(string, int) smtpstub.Fault { return smtpstub.CutAtQuit })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m := mailer.New("127.0.0.1", srv.Port(), "", "", "cerbix@example.com", "")
	if err := m.SendContext(ctx, "a@example.com", "s", "b"); err != nil {
		t.Errorf("a mail the server accepted before QUIT went unanswered: %v; want it sent", err)
	}
	if got := srv.Accepted(); len(got) != 1 {
		t.Fatalf("the server accepted %v; want one mail", got)
	}
}

// A send says whether the server certainly did not take the mail (ErrNotAccepted): cut at RCPT, or
// its end refused, it did not; cut after the whole message was written and before the end's answer
// was read, the server may hold it, and the error is not marked; nothing listening is not accepted.
func TestASendSaysWhetherTheServerCertainlyDidNotAcceptTheMail(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fault       smtpstub.Fault
		notAccepted bool
	}{
		{"cut at RCPT", smtpstub.CutAtRcpt, true},
		{"end refused", smtpstub.RefuseData, true},
		{"end unanswered", smtpstub.CutAfterData, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := smtpstub.Start(t, func(string, int) smtpstub.Fault { return tc.fault })
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			m := mailer.New("127.0.0.1", srv.Port(), "", "", "cerbix@example.com", "")
			err := m.SendContext(ctx, "a@example.com", "s", "b")
			if err == nil {
				t.Fatal("the send succeeded; want an error")
			}
			if got := errors.Is(err, mailer.ErrNotAccepted); got != tc.notAccepted {
				t.Fatalf("errors.Is(%v, ErrNotAccepted) = %v; want %v", err, got, tc.notAccepted)
			}
		})
	}
	t.Run("nothing listening", func(t *testing.T) {
		srv := smtpstub.Start(t, nil)
		port := srv.Port()
		srv.Close()
		m := mailer.New("127.0.0.1", port, "", "", "cerbix@example.com", "")
		err := m.SendContext(context.Background(), "a@example.com", "s", "b")
		if !errors.Is(err, mailer.ErrNotAccepted) {
			t.Fatalf("a send to nothing listening: %v; want ErrNotAccepted", err)
		}
	})
	t.Run("an ended context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		m := mailer.New("127.0.0.1", 25, "", "", "cerbix@example.com", "")
		err := m.SendContext(ctx, "a@example.com", "s", "b")
		if !errors.Is(err, mailer.ErrNotAccepted) || !errors.Is(err, context.Canceled) || err.Error() != context.Canceled.Error() {
			t.Fatalf("a send on an ended context: %v; want ErrNotAccepted around context.Canceled, reading as it", err)
		}
	})
}

// A send whose context is cancelled mid-session ends at once — the connection is closed — and says
// what the server did with the mail exactly as for any other cut: at RCPT the server certainly did not
// take it (ErrNotAccepted); after the whole message was written and before the end's answer it may
// hold it (an error without the mark); after the end was answered 250 it is sent. The context has no
// deadline, so only the cancellation can end the session before the stub is released.
func TestACancelledSendEndsAtOnceAndSaysWhatTheServerTook(t *testing.T) {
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
			srv := smtpstub.Start(t, func(string, int) smtpstub.Fault { return tc.fault })
			srv.Hold = true
			m := mailer.New("127.0.0.1", srv.Port(), "", "", "cerbix@example.com", "")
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
			var err error
			select {
			case err = <-done:
			case <-time.After(3 * time.Second):
				srv.Resume <- struct{}{}
				<-done
				t.Fatal("a cancelled send did not end within 3 s; it ran on until the server answered")
			}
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
			if got := errors.Is(err, mailer.ErrNotAccepted); got != tc.notAccepted {
				t.Fatalf("errors.Is(%v, ErrNotAccepted) = %v; want %v", err, got, tc.notAccepted)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the cancelled send's error %v does not carry context.Canceled", err)
			}
		})
	}
}
