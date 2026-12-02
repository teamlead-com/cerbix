package domain

import "testing"

// FR-048 D2: the one test of whom an incident event addresses among the subscribers — every event but
// an impact rise that does not reach critical (FR-042 §4.5).
func TestAnEventAddressesSubscribersUnlessItIsARiseBelowCritical(t *testing.T) {
	for _, c := range []struct {
		name string
		ev   IncidentEvent
		want bool
	}{
		{"opened", IncidentEvent{Type: EventIncidentOpened}, true},
		{"updated", IncidentEvent{Type: EventIncidentUpdated}, true},
		{"resolved", IncidentEvent{Type: EventIncidentResolved}, true},
		{"rise to minor", IncidentEvent{Type: EventIncidentUpdated, ImpactRaised: &ImpactRaise{From: ImpactNone, To: ImpactMinor}}, false},
		{"rise to major", IncidentEvent{Type: EventIncidentUpdated, ImpactRaised: &ImpactRaise{From: ImpactMinor, To: ImpactMajor}}, false},
		{"rise to critical", IncidentEvent{Type: EventIncidentUpdated, ImpactRaised: &ImpactRaise{From: ImpactMajor, To: ImpactCritical}}, true},
	} {
		if got := c.ev.AddressesSubscribers(); got != c.want {
			t.Errorf("%s: AddressesSubscribers = %v, want %v", c.name, got, c.want)
		}
	}
}
