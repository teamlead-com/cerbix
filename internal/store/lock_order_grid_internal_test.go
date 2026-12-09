package store

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

// pairGrid is a lock-order matrix's answers (iter-0232 round 6, item 19): one cell per ordered pair of
// paths, "first's answer; second's answer", each "nil" (with what the path did, where its row says),
// "40P01", or the refusal's text. log prints the whole grid; a pair that wrote no cell fails the test.
type pairGrid struct {
	mu    sync.Mutex
	cells map[[2]string]string
}

func newPairGrid() *pairGrid { return &pairGrid{cells: map[[2]string]string{}} }

func (g *pairGrid) put(first, second, firstAnswer, secondAnswer string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cells[[2]string{first, second}] = firstAnswer + "; " + secondAnswer
}

// pairAnswer is one path's answer in a cell.
func pairAnswer(err error, note string) string {
	switch {
	case err == nil && note != "":
		return "nil (" + note + ")"
	case err == nil:
		return "nil"
	case isDeadlock(err):
		return "40P01: " + err.Error()
	}
	return err.Error()
}

// log prints the grid as a table, rows the first path, columns the second, and the footer.
func (g *pairGrid) log(t *testing.T, names []string, footer string) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	var b strings.Builder
	b.WriteString("\n| first ↓ / second → |")
	for _, n := range names {
		b.WriteString(" " + n + " |")
	}
	b.WriteString("\n|---|")
	b.WriteString(strings.Repeat("---|", len(names)))
	missing := 0
	for _, f := range names {
		b.WriteString("\n| **" + f + "** |")
		for _, s := range names {
			c, ok := g.cells[[2]string{f, s}]
			if !ok {
				c = "MISSING"
				missing++
			}
			b.WriteString(" " + c + " |")
		}
	}
	t.Logf("%d of %d cells; %s%s", len(names)*len(names)-missing, len(names)*len(names), footer, b.String())
	if missing > 0 {
		t.Errorf("%d pairs wrote no answer", missing)
	}
}

// assertPathAnswer fails a path that answered 40P01, or any error but one of its typed refusals.
func assertPathAnswer(t *testing.T, name string, refusals []error, err error) {
	t.Helper()
	if err == nil {
		return
	}
	if isDeadlock(err) {
		t.Fatalf("%s answered 40P01: %v", name, err)
	}
	for _, r := range refusals {
		if errors.Is(err, r) {
			return
		}
	}
	t.Fatalf("%s answered %v, want nil or one of its refusals %v", name, err, refusals)
}
