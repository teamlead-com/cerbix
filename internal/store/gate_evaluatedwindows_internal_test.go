package store

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// evaluated_windows is a column of the ledger row (migration 00109), so it is no part of the
// row's evidence (iter-0232 round 6): a decision writes it to its column only, and the by-id read
// answers the column, also for a row written while the evidence still repeated the windows.
func TestGateLedgerKeepsEvaluatedWindowsInTheirColumnOnly(t *testing.T) {
	st, ctx := gateStore(t)
	f := gateService(t, st, ctx, 0, minute, 0)
	gatePut(t, st, ctx, f, nil, gateAllWindowsDoc(nil))

	decision := gateDecide(t, st, ctx, f)
	if len(decision.EvaluatedWindows) != 1 {
		t.Fatalf("evaluated windows = %+v, want the service's one target", decision.EvaluatedWindows)
	}
	var inEvidence bool
	var column int
	if err := st.pool.QueryRow(ctx, `SELECT evidence ? 'evaluated_windows', jsonb_array_length(evaluated_windows)
		  FROM service_gate_decisions WHERE id = $1`, decision.DecisionID).Scan(&inEvidence, &column); err != nil {
		t.Fatal(err)
	}
	if inEvidence {
		t.Errorf("the evidence of decision %s repeats evaluated_windows: it is the row's own column", decision.DecisionID)
	}
	if column != 1 {
		t.Errorf("the evaluated_windows column holds %d windows, want 1", column)
	}

	// A row of an earlier version, whose evidence repeated the windows: the column is what is read.
	if _, err := st.pool.Exec(ctx, `UPDATE service_gate_decisions
		   SET evidence = evidence || jsonb_build_object('evaluated_windows', '[{"window":"7d","burn_leases":[],"reasons":[]}]'::jsonb)
		 WHERE id = $1`, decision.DecisionID); err != nil {
		t.Fatal(err)
	}
	replayed, err := st.GetGateDecision(ctx, f.projectID, decision.DecisionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(replayed.EvaluatedWindows) != 1 || replayed.EvaluatedWindows[0].Window != decision.EvaluatedWindows[0].Window {
		t.Errorf("the by-id read answered %+v, want the column's %+v", replayed.EvaluatedWindows, decision.EvaluatedWindows)
	}
}

// A decision that evaluated no window — a NOT_CONFIGURED one, its column NULL — is read back with
// evaluated_windows [] (iter-0232 round 6).
func TestGateLedgerReadOfADecisionOfNoWindowAnswersAnEmptyArray(t *testing.T) {
	st, ctx := gateStore(t)
	bare := gateService(t, st, ctx, 0, minute, 0)
	nc := gateDecide(t, st, ctx, bare)
	if nc.State != domain.GateStateNotConfigured {
		t.Fatalf("state = %s, want NOT_CONFIGURED", nc.State)
	}
	read, err := st.GetGateDecision(ctx, bare.projectID, nc.DecisionID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"evaluated_windows":[]`) {
		t.Errorf("a NOT_CONFIGURED decision read back = %s, want evaluated_windows []", raw)
	}
}
