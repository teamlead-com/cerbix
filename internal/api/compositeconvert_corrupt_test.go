package api_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/api"
)

// iter-0230 round 2 P3-2: a composite whose STORED children hold an element that is not a UUID is a
// corrupted record, not a value of the request: converting it answers 500, not the 400 the
// request-value net gives a malformed id the client sent, and the error log names the operation
// without the stored value.
func TestConvertCompositeWithAMalformedStoredChildAnswers500(t *testing.T) {
	d := newBoundsDB(t)
	var logs bytes.Buffer
	h := api.New(d.st, slog.New(slog.NewTextHandler(&logs, nil)), 8).Router()

	a := d.createdID("create child", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody("edge-a")))
	b := d.createdID("create child", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors", d.monitorBody("edge-b")))
	comp := d.createdID("create composite", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
		`{"name":"Edge","type":"composite","config":{"children":"`+a+","+b+`","mode":"all"}}`))
	const corrupt = "stored-child-corrupt-7c1"
	if _, err := d.conn.Exec(d.ctx,
		`UPDATE monitors SET config = jsonb_set(config, '{children}', to_jsonb($2::text)) WHERE id = $1`,
		comp, a+","+corrupt); err != nil {
		t.Fatalf("corrupt the stored children: %v", err)
	}

	rec := do(h, d.admin, http.MethodPost, "/api/v1/monitors/"+comp+"/convert-to-service",
		`{"sli":[`+js(a)+`]}`)
	if rec.Code != http.StatusInternalServerError || strings.TrimSpace(rec.Body.String()) != `{"error":"internal error"}` {
		t.Fatalf("convert a composite with a corrupted stored child = %d %s, want 500 {\"error\":\"internal error\"}",
			rec.Code, truncate(rec.Body.String()))
	}
	got := logs.String()
	if !strings.Contains(got, "api_error") || !strings.Contains(got, "op=monitor_lifecycle") {
		t.Fatalf("no api_error line for op monitor_lifecycle in the log:\n%s", truncate(got))
	}
	if strings.Contains(got, corrupt) {
		t.Fatalf("the log carries the stored value:\n%s", truncate(got))
	}
}
