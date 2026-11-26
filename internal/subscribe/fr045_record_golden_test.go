package subscribe

import (
	"context"
	"reflect"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// TestFR045I3SubscriberCleanAttemptRecordsEachTargetOnce — FR-045 I3, its second half: with an
// attempt's recorder in the context, a clean first attempt mails exactly whom and what the golden
// mails — the two spellings of one mailbox included — and tells the recorder of each address once,
// as accepted, keyed by the hash of the address as listed; none is skipped or failed. Without a
// recorder the golden is TestFR045I3SubscriberCleanAttemptGolden, unchanged.
func TestFR045I3SubscriberCleanAttemptRecordsEachTargetOnce(t *testing.T) {
	for _, reversed := range []bool{false, true} {
		raw := fr045GoldenRun(t, context.Background(), reversed)
		recs := map[string]*fr045TestRecorder{}
		got := fr045GoldenRunEach(t, func(key string) context.Context {
			r := newFR045TestRecorder()
			recs[key] = r
			return domain.WithDeliveryRecorder(context.Background(), r)
		}, reversed)
		for key, g := range got {
			if !reflect.DeepEqual(g.Sends, raw[key].Sends) {
				t.Errorf("%s: a recorder changed the mails:\n got: %+v\nwant: %+v", key, g.Sends, raw[key].Sends)
			}
			var targets []string
			for _, s := range g.Sends {
				targets = append(targets, string(domain.TargetSubscriber)+"|"+domain.SubscriberTargetKey(s.To))
			}
			rec := recs[key]
			if !reflect.DeepEqual(rec.accepted, targets) || !reflect.DeepEqual(rec.asked, targets) ||
				len(rec.skipped) != 0 || len(rec.failed) != 0 {
				t.Errorf("%s: asked %v accepted %v skipped %v failed %v; want each address asked and accepted once, in order",
					key, rec.asked, rec.accepted, rec.skipped, rec.failed)
			}
		}
	}
}
