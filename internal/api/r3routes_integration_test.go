package api_test

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/authz"
)

// randomUUID is a well-formed version-4 uuid that names nothing.
func randomUUID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// iter-0232 round 3 (D-0297): the API routes track — one answer for a nested object that is not
// there, a list that is never null, and an organization that does not exist.

// ── item 27: DELETE of a monitor's channel link that does not exist ───────────────────────────

// TestUnlinkingAChannelThatIsNotLinkedIs404: every other DELETE of a nested object in this API — a
// membership, a service, a gate override, a secret, a status page's subscriber — answers 404 "not
// found" when the object is not there; the unlink of a monitor's channel answered 204 for a channel
// that does not exist, one of another project, one that was never linked and one already unlinked.
// It answers 404 "not found" for each, and 204 for a link that exists.
func TestUnlinkingAChannelThatIsNotLinkedIs404(t *testing.T) {
	d := newBoundsDB(t)
	mon := d.newMonitor()
	linked, unlinked := d.newTextChannel(), d.newTextChannel()
	if rec := d.do(http.MethodPost, "/api/v1/monitors/"+mon+"/notifications", `{"channel_id":`+js(linked)+`}`); rec.Code != http.StatusNoContent {
		t.Fatalf("link = %d %s, want 204", rec.Code, truncate(rec.Body.String()))
	}
	other, err := d.st.CreateProject(d.ctx, d.orgID, "other", "Other")
	if err != nil {
		t.Fatal(err)
	}
	foreign := d.createdID("a channel of another project", d.do(http.MethodPost,
		"/api/v1/projects/"+other.ID+"/notification-channels", `{"name":"elsewhere","type":"webhook","config":{"url":"https://hooks.example.com/x"}}`))

	for _, tc := range []struct{ label, channel string }{
		{"a channel that does not exist", randomUUID(t)},
		{"a channel of another project", foreign},
		{"a channel that is not linked", unlinked},
	} {
		wantError(t, "unlink "+tc.label, d.do(http.MethodDelete, "/api/v1/monitors/"+mon+"/notifications/"+tc.channel, ""),
			http.StatusNotFound, "not found")
	}
	if rec := d.do(http.MethodDelete, "/api/v1/monitors/"+mon+"/notifications/"+linked, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink a linked channel = %d %s, want 204", rec.Code, truncate(rec.Body.String()))
	}
	wantError(t, "unlink it again", d.do(http.MethodDelete, "/api/v1/monitors/"+mon+"/notifications/"+linked, ""),
		http.StatusNotFound, "not found")
}

// ── item 26: an organization that does not exist ─────────────────────────────────────────────

// TestEveryOrganizationRouteAnswers404ForAnOrganizationThatDoesNotExist walks every mounted route
// with an {orgID} — read and write, taken from the source as the request-value sweep takes them, so
// a route added later is walked too — with a well-formed id that names no organization and a valid
// body. A global admin, for whom every organization is in reach, got 200 null, 200 [], 200
// {"bundles":[]} or 400 "could not create …"; every route answers 404 "not found". An organization's
// admin, who is not in that organization, keeps today's answer: 404 "not found", and 403
// "forbidden" on the delete, which a global admin alone may make and which says so before it looks.
// No refused request writes a row.
func TestEveryOrganizationRouteAnswers404ForAnOrganizationThatDoesNotExist(t *testing.T) {
	e := newSweepEnv(t)
	doc := readSweepOpenAPI(t)
	var walked []string
	for _, r := range mountedRoutes(t) {
		if !strings.Contains(r.pattern, "{orgID}") {
			continue
		}
		walked = append(walked, r.String())
		if _, ok := asMap(doc.operation(r)["responses"])["404"]; !ok {
			t.Errorf("%s: openapi.yaml documents no 404", r)
		}
		e.startRoute()
		// The other path values (a membership) are created first, so the counts below are the
		// refused requests' own.
		target := e.fill(r, "orgID", randomUUID(t))
		before := e.rowCounts()
		for _, who := range []struct {
			name string
			p    authz.Principal
			code int
			msg  string
		}{
			{"global admin", e.admin, http.StatusNotFound, "not found"},
			{"org admin of another organization", e.member, http.StatusNotFound, "not found"},
		} {
			if who.p.UserID == e.member.UserID && r.String() == "DELETE /api/v1/organizations/{orgID}" {
				who.code, who.msg = http.StatusForbidden, "forbidden"
			}
			body, _ := e.sweepBaseline(doc, r)
			res := e.send(r, who.name, who.p, target, body)
			var got map[string]any
			_ = json.Unmarshal([]byte(res.body), &got)
			if res.code != who.code || got["error"] != who.msg || len(got) != 1 {
				t.Errorf("%s as %s, an organization that does not exist = %d %s, want %d {\"error\":%q}",
					r, who.name, res.code, truncate(strings.TrimSpace(res.body)), who.code, who.msg)
			}
		}
		if after := e.rowCounts(); after != before {
			t.Errorf("%s: the refused requests wrote rows: %v → %v", r, before, after)
		}
	}
	if len(walked) < 16 {
		t.Fatalf("walked %d {orgID} routes, want every one of them (16 or more): %v", len(walked), walked)
	}
	t.Logf("walked %d {orgID} routes: %s", len(walked), strings.Join(walked, "; "))
}

