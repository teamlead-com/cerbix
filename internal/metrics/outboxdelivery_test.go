package metrics

import (
	"bytes"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
)

// outboxDeliveryLines returns the FR-045 sample lines of a scrape, in order.
func outboxDeliveryLines(t *testing.T, reg *Registry) []string {
	t.Helper()
	var out bytes.Buffer
	reg.WritePrometheus(&out)
	var kept []string
	for _, line := range strings.Split(out.String(), "\n") {
		if (strings.HasPrefix(line, "cerbix_outbox_target_deliveries_total") ||
			strings.HasPrefix(line, "cerbix_outbox_delivery_record_errors_total")) && !strings.HasPrefix(line, "#") {
			kept = append(kept, line)
		}
	}
	return kept
}

// FR-045 §4.4: both families export every label value from the start, at 0; a recorder moves exactly
// its own series; a value outside a closed set is dropped and never becomes a label.
func TestOutboxDeliveryFamiliesExportEveryLabelValue(t *testing.T) {
	reg := New(buildinfo.Info{}, "all")
	zero := []string{
		`cerbix_outbox_target_deliveries_total{kind="channel",result="failed"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="channel",result="held"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="channel",result="sent"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="channel",result="skipped"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="subscriber",result="failed"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="subscriber",result="held"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="subscriber",result="sent"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="subscriber",result="skipped"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="webhook",result="failed"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="webhook",result="held"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="webhook",result="sent"} 0`,
		`cerbix_outbox_target_deliveries_total{kind="webhook",result="skipped"} 0`,
		`cerbix_outbox_delivery_record_errors_total{op="read"} 0`,
		`cerbix_outbox_delivery_record_errors_total{op="write"} 0`,
	}
	if got := outboxDeliveryLines(t, reg); strings.Join(got, "\n") != strings.Join(zero, "\n") {
		t.Fatalf("a fresh registry exports:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(zero, "\n"))
	}

	reg.RecordOutboxTargetDelivery("channel", "sent")
	reg.RecordOutboxTargetDelivery("channel", "sent")
	reg.RecordOutboxTargetDelivery("subscriber", "skipped")
	reg.RecordOutboxTargetDelivery("webhook", "failed")
	reg.RecordOutboxDeliveryRecordError("write")
	// Outside the closed sets: dropped.
	reg.RecordOutboxTargetDelivery("phone", "sent")
	reg.RecordOutboxTargetDelivery("channel", "accepted")
	reg.RecordOutboxTargetDelivery("a@x.org", "sent")
	reg.RecordOutboxDeliveryRecordError("purge")

	want := append([]string(nil), zero...)
	want[2] = `cerbix_outbox_target_deliveries_total{kind="channel",result="sent"} 2`
	want[7] = `cerbix_outbox_target_deliveries_total{kind="subscriber",result="skipped"} 1`
	want[8] = `cerbix_outbox_target_deliveries_total{kind="webhook",result="failed"} 1`
	want[13] = `cerbix_outbox_delivery_record_errors_total{op="write"} 1`
	if got := outboxDeliveryLines(t, reg); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("after recording:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	var out bytes.Buffer
	reg.WritePrometheus(&out)
	for _, family := range []string{"cerbix_outbox_target_deliveries_total", "cerbix_outbox_delivery_record_errors_total"} {
		if strings.Count(out.String(), "# TYPE "+family+" counter\n") != 1 || strings.Count(out.String(), "# HELP "+family+" ") != 1 {
			t.Fatalf("%s: want exactly one HELP and one TYPE counter line", family)
		}
	}
	if strings.Contains(out.String(), "a@x.org") || strings.Contains(out.String(), `"phone"`) {
		t.Fatal("a value outside a closed set became a label")
	}
}
