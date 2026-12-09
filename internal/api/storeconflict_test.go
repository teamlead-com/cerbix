package api_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/auth"
)

// TestServerErrorNetsStoreConflicts (iter-0232 round 7): serverError's net, driven through one door
// whose store error is the fake's to choose, the store's wrapping included. A deadlock victim is 503
// with Retry-After: 1 and one WARN api_deadlock; a foreign key that met its row deleted meanwhile is
// 409 with one WARN api_reference_gone naming the constraint; the nets before it keep their answers
// — the acting person's foreign key is 401 (round 6), a value PostgreSQL refuses is 400 — and any
// other error stays 500 with the ERROR api_error. The database's text reaches neither the answer nor
// the net's line. The sweep TestStoreConflictsAreNeverServerErrors drives every route over the real
// store.
func TestServerErrorNetsStoreConflicts(t *testing.T) {
	const secret = "net-secret-text-0c2e"
	wrap := func(pg *pgconn.PgError) error {
		pg.Message, pg.Detail = "refused "+secret, "Key (id)=("+secret+")"
		return fmt.Errorf("store: create component: %w", pg)
	}
	for _, tc := range []struct {
		name   string
		err    error
		status int
		body   string
		retry  string
		line   string
	}{
		{"deadlock", wrap(&pgconn.PgError{Code: "40P01"}), http.StatusServiceUnavailable,
			`{"error":"` + auth.DeadlockSentence + `"}`, "1", "level=WARN msg=api_deadlock op=create_component\n"},
		{"reference gone", wrap(&pgconn.PgError{Code: "23503", ConstraintName: "components_monitor_id_fkey"}), http.StatusConflict,
			`{"error":"` + auth.ReferenceGoneSentence + `"}`, "", "level=WARN msg=api_reference_gone op=create_component constraint=components_monitor_id_fkey\n"},
		{"acting person gone", wrap(&pgconn.PgError{Code: "23503", ConstraintName: "audit_logs_actor_user_id_fkey"}), http.StatusUnauthorized,
			`{"error":"unauthorized"}`, "", "level=INFO msg=api_actor_deleted_meanwhile op=create_component\n"},
		{"value refused", wrap(&pgconn.PgError{Code: "22021"}), http.StatusBadRequest,
			`{"error":"a text value contains a NUL character or is not valid UTF-8"}`, "", "level=INFO msg=api_request_value_refused op=create_component sqlstate=22021\n"},
		{"failure", errors.New("store: create component: connection reset"), http.StatusInternalServerError,
			`{"error":"internal error"}`, "", "level=ERROR msg=api_error op=create_component "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := seededStore()
			seedComponentContractBindings(fs)
			fs.createComponentErr = tc.err
			var logs bytes.Buffer
			h := api.New(fs, slog.New(slog.NewTextHandler(&logs, nil)), 8).Router()
			rec := do(h, o1Admin, http.MethodPost, "/api/v1/status-pages/sp1/components", `{"name":"Web"}`)
			body := strings.TrimSpace(rec.Body.String())
			if rec.Code != tc.status || body != tc.body || rec.Header().Get("Retry-After") != tc.retry {
				t.Fatalf("answer = %d %s Retry-After %q, want %d %s Retry-After %q", rec.Code, body,
					rec.Header().Get("Retry-After"), tc.status, tc.body, tc.retry)
			}
			if strings.Count(logs.String(), tc.line) != 1 {
				t.Fatalf("the log does not hold %q once:\n%s", tc.line, logs.String())
			}
			if tc.status != http.StatusInternalServerError && strings.Contains(logs.String(), secret) {
				t.Fatalf("the database's text reached the log:\n%s", logs.String())
			}
		})
	}
}
