package api_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// iter-0232 round 7 (step 14), the doors themselves: the row a door acts on is deleted after the
// handler's access check passed, and the store call that acts on it answers ErrNotFound — as the real
// store answers it, bare or wrapped. Each door answers what its own access check answers a row it does
// not find, never 500. Every row names the serverError site of TestAStoreNotFoundOnADoorsOwnTargetIsNever500
// it covers (fn|origin), and that walk must see the site answering ErrNotFound: the table cannot name
// a door the source no longer has, nor one that answers 500 again.

// goneStore is the fake store whose method `fail` answers err — the row deleted meanwhile.
type goneStore struct {
	*fakeStore
	fail string
	err  error
}

func (s *goneStore) gone(m string) bool { return s.fail == m }

func (s *goneStore) GetUser(ctx context.Context, id string) (domain.User, error) {
	if s.gone("GetUser") {
		return domain.User{}, s.err
	}
	return s.fakeStore.GetUser(ctx, id)
}

func (s *goneStore) SetTOTPSecret(ctx context.Context, userID, secret string) error {
	if s.gone("SetTOTPSecret") {
		return s.err
	}
	return s.fakeStore.SetTOTPSecret(ctx, userID, secret)
}

func (s *goneStore) CreateIncidentByPrincipal(ctx context.Context, inc domain.Incident, basis domain.ImpactBasisSource,
	openingBody, author string, actor store.AuditActor) (domain.Incident, error) {
	if s.gone("CreateIncidentByPrincipal") {
		return domain.Incident{}, s.err
	}
	return s.fakeStore.CreateIncidentByPrincipal(ctx, inc, basis, openingBody, author, actor)
}

func (s *goneStore) AddIncidentUpdateByPrincipal(ctx context.Context, upd domain.IncidentUpdate, actor store.AuditActor) (domain.IncidentUpdate, error) {
	if s.gone("AddIncidentUpdateByPrincipal") {
		return domain.IncidentUpdate{}, s.err
	}
	return s.fakeStore.AddIncidentUpdateByPrincipal(ctx, upd, actor)
}

func (s *goneStore) DeleteApiToken(ctx context.Context, id string, actor store.AuditActor) error {
	if s.gone("DeleteApiToken") {
		return s.err
	}
	return s.fakeStore.DeleteApiToken(ctx, id, actor)
}

func (s *goneStore) DeleteEscalationPolicy(ctx context.Context, id string) error {
	if s.gone("DeleteEscalationPolicy") {
		return s.err
	}
	return s.fakeStore.DeleteEscalationPolicy(ctx, id)
}

func (s *goneStore) UpdateEscalationPolicy(ctx context.Context, p domain.EscalationPolicy) (domain.EscalationPolicy, error) {
	if s.gone("UpdateEscalationPolicy") {
		return domain.EscalationPolicy{}, s.err
	}
	return s.fakeStore.UpdateEscalationPolicy(ctx, p)
}

func (s *goneStore) DeleteOnCallSchedule(ctx context.Context, id string) error {
	if s.gone("DeleteOnCallSchedule") {
		return s.err
	}
	return s.fakeStore.DeleteOnCallSchedule(ctx, id)
}

func (s *goneStore) UpdateOnCallSchedule(ctx context.Context, sc domain.OnCallSchedule) (domain.OnCallSchedule, error) {
	if s.gone("UpdateOnCallSchedule") {
		return domain.OnCallSchedule{}, s.err
	}
	return s.fakeStore.UpdateOnCallSchedule(ctx, sc)
}

func (s *goneStore) GetOnCallSchedule(ctx context.Context, id string) (domain.OnCallSchedule, error) {
	if s.gone("GetOnCallSchedule") {
		return domain.OnCallSchedule{}, s.err
	}
	return s.fakeStore.GetOnCallSchedule(ctx, id)
}

func (s *goneStore) DeleteOnCallOverride(ctx context.Context, id string) error {
	if s.gone("DeleteOnCallOverride") {
		return s.err
	}
	return s.fakeStore.DeleteOnCallOverride(ctx, id)
}

func (s *goneStore) UpsertPostmortemByPrincipal(ctx context.Context, incidentID, body, author string, actor store.AuditActor) (domain.Postmortem, error) {
	if s.gone("UpsertPostmortemByPrincipal") {
		return domain.Postmortem{}, s.err
	}
	return s.fakeStore.UpsertPostmortemByPrincipal(ctx, incidentID, body, author, actor)
}

func (s *goneStore) DeleteMonitorByPrincipal(ctx context.Context, id string, actor store.AuditActor) error {
	if s.gone("DeleteMonitorByPrincipal") {
		return s.err
	}
	return s.fakeStore.DeleteMonitorByPrincipal(ctx, id, actor)
}

