package api_test

// FR-044 D4 (docs/specs/func-alert-text-bounds.md §4.2): the subscription confirmation mail writes the
// status page's title through alerttext.Name.

import (
	"net/http"
	"strings"
	"testing"
)

func fr044Confirm(t *testing.T, title string) (subject, body string) {
	t.Helper()
	fs := seededStore()
	sp := fs.pages["sp1"]
	sp.Title = title
	fs.pages["sp1"] = sp
	h := newPublicHandlerWithMailer(fs, &fakeMailer{})
	if rec := do(h, outsider, http.MethodPost, "/api/v1/public/status-pages/acme-status/subscribers", `{"email":"a@x.com"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("subscribe = %d", rec.Code)
	}
	q := queuedConfirms(fs)
	if len(q) != 1 {
		t.Fatalf("queued %d", len(q))
	}
	return q[0].Subject, q[0].Body
}

// TestFR044I3ConfirmMailTitle (I3): a title of 100,000 characters is its first 119 and "…".
func TestFR044I3ConfirmMailTitle(t *testing.T) {
	cut := strings.Repeat("ж", 119) + "…"
	subject, body := fr044Confirm(t, strings.Repeat("ж", 100000))
	if subject != "Confirm your subscription to "+cut || !strings.HasPrefix(body, "Confirm your subscription to "+cut+" status updates:\n") {
		t.Fatalf("subject of %d bytes, body of %d", len(subject), len(body))
	}
}

// TestFR044I7ConfirmMailOneLine (I7): a title with line and format characters is one line.
func TestFR044I7ConfirmMailOneLine(t *testing.T) {
	const family = "👨\u200D👩\u200D👧"
	const cleaned = "edge router west side xy " + family
	subject, body := fr044Confirm(t, "edge\nrouter\rwest\tside\u2028x\u200By "+family)
	if subject != "Confirm your subscription to "+cleaned || !strings.HasPrefix(body, "Confirm your subscription to "+cleaned+" status updates:\n") {
		t.Fatalf("%q / %q", subject, body)
	}
}
