package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/prober"
)

// iter-0232 round 5 (P2-1): a composite's children, once in lower case, are one set — a child named
// twice, in either case, is one child, kept where it is first named — as every other list of ids is.
// They were stored as named: one child in two cases was two children, two votes of a quorum, a
// quorum over the children as written, and a conversion that found fewer live children than the
// composite declared.
func TestACompositeChildNamedTwiceIsOneChild(t *testing.T) {
	d := newBoundsDB(t)
	a, b := d.newMonitor(), d.newMonitor()
	create := func(children, quorum string) (string, int, string) {
		config := `{"children":` + js(children) + `,"mode":"quorum","quorum":` + js(quorum) + `}`
		rec := d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
			`{"name":`+js(d.uniq("set"))+`,"type":"composite","config":`+config+`}`)
		if rec.Code != http.StatusCreated {
			return "", rec.Code, strings.TrimSpace(rec.Body.String())
		}
		return d.createdID("create composite", rec), rec.Code, ""
	}

	t.Run("one quorum vote", func(t *testing.T) {
		comp, code, body := create(a+","+strings.ToUpper(a)+","+b, "2")
		if code != http.StatusCreated {
			t.Fatalf("create = %d %s, want 201", code, body)
		}
		if got := d.stored("monitors", "config->>'children'", comp); got != a+","+b {
			t.Errorf("stored children = %q, want %q: one child in two cases is one child, kept where first named", got, a+","+b)
		}
		mon, err := d.st.GetMonitor(d.ctx, comp)
		if err != nil {
			t.Fatal(err)
		}
		// a is down and b is up: one down vote, short of a quorum of 2. Two votes for a would put the
		// set down.
		statuses := map[string]domain.MonitorStatus{a: domain.StatusDown, b: domain.StatusUp}
		hb := prober.NewRunner().WithChildStatus(func(context.Context, []string) (map[string]domain.MonitorStatus, error) {
			return statuses, nil
		}).Run(d.ctx, mon)
		if !hb.Up {
			t.Errorf("the set with a down = down (%q), want up: a is one vote of the quorum of 2, however often it is named", hb.Msg)
		}
		ok2xx(t, "update naming b twice", d.do(http.MethodPatch, "/api/v1/monitors/"+comp,
			`{"config":{"children":`+js(strings.ToUpper(b)+","+a+","+b)+`,"mode":"quorum","quorum":"2"}}`))
		if got := d.stored("monitors", "config->>'children'", comp); got != b+","+a {
			t.Errorf("stored children after the update = %q, want %q", got, b+","+a)
		}
	})

	t.Run("a quorum over more children than are named", func(t *testing.T) {
		const sentence = "monitor: composite quorum must be between 1 and the number of children (1)"
		_, code, body := create(a+","+strings.ToUpper(a), "2")
		if code != http.StatusBadRequest || !strings.Contains(body, sentence) {
			t.Errorf("create a quorum of 2 over one child named twice = %d %s, want 400 %q", code, body, sentence)
		}
	})

	t.Run("convert-to-service", func(t *testing.T) {
		comp, code, body := create(strings.ToUpper(a)+","+b+","+a, "1")
		if code != http.StatusCreated {
			t.Fatalf("create = %d %s, want 201", code, body)
		}
		rec := d.do(http.MethodPost, "/api/v1/monitors/"+comp+"/convert-to-service", `{"sli":[`+js(a)+`,`+js(b)+`]}`)
		if rec.Code != http.StatusCreated {
			t.Errorf("convert a composite that named a child twice = %d %s, want 201", rec.Code, truncate(rec.Body.String()))
		}
	})
}