func (s *goneStore) SetNotificationChannelEnabled(ctx context.Context, id string, enabled bool) error {
	if s.gone("SetNotificationChannelEnabled") {
		return s.err
	}
	return s.fakeStore.SetNotificationChannelEnabled(ctx, id, enabled)
}

func (s *goneStore) ProjectSLAReportEnabled(ctx context.Context, projectID string) (bool, error) {
	if s.gone("ProjectSLAReportEnabled") {
		return false, s.err
	}
	return s.fakeStore.ProjectSLAReportEnabled(ctx, projectID)
}

func (s *goneStore) SetProjectSLAReport(ctx context.Context, projectID string, enabled bool) (bool, error) {
	if s.gone("SetProjectSLAReport") {
		return false, s.err
	}
	return s.fakeStore.SetProjectSLAReport(ctx, projectID, enabled)
}

func (s *goneStore) ProjectTelephonyEffective(ctx context.Context, projectID string) (domain.EffectiveTelephony, error) {
	if s.gone("ProjectTelephonyEffective") {
		return domain.EffectiveTelephony{}, s.err
	}
	return s.fakeStore.ProjectTelephonyEffective(ctx, projectID)
}

func (s *goneStore) SetWebhookEnabled(ctx context.Context, id string, enabled bool, actor store.AuditActor) error {
	if s.gone("SetWebhookEnabled") {
		return s.err
	}
	return s.fakeStore.SetWebhookEnabled(ctx, id, enabled, actor)
}

func (s *goneStore) DeleteWebhook(ctx context.Context, id string, actor store.AuditActor) error {
	if s.gone("DeleteWebhook") {
		return s.err
	}
	return s.fakeStore.DeleteWebhook(ctx, id, actor)
}

// goneDoor is one door whose own target is deleted between its access check and its store call.
type goneDoor struct {
	site    string // the serverError site of the source walk: fn|origin
	method  string // the store method that answers ErrNotFound
	err     error  // as the real store returns it
	who     authz.Principal
	verb    string
	pattern string // the route as openapi.yaml spells it
	path    string
	body    string
	seed    func(fs *fakeStore, h http.Handler) // the rows the access check finds; may drive the door first
	want    int
	wantMsg string
}

