package telephony

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// M3 (final review): the provider's official request validators check the signature over the URL
// with AND without its port — "since sig generation on back-end is inconsistent" — adding the
// scheme's default port when the URL has none (443 for https, 80 otherwise) and stripping whatever
// port it has (twilio-go client/request_validator.go ValidateWithAlgorithm/addPort/removePort;
// twilio-python twilio/request_validator.py validate/add_port/remove_port); the security page says
// voice callbacks over HTTPS are signed with the port dropped. VerifyInbound accepts exactly those two
// forms of the URL it rebuilt from public_base_url, and no other port.
func TestTwilioVerifyInboundWithAndWithoutPort(t *testing.T) {
	token := "secret-" + "token"
	tw := NewTwilio(TwilioConfig{AccountSID: "AC" + strings.Repeat("a1", 16), AuthToken: token, From: testFrom}, nil)
	form := url.Values{"CallSid": {"CA" + strings.Repeat("0f", 16)}, "Digits": {"1"}}
	const path = "/api/v1/telephony/k/voice/gather?d=7"
	signed := func(signedOver string) http.Header {
		h := http.Header{}
		h.Set("X-Twilio-Signature", TwilioSignature(token, signedOver, form))
		return h
	}
	for _, c := range []struct {
		name, ours, theirs string
		want               bool
	}{
		{"no port, signed as is", "https://cerbix.example.com" + path, "https://cerbix.example.com" + path, true},
		{"no port, signed with :443", "https://cerbix.example.com" + path, "https://cerbix.example.com:443" + path, true},
		{"http, signed with :80", "http://cerbix.example.com" + path, "http://cerbix.example.com:80" + path, true},
		{"explicit port, signed as is", "https://cerbix.example.com:8443" + path, "https://cerbix.example.com:8443" + path, true},
		{"explicit port, signed with it dropped", "https://cerbix.example.com:8443" + path, "https://cerbix.example.com" + path, true},
		{"no port, signed with another port", "https://cerbix.example.com" + path, "https://cerbix.example.com:8443" + path, false},
		{"https, signed with :80", "https://cerbix.example.com" + path, "https://cerbix.example.com:80" + path, false},
		{"explicit port, signed with another", "https://cerbix.example.com:8443" + path, "https://cerbix.example.com:9443" + path, false},
		{"another host", "https://cerbix.example.com" + path, "https://evil.example.com" + path, false},
	} {
		if got := tw.VerifyInbound(c.ours, form, signed(c.theirs)); got != c.want {
			t.Errorf("%s: verified %v, want %v", c.name, got, c.want)
		}
	}
}
