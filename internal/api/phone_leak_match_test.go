package api_test

import (
	"testing"
)

// I2 (final review): the leak check must find a code in every shape a leak would take, and must not
// find one in a timestamp's microsecond fraction or inside a UUID, which carry six digits by chance.
func TestLeaksMatchesCodeShapesOnly(t *testing.T) {
	const c = "482193"
	for _, body := range []string{
		"reply: ACK " + c,
		"SNOOZE " + c + " 45",
		`{"ack_code":"` + c + `"}`,
		`level=INFO msg=x code=` + c,
		"the code " + c + ".",
		c,
		"code:" + c + "\n",
		`{x="` + c + `"} 1`,
	} {
		if l := leaks(body, []string{c}); len(l) != 1 {
			t.Errorf("a leak of the code was not found in %q", body)
		}
	}
	for _, body := range []string{
		`{"created_at":"2026-11-19T15:20:16.` + c + `Z"}`,
		`time=2026-11-19T15:20:16.` + c + `+00:00 msg=x`,
		`request_id=3fa85f64-5717-4562-b3fc-2c9a` + c + `aa`,
		`incident 0e` + c + `-5717-4562-b3fc-2c963f66afa6`,
		`id=a1b2c3d4-5717-4562-b3fc-` + c + `abcdef`,
		`id=a1b2c3d4-5717-4562-b3fc-abcdef` + c,
		"1" + c,
		c + "7",
	} {
		if l := leaks(body, []string{c}); len(l) != 0 {
			t.Errorf("a code was found by chance in %q", body)
		}
	}
	// The other forbidden strings (numbers, keys, the token) are still found anywhere.
	if l := leaks("to=+14155550111", []string{"+14155550111"}); len(l) != 1 {
		t.Error("a number was not found")
	}
}