// goneDoors are the doors round 7 found answering 500 (iter-0232, step 14).
var goneDoors = []goneDoor{
	{site: "me|store.GetUser", method: "GetUser", err: store.ErrNotFound, who: o1Viewer,
		verb: http.MethodGet, pattern: "/api/v1/me", path: "/api/v1/me",
		want: http.StatusUnauthorized, wantMsg: "unauthorized"},
	{site: "totpEnroll|store.SetTOTPSecret", method: "SetTOTPSecret", err: store.ErrNotFound, who: o1Viewer,
		verb: http.MethodPost, pattern: "/api/v1/me/totp/enroll", path: "/api/v1/me/totp/enroll",
		seed: func(fs *fakeStore, _ http.Handler) { fs.passwords["u1"] = "hash" },
		want: http.StatusUnauthorized, wantMsg: "unauthorized"},
	{site: "alertmanagerWebhook|h.openExternalIncident", method: "CreateIncidentByPrincipal",
		err: fmt.Errorf("store: create incident: project %s: %w", "p1", store.ErrNotFound), who: tokenEditor,
		verb: http.MethodPost, pattern: "/api/v1/projects/{projectID}/alerts/alertmanager", path: "/api/v1/projects/p1/alerts/alertmanager",
		body: `{"alerts":[{"status":"firing","fingerprint":"fp-gone","labels":{"alertname":"Gone"}}]}`,
		want: http.StatusNotFound, wantMsg: "not found"},
	{site: "alertmanagerWebhook|h.resolveExternalIncident", method: "AddIncidentUpdateByPrincipal", err: store.ErrNotFound, who: tokenEditor,
		verb: http.MethodPost, pattern: "/api/v1/projects/{projectID}/alerts/alertmanager", path: "/api/v1/projects/p1/alerts/alertmanager",
		body: `{"alerts":[{"status":"resolved","fingerprint":"fp-gone","labels":{"alertname":"Gone"}}]}`,
		seed: func(fs *fakeStore, _ http.Handler) {
			fs.incidents["inc-am"] = domain.Incident{ID: "inc-am", ProjectID: "p1", Title: "Gone", Status: domain.IncidentInvestigating,
				Impact: domain.ImpactMinor, Source: domain.SourceAPI, ExternalKey: "fp-gone"}
		},
		want: http.StatusNotFound, wantMsg: "not found"},
	{site: "deleteApiToken|store.DeleteApiToken", method: "DeleteApiToken", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodDelete, pattern: "/api/v1/tokens/{tokenID}", path: "/api/v1/tokens/at1",
		want: http.StatusNotFound, wantMsg: "not found"},
	{site: "deleteEscalationPolicy|store.DeleteEscalationPolicy", method: "DeleteEscalationPolicy", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodDelete, pattern: "/api/v1/escalation-policies/{policyID}", path: "/api/v1/escalation-policies/ep1",
		seed: seedEscalation, want: http.StatusNotFound, wantMsg: "not found"},
	{site: "updateEscalationPolicy|store.UpdateEscalationPolicy", method: "UpdateEscalationPolicy", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodPut, pattern: "/api/v1/escalation-policies/{policyID}", path: "/api/v1/escalation-policies/ep1",
		body: `{"name":"ops","steps":[{"after_seconds":0,"targets":[{"type":"channel","id":"nc1"}]}]}`,
		seed: seedEscalation, want: http.StatusNotFound, wantMsg: "not found"},
	{site: "deleteOnCallSchedule|store.DeleteOnCallSchedule", method: "DeleteOnCallSchedule", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodDelete, pattern: "/api/v1/oncall-schedules/{scheduleID}", path: "/api/v1/oncall-schedules/sc1",
		seed: seedEscalation, want: http.StatusNotFound, wantMsg: "not found"},
	{site: "updateOnCallSchedule|store.UpdateOnCallSchedule", method: "UpdateOnCallSchedule", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodPut, pattern: "/api/v1/oncall-schedules/{scheduleID}", path: "/api/v1/oncall-schedules/sc1",
		body: `{"name":"rota","shift_seconds":604800,"anchor_at":"2026-01-05T00:00:00Z","participants":["` + goneChannel + `"]}`,
		seed: seedEscalation, want: http.StatusNotFound, wantMsg: "not found"},
	{site: "deleteOverride|store.GetOnCallSchedule", method: "GetOnCallSchedule", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodDelete, pattern: "/api/v1/oncall-overrides/{overrideID}", path: "/api/v1/oncall-overrides/ov1",
		seed: seedEscalation, want: http.StatusNotFound, wantMsg: "not found"},
	{site: "deleteOverride|store.DeleteOnCallOverride", method: "DeleteOnCallOverride", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodDelete, pattern: "/api/v1/oncall-overrides/{overrideID}", path: "/api/v1/oncall-overrides/ov1",
		seed: seedEscalation, want: http.StatusNotFound, wantMsg: "not found"},
	{site: "putPostmortem|store.UpsertPostmortemByPrincipal", method: "UpsertPostmortemByPrincipal", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodPut, pattern: "/api/v1/incidents/{incidentID}/postmortem", path: "/api/v1/incidents/inc1/postmortem",
		body: `{"body":"what happened"}`,
		seed: func(fs *fakeStore, _ http.Handler) {
			inc := fs.incidents["inc1"]
			inc.Status = domain.IncidentResolved
			fs.incidents["inc1"] = inc
		},
		want: http.StatusNotFound, wantMsg: "not found"},
	{site: "deleteMonitor|store.DeleteMonitorByPrincipal", method: "DeleteMonitorByPrincipal", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodDelete, pattern: "/api/v1/monitors/{monitorID}", path: "/api/v1/monitors/mon1",
		want: http.StatusNotFound, wantMsg: "not found"},
	{site: "updateChannel|store.SetNotificationChannelEnabled", method: "SetNotificationChannelEnabled", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodPatch, pattern: "/api/v1/notification-channels/{channelID}", path: "/api/v1/notification-channels/nc1",
		body: `{"enabled":false}`, want: http.StatusNotFound, wantMsg: "not found"},
	{site: "projectSLA|store.ProjectSLAReportEnabled", method: "ProjectSLAReportEnabled", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodGet, pattern: "/api/v1/projects/{projectID}/sla", path: "/api/v1/projects/p1/sla",
		want: http.StatusNotFound, wantMsg: "not found"},
	{site: "setProjectSLAReport|store.SetProjectSLAReport", method: "SetProjectSLAReport", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodPut, pattern: "/api/v1/projects/{projectID}/sla-report", path: "/api/v1/projects/p1/sla-report",
		body: `{"enabled":true}`, want: http.StatusNotFound, wantMsg: "not found"},
	{site: "postProjectTelephonyTestSMS|store.ProjectTelephonyEffective", method: "ProjectTelephonyEffective", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodPost, pattern: "/api/v1/projects/{projectID}/telephony/test-sms", path: "/api/v1/projects/p1/telephony/test-sms",
		want: http.StatusNotFound, wantMsg: "not found"},
	{site: "updateWebhook|store.SetWebhookEnabled", method: "SetWebhookEnabled", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodPatch, pattern: "/api/v1/webhooks/{webhookID}", path: "/api/v1/webhooks/wh1",
		body: `{"enabled":false}`, want: http.StatusNotFound, wantMsg: "not found"},
	{site: "deleteWebhook|store.DeleteWebhook", method: "DeleteWebhook", err: store.ErrNotFound, who: o1Admin,
		verb: http.MethodDelete, pattern: "/api/v1/webhooks/{webhookID}", path: "/api/v1/webhooks/wh1",
		want: http.StatusNotFound, wantMsg: "not found"},
}

