package api_test

// iter-0232 round 7 (the owner's rule for every route): a deadlock victim (40P01) or a foreign key
// that met its row deleted meanwhile (23503) that reaches a response is never a 500. The net of
// serverError — and storeFailed of the sign-in doors, which share it (auth.WriteStoreConflict) —
// answers the first 503 {"error":"the request conflicted with another one; try again"} with
// Retry-After: 1 and one WARN api_deadlock, the second 409 {"error":"a record the request refers to
// was deleted meanwhile; try again"} with one WARN api_reference_gone naming the constraint; a door
// that answers one of them itself keeps its answer.
//
// The sweep drives every route the request-value sweep drives — read from the source, the sign-in
// operations from openapi.yaml, so a route added later is swept without touching this file — over
// the real store, in a database of its own. The fault is the DATABASE's: a trigger on every table of
// the schema raises the SQLSTATE, with a constraint's name, a message and a detail of its own, on
// every row a statement inserts, updates or deletes while the fault is on. So every write of every
// route meets it, and the error comes back wrapped exactly as the store wraps it in production —
// no store method is listed or faked by hand. The fault is turned on for one request at a time,
// after the route's entities and body are ready, and off again before anything else is written.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/totp"
)

// The text and the value of every faulted statement's error: neither may reach an answer, nor the
// net's line.
const (
	faultMessage    = "sweep-fault-text-91c4"
	faultDetail     = "Key (id)=(sweep-fault-value-91c4) is not present"
	faultConstraint = "sweep_fault_fkey"
)

// storeFault is one SQLSTATE the sweep injects, and what the net answers it with.
type storeFault struct {
	name, code string
	status     int
	sentence   string
	line       string // the net's log line, up to its first key's value
}

var storeFaults = []storeFault{
	{"deadlock", "40P01", http.StatusServiceUnavailable, auth.DeadlockSentence, "level=WARN msg=api_deadlock op="},
	{"reference gone", "23503", http.StatusConflict, auth.ReferenceGoneSentence, "level=WARN msg=api_reference_gone op="},
}

// storeFaultSwitch is the installed fault: the schema, named at run time, that holds its switch, its
// counter, its functions and the name of its triggers.
type storeFaultSwitch struct {
	e      *sweepEnv
	schema string
}

// installStoreFaults creates the fault's schema — its switch, its counter, the predicate its triggers
// fire on and its trigger function — and a BEFORE ROW trigger on every table of the public schema (a
// partitioned table and a hypertable pass theirs to their partitions and chunks). Every name is the
// run's own (the process and the clock), and the trigger fires only WHEN the switch is on, so it
// touches no row while it is off. A cleanup drops the schema, and with it every trigger.
func (e *sweepEnv) installStoreFaults(t *testing.T) *storeFaultSwitch {
	t.Helper()
	f := &storeFaultSwitch{e: e, schema: fmt.Sprintf("sweepfault_%d_%d", os.Getpid(), time.Now().UnixNano())}
	sc := f.schema
	t.Cleanup(func() {
		if _, err := e.conn.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+sc+` CASCADE`); err != nil {
			t.Errorf("drop the store fault: %v", err)
		}
	})
	ddl := []string{
		`CREATE SCHEMA ` + sc,
		`CREATE TABLE ` + sc + `.mode (code text, constraint_name text)`,
		`INSERT INTO ` + sc + `.mode VALUES (NULL, NULL)`,
		`CREATE SEQUENCE ` + sc + `.hits`,
		`CREATE FUNCTION ` + sc + `.armed() RETURNS boolean LANGUAGE sql VOLATILE AS
			$$ SELECT code IS NOT NULL FROM ` + sc + `.mode $$`,
		`CREATE FUNCTION ` + sc + `.fire() RETURNS trigger LANGUAGE plpgsql AS $$
		DECLARE c text; k text;
		BEGIN
			SELECT code, constraint_name INTO c, k FROM ` + sc + `.mode;
			IF c IS NOT NULL THEN
				PERFORM nextval('` + sc + `.hits');
				RAISE EXCEPTION USING ERRCODE = c, CONSTRAINT = coalesce(k, ''),
					MESSAGE = '` + faultMessage + `', DETAIL = '` + faultDetail + `';
			END IF;
			IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
			RETURN NEW;
		END $$`,
	}
	for _, q := range ddl {
		if _, err := e.conn.Exec(e.ctx, q); err != nil {
			t.Fatalf("install the store fault: %v\n%s", err, q)
		}
	}
	tables := f.publicTables(t)
	if len(tables) < 80 {
		t.Fatalf("found %d tables to fault, want the whole schema (80 or more)", len(tables))
	}
	for _, table := range tables {
		if _, err := e.conn.Exec(e.ctx, `CREATE TRIGGER `+sc+` BEFORE INSERT OR UPDATE OR DELETE ON `+table+
			` FOR EACH ROW WHEN (`+sc+`.armed()) EXECUTE FUNCTION `+sc+`.fire()`); err != nil {
			t.Fatalf("fault %s: %v", table, err)
		}
	}
	t.Logf("a store fault on %d tables", len(tables))
	return f
}

