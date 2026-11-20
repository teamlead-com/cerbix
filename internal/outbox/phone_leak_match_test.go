package outbox

import "testing"

// I2 (final review): the timeline check's leak matcher finds a code in every shape a leak would take
// and not in a timestamp's microsecond fraction or inside a UUID, where six digits occur by chance.
func TestTimelineLeaksMatchesCodeShapesOnly(t *testing.T) {
	const c = "482193"
	for _, body := range []string{
		"ACK " + c, "snooze " + c, `{"code":"` + c + `"}`, "code=" + c, "the code " + c + ".", c,
	} {
		if l := leaks(body, []string{c}); len(l) != 1 {
			t.Errorf("a leak of the code was not found in %q", body)
		}
	}
	for _, body := range []string{
		`{"created_at":"2026-11-19T15:20:16.` + c + `Z"}`,
		`<updated>2026-11-19T15:20:16.` + c + `+00:00</updated>`,
		`"id":"3fa85f64-5717-4562-b3fc-2c9a` + c + `aa"`,
		`"id":"0e` + c + `-5717-4562-b3fc-2c963f66afa6"`,
		`"id":"a1b2c3d4-5717-4562-b3fc-abcdef` + c + `"`,
	} {
		if l := leaks(body, []string{c}); len(l) != 0 {
			t.Errorf("a code was found by chance in %q", body)
		}
	}
	if l := leaks("Snoozed by Ada", []string{"snooz", "ada"}); len(l) != 2 {
		t.Errorf("the case-insensitive words were not found: %v", l)
	}
}