// goneChannel is a channel of p1 whose id is a uuid, as an on-call participant's must be.
const goneChannel = "0b8f6f2e-5d1a-4c3e-9a77-1f2e3d4c5b6a"

// seedEscalation stores a policy, a schedule and an override of p1.
func seedEscalation(fs *fakeStore, _ http.Handler) {
	fs.channels[goneChannel] = domain.NotificationChannel{ID: goneChannel, ProjectID: "p1", Type: domain.ChannelWebhook, Name: "rota",
		Config: map[string]string{"url": "https://hook.example/r"}, Enabled: true}
	fs.escPolicies = map[string]domain.EscalationPolicy{"ep1": {ID: "ep1", ProjectID: "p1", Name: "ops",
		Steps: []domain.EscalationStep{{Targets: []domain.EscalationTarget{{Type: domain.EscalationTargetChannel, ID: "nc1"}}}}}}
	fs.oncall = map[string]domain.OnCallSchedule{"sc1": {ID: "sc1", ProjectID: "p1", Name: "rota", ShiftSeconds: 604800,
		Participants: []string{goneChannel}}}
	fs.overrides = map[string]domain.OnCallOverride{"ov1": {ID: "ov1", ScheduleID: "sc1", ChannelID: "nc1"}}
}

func TestADoorsOwnTargetDeletedMeanwhileIsNever500(t *testing.T) {
	for _, d := range goneDoors {
		t.Run(d.site, func(t *testing.T) {
			fs := seededStore()
			gs := &goneStore{fakeStore: fs}
			src := &fakeProviderSource{p: telephony.NewFakeProvider()}
			h := api.New(gs, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithTelephony(src).Router()
			if d.seed != nil {
				d.seed(fs, h)
			}
			gs.fail, gs.err = d.method, d.err
			rec := do(h, d.who, d.verb, d.path, d.body)
			want := `{"error":` + strconv.Quote(d.wantMsg) + `}`
			if got := strings.TrimSpace(rec.Body.String()); rec.Code != d.want || got != want {
				t.Errorf("%s %s with %s answering ErrNotFound = %d %s, want %d %s", d.verb, d.path, d.method, rec.Code, got, d.want, want)
			}
		})
	}
}

// Every row names a serverError site of the source walk that answers ErrNotFound, and its status is
// documented for its operation in openapi.yaml.
func TestTheGoneDoorsAreTheWalksAnsweredSites(t *testing.T) {
	sites := serverErrorSites(t, storeNotFoundFuncs(t))
	answered := map[string]bool{}
	present := map[string]bool{}
	for _, s := range sites {
		present[s.key()] = true
		if s.mapped {
			answered[s.key()] = true
		}
	}
	doc := readSweepOpenAPI(t)
	param := regexp.MustCompile(`\{[^}]*\}`)
	for _, d := range goneDoors {
		switch {
		case !present[d.site]:
			t.Errorf("goneDoors names %q, which the source no longer has: update the row", d.site)
		case !answered[d.site]:
			t.Errorf("%s: the source walk sees the site handing ErrNotFound to serverError unanswered", d.site)
		}
		var op map[string]any
		for p, ops := range doc.Paths {
			if param.ReplaceAllString(p, "{}") == param.ReplaceAllString(d.pattern, "{}") {
				op = asMap(ops[strings.ToLower(d.verb)])
			}
		}
		if op == nil {
			t.Errorf("%s: openapi.yaml has no operation %s %s", d.site, d.verb, d.pattern)
			continue
		}
		if _, ok := asMap(op["responses"])[strconv.Itoa(d.want)]; !ok {
			t.Errorf("%s: openapi.yaml's %s %s does not document %d", d.site, d.verb, d.pattern, d.want)
		}
	}
}
