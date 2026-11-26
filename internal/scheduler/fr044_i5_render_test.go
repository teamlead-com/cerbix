package scheduler

// FR-044 I5: the renderer shared by the golden capture (run once on the pristine main) and the
// comparison (fr044_i5_test.go): the phone quota warning mail.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/mailer"
)

var fr044I5Names = []struct{ key, name string }{
	{"plain", "Payments API"},
	{"two_spaces", "API  Gateway"},
	{"nbsp", "API\u00A0Gateway"},
	{"zwj_emoji", "db 👨\u200D👩\u200D👧 primary"},
	{"len120", strings.Repeat("abcdefghij", 12)},
}

func fr044I5Render(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	month := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, nc := range fr044I5Names {
		k, n := nc.key, nc.name
		for _, kind := range []string{domain.PhoneQuotaSMSSegments, domain.PhoneQuotaCallMinutes} {
			for _, level := range []int{domain.PhoneQuotaWarn80, domain.PhoneQuotaWarn100} {
				for _, own := range []bool{false, true} {
					w := domain.PhoneQuotaWarning{Scope: domain.PhoneQuotaScopeProject, ProjectID: "p1", ProjectName: n,
						OwnBlock: own, Kind: kind, Level: level, Used: 1600, Limit: 2000, Month: month}
					subject, body := phoneQuotaWarningMail(w, "https://cerbix.example.com/")
					msg, err := mailer.BuildMessage("cerbix@example.com", []string{"admin@example.com"}, subject, body)
					if err != nil {
						t.Fatal(err)
					}
					out[fmt.Sprintf("%s/%s/%d/own_%v", k, kind, level, own)] = "SUBJECT " + subject + "\nBODY " + body + "\nMESSAGE\n" + string(msg)
				}
			}
		}
	}
	return out
}
