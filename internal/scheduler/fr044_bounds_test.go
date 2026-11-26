package scheduler

// FR-044 D4 (docs/specs/func-alert-text-bounds.md §4.2): the phone quota warning mail writes the
// project's name through alerttext.Name.

import (
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

func fr044Warnings(name string) map[string]domain.PhoneQuotaWarning {
	base := domain.PhoneQuotaWarning{Scope: domain.PhoneQuotaScopeProject, ProjectID: "p1", ProjectName: name,
		Kind: domain.PhoneQuotaSMSSegments, Used: 1600, Limit: 2000, Month: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	w80, w100 := base, base
	w80.Level, w100.Level, w100.Kind = domain.PhoneQuotaWarn80, domain.PhoneQuotaWarn100, domain.PhoneQuotaCallMinutes
	return map[string]domain.PhoneQuotaWarning{"80": w80, "100": w100}
}

// TestFR044I3QuotaWarningMail (I3): a project name of 100,000 characters is its first 119 and "…" in
// the subject and the body.
func TestFR044I3QuotaWarningMail(t *testing.T) {
	cut := strings.Repeat("ж", 119) + "…"
	for k, w := range fr044Warnings(strings.Repeat("ж", 100000)) {
		subject, body := phoneQuotaWarningMail(w, "https://cerbix.example.com")
		if !strings.HasSuffix(subject, "project "+cut) || strings.Count(body, "ж") != 119 || !strings.Contains(body, "Project "+cut+" has used") {
			t.Errorf("%s: subject of %d bytes, %d name characters in the body", k, len(subject), strings.Count(body, "ж"))
		}
	}
}

// TestFR044I7QuotaWarningMailOneLine (I7): a project name with line and format characters is one line.
func TestFR044I7QuotaWarningMailOneLine(t *testing.T) {
	const family = "👨\u200D👩\u200D👧"
	const cleaned = "edge router west side xy " + family
	for k, w := range fr044Warnings("edge\nrouter\rwest\tside\u2028x\u200By " + family) {
		subject, body := phoneQuotaWarningMail(w, "")
		if !strings.HasSuffix(subject, "project "+cleaned) || !strings.Contains(body, "Project "+cleaned+" has used") ||
			strings.ContainsAny(subject+body, "\r\t\u2028\u200B") {
			t.Errorf("%s: %q / %q", k, subject, body)
		}
	}
}
