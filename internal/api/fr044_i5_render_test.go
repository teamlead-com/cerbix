package api_test

// FR-044 I5: the renderer shared by the golden capture (run once on the pristine main) and the
// comparison (fr044_i5_confirm_test.go): the status-page subscription confirmation mail as queued.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

var fr044I5Names = []struct{ key, name string }{
	{"plain", "Payments API"},
	{"two_spaces", "API  Gateway"},
	{"nbsp", "API\u00A0Gateway"},
	{"zwj_emoji", "db 👨\u200D👩\u200D👧 primary"},
	{"len120", strings.Repeat("abcdefghij", 12)},
}

func fr044I5RenderConfirm(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, nc := range fr044I5Names {
		fs := seededStore()
		sp := fs.pages["sp1"]
		sp.Title = nc.name
		fs.pages["sp1"] = sp
		h := newPublicHandlerWithMailer(fs, &fakeMailer{})
		rec := do(h, outsider, http.MethodPost, "/api/v1/public/status-pages/acme-status/subscribers", `{"email":"a@x.com"}`)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s: subscribe = %d", nc.key, rec.Code)
		}
		q := queuedConfirms(fs)
		if len(q) != 1 {
			t.Fatalf("%s: queued %d", nc.key, len(q))
		}
		tok := onlyToken(fs)
		body := strings.ReplaceAll(q[0].Body, tok, "TOKEN")
		out[nc.key] = "TO " + q[0].To + "\nSUBJECT " + q[0].Subject + "\nBODY " + body
		_ = domain.TopicSubscriberConfirm
	}
	return out
}
