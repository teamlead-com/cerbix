package api_test

// iter-0232 round 6 item 15 (round 5's open defect 4): a status page does not lose an incident when
// the clocks disagree. Every `resolved_at` is written by the database's clock; the page's window used
// to end at this process's clock, so with the database ahead by d an incident resolved within the
// last d was on neither list of the page — resolved, so not active; "after" the window, so not
// recent — and missing from the history too.
//
// The database is made 5 s ahead of this process: the incident's resolved_at is the database's
// clock plus 5 s (the UPDATE below), and the store the handler reads the database's clock through
// answers that clock plus 5 s. This process's clock stays where it is.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/store"
)

// aheadStore is the real store over a database whose clock runs `ahead` of this process's.
type aheadStore struct {
	*store.Store
	ahead time.Duration
}

func (s aheadStore) DatabaseNow(ctx context.Context) (time.Time, error) {
	now, err := s.Store.DatabaseNow(ctx)
	return now.Add(s.ahead), err
}

func TestAStatusPageKeepsAnIncidentResolvedAheadOfTheProcessClock(t *testing.T) {
	d := newBoundsDB(t)
	page := d.createdID("create the page", d.do(http.MethodPost, "/api/v1/organizations/"+d.orgID+"/status-pages",
		`{"slug":"clock","title":"Clock","project_id":"`+d.projID+`","visibility":"public"}`))
	inc := d.createdID("create the incident", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/incidents",
		`{"title":"resolved just now","status":"resolved","impact":"minor"}`))
	if _, err := d.conn.Exec(d.ctx,
		`UPDATE incidents SET resolved_at = now() + interval '5 seconds' WHERE id = $1`, inc); err != nil {
		t.Fatalf("move resolved_at ahead: %v", err)
	}
	h := api.New(aheadStore{Store: d.st, ahead: 5 * time.Second}, slog.New(slog.NewTextHandler(io.Discard, nil)), 8).Router()

	ids := func(label string, rec interface{ Bytes() []byte }, key string) []string {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(rec.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode: %v", label, err)
		}
		var list []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body[key], &list); err != nil {
			t.Fatalf("%s: decode %s: %v", label, key, err)
		}
		out := make([]string, 0, len(list))
		for _, it := range list {
			out = append(out, it.ID)
		}
		return out
	}
	has := func(list []string) bool {
		for _, id := range list {
			if id == inc {
				return true
			}
		}
		return false
	}

	rec := do(h, d.admin, http.MethodGet, "/api/v1/status-pages/"+page+"/render", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("render = %d %s", rec.Code, truncate(rec.Body.String()))
	}
	active, recent := ids("render", rec.Body, "active_incidents"), ids("render", rec.Body, "recent_incidents")
	if !has(recent) {
		t.Errorf("the render lists active %v and recent %v: the incident resolved 5 s ahead of the process clock "+
			"is on neither list", active, recent)
	}

	rec = do(h, d.admin, http.MethodGet, "/api/v1/status-pages/"+page+"/history", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("history = %d %s", rec.Code, truncate(rec.Body.String()))
	}
	if got := ids("history", rec.Body, "incidents"); !has(got) {
		t.Errorf("the history lists %v: the incident resolved 5 s ahead of the process clock is missing", got)
	}
}
