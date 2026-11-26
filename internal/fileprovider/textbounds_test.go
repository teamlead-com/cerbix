package fileprovider

import (
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/alerttext"
)

// FR-044 §4.1 "Bundles", I1: a service's name is checked where the bundle is decoded, now in
// characters (it was 120 bytes): exactly the limit — in four-byte characters too — decodes, one more
// is refused with the existing error shape, and owner references get no limit.
func TestFR044ServiceNameCountsCharacters(t *testing.T) {
	withName := func(name string) string {
		return strings.Replace(format2Bundle, "    name: Checkout\n", "    name: \""+name+"\"\n", 1)
	}
	for _, name := range []string{strings.Repeat("a", alerttext.NameMax), strings.Repeat("𝄞", alerttext.NameMax), strings.Repeat("é", alerttext.NameMax)} {
		dp := decodeOK(t, withName(name))
		if got := dp.Services["checkout"].Name; got != name {
			t.Fatalf("service name = %q, want it whole", got)
		}
	}
	be := decodeErr(t, withName(strings.Repeat("é", alerttext.NameMax+1)))
	if be.Reason != ReasonDomainInvalid || be.UID != "checkout" || be.Error() != "domain_invalid [checkout]: name must be at most 120 characters" {
		t.Fatalf("one over = %v", be)
	}
	// The name is counted as stored: trimmed, as the decoder stores it.
	if dp := decodeOK(t, withName("  "+strings.Repeat("a", alerttext.NameMax)+"  ")); dp.Services["checkout"].Name != strings.Repeat("a", alerttext.NameMax) {
		t.Fatal("a padded name of the limit was not stored trimmed")
	}
	// owner.escalation_policy is a reference: no limit.
	longRef := strings.Repeat("r", alerttext.NameMax+50)
	dp := decodeOK(t, strings.Replace(format2Bundle, "escalation_policy: payments-oncall", "escalation_policy: "+longRef, 1))
	if dp.Services["checkout"].EscalationPolicy != longRef {
		t.Fatal("an owner reference was cut or refused")
	}
}
