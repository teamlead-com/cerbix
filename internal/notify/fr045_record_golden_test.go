package notify

import (
	"context"
	"reflect"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// TestFR045I3NotifyCleanAttemptRecordsEachTargetOnce — FR-045 I3, its second half: with an attempt's
// recorder in the context, a clean first attempt makes exactly the golden's sends — the same bytes,
// in the same order where the store states one — and tells the recorder of each target sent to once,
// as accepted, in the order sent; it asks about each once, skips none and reports no failure. The
// recorder's D6 question never changes a ChannelDelivery the golden holds. Without a recorder the
// golden is TestFR045I3NotifyCleanAttemptGolden, unchanged.
func TestFR045I3NotifyCleanAttemptRecordsEachTargetOnce(t *testing.T) {
	want := fr045LoadGolden(t)
	for _, reversed := range []bool{false, true} {
		recs := map[string]*fr045TestRecorder{}
		got := fr045GoldenRunEach(t, func(key string) context.Context {
			r := newFR045TestRecorder()
			recs[key] = r
			return domain.WithDeliveryRecorder(context.Background(), r)
		}, reversed)
		for _, c := range fr045Cases() {
			w, g, rec := want[c.key], got[c.key], recs[c.key]
			if w.Ordered && !reversed {
				if !reflect.DeepEqual(g.Sends, w.Sends) {
					t.Errorf("%s: the sends changed (in order):\n got: %+v\nwant: %+v", c.key, g.Sends, w.Sends)
				}
			} else if !reflect.DeepEqual(fr045SortedSends(g.Sends), fr045SortedSends(w.Sends)) {
				t.Errorf("%s (reversed %v): the sends changed (as a set)", c.key, reversed)
			}
			if !reflect.DeepEqual(g.Delivery, w.Delivery) {
				t.Errorf("%s (reversed %v): delivery %+v, golden %+v", c.key, reversed, g.Delivery, w.Delivery)
			}
			var targets []string
			for _, s := range g.Sends {
				targets = append(targets, string(domain.TargetChannel)+"|"+s.Target)
			}
			if !reflect.DeepEqual(rec.accepted, targets) {
				t.Errorf("%s (reversed %v): accepted %v; want one per target sent, in order: %v", c.key, reversed, rec.accepted, targets)
			}
			if !reflect.DeepEqual(rec.asked, targets) || len(rec.skipped) != 0 || len(rec.failed) != 0 {
				t.Errorf("%s (reversed %v): asked %v skipped %v failed %v; want each target asked once, none skipped or failed",
					c.key, reversed, rec.asked, rec.skipped, rec.failed)
			}
		}
	}
}
