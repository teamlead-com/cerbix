package metrics

import (
	"bytes"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
)

// FR-048 §4.3: cerbix_outbox_target_deliveries_total gains the result `held` for every kind, exported
// from the start at 0 and named in the help text; cerbix_outbox_dead_total's help text no longer says a
// dead event exhausted its retries — an event parked while held spent none.
func TestTheHeldResultIsExportedAndTheHelpTextsSayParkedAsDead(t *testing.T) {
	reg := New(buildinfo.Info{}, "all")
	reg.RecordOutboxTargetDelivery("webhook", "held")
	reg.RecordOutboxTargetDelivery("subscriber", "held")
	reg.RecordOutboxTargetDelivery("subscriber", "held")
	var out bytes.Buffer
	reg.WritePrometheus(&out)
	scrape := out.String()
	for _, line := range []string{
		`cerbix_outbox_target_deliveries_total{kind="channel",result="held"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="subscriber",result="held"} 2`,
		`cerbix_outbox_target_deliveries_total{kind="webhook",result="held"} 1`,
	} {
		if !strings.Contains(scrape, line+"\n") {
			t.Fatalf("the scrape lacks %q", line)
		}
	}
	var help, dead string
	for _, l := range strings.Split(scrape, "\n") {
		if strings.HasPrefix(l, "# HELP cerbix_outbox_target_deliveries_total ") {
			help = l
		}
		if strings.HasPrefix(l, "# HELP cerbix_outbox_dead_total ") {
			dead = l
		}
	}
	if !strings.Contains(help, "held (") {
		t.Fatalf("the help text %q does not name the result held", help)
	}
	if !strings.Contains(dead, "parked as dead") || strings.Contains(dead, "exhaust") {
		t.Fatalf("the help text %q; want \"parked as dead\" and nothing about exhausted retries", dead)
	}
}
