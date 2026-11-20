package api_test

import (
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// asSent marks u1's code on delivery id as naming its subject as the SMS carrying it did.
func (r *inRig) asSent(id string) {
	in := r.fs.inbound()
	for i, c := range in.codes["u1"] {
		if c.DeliveryID == id {
			in.codes["u1"][i].SubjectAsSent = true
		}
	}
	t := in.targets[id]
	t.SubjectAsSent = true
	in.targets[id] = t
}

// §5.2 revision 12: every reply that names a subject, on a subject with no label — a name that is not
// ASCII on a `unicode` instance — names the incident's reference alone; a list entry is its code alone.
func TestSMSRepliesWithoutASubjectLabel(t *testing.T) {
	unicodeRig := func(t *testing.T) *inRig {
		r := newInRig(t)
		ts := inSettings()
		ts.SMSEncoding = domain.TelephonySMSUnicode
		r.src.set(ts)
		r.person()
		r.openCode("d1", "482193", "Платёжный шлюз", true, time.Minute)
		return r
	}
	cases := []struct {
		name  string
		setup func(r *inRig)
		text  string
		want  string
	}{
		{"acknowledged", nil, "ACK 482193", "Acknowledged: incident X7K2P9QM."},
		{"already acknowledged", func(r *inRig) {
			r.fs.inbound().ack["inc-d1"] = store.IncidentAckResult{Outcome: store.IncidentAckAlreadyAcknowledged, AcknowledgedByName: "Chen Li"}
		}, "ACK", "Already acknowledged by Chen Li: incident X7K2P9QM."},
		{"already resolved", func(r *inRig) {
			r.fs.inbound().ack["inc-d1"] = store.IncidentAckResult{Outcome: store.IncidentAckAlreadyResolved}
		}, "ACK", "Already resolved: incident X7K2P9QM."},
		{"snoozed", nil, "SNOOZE 482193 45", "Snoozed for 45 minutes: incident X7K2P9QM."},
		{"snooze shortened", func(r *inRig) {
			r.fs.inbound().snooze["inc-d1"] = store.IncidentSnoozeResult{Outcome: store.IncidentSnoozeShortened, GrantedMinutes: 12}
		}, "SNOOZE", "Snoozed for 12 minutes - the 4 hour limit is reached: incident X7K2P9QM."},
		{"ack permission gone", func(r *inRig) { r.fs.members["o1"] = nil }, "ACK", "Not acknowledged: you may no longer acknowledge incident X7K2P9QM."},
		{"snooze permission gone", func(r *inRig) { r.fs.members["o1"] = nil }, "SNOOZE 482193 30", "Not snoozed: you may no longer snooze incident X7K2P9QM."},
		{"nothing to acknowledge", func(r *inRig) { r.noIncident("d1") }, "ACK", "Nothing to acknowledge: no open incident."},
		{"nothing to snooze", func(r *inRig) { r.noIncident("d1") }, "SNOOZE 45", "Nothing to snooze: no open incident."},
		{"a list", func(r *inRig) { r.openCode("d2", "551020", "checkout", false, 0) }, "ACK", "2 open: ACK 551020 checkout, ACK 482193"},
		{"the name as sent, not ASCII", func(r *inRig) { r.asSent("d1"); r.rename("d1", "Платёжный...") }, "ACK", "Acknowledged: incident X7K2P9QM."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := unicodeRig(t)
			if c.setup != nil {
				c.setup(r)
			}
			if got := r.reply(c.text); got != c.want {
				t.Fatalf("%q = %q, want %q", c.text, got, c.want)
			}
		})
	}

	// On a transliterate instance: a name as sent is named as sent — shortened, or even not ASCII if the
	// instance sent it before switching encodings (left out); a name never recorded is transliterated.
	translit := []struct {
		name, subject string
		asSent        bool
		want          string
	}{
		{"shortened as sent", "payments-...", true, "Acknowledged: incident X7K2P9QM service payments-...."},
		{"sent as written, then the encoding changed", "Платёжный шлюз", true, "Acknowledged: incident X7K2P9QM."},
		{"never recorded", "Платёжный шлюз", false, "Acknowledged: incident X7K2P9QM service Platezhnyy shlyuz."},
	}
	for _, c := range translit {
		t.Run("transliterate: "+c.name, func(t *testing.T) {
			r := newInRig(t)
			r.person()
			r.openCode("d1", "482193", c.subject, true, time.Minute)
			if c.asSent {
				r.asSent("d1")
			}
			if got := r.reply("ACK"); got != c.want {
				t.Fatalf("ACK = %q, want %q", got, c.want)
			}
		})
	}
}

func (r *inRig) noIncident(id string) {
	t := r.fs.inbound().targets[id]
	t.IncidentID, t.IncidentRef = "", ""
	r.fs.inbound().targets[id] = t
}

func (r *inRig) rename(id, name string) {
	in := r.fs.inbound()
	for i, c := range in.codes["u1"] {
		if c.DeliveryID == id {
			in.codes["u1"][i].SubjectName = name
		}
	}
	t := in.targets[id]
	t.SubjectName = name
	in.targets[id] = t
}
