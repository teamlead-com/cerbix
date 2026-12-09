package store

import (
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c, D31 rule 1 with a project's own block and a fallback (§6.3, §6.5, §4.6): "telephony in
// effect" is the instance's switch AND the project's block's when it has one; a voice channel is
// judged by the effective provider (the block's when there is one); and a phone channel that fails
// ONLY that clause is still a route while it names a live fallback. Every place that asks reads the
// same answer: both halves of routablePredicate, resolveServiceRecipientsTx (the on-call channel and
// the project's channels), PhoneTargets, the channel DTO's deliverable/fallback_live, and
// only_route_for. The step resolution is TestPhoneFallbackKeepsAStepTarget's.

// fallbackRouteCase is one project of the matrix world: a paging service whose on-call schedule names
// one phone channel, and the Slack channel that channel names as its fallback (or none).
type fallbackRouteCase struct {
	kind     domain.ChannelType
	fallback string // live, disabled, none, unverified (a live fallback, but the recipient has no verified number)
	project  string
	service  string
	schedule string
	phone    string
	slack    string // "" for none
}

type fallbackRouteWorld struct {
	phoneChannelWorld
	cases []fallbackRouteCase
}

const (
	fbLive       = "live"
	fbDisabled   = "disabled"
	fbNone       = "none"
	fbUnverified = "unverified"
)

func newFallbackRouteWorld(t *testing.T) fallbackRouteWorld {
	t.Helper()
	st, ctx, c := telephonyStore(t)
	org, err := st.CreateOrganization(ctx, "fallback", "Fallback")
	if err != nil {
		t.Fatal(err)
	}
	admin := phoneUser(t, st, ctx, "fbadmin@example.com")
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: admin, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	w := fallbackRouteWorld{phoneChannelWorld: phoneChannelWorld{st: st, ctx: ctx, c: c, org: org.ID, admin: admin,
		actor: AuditActor{ActorUserID: admin, Label: "fbadmin@example.com"}}}
	w.telephony(t, true, domain.TelephonyProviderTwilio)
	n := 0
	for _, kind := range []domain.ChannelType{domain.ChannelSMS, domain.ChannelVoice} {
		for _, fb := range []string{fbLive, fbDisabled, fbNone, fbUnverified} {
			n++
			c := fallbackRouteCase{kind: kind, fallback: fb}
			proj, err := st.CreateProject(ctx, org.ID, fmt.Sprintf("p%d", n), fmt.Sprintf("P%02d %s %s", n, kind, fb))
			if err != nil {
				t.Fatal(err)
			}
			c.project = proj.ID
			svc, err := st.CreateService(ctx, domain.Service{ProjectID: proj.ID, Slug: fmt.Sprintf("svc-%d", n), Name: fmt.Sprintf("SVC %d", n)})
			if err != nil {
				t.Fatal(err)
			}
			c.service = svc.ID
			exec(t, st, ctx, `UPDATE services SET owns_paging = true WHERE id = $1`, svc.ID)
			pw := w.phoneChannelWorld
			pw.project = proj.ID
			person := pw.member(t, fmt.Sprintf("person%d@example.com", n), domain.RoleEditor)
			if fb != fbUnverified {
				pw.verifiedPhone(t, person, fmt.Sprintf("+1555010%04d", n))
			}
			if fb != fbNone {
				slack, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: domain.ChannelSlack,
					Name: "team", Config: map[string]string{"url": "https://hooks.example/team"}, Enabled: true})
				if err != nil {
					t.Fatal(err)
				}
				c.slack = slack.ID
			}
			ch, err := st.CreatePhoneChannel(ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: kind, Name: "pager",
				Recipient: domain.PhoneRecipientUser, RecipientUserID: person, Enabled: true,
				FallbackChannelID: domain.NullableID{Present: c.slack != "", ID: c.slack}}, "", w.actor)
			if err != nil {
				t.Fatalf("create %s: %v", kind, err)
			}
			c.phone = ch.ID
			if fb == fbDisabled {
				// Disabling a fallback is not refused (PLAN L8): it only stops being live.
				if err := st.SetNotificationChannelEnabled(ctx, c.slack, false); err != nil {
					t.Fatal(err)
				}
			}
			sched, err := st.CreateOnCallSchedule(ctx, domain.OnCallSchedule{ProjectID: proj.ID, Name: "primary",
				ShiftSeconds: 86400, Participants: []string{ch.ID}, AnchorAt: time.Now().Add(-24 * time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			c.schedule = sched.ID
			exec(t, st, ctx, `UPDATE services SET oncall_schedule_id = $2 WHERE id = $1`, svc.ID, sched.ID)
			w.cases = append(w.cases, c)
		}
	}
	return w
}

// fbProvider is a provider as the matrix sets it: its name and the Twilio `from` (an MG SID for the
// Messaging Service form).
type fbProvider struct {
	name, provider, from string
	canCall              bool
}

var fbProviders = []fbProvider{
	{"twilio", domain.TelephonyProviderTwilio, "+15005550006", true},
	{"twilio MG", domain.TelephonyProviderTwilio, testMessagingServiceSID, false},
	{"generic_http", domain.TelephonyProviderGenericHTTP, "", false},
}

// setInstance writes the instance's typed columns and its `from` by hand, as a settings save leaves
// them (the generated telephony_can_place_calls reads the document).
func (w fallbackRouteWorld) setInstance(t *testing.T, enabled bool, p fbProvider) {
	t.Helper()
	w.telephony(t, enabled, p.provider)
	exec(t, w.st, w.ctx, `UPDATE instance_settings
		   SET telephony = jsonb_set(telephony, '{twilio}', jsonb_build_object('from', $1::text)) WHERE id = true`, p.from)
}

// setBlock gives every project of the world a block in state "none" (no row), "off" or "on" with
// provider p, written by hand as SaveProjectTelephony leaves the typed columns.
func (w fallbackRouteWorld) setBlock(t *testing.T, state string, p fbProvider) {
	t.Helper()
	for _, c := range w.cases {
		if state == "none" {
			exec(t, w.st, w.ctx, `DELETE FROM project_telephony WHERE project_id = $1`, c.project)
			continue
		}
		exec(t, w.st, w.ctx, `INSERT INTO project_telephony (project_id, telephony, enabled, provider)
			VALUES ($1, jsonb_build_object('twilio', jsonb_build_object('from', $3::text)), $2, $4)
			ON CONFLICT (project_id) DO UPDATE SET telephony = EXCLUDED.telephony, enabled = EXCLUDED.enabled,
			    provider = EXCLUDED.provider`, c.project, state == "on", p.from, p.provider)
	}
}

func (w fallbackRouteWorld) halves(t *testing.T, serviceID string) (schedule, project bool) {
	t.Helper()
	if err := w.st.pool.QueryRow(w.ctx, `SELECT `+routableScheduleSQL+`, `+routableProjectChannelsSQL+`
		  FROM services s WHERE s.id = $1`, serviceID).Scan(&schedule, &project); err != nil {
		t.Fatalf("routable halves: %v", err)
	}
	return schedule, project
}

func (w fallbackRouteWorld) resolve(t *testing.T, projectID, scheduleID string) []string {
	t.Helper()
	tx, err := w.st.pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(w.ctx) //nolint:errcheck // read-only probe
	got, err := resolveServiceRecipientsTx(w.ctx, tx, projectID, scheduleID, time.Now())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	return got
}

// The matrix: {instance off, on} × {no block, block off, block on} × {sms, voice} × {twilio, twilio MG,
// generic_http} × {fallback live, disabled, none, live but another clause fails}. A phone fallback is
// impossible (00122's CHECK and the writers), so it is not a case. Under a block the instance's
// provider is generic_http, which cannot call: a voice channel there is a route only when the BLOCK's
// provider can call.
func TestPhoneFallbackRoutePredicateMatrix(t *testing.T) {
	w := newFallbackRouteWorld(t)
	for _, instOn := range []bool{false, true} {
		for _, block := range []string{"none", "off", "on"} {
			for _, p := range fbProviders {
				if block == "none" {
					w.setInstance(t, instOn, p)
				} else {
					w.setInstance(t, instOn, fbProviders[2])
				}
				w.setBlock(t, block, p)
				inEffect := instOn && block != "off"
				for _, c := range w.cases {
					label := fmt.Sprintf("instance on %v / block %s / %s / %s / fallback %s", instOn, block, p.name, c.kind, c.fallback)
					telephonyReason := ""
					switch {
					case !inEffect:
						telephonyReason = domain.DeliverableTelephonyDisabled
					case c.kind == domain.ChannelVoice && !p.canCall:
						telephonyReason = domain.DeliverableVoiceUnsupportedByProvider
					}
					reason := telephonyReason // R11: the telephony clause is displayed before no_verified_number
					if reason == "" && c.fallback == fbUnverified {
						reason = domain.DeliverableNoVerifiedNumber
					}
					slackLive := c.fallback == fbLive || c.fallback == fbUnverified
					route := reason == "" || (telephonyReason != "" && c.fallback == fbLive)
					via := route && reason != ""
					checkFallbackRouteCase(t, w, c, label, reason, route, via, slackLive)
				}
			}
		}
	}
}

func checkFallbackRouteCase(t *testing.T, w fallbackRouteWorld, c fallbackRouteCase, label, reason string, route, via, slackLive bool) {
	t.Helper()
	// The DTO.
	ch := w.get(t, c.phone)
	want := domain.ChannelDeliverable{Route: route, Reason: reason}
	if via {
		want.Via = domain.DeliverableViaFallback
	}
	if ch.Deliverable == nil || *ch.Deliverable != want {
		t.Errorf("%s: deliverable = %+v, want %+v", label, ch.Deliverable, want)
	}
	if ch.FallbackLive == nil || *ch.FallbackLive != slackLive {
		t.Errorf("%s: fallback_live = %v, want %v", label, ch.FallbackLive, slackLive)
	}
	if want := (domain.NullableID{Present: true, ID: c.slack}); ch.FallbackChannelID != want {
		t.Errorf("%s: fallback_channel_id = %+v, want %+v", label, ch.FallbackChannelID, want)
	}

	// Both halves of routablePredicate. The project half also counts the Slack channel itself, a live
	// channel of the project whenever it is enabled.
	schedule, project := w.halves(t, c.service)
	if schedule != route || project != (route || slackLive) {
		t.Errorf("%s: halves schedule %v project %v, want %v %v", label, schedule, project, route, route || slackLive)
	}

	// resolveServiceRecipientsTx: the project's channels, and the on-call channel (which falls back to
	// the project's channels when it is no route).
	var projectRoutes []string
	if route {
		projectRoutes = append(projectRoutes, c.phone)
	}
	if slackLive {
		projectRoutes = append(projectRoutes, c.slack)
	}
	sort.Strings(projectRoutes)
	if got := w.resolve(t, c.project, ""); !reflect.DeepEqual(got, projectRoutes) {
		t.Errorf("%s: project channels resolved %v, want %v", label, got, projectRoutes)
	}
	onCall := projectRoutes
	if route {
		onCall = []string{c.phone}
	}
	if got := w.resolve(t, c.project, c.schedule); !reflect.DeepEqual(got, onCall) {
		t.Errorf("%s: on-call resolved %v, want %v", label, got, onCall)
	}

	// PhoneTargets: the verdict at send, with what the send path needs to tell the fallback.
	targets, err := w.st.PhoneTargets(w.ctx, []string{c.phone})
	if err != nil || len(targets) != 1 {
		t.Fatalf("%s: targets %v, %v", label, targets, err)
	}
	tg := targets[0]
	if tg.NotRouteReason != reason || tg.ViaFallback != via || tg.RouteByConfiguration() != route ||
		tg.FallbackChannelID != c.slack || tg.FallbackLive != slackLive {
		t.Errorf("%s: target = reason %q via %v route %v fallback %q live %v; want %q %v %v %q %v", label,
			tg.NotRouteReason, tg.ViaFallback, tg.RouteByConfiguration(), tg.FallbackChannelID, tg.FallbackLive,
			reason, via, route, c.slack, slackLive)
	}
	if tg.Route() != (route && !via) {
		t.Errorf("%s: target.Route() = %v, want %v (phoned only when no telephony reason stands)", label, tg.Route(), route && !via)
	}

	// only_route_for: the channel is the only route of its service when it is one and the Slack channel
	// is not live — a live fallback is itself a route of the project.
	only, err := w.st.PhoneChannelsOnlyRouteFor(w.ctx, []string{c.phone})
	if err != nil {
		t.Fatalf("%s: only_route_for: %v", label, err)
	}
	wantOnly := 0
	if route && !slackLive {
		wantOnly = 1
	}
	if got := only[c.phone]; got.Total != wantOnly || len(got.Services) != wantOnly {
		t.Errorf("%s: only_route_for = %+v, want %d service(s)", label, got, wantOnly)
	}
}

// §4.6 — the step resolution (channelInProject): a phone channel kept a route by its live fallback is
// enqueued on its step with telephony off, and one whose fallback is disabled is not; a DISABLED Slack
// channel on a step is still enqueued and still moves last_escalated_at (P14), whatever names it as a
// fallback.
func TestPhoneFallbackKeepsAStepTarget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		slackOn   bool
		wantPhone bool
	}{
		{"live fallback", true, true},
		{"disabled fallback", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPhoneRouteWorld(t)
			alice := w.member(t, "alice@example.com", domain.RoleEditor)
			w.verifiedPhone(t, alice, phoneA)
			slack, err := w.st.CreateNotificationChannel(w.ctx, domain.NotificationChannel{ProjectID: w.f.projectID,
				Type: domain.ChannelSlack, Name: "team", Config: map[string]string{"url": "https://hooks.example/team"}, Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			phone, err := w.st.CreatePhoneChannel(w.ctx, domain.NotificationChannel{ProjectID: w.f.projectID, Type: domain.ChannelSMS,
				Name: "pager", Recipient: domain.PhoneRecipientUser, RecipientUserID: alice, Enabled: true,
				FallbackChannelID: domain.NullableID{Present: true, ID: slack.ID}}, "", w.actor)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.slackOn {
				if err := w.st.SetNotificationChannelEnabled(w.ctx, slack.ID, false); err != nil {
					t.Fatal(err)
				}
			}
			w.telephony(t, false, domain.TelephonyProviderTwilio)
			sched := w.attachSchedule(t, phone.ID)

			got := w.runLadder(t, sched, phone.ID, slack.ID)
			if got.step != 2 {
				t.Fatalf("the ladder stopped at step %d", got.step)
			}
			// Step 0 names the phone and the Slack channel; step 1 the schedule, whose on-call channel is
			// the phone.
			want0 := []string{slack.ID}
			if tc.wantPhone {
				want0 = []string{phone.ID, slack.ID}
			}
			var want1 []string
			if tc.wantPhone {
				want1 = []string{phone.ID}
			}
			byStep := map[int][]string{}
			for _, s := range got.steps {
				byStep[s.Step] = s.ChannelIDs
			}
			if !reflect.DeepEqual(byStep[0], want0) {
				t.Fatalf("step 0 channels = %v, want %v (a disabled Slack is still enqueued)", byStep[0], want0)
			}
			if !reflect.DeepEqual(byStep[1], want1) {
				t.Fatalf("step 1 channels = %v, want %v", byStep[1], want1)
			}
			if got.lastEscalated == nil {
				t.Fatal("last_escalated_at did not move")
			}
		})
	}
}

