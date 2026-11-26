package subscribe

// FR-044 I5: the renderer shared by the golden capture (run once on the pristine main) and the
// comparison (fr044_i5_test.go): the subscriber mails, as subject and body and as the message built.

import (
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/mailer"
)

var fr044I5Names = []struct{ key, name string }{
	{"plain", "Payments API"},
	{"two_spaces", "API  Gateway"},
	{"nbsp", "API\u00A0Gateway"},
	{"zwj_emoji", "db 👨\u200D👩\u200D👧 primary"},
	{"len120", strings.Repeat("abcdefghij", 12)},
}

func fr044I5Render(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, nc := range fr044I5Names {
		k, n := nc.key, nc.name
		for _, title := range []struct{ key, title string }{{"name", n}, {"down", n + " is down"}} {
			inc := domain.Incident{ID: "i1", ProjectID: "p1", Title: title.title, Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor}
			upd := &domain.IncidentUpdate{ID: "u1", IncidentID: "i1", Body: "We are looking into it.\nSecond line.", Status: domain.IncidentInvestigating}
			evs := map[string]domain.IncidentEvent{
				"opened":   {Type: domain.EventIncidentOpened, Incident: inc, Update: upd},
				"updated":  {Type: domain.EventIncidentUpdated, Incident: inc, Update: upd},
				"resolved": {Type: domain.EventIncidentResolved, Incident: inc},
				"raised":   {Type: domain.EventIncidentUpdated, Incident: inc, Update: upd, ImpactRaised: &domain.ImpactRaise{From: domain.ImpactMajor, To: domain.ImpactCritical}},
			}
			for _, ek := range []string{"opened", "updated", "resolved", "raised"} {
				subject, body := render(evs[ek])
				msg, err := mailer.BuildMessage("cerbix@example.com", []string{"sub@example.com"}, subject, body)
				if err != nil {
					t.Fatal(err)
				}
				out[k+"/"+title.key+"/"+ek] = "SUBJECT " + subject + "\nBODY " + body + "\nMESSAGE\n" + string(msg)
			}
		}
	}
	return out
}