// publicTables lists the tables of the public schema that are not partitions.
func (f *storeFaultSwitch) publicTables(t *testing.T) []string {
	t.Helper()
	rows, err := f.e.conn.Query(f.e.ctx, `SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return tables
}

// set turns the fault on (code != "") or off.
func (f *storeFaultSwitch) set(t *testing.T, code string) {
	t.Helper()
	var c, k any
	if code != "" {
		c, k = code, faultConstraint
	}
	if _, err := f.e.conn.Exec(f.e.ctx, `UPDATE `+f.schema+`.mode SET code = $1, constraint_name = $2`, c, k); err != nil {
		t.Fatalf("set the store fault: %v", err)
	}
}

// hits is how many rows have met the fault so far (a sequence: a rolled-back write still counts).
func (f *storeFaultSwitch) hits(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.e.conn.QueryRow(f.e.ctx, `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM `+f.schema+`.hits`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// faultRequest is the request a route is sent under the fault.
type faultRequest struct {
	target string
	body   any
	who    authz.Principal
	cookie string // a session cookie's value, for POST /auth/logout
	query  string // added to the route's query
	header http.Header
}

// faultPrep readies what a route's baseline does not bring to a write — the state the write changes
// — and returns the body to send (nil: the baseline's) and the person to send it as (nil: the global
// admin). A route about the caller's own account is sent as a person of its own, so the routes do
// not share a password, a second factor or a phone's hourly codes.
type faultPrep func(e *sweepEnv, doc oaDoc, r sweepRoute, req *faultRequest)

// faultPassword is the password of every person a prep creates.
const faultPassword = "sweep-password-1"

// faultPerson creates a local person with faultPassword, sent as on req.
func (e *sweepEnv) faultPerson(req *faultRequest) string {
	email := e.uniq("person") + "@example.com"
	hash, err := auth.HashPassword(faultPassword)
	if err != nil {
		e.t.Fatal(err)
	}
	u, err := e.st.CreateLocalUser(e.ctx, email, "Person", hash, false)
	if err != nil {
		e.t.Fatal(err)
	}
	req.who = authz.Principal{UserID: u.ID, AuditLabel: email}
	return u.ID
}

// faultPhone gives a person of their own a stored, unverified number and returns its code.
func (e *sweepEnv) faultPhone(req *faultRequest) string {
	id := e.faultPerson(req)
	_, code, err := e.st.SetUserPhone(e.ctx, id, "+15555550"+fmt.Sprintf("%03d", e.seq%1000), fixtureAuditActor)
	if err != nil {
		e.t.Fatalf("store a phone: %v", err)
	}
	return code
}

// faultTOTP enrols a person of their own in two-factor authentication — enabled when enable is set —
// and returns a current code.
func (e *sweepEnv) faultTOTP(req *faultRequest, enable bool) string {
	e.faultPerson(req)
	enrol := e.serve(req.who, http.MethodPost, "/api/v1/me/totp/enroll", nil)
	var got struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(enrol.Body.Bytes(), &got); err != nil || got.Secret == "" {
		e.t.Fatalf("enrol two-factor = %d %s", enrol.Code, truncate(enrol.Body.String()))
	}
	code, err := totp.Code(got.Secret, time.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	if enable {
		rec := e.serve(req.who, http.MethodPost, "/api/v1/me/totp/enable", []byte(`{"code":`+js(code)+`}`))
		if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
			e.t.Fatalf("enable two-factor = %d %s", rec.Code, truncate(rec.Body.String()))
		}
	}
	return code
}

// putFirst sends the PUT a DELETE removes, with the PUT route's own baseline.
func (e *sweepEnv) putFirst(doc oaDoc, r sweepRoute) {
	put := sweepRoute{http.MethodPut, r.pattern}
	body, _ := e.sweepBaseline(doc, put)
	raw, _ := json.Marshal(body)
	if rec := e.do(http.MethodPut, e.fill(put, "", ""), string(raw)); rec.Code >= 300 {
		e.t.Fatalf("PUT before %s = %d %s", r, rec.Code, truncate(rec.Body.String()))
	}
}

// faultPreps are the routes whose baseline leaves nothing for the write to change: the entity it
// removes, confirms or acts on is made first.
var faultPreps = map[string]faultPrep{
	"POST /api/v1/me/password": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		e.faultPerson(req)
		req.body = map[string]any{"current_password": faultPassword, "new_password": "sweep-password-2"}
	},
	"POST /api/v1/me/totp/enable": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		req.body = map[string]any{"code": e.faultTOTP(req, false)}
	},
	"POST /api/v1/me/totp/disable": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		e.faultTOTP(req, true)
		req.body = map[string]any{"password": faultPassword}
	},
	"DELETE /api/v1/me/phone": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) { e.faultPhone(req) },
	"PATCH /api/v1/me/phone/preferences": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		e.faultPhone(req)
		req.body = map[string]any{"language": "de-DE", "quiet_hours": nil}
	},
	"POST /api/v1/me/phone/verify": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		req.body = map[string]any{"code": e.faultPhone(req)}
	},
	"POST /api/v1/me/phone/verify/send": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) { e.faultPhone(req) },
	"DELETE /api/v1/monitors/{monitorID}/notifications/{channelID}": func(e *sweepEnv, _ oaDoc, r sweepRoute, _ *faultRequest) {
		m, ch := e.pathValue(r, "monitorID"), e.pathValue(r, "channelID")
		if rec := e.do(http.MethodPost, "/api/v1/monitors/"+m+"/notifications", `{"channel_id":`+js(ch)+`}`); rec.Code >= 300 {
			e.t.Fatalf("bind a channel = %d %s", rec.Code, truncate(rec.Body.String()))
		}
	},
	"POST /api/v1/monitors/{monitorID}/reactivate": func(e *sweepEnv, _ oaDoc, r sweepRoute, _ *faultRequest) {
		if rec := e.do(http.MethodPost, "/api/v1/monitors/"+e.pathValue(r, "monitorID")+"/retire", ""); rec.Code >= 300 {
			e.t.Fatalf("retire = %d %s", rec.Code, truncate(rec.Body.String()))
		}
	},
	"PATCH /api/v1/projects/{projectID}": func(_ *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		req.body = map[string]any{"default_incident_impact": "minor"}
	},
	"DELETE /api/v1/projects/{projectID}/gate/policy": func(e *sweepEnv, doc oaDoc, r sweepRoute, req *faultRequest) {
		e.putFirst(doc, r)
		req.query = "expected_revision=1"
	},
	"DELETE /api/v1/projects/{projectID}/services/{serviceID}/gate/policy": func(e *sweepEnv, doc oaDoc, r sweepRoute, req *faultRequest) {
		e.putFirst(doc, r)
		req.query = "expected_revision=1"
	},
	"DELETE /api/v1/projects/{projectID}/telephony": func(e *sweepEnv, doc oaDoc, r sweepRoute, _ *faultRequest) {
		e.putFirst(doc, r)
	},
	"POST /api/v1/projects/{projectID}/telephony/regenerate-routes": func(e *sweepEnv, doc oaDoc, _ sweepRoute, _ *faultRequest) {
		e.putFirst(doc, sweepRoute{http.MethodDelete, "/api/v1/projects/{projectID}/telephony"})
	},
	"POST /api/v1/projects/{projectID}/telephony/test-sms": func(e *sweepEnv, doc oaDoc, _ sweepRoute, _ *faultRequest) {
		e.putFirst(doc, sweepRoute{http.MethodDelete, "/api/v1/projects/{projectID}/telephony"})
	},
	"PATCH /api/v1/projects/{projectID}/services/{serviceID}/alerting": func(_ *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		req.body = map[string]any{"owns_paging": true}
	},
	"PUT /api/v1/projects/{projectID}/services/{serviceID}/sla-target/burn-alerting": func(_ *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		req.body = map[string]any{"window": "30d", "burn_alert_enabled": true}
	},
	"POST /api/v1/settings/telephony/test-sms": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		code := e.faultPhone(req)
		if _, err := e.st.VerifyUserPhone(e.ctx, req.who.UserID, code, fixtureAuditActor); err != nil {
			e.t.Fatalf("verify a phone: %v", err)
		}
		req.who.IsGlobalAdmin = true
	},
	"POST /api/v1/agent/backfill": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		// The result's monitor in the agent's region, so the result is recorded, not skipped.
		results, _ := asMap(req.body)["results"].([]any)
		m, err := e.st.GetMonitor(e.ctx, asMap(results[0])["monitor_id"].(string))
		if err != nil {
			e.t.Fatal(err)
		}
		req.query = "region=" + m.Region
	},
	"POST /api/v1/agent/results": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		// A claimed job for the ack to remove.
		if err := e.st.EnqueuePullJob(e.ctx, "core", []byte(`{}`), 60, 60, ""); err != nil {
			e.t.Fatal(err)
		}
		jobs, err := e.st.ClaimPullJobs(e.ctx, "core", 1, 60, nil)
		if err != nil || len(jobs) != 1 {
			e.t.Fatalf("claim a pull job = %d, %v", len(jobs), err)
		}
		asMap(req.body)["ack"] = []any{jobs[0].Token}
	},
	"DELETE /api/v1/projects/{projectID}/sla-target": func(e *sweepEnv, _ oaDoc, _ sweepRoute, _ *faultRequest) {
		if rec := e.do(http.MethodPut, "/api/v1/projects/"+e.projID+"/sla-target", `{"window":"30d","objective":99.9}`); rec.Code >= 300 {
			e.t.Fatalf("PUT sla-target = %d %s", rec.Code, truncate(rec.Body.String()))
		}
	},
	"DELETE /api/v1/projects/{projectID}/services/{serviceID}/gate/overrides/{overrideID}": func(e *sweepEnv, doc oaDoc, _ sweepRoute, _ *faultRequest) {
		post := sweepRoute{http.MethodPost, "/api/v1/projects/{projectID}/services/{serviceID}/gate/override"}
		body, _ := e.sweepBaseline(doc, post)
		raw, _ := json.Marshal(body)
		e.cache["overrideID"] = e.createdID("grant an override", e.do(http.MethodPost, e.fill(post, "", ""), string(raw)))
	},
	"POST /api/v1/public/subscriptions/{token}/confirm": func(e *sweepEnv, _ oaDoc, _ sweepRoute, _ *faultRequest) {
		e.cache["token"] = e.faultSubscriber()
	},
	"DELETE /api/v1/public/subscriptions/{token}": func(e *sweepEnv, _ oaDoc, _ sweepRoute, _ *faultRequest) {
		e.cache["token"] = e.faultSubscriber()
	},
	"POST /api/v1/admin/outbox/dead/{eventID}/replay": func(e *sweepEnv, _ oaDoc, _ sweepRoute, _ *faultRequest) {
		var id string
		if err := e.conn.QueryRow(e.ctx, `INSERT INTO outbox_events (topic, payload, status, attempts)
			VALUES ('monitor_transition', '{}', 'dead', 10) RETURNING id`).Scan(&id); err != nil {
			e.t.Fatalf("a dead outbox event: %v", err)
		}
		e.cache["eventID"] = id
	},
	"POST /api/v1/agent/test-results": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		id, err := e.st.EnqueuePullTest(e.ctx, "core", []byte(`{}`), 60)
		if err != nil {
			e.t.Fatal(err)
		}
		req.body = map[string]any{"id": id, "result": map[string]any{"up": true, "msg": "m"}}
	},
	"POST /auth/logout": func(e *sweepEnv, _ oaDoc, _ sweepRoute, req *faultRequest) {
		req.cookie = "sweep-logout-" + e.uniq("s")
		if _, err := e.st.CreateSession(e.ctx, e.admin.UserID, req.cookie, time.Now().Add(time.Hour)); err != nil {
			e.t.Fatal(err)
		}
	},
}

func init() {
	// Every claim of the agent protocol, given a row of its generation to claim (a write: the claim
	// leases the row).
	for path, enqueue := range map[string]func(e *sweepEnv) error{
		"/api/v1/agent/jobs":    func(e *sweepEnv) error { return e.st.EnqueuePullJob(e.ctx, "core", []byte(`{}`), 60, 60, "") },
		"/api/v1/agent/v2/jobs": func(e *sweepEnv) error { return e.st.EnqueuePullJobV2(e.ctx, "core", []byte(`{}`), 60, 60, "") },
		"/api/v1/agent/v3/jobs": func(e *sweepEnv) error { return e.st.EnqueuePullJobV3(e.ctx, "core", []byte(`{}`), 60, 60, "") },
		"/api/v1/agent/v4/jobs": func(e *sweepEnv) error { return e.st.EnqueuePullJobV4(e.ctx, "core", []byte(`{}`), 60, 60, "") },
		"/api/v1/agent/tests": func(e *sweepEnv) error {
			_, err := e.st.EnqueuePullTest(e.ctx, "core", []byte(`{}`), 60)
			return err
		},
		"/api/v1/agent/v2/tests": func(e *sweepEnv) error {
			_, err := e.st.EnqueuePullTestV2(e.ctx, "core", []byte(`{}`), 60)
			return err
		},
		"/api/v1/agent/v3/tests": func(e *sweepEnv) error {
			_, err := e.st.EnqueuePullTestV3(e.ctx, "core", []byte(`{}`), 60)
			return err
		},
	} {
		faultPreps["GET "+path] = func(e *sweepEnv, _ oaDoc, r sweepRoute, req *faultRequest) {
			if err := enqueue(e); err != nil {
				e.t.Fatalf("a row for %s: %v", r, err)
			}
			// What every claim declares: the newest generation's capabilities.
			req.header = http.Header{"X-Cerbix-Credential-Envelope": {"2"}, "X-Cerbix-Ledger": {"1"}}
		}
	}
}

// faultUnreached are the routes other than GET that no request of the sweep brings to a write, each
// with why. An entry is also checked to stay true: a route named here that meets the fault must leave.
var faultUnreached = map[string]string{
	"POST /api/v1/components/{componentID}/conversion/preview": "a preview writes nothing",
	"POST /api/v1/projects/{projectID}/monitors/test":          "a test of a monitor writes nothing",
	"POST /api/v1/notification-channels/{channelID}/verify":    "the code a phone channel was sent is not the sweep's to read",
	"POST /api/v1/projects/{projectID}/alerts/alertmanager": "an alert opens an incident only for a service with a matching " +
		"alerting source, which the sweep does not configure",
	"POST /api/v1/projects/{projectID}/telephony/regenerate-routes": "the project needs a provider that receives replies",
	"POST /api/v1/projects/{projectID}/telephony/test-sms":          "the project needs phone alerts on and a provider of its own",
	"POST /api/v1/telephony/{route_key}/sms": "a provider's callback is refused before any write without its signature; " +
		"TestInboundStoreConflicts drives its store errors",
	"POST /api/v1/telephony/{route_key}/status":       "as …/sms",
	"POST /api/v1/telephony/{route_key}/voice/gather": "as …/sms",
}

// faultSubscriber creates a subscriber of a page of its own and returns its token.
func (e *sweepEnv) faultSubscriber() string {
	tok := e.uniq("sweep-subscriber-token")
	if _, err := e.st.CreateSubscriber(e.ctx, domain.Subscriber{StatusPageID: e.newStatusPage(),
		Email: e.uniq("sub") + "@example.com", ConfirmToken: tok}); err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// faultBaseline prepares the request the route is sent under the fault: the route's entities, the
// query it needs and the request-value sweep's baseline body, with faultPreps' state on top. A
// sign-in route is given what makes it write: an account with a password, a pending sign-in, a reset
// token.
func (e *sweepEnv) faultBaseline(doc oaDoc, r sweepRoute) faultRequest {
	req := faultRequest{who: e.admin}
	if r == (sweepRoute{http.MethodDelete, "/api/v1/organizations/{orgID}"}) {
		// The sweep's organization is every route's: this delete is given one of its own.
		org, err := e.st.CreateOrganization(e.ctx, e.uniq("doomed"), "Doomed")
		if err != nil {
			e.t.Fatal(err)
		}
		e.cache["orgID"] = org.ID
	}
	req.body, _ = e.sweepBaseline(doc, r)
	if prep := faultPreps[r.String()]; prep != nil {
		prep(e, doc, r, &req)
	}
	req.target = e.fill(r, "", "")
	q := e.queryBaseline(doc, r)
	if req.query != "" {
		extra, err := url.ParseQuery(req.query)
		if err != nil {
			e.t.Fatal(err)
		}
		for k, v := range extra {
			q[k] = v
		}
	}
	if len(q) > 0 {
		req.target += "?" + q.Encode()
	}
	switch r.String() {
	case "POST /auth/local/login", "POST /auth/local/reset/request":
		var probe faultRequest
		e.faultPerson(&probe)
		email := probe.who.AuditLabel
		if r.pattern == "/auth/local/login" {
			req.body = map[string]any{"username": email, "password": faultPassword}
		} else {
			req.body = map[string]any{"email": email}
		}
	case "POST /auth/local/reset/confirm":
		var probe faultRequest
		id := e.faultPerson(&probe)
		tok := e.uniq("sweep-reset-token")
		if err := e.st.CreatePasswordResetToken(e.ctx, id, store.HashToken(tok), time.Now().Add(time.Hour)); err != nil {
			e.t.Fatal(err)
		}
		req.body = map[string]any{"token": tok, "new_password": "sweep-password-2"}
	case "GET /auth/callback":
		state := e.uniq("sweep-state")
		if err := e.st.CreateAuthFlow(e.ctx, store.AuthFlow{State: state, Nonce: "n", PKCEVerifier: strings.Repeat("v", 43),
			RedirectTo: "/", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			e.t.Fatal(err)
		}
		req.target = r.pattern + "?state=" + state + "&code=sweep-code"
	}
	return req
}

// sendRaw sends one request as send does, and keeps the whole answer.
func (e *sweepEnv) sendRaw(r sweepRoute, req faultRequest) (*httptest.ResponseRecorder, string) {
	var raw []byte
	if req.body != nil {
		raw, _ = json.Marshal(req.body)
	} else if r.method == http.MethodPost || r.method == http.MethodPut || r.method == http.MethodPatch {
		raw = []byte(`{}`)
	}
	target := req.target
	if strings.HasPrefix(r.pattern, "/api/v1/agent/") {
		target = withAgentQuery(target)
	}
	var rd io.Reader
	if raw != nil {
		rd = bytes.NewReader(raw)
	}
	hr := httptest.NewRequest(r.method, target, rd)
	if raw != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	if strings.HasPrefix(target, "/api/v1/agent/") {
		hr.Header.Set("Authorization", "Bearer "+sweepAgentToken)
	}
	for k, v := range req.header {
		hr.Header[k] = v
	}
	if req.cookie != "" {
		hr.AddCookie(&http.Cookie{Name: "cerbix_session", Value: req.cookie})
	}
	hr = hr.WithContext(auth.WithPrincipal(hr.Context(), req.who))
	e.logs.take()
	rec := httptest.NewRecorder()
	func() {
		defer func() {
			if v := recover(); v != nil { // one route cannot end the sweep
				rec = httptest.NewRecorder()
				rec.Code = 599
				fmt.Fprintf(rec.Body, "panic: %v", v)
			}
		}()
		e.app.ServeHTTP(rec, hr)
	}()
	return rec, e.logs.take()
}

// faultResult is one route sent under one fault.
type faultResult struct {
	route     sweepRoute
	fault     storeFault
	hits      int64 // rows that met the fault during the request
	code      int
	body      string
	retry     string
	ctype     string // the answer's Content-Type
	setCookie string // the answer's Set-Cookie, if any
	log       string
}

// retryingDoors are the routes whose store runs a deadlock victim's transaction again, three runs in
// all (store.retryOnDeadlock, iter-0232 round 6): under the deadlock fault every run is a victim, and
// the last one is answered by the net.
var retryingDoors = map[string]bool{
	"POST /api/v1/status-pages/{pageID}/components": true,
	"PUT /api/v1/monitors/{monitorID}/successor":    true,
}

// TestStoreConflictsAreNeverServerErrors is the sweep. It logs one line per violation, and the routes
// whose own answer to a fault is not the net's.
func TestStoreConflictsAreNeverServerErrors(t *testing.T) {
	e := newSweepEnv(t)
	doc := readSweepOpenAPI(t)
	routes := append(mountedRoutes(t), documentedAuthRoutes(t, doc)...)
	fault := e.installStoreFaults(t)
	var results []faultResult
	for _, r := range routes {
		for _, f := range storeFaults {
			e.startRoute()
			req := e.faultBaseline(doc, r)
			before := fault.hits(t)
			fault.set(t, f.code)
			rec, log := e.sendRaw(r, req)
			fault.set(t, "")
			results = append(results, faultResult{route: r, fault: f, hits: fault.hits(t) - before, code: rec.Code,
				body: strings.TrimSpace(rec.Body.String()), retry: rec.Header().Get("Retry-After"),
				ctype: rec.Header().Get("Content-Type"), setCookie: rec.Header().Get("Set-Cookie"), log: log})
		}
	}
	checkStoreConflicts(t, results)
}

// netLine matches the net's line in a text log: its message, op and, for a reference, constraint —
// and nothing after them.
var netLine = regexp.MustCompile(`(?m)^time=\S+ (level=WARN msg=api_(?:deadlock|reference_gone) op=\S+(?: constraint=\S+)?)$`)

// doorsLoggingTheRule are the doors that keep an answer of their own to both faults and still log
// the rule's line (iter-0232 round 8): the sign-out's 200 for a reference gone (its deadlock is the
// rule's 503), the reset request's designed 200, the push's 503 `could not record the result`.
var doorsLoggingTheRule = map[string]bool{
	"POST /auth/logout":                true,
	"POST /auth/local/reset/request":   true,
	"POST /api/v1/public/push/{token}": true,
}

// textDoors are the identity provider's doors, whose every refusal is plain text for the browser
// that followed a redirect: they answer the net's sentence alone, as text/plain (iter-0232 round 8).
var textDoors = map[string]bool{
	"GET /auth/login":    true,
	"GET /auth/callback": true,
}

// checkFaultLog holds one route's log, whatever it answered, to the rule (iter-0232 round 8): the
// fault's text and value never reach it, its constraint only in the net's own line, and nothing
// the fault caused is an ERROR.
func checkFaultLog(t *testing.T, where string, res faultResult) {
	t.Helper()
	if l := linesWith(res.log, "sweep-fault"); l != "" {
		t.Errorf("%s logged the database's text: %s", where, truncate(l))
	}
	if l := linesWith(netLine.ReplaceAllString(res.log, ""), faultConstraint); l != "" {
		t.Errorf("%s logged the constraint outside the net's line: %s", where, truncate(l))
	}
	if l := linesWith(res.log, "level=ERROR"); res.hits > 0 && l != "" {
		t.Errorf("%s met the fault and logged an ERROR: %s", where, truncate(l))
	}
}

// linesWith is the lines of log that hold s, so a failure names the line at fault.
func linesWith(log, s string) string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, s) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// checkNetLine holds lines, the net's lines of one route's log, to exactly one of the fault's.
func checkNetLine(t *testing.T, where string, res faultResult, lines [][]string) {
	t.Helper()
	if len(lines) != 1 || !strings.HasPrefix(lines[0][1], res.fault.line) ||
		(res.fault.code == "23503") != strings.HasSuffix(lines[0][1], " constraint="+faultConstraint) {
		t.Errorf("%s: the log holds %d lines of the net, want one %q…: %s", where, len(lines), res.fault.line, truncate(res.log))
	}
}

func checkStoreConflicts(t *testing.T, results []faultResult) {
	t.Helper()
	answered := map[string]int{}
	var own []string
	for _, res := range results {
		where := fmt.Sprintf("%s [%s, %d rows met it]", res.route, res.fault.name, res.hits)
		if strings.Contains(res.body, "sweep-fault") || strings.Contains(res.body, faultConstraint) {
			t.Errorf("%s answered the database's text: %s", where, truncate(res.body))
		}
		checkFaultLog(t, where, res)
		var said struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal([]byte(res.body), &said)
		if textDoors[res.route.String()] && (res.body == auth.DeadlockSentence || res.body == auth.ReferenceGoneSentence) {
			said.Error = res.body // the identity provider's doors answer in plain text
		}
		lines := netLine.FindAllStringSubmatch(res.log, -1)
		switch {
		case said.Error == res.fault.sentence:
			answered[res.fault.name]++
			wantRetry := ""
			if res.fault.status == http.StatusServiceUnavailable {
				wantRetry = "1"
			}
			wantBody, wantType := `{"error":`+js(res.fault.sentence)+`}`, "application/json"
			if textDoors[res.route.String()] {
				wantBody, wantType = res.fault.sentence, "text/plain; charset=utf-8"
			}
			if res.code != res.fault.status || res.retry != wantRetry || res.body != wantBody || res.ctype != wantType {
				t.Errorf("%s = %d %s %q Retry-After %q, want %d %s %q Retry-After %q", where, res.code, res.ctype,
					truncate(res.body), res.retry, res.fault.status, wantType, wantBody, wantRetry)
			}
			if res.setCookie != "" {
				t.Errorf("%s answered the net and set a cookie: %s", where, res.setCookie)
			}
			if res.hits == 0 {
				t.Errorf("%s answered the net, but no row met the fault", where)
			}
			checkNetLine(t, where, res, lines)
			if retryingDoors[res.route.String()] && res.fault.code == "40P01" && res.hits < 3 {
				t.Errorf("%s: %d runs met the deadlock, want three (the first and two more)", where, res.hits)
			}
		case said.Error == auth.DeadlockSentence || said.Error == auth.ReferenceGoneSentence:
			t.Errorf("%s answered the other fault's sentence: %d %s", where, res.code, truncate(res.body))
		case res.code >= 500 && res.code != http.StatusNotImplemented && res.code != http.StatusServiceUnavailable:
			t.Errorf("%s answered %d %s | log: %s", where, res.code, truncate(res.body), truncate(res.log))
		case res.hits == 0 && len(lines) > 0:
			t.Errorf("%s logged the net's line, but no row met the fault: %d %s", where, res.code, truncate(res.body))
		case res.hits > 0:
			// A door that answers the fault itself: a 503 of its own sentence (a push, a subscription's
			// mail), a 404 or 400 of a parent it takes as gone, the designed 200 of a reset request, a
			// best-effort write. Its log is held as every route's (checkFaultLog); a line of the net it
			// writes is the fault's one, and doorsLoggingTheRule must write it. Listed, so a reader
			// sees which.
			if len(lines) > 0 || doorsLoggingTheRule[res.route.String()] {
				checkNetLine(t, where, res, lines)
			}
			own = append(own, fmt.Sprintf("%s → %d %s", where, res.code, truncate(res.body)))
		}
	}
	for key := range doorsLoggingTheRule {
		for _, f := range storeFaults {
			if !sweptUnderFault(results, key, f.code) {
				t.Errorf("%s did not meet the %s fault: doorsLoggingTheRule holds only what the sweep reaches", key, f.name)
			}
		}
	}
	met := map[string]bool{}
	for _, res := range results {
		met[res.route.String()] = met[res.route.String()] || res.hits > 0
	}
	for _, res := range results {
		key := res.route.String()
		if res.fault.code != "40P01" || met[key] {
			if _, listed := faultUnreached[key]; listed && met[key] && res.fault.code == "40P01" {
				t.Errorf("%s meets the fault now: remove it from faultUnreached (%s)", key, faultUnreached[key])
			}
			continue
		}
		if _, listed := faultUnreached[key]; !listed && res.route.method != http.MethodGet {
			t.Errorf("%s never met the fault (%d %s): give it a faultPreps entry that brings it to its write, "+
				"or name in faultUnreached why none can", key, res.code, truncate(res.body))
		}
	}
	for key := range faultUnreached {
		if _, swept := met[key]; !swept {
			t.Errorf("faultUnreached names %s, which the sweep does not send", key)
		}
	}
	sort.Strings(own)
	t.Logf("the net answered %d routes under the deadlock and %d under the reference gone; %d answers of a door's own:\n%s",
		answered["deadlock"], answered["reference gone"], len(own), strings.Join(own, "\n"))
	// The sweep is only as strong as its writes: every route that writes must meet the fault. Fewer
	// answers of the net than this means the trigger or a baseline broke and the sweep went blind.
	for name, floor := range map[string]int{"deadlock": 110, "reference gone": 110} {
		if answered[name] < floor {
			t.Errorf("the net answered %d routes under the %s fault, want at least %d", answered[name], name, floor)
		}
	}
}

// sweptUnderFault reports whether the route key met the fault code in results.
func sweptUnderFault(results []faultResult, key, code string) bool {
	for _, res := range results {
		if res.route.String() == key && res.fault.code == code && res.hits > 0 {
			return true
		}
	}
	return false
}

// TestStoreConflictsAreDocumentedOnce holds openapi.yaml to the rule (iter-0232 round 7): both answers
// are described once, as shared responses, and named by the general rule at the beginning of the
// file, which covers every operation — so no operation lists them, and the request-value sweep's
// documented-responses guard (checkDocumented400) has nothing of theirs to hold per route.
func TestStoreConflictsAreDocumentedOnce(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Info struct {
			Description string `yaml:"description"`
		} `yaml:"info"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	shared := sharedResponses(t)
	for name, sentence := range map[string]string{"RequestConflicted": auth.DeadlockSentence, "ReferenceDeletedMeanwhile": auth.ReferenceGoneSentence} {
		resp, ok := shared[name]
		if !ok {
			t.Errorf("openapi.yaml has no components/responses/%s", name)
			continue
		}
		if desc, _ := resp["description"].(string); !strings.Contains(desc, sentence) {
			t.Errorf("components/responses/%s does not quote %q", name, sentence)
		}
		if !strings.Contains(doc.Info.Description, "#/components/responses/"+name) || !strings.Contains(doc.Info.Description, sentence) {
			t.Errorf("the general rule of openapi.yaml does not name components/responses/%s and its sentence", name)
		}
		if n := strings.Count(string(raw), "#/components/responses/"+name); n != 1 {
			t.Errorf("components/responses/%s is referred to %d times, want once — by the general rule, not by an operation", name, n)
		}
	}
	if asMap(asMap(shared["RequestConflicted"]["headers"])["Retry-After"]) == nil {
		t.Errorf("components/responses/RequestConflicted does not describe Retry-After")
	}
}

// TestStoreConflictAnswersOfTheirOwnFormAreDocumented holds openapi.yaml to the doors that answer the
// rule in a form of their own (iter-0232 round 8): the identity provider's doors, /auth/login and
// /auth/callback, list both answers as text/plain quoting the sentence, the 503 with Retry-After, and
// the general rule says so; the sign-out lists its 503 of a session a deadlock kept, in JSON with
// Retry-After.
func TestStoreConflictAnswersOfTheirOwnFormAreDocumented(t *testing.T) {
	doc := readSweepOpenAPI(t)
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Info struct {
			Description string `yaml:"description"`
		} `yaml:"info"`
	}
	if err := yaml.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(info.Info.Description, "`/auth/login` and `/auth/callback`") || !strings.Contains(info.Info.Description, "`text/plain`") {
		t.Errorf("the general rule of openapi.yaml does not say that /auth/login and /auth/callback answer it as text/plain")
	}
	check := func(method, path, status, mediaType, sentence string, retryAfter bool) {
		t.Helper()
		resp := asMap(asMap(asMap(asMap(doc.Paths[path])[method])["responses"])[status])
		desc, _ := resp["description"].(string)
		if resp == nil || !strings.Contains(desc, sentence) {
			t.Errorf("%s %s does not list %s quoting %q", strings.ToUpper(method), path, status, sentence)
			return
		}
		if asMap(resp["content"])[mediaType] == nil || len(asMap(resp["content"])) != 1 {
			t.Errorf("%s %s lists %s as %v, want %s alone", strings.ToUpper(method), path, status, asMap(resp["content"]), mediaType)
		}
		if (asMap(asMap(resp["headers"])["Retry-After"]) != nil) != retryAfter {
			t.Errorf("%s %s %s: Retry-After described %v, want %v", strings.ToUpper(method), path, status, !retryAfter, retryAfter)
		}
	}
	for _, path := range []string{"/auth/login", "/auth/callback"} {
		check("get", path, "409", "text/plain", auth.ReferenceGoneSentence, false)
		check("get", path, "503", "text/plain", auth.DeadlockSentence, true)
	}
	check("post", "/auth/logout", "503", "application/json", auth.DeadlockSentence, true)
}