// P20 with a fallback: a service whose only phone channel is off with telephony is routable when the
// phone names a live fallback, and announces to both — the phone (which records telephony_disabled
// and hands the alert over) and the fallback itself.
func TestPhoneFallbackServiceAnnouncesWithTelephonyOff(t *testing.T) {
	w := newPhoneRouteWorld(t)
	exec(t, w.st, w.ctx, `DELETE FROM service_alert_state`)
	f := alertFixture{projectID: w.f.projectID, serviceID: w.f.serviceID, monitorID: w.f.monitorID}
	bob := w.member(t, "bob@example.com", domain.RoleEditor)
	w.verifiedPhone(t, bob, phoneA)
	slack, err := w.st.CreateNotificationChannel(w.ctx, domain.NotificationChannel{ProjectID: w.f.projectID,
		Type: domain.ChannelSlack, Name: "team", Config: map[string]string{"url": "https://hooks.example/team"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	phone, err := w.st.CreatePhoneChannel(w.ctx, domain.NotificationChannel{ProjectID: w.f.projectID, Type: domain.ChannelSMS,
		Name: "pager", Recipient: domain.PhoneRecipientUser, RecipientUserID: bob, Enabled: true,
		FallbackChannelID: domain.NullableID{Present: true, ID: slack.ID}}, "", w.actor)
	if err != nil {
		t.Fatal(err)
	}
	w.attachSchedule(t, phone.ID)
	w.telephony(t, false, domain.TelephonyProviderTwilio)

	setMemberHealth(t, w.st, w.ctx, f, true)
	evalOnce(t, w.st, w.ctx)
	setMemberHealth(t, w.st, w.ctx, f, false)
	evalOnce(t, w.st, w.ctx)
	got := evalOnce(t, w.st, w.ctx)
	if got.Onsets != 1 {
		t.Fatalf("evaluation = %+v, want the onset announced", got)
	}
	events := alertEvents(t, w.st, w.ctx)
	if len(events) != 1 || !reflect.DeepEqual(events[0].Recipients, []string{phone.ID}) {
		t.Fatalf("announcement = %+v, want one to the on-call phone %s (kept a route by its fallback)", events, phone.ID)
	}
}
