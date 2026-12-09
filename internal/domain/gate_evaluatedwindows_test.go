package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

// A gate decision answers evaluated_windows always, an empty array included (iter-0232 round 6,
// open defect 5 of round 5): openapi.yaml marks it required. A one-window decision, a NOT_CONFIGURED
// one and an all-windows decision of a service with no target hold none, and say so with [] — never
// by leaving the field out, never null.
func TestAGateDecisionAlwaysAnswersEvaluatedWindows(t *testing.T) {
	for _, tc := range []struct {
		name    string
		windows []GateEvaluatedWindow
	}{
		{"nil: a one-window or NOT_CONFIGURED decision", nil},
		{"empty: an all-windows decision of a service with no target", []GateEvaluatedWindow{}},
	} {
		dec := GateDecision{DecisionID: "d", Reasons: []GateReasonEntry{}}
		dec.EvaluatedWindows = tc.windows
		raw, err := json.Marshal(dec)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		w, present := got["evaluated_windows"]
		if !present {
			t.Errorf("%s: the decision %s has no evaluated_windows, want []", tc.name, raw)
			continue
		}
		if string(w) != "[]" {
			t.Errorf("%s: evaluated_windows = %s, want []", tc.name, w)
		}
	}
	// A decision with windows answers them as they are.
	dec := GateDecision{DecisionID: "d", Reasons: []GateReasonEntry{}}
	dec.EvaluatedWindows = []GateEvaluatedWindow{{Window: "30d", BurnLeases: []GateBurnLease{}, Reasons: []GateReasonEntry{}}}
	raw, err := json.Marshal(dec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"evaluated_windows":[{"window":"30d","burn_leases":[],"reasons":[]}]`) {
		t.Errorf("a decision with one window = %s, want its window", raw)
	}
}
