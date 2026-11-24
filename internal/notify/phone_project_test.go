package notify

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// FR-041c §6.5 in DeliverPhone: each channel is delivered through its project's EFFECTIVE configuration
// — the project's own block's provider, SMS options and voice language when it has one — and the
// reservation is handed the configuration the provider was built from, which the store checks under
// its locks. A configuration that cannot be read at all reserves nothing and retries the event.

// blockTelephony is fakeTelephony with project p2 on its own block: a provider of its own, a voice
// language of its own.
func blockTelephony(instance, block telephony.Provider) *fakeTelephony {
	src := enabledTelephony(instance)
	pt := domain.ProjectTelephony{Enabled: true, Provider: domain.TelephonyProviderTwilio, VoiceLanguage: "de-DE",
		UpdatedAt: time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)}
	pt.Normalize()
	src.blocks = map[string]fakeBlock{"p2": {eff: domain.EffectiveTelephonyFor(src.ts, &pt), provider: block}}
	return src
}

func TestDeliverPhoneThroughEachProjectsConfiguration(t *testing.T) {
	instP, blkP := telephony.NewFakeProvider(), telephony.NewFakeProvider()
	plain := voiceTarget("v1", "u1", numA)
	own := voiceTarget("v2", "u2", numB)
	own.ProjectID = "p2"
	st := newPhoneStore(plain, own)
	src := blockTelephony(instP, blkP)
	d := New(st, nil).WithPhone(st, src, nil, discardLogger())

	res, err := d.DeliverPhone(context.Background(), []string{"v1", "v2"}, stepAlert, domain.PhoneEventRef{OutboxEventID: "e1"})
	if err != nil || res.Delivered != 2 {
		t.Fatalf("DeliverPhone = %+v, %v", res, err)
	}
	if c := instP.Calls(); len(c) != 1 || c[0].To != numA || !strings.Contains(c[0].Body, `language="en-US"`) {
		t.Fatalf("the instance's provider: %+v", c)
	}
	if c := blkP.Calls(); len(c) != 1 || c[0].To != numB || !strings.Contains(c[0].Body, `language="de-DE"`) {
		t.Fatalf("the block's provider: %+v; want the block's call in its language", c)
	}
	used := map[string]domain.PhoneProviderUsed{}
	for _, in := range st.reserved {
		used[in.ChannelID] = in.Provider
	}
	if used["v1"].ScopeOrInstance() != domain.PhoneProviderScopeInstance || used["v2"].Scope != domain.PhoneProviderScopeProject ||
		!used["v2"].BlockUpdatedAt.Equal(time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("the reservations were handed %+v; want each project's configuration", used)
	}
}

// A configuration that read nothing (no source of blocks wired, a database error): no reservation, no
// call, the route still counted, and an error that retries the event. A refusal that read the
// configuration (telephony off in the snapshot) is part (a)'s unavailable provider, as before.
func TestDeliverPhoneConfigurationUnreadable(t *testing.T) {
	st := newPhoneStore(smsTarget("c1", numA))
	src := &unreadableTelephony{}
	res, err := New(st, nil).WithPhone(st, src, nil, discardLogger()).
		DeliverPhone(context.Background(), []string{"c1"}, stepAlert, domain.PhoneEventRef{OutboxEventID: "e1"})
	if err == nil || !errors.Is(err, telephony.ErrProjectSourceMissing) || res.Resolved != 1 || res.Delivered != 0 {
		t.Fatalf("DeliverPhone = %+v, %v; want the route counted and the event retried", res, err)
	}
	if len(st.reserved) != 0 || len(st.unsent) != 0 {
		t.Fatalf("an unread configuration reserved %d / recorded %d rows", len(st.reserved), len(st.unsent))
	}
}

// A reservation refused because the block changed meanwhile (domain.ErrPhoneProviderChanged) sends
// nothing and retries the event.
func TestDeliverPhoneProviderChangedIsRetried(t *testing.T) {
	st := newPhoneStore(smsTarget("c1", numA))
	st.reserveErr["c1"] = domain.ErrPhoneProviderChanged
	p := telephony.NewFakeProvider()
	res, err := New(st, nil).WithPhone(st, enabledTelephony(p), nil, discardLogger()).
		DeliverPhone(context.Background(), []string{"c1"}, stepAlert, domain.PhoneEventRef{OutboxEventID: "e1"})
	if !errors.Is(err, domain.ErrPhoneProviderChanged) || res.Resolved != 1 || len(p.Calls()) != 0 {
		t.Fatalf("DeliverPhone = %+v, %v, calls %d", res, err, len(p.Calls()))
	}
}

type unreadableTelephony struct{}

func (unreadableTelephony) ProjectEffective(context.Context, string) (domain.EffectiveTelephony, error) {
	return domain.EffectiveTelephony{}, telephony.ErrProjectSourceMissing
}

func (unreadableTelephony) ProjectProvider(context.Context, string) (telephony.Provider, domain.EffectiveTelephony, error) {
	return nil, domain.EffectiveTelephony{}, telephony.ErrProjectSourceMissing
}
