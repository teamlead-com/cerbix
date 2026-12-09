package domain

import "testing"

// TestIsUUIDIsTheHyphenatedFormOnly: the one definition of a UUID in a request (iter-0232 round 3)
// takes the hyphenated 8-4-4-4-12 form in either case and none of the other spellings PostgreSQL's
// uuid input takes.
func TestIsUUIDIsTheHyphenatedFormOnly(t *testing.T) {
	for v, want := range map[string]bool{
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11":    true,
		"A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11":    true,
		"00000000-0000-0000-0000-000000000000":    true,
		"a0eebc999c0b4ef8bb6d6bb9bd380a11":        false, // no hyphens
		"{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11}":  false, // braces
		"a0ee-bc99-9c0b-4ef8-bb6d-6bb9-bd38-0a11": false, // hyphens after other groups of four
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a1":     false,
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a111":   false,
		"g0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11":    false,
		"a0eebc99x9c0b-4ef8-bb6d-6bb9bd380a11":    false,
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a1\x00": false,
		"": false,
	} {
		if got := IsUUID(v); got != want {
			t.Errorf("IsUUID(%q) = %v, want %v", v, got, want)
		}
		if IsChannelID(v) != IsUUID(v) {
			t.Errorf("IsChannelID(%q) differs from IsUUID", v)
		}
	}
}
