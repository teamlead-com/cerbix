package telephony

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// signedExample is the request Twilio's security documentation signs as its worked example
// (https://www.twilio.com/docs/usage/security#validating-requests): token "12345", the URL below and
// five POST parameters.
func signedExample() (token, fullURL string, form url.Values) {
	return "1" + "2345", "https://mycompany.com/myapp.php?foo=1&bar=2", url.Values{
		"CallSid": {"CA1234567890ABCDE"}, "Caller": {"+14158675310"}, "Digits": {"1234"},
		"From": {"+14158675310"}, "To": {"+18005551212"},
	}
}

// TestTwilioSignaturePublishedVector: the documented example's signature, GvWf1cFY/Q7PnoempGyD5oXAezc=,
// taken from the same page; and a second vector computed independently with
//
//	printf '%s' 'https://cerbix.example.com/api/v1/telephony/k/status?d=7Bodya bZed1d1d2' \
//	  | openssl dgst -sha1 -hmac 'secret-token' -binary | base64
//
// whose parameters have a repeated key (values in order), a space and an upper-case key that sorts before a lower-case one.
func TestTwilioSignaturePublishedVector(t *testing.T) {
	token, u, form := signedExample()
	if got, want := TwilioSignature(token, u, form), "GvWf1cFY/Q7PnoempGyD5oXAezc="; got != want {
		t.Errorf("published vector = %q, want %q", got, want)
	}
	form2 := url.Values{"d": {"1", "2"}, "Body": {"a b"}, "Zed": {"1"}}
	got := TwilioSignature("secret-"+"token", "https://cerbix.example.com/api/v1/telephony/k/status?d=7", form2)
	if want := "+ryWXF83yJU3DhiDft72HO4yzI8="; got != want {
		t.Errorf("openssl vector = %q, want %q", got, want)
	}
}

func TestTwilioVerifyInboundRefuses(t *testing.T) {
	token, u, form := signedExample()
	tw := NewTwilio(TwilioConfig{AccountSID: "AC" + strings.Repeat("a1", 16), AuthToken: token, From: testFrom}, nil)
	hdr := func(sig string) http.Header {
		h := http.Header{}
		if sig != "" {
			h.Set("X-Twilio-Signature", sig)
		}
		return h
	}
	good := TwilioSignature(token, u, form)
	if !tw.VerifyInbound(u, form, hdr(good)) {
		t.Fatal("the genuine request does not verify")
	}
	clone := func() url.Values {
		c := url.Values{}
		for k, v := range form {
			c[k] = append([]string(nil), v...)
		}
		return c
	}
	badD := clone()
	badD.Set("Digits", "1235")
	badP := clone()
	badP.Set("To", "+18005551213")
	extra := clone()
	extra.Set("X", "y")
	other := NewTwilio(TwilioConfig{AuthToken: token + "x", From: testFrom}, nil)
	flipped := []byte(good)
	flipped[0] ^= 1
	cases := map[string]bool{
		"url byte":    tw.VerifyInbound(strings.Replace(u, "foo=1", "foo=2", 1), form, hdr(good)),
		"digits":      tw.VerifyInbound(u, badD, hdr(good)),
		"parameter":   tw.VerifyInbound(u, badP, hdr(good)),
		"extra param": tw.VerifyInbound(u, extra, hdr(good)),
		"token":       other.VerifyInbound(u, form, hdr(good)),
		"header":      tw.VerifyInbound(u, form, hdr(string(flipped))),
		"no header":   tw.VerifyInbound(u, form, hdr("")),
		"empty token": NewTwilio(TwilioConfig{}, nil).VerifyInbound(u, form, hdr(TwilioSignature("", u, form))),
	}
	for name, ok := range cases {
		if ok {
			t.Errorf("%s: verified", name)
		}
	}
}

func TestTwilioStatusCallbackParameter(t *testing.T) {
	cb := "https://cerbix.example.com/api/v1/telephony/k/status?d=abc"
	rec := newRecorder(t, 201, `{"sid":"`+testSMSID+`"}`)
	p := twilioAt(rec.srv.URL, testFrom)
	if !p.SupportsInbound() {
		t.Error("twilio supports inbound")
	}
	p.SendSMS(context.Background(), testTo, "x", SendOptions{StatusCallback: cb})
	p.PlaceCall(context.Background(), testTo, "<Response/>", SendOptions{StatusCallback: cb})
	p.SendSMS(context.Background(), testTo, "x", SendOptions{})
	p.PlaceCall(context.Background(), testTo, "<Response/>", SendOptions{})
	reqs := rec.requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests", len(reqs))
	}
	for i, r := range reqs {
		f := parseForm(t, r.body)
		if _, ok := f["StatusCallbackEvent"]; ok {
			t.Errorf("request %d subscribes to events", i)
		}
		if i < 2 {
			wantForm(t, f, map[string]string{"StatusCallback": cb})
		} else {
			wantForm(t, f, nil, "StatusCallback")
		}
	}
}

