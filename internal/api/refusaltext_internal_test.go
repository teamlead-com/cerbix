package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/store"
)

// iter-0232 item 19 (D-0297): a typed refusal is answered with its own sentence — and the detail the
// store attached right after it — never with the "store: " every store error starts with, nor with a
// layer wrapped around it. Each case wraps the refusal as the store does and once more with an outer
// layer, the way a caller's fmt.Errorf("store: …: %w") would, and holds the whole body.

// outer wraps err the way an enclosing store function would.
func outer(err error) error { return fmt.Errorf("store: an enclosing step: %w", err) }

type refusalCase struct {
	name   string
	write  func(w http.ResponseWriter, err error)
	err    error
	status int
	want   string
}

func checkRefusal(t *testing.T, tc refusalCase) {
	t.Helper()
	for _, err := range []error{tc.err, outer(tc.err)} {
		rec := httptest.NewRecorder()
		tc.write(rec, err)
		var body map[string]any
		if jerr := json.Unmarshal(rec.Body.Bytes(), &body); jerr != nil {
			t.Errorf("%s (%v): body %q is not JSON", tc.name, err, rec.Body.String())
			continue
		}
		if rec.Code != tc.status || body["error"] != tc.want {
			t.Errorf("%s (%v) = %d %q, want %d %q", tc.name, err, rec.Code, body["error"], tc.status, tc.want)
		}
		if strings.Contains(rec.Body.String(), "store:") {
			t.Errorf("%s (%v): the body carries a store prefix: %s", tc.name, err, rec.Body.String())
		}
	}
}

func TestTypedRefusalsAnswerTheirOwnSentence(t *testing.T) {
	h := New(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 8)
	conv := func(w http.ResponseWriter, err error) { h.writeConversionError(w, err) }
	life := func(w http.ResponseWriter, err error) {
		h.writeLifecycleError(w, httptest.NewRequest(http.MethodPost, "/api/v1/monitors/m1/retire", nil), "m1", err)
	}
	maint := func(w http.ResponseWriter, err error) { h.writeMaintenanceError(w, "op", err) }
	route := func(w http.ResponseWriter, err error) { h.routingReferenceError(w, "op", err) }
	cases := []refusalCase{
		{"conversion target", conv, fmt.Errorf("%w: monitors 7d0c is not in this organization", store.ErrComponentConversionTarget),
			400, "invalid conversion target for this component: monitors 7d0c is not in this organization"},
		{"conversion stale", conv, fmt.Errorf("%w: page generation 3, expected 2", store.ErrComponentConversionStale),
			409, "page_configuration_stale: component conversion preview is stale: page generation 3, expected 2"},
		{"conversion ceiling", conv, store.ErrPageComponentCeiling, 409, "status page is at its component ceiling"},
		{"already retired", life, store.ErrMonitorAlreadyRetired, 409, "monitor is already retired"},
		{"not retired", life, store.ErrMonitorNotRetired, 409, "monitor is not retired"},
		{"successor", life, store.ErrSuccessorNotAService, 400, "successor must be a service in the same project"},
		{"not a composite", life, fmt.Errorf("%w: web is a http monitor", store.ErrCompositeNotComposite),
			400, "monitor is not a composite: web is a http monitor"},
		{"composite only", life, fmt.Errorf("%w: m1 is a http monitor", store.ErrNotAComposite),
			400, "this action applies to composite monitors only: m1 is a http monitor"},
		{"quorum", life, fmt.Errorf("%w: children span 2 regions", store.ErrCompositeQuorumNotTranslatable),
			400, strings.TrimPrefix(store.ErrCompositeQuorumNotTranslatable.Error(), "store: ") + ": children span 2 regions"},
		{"quorum out of range", life, fmt.Errorf("%w: quorum 2 is outside 1..1", store.ErrCompositeQuorumOutOfRange),
			400, "a quorum composite's quorum must be between 1 and the number of children chosen as reliability inputs: quorum 2 is outside 1..1"},
		{"sli required", life, fmt.Errorf("%w: choose from 2 live children", store.ErrCompositeSLIRequired),
			400, "converting a composite requires an explicit sli selection: choose from 2 live children"},
		{"sli not a child", life, fmt.Errorf("%w: 9f1e", store.ErrCompositeSLINotAChild),
			400, "every sli member must be a live child of the composite: 9f1e"},
		{"child missing", life, fmt.Errorf("%w: 9f1e (declared 2, live 1)", store.ErrCompositeChildMissing),
			400, "a declared child of this composite no longer exists: 9f1e (declared 2, live 1)"},
		{"slug taken", life, fmt.Errorf("%w: %q", store.ErrServiceSlugTaken, "checkout"),
			409, `a service with this slug already exists: "checkout"`},
		{"conflict", life, store.ErrConflict, 409, "conflict"},
		// A file-managed monitor is answered as the monitor routes answer it (iter-0232 round 2,
		// defect 9): TestEveryRouteRefusingAFileManagedMonitorAnswersAlike holds the provenance on a
		// real store, and the service's provenance (`via: service`) for a monitor a file-owned service
		// declares (round 3, item 4); a bare ErrServiceManagedByFile, without that provenance, is the
		// code alone.
		{"service managed by file", life, fmt.Errorf("%w: a service owned by %q declares this monitor", store.ErrServiceManagedByFile, "ops"),
			409, "managed_by_file"},
		{"unrecomputable", maint, fmt.Errorf("%w: earliest repairable is 2026-11-01T00:00:00Z", store.ErrUnrecomputableRange),
			422, "range is no longer recomputable from raw data: earliest repairable is 2026-11-01T00:00:00Z"},
		{"participant", route, &store.OnCallParticipantError{Position: 2}, 400, "on-call schedule: participant 2 is not a channel id"},
	}
	for _, tc := range cases {
		checkRefusal(t, tc)
	}
	if errors.Is(outer(store.ErrConflict), store.ErrNotFound) {
		t.Fatal("the outer wrap must not change what the error is")
	}
}
