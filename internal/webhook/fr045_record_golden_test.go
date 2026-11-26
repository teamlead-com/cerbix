package webhook

import (
	"context"
	"reflect"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// TestFR045I3WebhookCleanAttemptRecordsEachTargetOnce — FR-045 I3, its second half: with an attempt's
// recorder in the context, a clean first attempt posts exactly the golden's requests, in order, and
// tells the recorder of each webhook once, as accepted, in the order posted; none is skipped or
// failed. Without a recorder the golden is TestFR045I3WebhookCleanAttemptGolden, unchanged.
func TestFR045I3WebhookCleanAttemptRecordsEachTargetOnce(t *testing.T) {
	raw := fr045GoldenRun(t, context.Background(), false) // the golden's own run, for the keys
	recs := map[string]*fr045TestRecorder{}
	got := fr045GoldenRunEach(t, func(key string) context.Context {
		r := newFR045TestRecorder()
		recs[key] = r
		return domain.WithDeliveryRecorder(context.Background(), r)
	}, false)
	if len(got) != len(raw) {
		t.Fatalf("%d cases with a recorder, %d without", len(got), len(raw))
	}
	for key, g := range got {
		if !reflect.DeepEqual(g.Sends, raw[key].Sends) {
			t.Errorf("%s: a recorder changed the requests:\n got: %+v\nwant: %+v", key, g.Sends, raw[key].Sends)
		}
		var targets []string
		for _, s := range g.Sends {
			targets = append(targets, string(domain.TargetWebhook)+"|"+s.Target)
		}
		rec := recs[key]
		if !reflect.DeepEqual(rec.accepted, targets) || !reflect.DeepEqual(rec.asked, targets) ||
			len(rec.skipped) != 0 || len(rec.failed) != 0 {
			t.Errorf("%s: asked %v accepted %v skipped %v failed %v; want each webhook asked and accepted once, in order: %v",
				key, rec.asked, rec.accepted, rec.skipped, rec.failed, targets)
		}
	}
}
