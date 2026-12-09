package scheduler

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/mailer"
)

// hangingQuotaMailer is an SMTP server that never answers: each send waits for its context to end
// and is refused before the server took anything.
type hangingQuotaMailer struct {
	entered  chan struct{}
	returned atomic.Bool
}

func (m *hangingQuotaMailer) Enabled() bool   { return true }
func (m *hangingQuotaMailer) BaseURL() string { return "" }
func (m *hangingQuotaMailer) SendContext(ctx context.Context, _, _, _ string) error {
	select {
	case m.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	m.returned.Store(true)
	return fmt.Errorf("%w: %w", mailer.ErrNotAccepted, ctx.Err())
}

// iter-0232 round 3 (P2-3, the coordinator's follow-up): the quota warnings' mail runs in a loop of
// its own, off the leader's tick, like the voice retry and the fallback sweep. A mail server that
// hangs holds that loop for the mail's bound and nothing else: the tick's own steps — here the
// orphan-counter purge, which the tick runs right after where the quota pass used to run — go on
// while the send hangs. On the old code the tick waited for the send.
func TestAHangingQuotaMailDoesNotHoldTheLeadersTick(t *testing.T) {
	fs := &fakeStore{leader: true, quotaWarnings: [][]domain.PhoneQuotaWarning{{{Scope: domain.PhoneQuotaScopeInstance,
		Kind: domain.PhoneQuotaSMSSegments, Level: 80, Used: 8, Limit: 10, Month: nov2026,
		Recipients: []string{"admin@x.example"}}}}}
	mail := &hangingQuotaMailer{entered: make(chan struct{}, 1)}
	s := New(fs, dispatch.NewInProc(8), testLogger()).WithPhoneQuota(mail, nil)
	s.tick = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("Run did not return after the stop")
		}
	}()

	select {
	case <-mail.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the quota warning's mail was never sent")
	}
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&fs.quotaPurges) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if atomic.LoadInt32(&fs.quotaPurges) == 0 {
		t.Fatalf("the tick's next step did not run in 5 s while the quota mail hung (the send returned: %v)", mail.returned.Load())
	}
	if mail.returned.Load() {
		t.Fatal("the hanging send returned before the tick's step was seen; the test proves nothing")
	}
}
