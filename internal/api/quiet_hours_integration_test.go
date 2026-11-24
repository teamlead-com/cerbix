package api_test

// FR-041c §6.4 "In force now" and "Whose business" on PostgreSQL: the quiet hours a person writes through
// PATCH /api/v1/me/phone/preferences come back on GET /api/v1/me with `active` judged by the server —
// PostgreSQL, which also refuses a zone it cannot load (PLAN L9) — and are returned to that person
// only: not on another person's /me, not on any operator's read (channels, recipients, deliveries, the
// incident's Phone panel, members, users). An operator learns of them only through a
// `quiet_hours_deferred` row, which names no window and no zone.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
)

func TestQuietHoursReturnedToTheirOwnerOnly(t *testing.T) {
	d := newInDB(t)
	ada := d.person("ada@example.com", "Ada Lovelace")
	bob := d.person("bob@example.com", "Bob Byte")
	adaCh := d.channel(domain.ChannelSMS, ada.id)
	asAda := authz.Principal{UserID: ada.id}
	asBob := authz.Principal{UserID: bob.id}
	const prefs = "/api/v1/me/phone/preferences"

	type meQuiet struct {
		Phone *struct {
			QuietHours *struct {
				TZ     string `json:"tz"`
				Start  string `json:"start"`
				End    string `json:"end"`
				Active bool   `json:"active"`
			} `json:"quiet_hours"`
		} `json:"phone"`
	}
	me := func(p authz.Principal) (meQuiet, string) {
		t.Helper()
		rec := do(d.app, p, http.MethodGet, "/api/v1/me", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /me = %d %s", rec.Code, rec.Body.String())
		}
		var m meQuiet
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || m.Phone == nil {
			t.Fatalf("GET /me: %s %v", rec.Body.String(), err)
		}
		return m, rec.Body.String()
	}
	window := func(from, to time.Duration) string {
		now := time.Now().UTC()
		return `{"quiet_hours":{"tz":"Etc/UTC","start":"` + now.Add(from).Format("15:04") + `","end":"` +
			now.Add(to).Format("15:04") + `"}}`
	}

	// A window two hours wide around now is in force; one that starts in two hours is not — whatever
	// the reader's clock says, the server judges.
	if rec := do(d.app, asAda, http.MethodPatch, prefs, window(-time.Hour, time.Hour)); rec.Code != http.StatusOK {
		t.Fatalf("PATCH = %d %s", rec.Code, rec.Body.String())
	}
	if m, _ := me(asAda); m.Phone.QuietHours == nil || !m.Phone.QuietHours.Active || m.Phone.QuietHours.TZ != "Etc/UTC" {
		t.Fatalf("Ada's /me inside the window: %+v", m.Phone.QuietHours)
	}
	if rec := do(d.app, asAda, http.MethodPatch, prefs, window(2*time.Hour, 3*time.Hour)); rec.Code != http.StatusOK {
		t.Fatalf("PATCH = %d %s", rec.Code, rec.Body.String())
	}
	if m, _ := me(asAda); m.Phone.QuietHours == nil || m.Phone.QuietHours.Active {
		t.Fatalf("Ada's /me outside the window: %+v", m.Phone.QuietHours)
	}
	// A zone PostgreSQL cannot load is refused, and nothing changes.
	for _, tz := range []string{"Mars/Olympus_Mons", "UTC+3", "etc/utc"} {
		body := `{"quiet_hours":{"tz":"` + tz + `","start":"22:00","end":"07:00"}}`
		if rec := do(d.app, asAda, http.MethodPatch, prefs, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("zone %q = %d %s, want 400", tz, rec.Code, rec.Body.String())
		}
	}
	if rec := do(d.app, asAda, http.MethodPatch, prefs, window(-time.Hour, time.Hour)); rec.Code != http.StatusOK {
		t.Fatalf("PATCH = %d %s", rec.Code, rec.Body.String())
	}

	// Bob's /me is Bob's: none of his own, and nothing of Ada's.
	if m, body := me(asBob); m.Phone.QuietHours != nil || strings.Contains(body, "Etc/UTC") {
		t.Fatalf("Bob's /me: %s", body)
	}

	// A deferred delivery on an incident, the operator's one trace of Ada's quiet hours.
	mon := d.monitor("quiet", false)
	incID, _ := d.incident(mon, "")
	res, err := d.st.ReservePhoneDelivery(d.ctx, domain.PhoneReserveInput{ProjectID: d.project, ChannelID: adaCh,
		OutboxEventID: d.uuid(), Kind: domain.ChannelSMS, AlertKind: domain.PhoneAlertMonitorDown, MonitorID: mon,
		MonitorSeq: 1, UserID: ada.id, Number: ada.number, AckEligible: true})
	if err != nil || res.Status != domain.PhoneReservationQuietHoursDeferred {
		t.Fatalf("Ada's DOWN inside her quiet hours: %+v %v", res, err)
	}

	var orgID string
	if err := d.conn.QueryRow(d.ctx, `SELECT org_id::text FROM projects WHERE id = $1`, d.project).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/api/v1/projects/" + d.project + "/notification-channels",
		"/api/v1/notification-channels/" + adaCh + "/phone-deliveries",
		"/api/v1/projects/" + d.project + "/phone-recipients",
		"/api/v1/incidents/" + incID + "/phone-activity",
		"/api/v1/incidents/" + incID,
		"/api/v1/projects/" + d.project + "/members",
		"/api/v1/organizations/" + orgID + "/members",
		"/api/v1/admin/users",
	} {
		rec := do(d.app, d.admin, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		for _, leak := range []string{"quiet_hours\"", "Etc/UTC", "\"active\""} {
			if strings.Contains(rec.Body.String(), leak) {
				t.Fatalf("GET %s carries %s: %s", path, leak, rec.Body.String())
			}
		}
		if strings.HasSuffix(path, "/phone-activity") && !strings.Contains(rec.Body.String(), domain.PhoneReasonQuietHoursDeferred) {
			t.Fatalf("the incident's Phone panel does not show the deferred row: %s", rec.Body.String())
		}
	}
}

// T5 review 1: a stored zone PostgreSQL can no longer load does not take the person's phone off
// GET /api/v1/me: the window comes back with active false, and the preferences PATCH still works.
func TestQuietHoursZoneTheDatabaseCannotLoadStaysReadable(t *testing.T) {
	d := newInDB(t)
	ada := d.person("ada@example.com", "Ada Lovelace")
	asAda := authz.Principal{UserID: ada.id}
	d.exec(`UPDATE user_phones SET quiet_hours = '{"tz":"Mars/Gone","start":"22:00","end":"07:00"}' WHERE user_id = $1`, ada.id)
	rec := do(d.app, asAda, http.MethodGet, "/api/v1/me", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(),
		`"quiet_hours":{"tz":"Mars/Gone","start":"22:00","end":"07:00","active":false}`) {
		t.Fatalf("GET /me = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(d.app, asAda, http.MethodPatch, "/api/v1/me/phone/preferences", `{"language":"de-DE"}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"active":false`) {
		t.Fatalf("PATCH language = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(d.app, asAda, http.MethodPatch, "/api/v1/me/phone/preferences",
		`{"quiet_hours":{"tz":"Europe/Berlin","start":"22:00","end":"07:00"}}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"tz":"Europe/Berlin"`) {
		t.Fatalf("PATCH a new window = %d %s", rec.Code, rec.Body.String())
	}
}