// rowCounts counts the rows an organization's routes write.
func (e *sweepEnv) rowCounts() [6]int {
	var out [6]int
	for i, table := range []string{"organizations", "projects", "memberships", "status_pages", "api_tokens", "webhooks"} {
		out[i] = e.count(`SELECT count(*) FROM ` + table)
	}
	return out
}

// iter-0232 round 4 item 22 (review P3-3): an organization's existence is not told to a caller who
// is not in it. Over every {orgID} route, read and write, a non-member — an organization's admin,
// not a global admin — gets the same answer, byte for byte, for an organization that does not exist
// and for another organization that does: the status, every header and the body. The other path
// values name entities of that other organization, so only the organization id differs between the
// two requests, and neither writes a row.
func TestANonMemberHearsTheSameForAMissingAndAForeignOrganization(t *testing.T) {
	e := newSweepEnv(t)
	doc := readSweepOpenAPI(t)
	var walked []string
	for _, r := range mountedRoutes(t) {
		if !strings.Contains(r.pattern, "{orgID}") {
			continue
		}
		walked = append(walked, r.String())
		foreign, err := e.st.CreateOrganization(e.ctx, e.uniq("foreign"), "Foreign")
		if err != nil {
			t.Fatal(err)
		}
		e.orgID = foreign.ID
		e.startRoute()
		existing := e.fill(r, "", "")
		missing := e.fill(r, "orgID", randomUUID(t))
		body, _ := e.sweepBaseline(doc, r)
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		} else if r.method == http.MethodPost || r.method == http.MethodPut || r.method == http.MethodPatch {
			raw = []byte(`{}`)
		}
		before := e.rowCounts()
		a := e.serve(e.member, r.method, existing, raw)
		b := e.serve(e.member, r.method, missing, raw)
		if a.Code != b.Code || a.Body.String() != b.Body.String() {
			t.Errorf("%s as a non-member: another organization = %d %s; one that does not exist = %d %s; want the same answer",
				r, a.Code, truncate(strings.TrimSpace(a.Body.String())), b.Code, truncate(strings.TrimSpace(b.Body.String())))
		}
		if ha, hb := headerText(a.Header()), headerText(b.Header()); ha != hb {
			t.Errorf("%s as a non-member: the headers differ — another organization:\n%s\none that does not exist:\n%s", r, ha, hb)
		}
		if a.Code < 400 {
			t.Errorf("%s as a non-member answered %d for another organization: %s", r, a.Code, truncate(a.Body.String()))
		}
		if after := e.rowCounts(); after != before {
			t.Errorf("%s: the refused requests wrote rows: %v → %v", r, before, after)
		}
	}
	if len(walked) < 16 {
		t.Fatalf("walked %d {orgID} routes, want every one of them (16 or more): %v", len(walked), walked)
	}
	t.Logf("walked %d {orgID} routes: %s", len(walked), strings.Join(walked, "; "))
}

// headerText is a response's headers, one sorted line each.
func headerText(h http.Header) string {
	lines := make([]string, 0, len(h))
	for k, v := range h {
		lines = append(lines, k+": "+strings.Join(v, ", "))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}