func TestGenericHTTPHasNoInbound(t *testing.T) {
	rec := newRecorder(t, 200, ``)
	g := genericAt(t, GenericHTTPConfig{URL: rec.srv.URL})
	if g.SupportsInbound() {
		t.Error("generic_http supports inbound")
	}
	if g.VerifyInbound("https://x", url.Values{}, http.Header{"X-Twilio-Signature": {"x"}}) {
		t.Error("generic_http verified a request")
	}
	g.SendSMS(context.Background(), testTo, "x", SendOptions{StatusCallback: "https://x/status?d=1"})
	if b := rec.only(t).body; strings.Contains(b, "status?d=1") {
		t.Errorf("the option reached the gateway: %s", b)
	}
}

func TestFakeRecordsStatusCallback(t *testing.T) {
	f := NewFakeProvider()
	if f.SupportsInbound() {
		t.Error("a new fake has no inbound")
	}
	f.SendSMS(context.Background(), testTo, "a", SendOptions{StatusCallback: "u1"})
	f.PlaceCall(context.Background(), testTo, "b", SendOptions{StatusCallback: "u2"})
	c := f.Calls()
	if c[0].StatusCallback != "u1" || c[1].StatusCallback != "u2" {
		t.Errorf("calls = %+v", c)
	}
	token, u, form := signedExample()
	f.SetInbound(token)
	if !f.SupportsInbound() {
		t.Error("SetInbound did not enable inbound")
	}
	h := http.Header{"X-Twilio-Signature": {TwilioSignature(token, u, form)}}
	if !f.VerifyInbound(u, form, h) || f.VerifyInbound(u+"1", form, h) {
		t.Error("the fake does not verify as Twilio does")
	}
}

func TestServiceCurrentInbound(t *testing.T) {
	ts := twilioSettings()
	ts.PublicBaseURL = "https://cerbix.example.com"
	src := &staticSettings{ts: ts}
	svc := NewService(src, nil)
	p, got, err := svc.CurrentInbound(context.Background())
	if err != nil || p == nil || !p.SupportsInbound() || got.PublicBaseURL != ts.PublicBaseURL {
		t.Fatalf("active: %v %v %+v", p, err, got)
	}
	for name, mut := range map[string]func(*domain.TelephonySettings){
		"disabled": func(s *domain.TelephonySettings) { s.Enabled = false },
		"no url":   func(s *domain.TelephonySettings) { s.PublicBaseURL = " " },
		"generic": func(s *domain.TelephonySettings) {
			*s = genericSettings("https://gw.example.com")
			s.PublicBaseURL = ts.PublicBaseURL
		},
		"unreadable": func(s *domain.TelephonySettings) { s.AuthTokenUnreadable = true },
	} {
		c := ts
		mut(&c)
		src.set(c)
		if p, _, err := svc.CurrentInbound(context.Background()); err == nil || p != nil {
			t.Errorf("%s: provider %v err %v, want a refusal", name, p, err)
		}
	}
}

// A public_base_url whose host is an IPv6 literal with a port loses only the port: the brackets stay, so
// the provider's second signed form (port dropped) verifies; a wrong signature still fails (R13, P2-4).
func TestTwilioVerifyInboundIPv6HostWithPort(t *testing.T) {
	token, _, form := signedExample()
	tw := NewTwilio(TwilioConfig{AccountSID: "AC" + strings.Repeat("a1", 16), AuthToken: token, From: testFrom}, nil)
	hdr := func(sig string) http.Header {
		h := http.Header{}
		h.Set("X-Twilio-Signature", sig)
		return h
	}
	for _, c := range []struct{ name, signed, dropped string }{
		{"ipv6 with port", "https://[2001:db8::1]:8443/api/v1/telephony/k/sms?d=1", "https://[2001:db8::1]/api/v1/telephony/k/sms?d=1"},
		{"ipv6 without port", "https://[2001:db8::1]/api/v1/telephony/k/sms?d=1", "https://[2001:db8::1]/api/v1/telephony/k/sms?d=1"},
		{"ipv4 with port", "https://192.0.2.7:8443/x", "https://192.0.2.7/x"},
		{"name with port", "https://example.com:8443/x", "https://example.com/x"},
		{"name without port", "https://example.com/x", "https://example.com/x"},
	} {
		if got := twilioRemovePort(c.signed); got != c.dropped {
			t.Errorf("%s: twilioRemovePort(%q) = %q, want %q", c.name, c.signed, got, c.dropped)
		}
		if !tw.VerifyInbound(c.signed, form, hdr(TwilioSignature(token, c.dropped, form))) {
			t.Errorf("%s: the genuine signature over the port-dropped URL does not verify", c.name)
		}
		if tw.VerifyInbound(c.signed, form, hdr(TwilioSignature(token, c.dropped+"x", form))) {
			t.Errorf("%s: a wrong signature verifies", c.name)
		}
	}
}
