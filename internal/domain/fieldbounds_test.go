package domain

import (
	"errors"
	"strings"
	"testing"
)

// FR-046 §4.2 (docs/specs/func-field-bounds.md): the byte forms of the two checks and of the
// refusal, the unit every refusal names, the field words of D2, and the test for a data: logo.

func TestFR046LimitsOfD1(t *testing.T) {
	for name, c := range map[string]struct{ got, want int }{
		"SlugMax":                 {SlugMax, 63},
		"PostmortemBodyMax":       {PostmortemBodyMax, 100000},
		"MaintenanceReasonMax":    {MaintenanceReasonMax, 500},
		"ComponentDescriptionMax": {ComponentDescriptionMax, 500},
		"ComponentGroupMax":       {ComponentGroupMax, 120},
		"ServiceDescriptionMax":   {ServiceDescriptionMax, 500},
		"TokenNameMax":            {TokenNameMax, 120},
		"ProductNameMax":          {ProductNameMax, 60},
		"BrandingTextMax":         {BrandingTextMax, 500},
		"ButtonLabelMax":          {ButtonLabelMax, 60},
		"URLMax":                  {URLMax, 2000},
		"DataLogoURLMax":          {DataLogoURLMax, 100000},
		"AgentIDMax":              {AgentIDMax, 300},
		"OIDCIssuerMaxBytes":      {OIDCIssuerMaxBytes, 1024},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, D1 says %d", name, c.got, c.want)
		}
	}
}

// The sentence names its unit; FR-044's sentences are unchanged (characters).
func TestFR046RefusalNamesItsUnit(t *testing.T) {
	err := CheckNewTextBytes(FieldIssuer, strings.Repeat("i", 1025), OIDCIssuerMaxBytes)
	if err == nil || err.Error() != "issuer must be at most 1024 bytes" {
		t.Fatalf("issuer: err = %v", err)
	}
	var tl TextTooLongError
	if !errors.As(err, &tl) || tl.Field != FieldIssuer || tl.Max != 1024 || tl.Unit != UnitBytes {
		t.Fatalf("issuer: %#v", err)
	}
	err = CheckNewText(FieldAnnouncementText, strings.Repeat("a", 501), BrandingTextMax)
	if err == nil || err.Error() != "announcement.text must be at most 500 characters" {
		t.Fatalf("announcement.text: err = %v", err)
	}
	if !errors.As(err, &tl) || tl.Unit != UnitCharacters {
		t.Fatalf("announcement.text: %#v", err)
	}
	for _, w := range []struct{ field, want string }{
		{FieldSlug, "slug must be at most 63 characters"},
		{FieldReason, "reason must be at most 63 characters"},
		{FieldDescription, "description must be at most 63 characters"},
		{FieldGroup, "group must be at most 63 characters"},
		{FieldProductName, "product_name must be at most 63 characters"},
		{FieldFooterText, "footer_text must be at most 63 characters"},
		{FieldButtonLabel, "button_label must be at most 63 characters"},
		{FieldLogoURL, "logo_url must be at most 63 characters"},
		{FieldSupportURL, "support_url must be at most 63 characters"},
		{FieldPublicBaseURL, "public_base_url must be at most 63 characters"},
		{FieldURL, "url must be at most 63 characters"},
		{FieldAgentID, "agent_id must be at most 63 characters"},
		{TextFieldBody, "body must be at most 63 characters"},
		{TextFieldName, "name must be at most 63 characters"},
	} {
		if err := CheckNewText(w.field, strings.Repeat("x", 64), 63); err == nil || err.Error() != w.want {
			t.Errorf("%s: err = %v, want %q", w.field, err, w.want)
		}
	}
}

// The byte form counts bytes: 256 four-byte characters are exactly 1,024 bytes.
func TestFR046CheckNewTextBytesCountsBytes(t *testing.T) {
	four := strings.Repeat("𝄞", 256)
	if err := CheckNewTextBytes(FieldIssuer, four, OIDCIssuerMaxBytes); err != nil {
		t.Errorf("1,024 bytes refused: %v", err)
	}
	if err := CheckNewTextBytes(FieldIssuer, four+"a", OIDCIssuerMaxBytes); err == nil {
		t.Errorf("1,025 bytes accepted")
	}
	// 300 characters is 1,200 bytes: within a 300-character limit, over a 300-byte one.
	if err := CheckNewText(FieldAgentID, strings.Repeat("Ж", 300), AgentIDMax); err != nil {
		t.Errorf("300 characters refused by the character form: %v", err)
	}
	if err := CheckNewTextBytes(FieldAgentID, strings.Repeat("Ж", 300), 300); err == nil {
		t.Errorf("600 bytes accepted by a 300-byte form")
	}
}

// D3's three rules in bytes: the stored bytes are kept by rule 2.
func TestFR046CheckTextChangeBytes(t *testing.T) {
	max := 10
	long := strings.Repeat("é", 8) // 16 bytes
	other := strings.Repeat("ö", 8)
	if got, err := CheckTextChangeBytes(FieldIssuer, "abcdefghij", long, max); err != nil || got != "abcdefghij" {
		t.Errorf("rule 1: %q, %v", got, err)
	}
	if got, err := CheckTextChangeBytes(FieldIssuer, " "+long+" ", long, max); err != nil || got != long {
		t.Errorf("rule 2: %q, %v", got, err)
	}
	if _, err := CheckTextChangeBytes(FieldIssuer, other, long, max); err == nil || err.Error() != "issuer must be at most 10 bytes" {
		t.Errorf("rule 3: %v", err)
	}
	// Five characters, ten bytes: within the bytes; eleven bytes over a short stored value is rule 3.
	if _, err := CheckTextChangeBytes(FieldIssuer, "ééééé", "x", max); err != nil {
		t.Errorf("ten bytes refused: %v", err)
	}
	if _, err := CheckTextChangeBytes(FieldIssuer, "éééééa", "x", max); err == nil {
		t.Errorf("eleven bytes over a short stored value accepted")
	}
}

// The data: test, D1: the prefix compared without regard to case, the value not trimmed — and the
// cases both sides read (frontend/src/lib/fieldBounds.cases.json, I10) are run by the SPA test.
func TestFR046IsDataLogoURL(t *testing.T) {
	for v, want := range map[string]bool{
		"data:image/png;base64,AA": true,
		"DATA:x":                   true,
		"dAtA:":                    true,
		" data:x":                  false,
		"data":                     false,
		"https://x/data:":          false,
		"":                         false,
	} {
		if got := IsDataLogoURL(v); got != want {
			t.Errorf("IsDataLogoURL(%q) = %v, want %v", v, got, want)
		}
	}
	if LogoURLMax("data:x") != DataLogoURLMax || LogoURLMax("https://x/") != URLMax {
		t.Errorf("LogoURLMax: data %d, url %d", LogoURLMax("data:x"), LogoURLMax("https://x/"))
	}
}

func TestFR046RegionSentence(t *testing.T) {
	if RegionRuleSentence != "region must be 1 to 40 lower-case letters, digits or hyphens" {
		t.Fatalf("RegionRuleSentence = %q", RegionRuleSentence)
	}
}
