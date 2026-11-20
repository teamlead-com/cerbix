package telephony

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// TwilioBaseURL is the API root a new Twilio provider talks to. Tests point a provider at an
// httptest server instead; production never changes it.
var TwilioBaseURL = "https://api.twilio.com"

// TwilioConfig is the instance's twilio block (§4.1). From is an E.164 number or a Messaging Service
// SID (`MG…`, SMS only — R14).
type TwilioConfig struct {
	AccountSID string
	AuthToken  string
	From       string
}

// Twilio sends SMS through the Messages resource and places calls through the Calls resource with
// the TwiML inline (§5.1). Part (a): no StatusCallback, no Gather.
type Twilio struct {
	cfg     TwilioConfig
	client  *http.Client
	baseURL string
}

// NewTwilio builds the provider. client is the notification egress guard's client in production; nil
// gets a fallback that refuses redirects the same way.
func NewTwilio(cfg TwilioConfig, client *http.Client) *Twilio {
	return &Twilio{cfg: cfg, client: defaultClient(client), baseURL: TwilioBaseURL}
}

func (t *Twilio) Name() string { return "twilio" }

// SupportsVoice is false while `from` is a Messaging Service SID, which sends messages only (D3): the
// provider-side face of the database's telephony_can_place_calls.
func (t *Twilio) SupportsVoice() bool { return !t.fromIsMessagingService() }

func (t *Twilio) fromIsMessagingService() bool { return strings.HasPrefix(t.cfg.From, "MG") }

// SendSMS posts To, Body and either From or MessagingServiceSid.
func (t *Twilio) SendSMS(ctx context.Context, to, text string, opt SendOptions) Result {
	form := url.Values{"To": {to}, "Body": {text}}
	if t.fromIsMessagingService() {
		form.Set("MessagingServiceSid", t.cfg.From)
	} else {
		form.Set("From", t.cfg.From)
	}
	if opt.StatusCallback != "" {
		form.Set("StatusCallback", opt.StatusCallback)
	}
	return t.post(ctx, "Messages.json", form)
}

// PlaceCall posts To, From and the TwiML inline. A Messaging Service SID cannot call: rejected
// without a request (R14).
func (t *Twilio) PlaceCall(ctx context.Context, to, twiml string, opt SendOptions) Result {
	if t.fromIsMessagingService() {
		return Result{Outcome: Rejected, Code: CodeVoiceNeedsFromNumber}
	}
	form := url.Values{"To": {to}, "From": {t.cfg.From}, "Twiml": {twiml}}
	if opt.StatusCallback != "" {
		form.Set("StatusCallback", opt.StatusCallback)
	}
	return t.post(ctx, "Calls.json", form)
}

// SupportsInbound is true: replies, keypresses and status callbacks are Twilio's (§5.1).
func (t *Twilio) SupportsInbound() bool { return true }

// VerifyInbound compares X-Twilio-Signature with the signature of signedURL and form under this
// account's auth token, in constant time. No header, no token or a different length is false.
//
// The URL is tried in the two forms the provider's official validators try (twilio-go
// client/request_validator.go, twilio-python twilio/request_validator.py: "check signature of uri
// with and without port, since sig generation on back end is inconsistent"): with the scheme's
// default port added when it has none, and with whatever port it has removed — the provider signs a
// voice callback over HTTPS with the port dropped. Both forms come from signedURL, which the caller
// rebuilt from public_base_url; no header ever enters it.
func (t *Twilio) VerifyInbound(signedURL string, form url.Values, h http.Header) bool {
	got := h.Get("X-Twilio-Signature")
	if got == "" || t.cfg.AuthToken == "" {
		return false
	}
	withPort := TwilioSignature(t.cfg.AuthToken, twilioAddPort(signedURL), form)
	withoutPort := TwilioSignature(t.cfg.AuthToken, twilioRemovePort(signedURL), form)
	a := subtle.ConstantTimeCompare([]byte(got), []byte(withPort))
	b := subtle.ConstantTimeCompare([]byte(got), []byte(withoutPort))
	return a|b == 1
}

// twilioAddPort is the official validator's addPort: the URL unchanged when it has a port, else with
// 443 (https) or 80 (any other scheme) added. An unparseable URL is returned unchanged.
func twilioAddPort(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Port() != "" {
		return raw
	}
	port := "80"
	if u.Scheme == "https" {
		port = "443"
	}
	u.Host += ":" + port
	return u.String()
}

// twilioRemovePort is the official validator's removePort: the URL unchanged when it has no port,
// else with the host alone, whatever the port was. An IPv6 literal keeps its brackets and loses only
// the port after them.
func twilioRemovePort(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Port() == "" {
		return raw
	}
	u.Host = strings.TrimSuffix(u.Host, ":"+u.Port())
	return u.String()
}

// TwilioSignature is the request signature Twilio documents (https://www.twilio.com/docs/usage/security):
// the base64 of the HMAC-SHA1, keyed with the auth token, of the full URL followed by every POST
// parameter as key then value, the keys sorted and a repeated key's values in the order received.
func TwilioSignature(authToken, fullURL string, form url.Values) string {
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(fullURL)
	for _, k := range keys {
		for _, v := range form[k] {
			b.WriteString(k)
			b.WriteString(v)
		}
	}
	mac := hmac.New(sha1.New, []byte(authToken))
	mac.Write([]byte(b.String()))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// twilioAnswer is the part of a Twilio answer that is read: the resource's sid on success, the
// numeric error code on a refusal. message and more_info are never decoded.
type twilioAnswer struct {
	SID  string          `json:"sid"`
	Code json.RawMessage `json:"code"`
}

func (t *Twilio) post(ctx context.Context, resource string, form url.Values) Result {
	endpoint := strings.TrimRight(t.baseURL, "/") + "/2010-04-01/Accounts/" +
		url.PathEscape(t.cfg.AccountSID) + "/" + resource
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		// Only a malformed base URL gets here; its text is not kept.
		return Result{Outcome: Rejected}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(t.cfg.AccountSID, t.cfg.AuthToken)

	res, body := do(t.client, req)
	if res.HTTPStatus == 0 {
		return res
	}
	var ans twilioAnswer
	if json.Unmarshal(body, &ans) != nil {
		return res
	}
	if res.Outcome == Sent {
		if validRef(ans.SID) {
			res.Ref = ans.SID
		}
		return res
	}
	res.Code = numericCode(ans.Code)
	return res
}

// numericCode keeps a JSON integer as written, or nothing.
func numericCode(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return ""
		}
	}
	if s := string(raw); validCode(s) {
		return s
	}
	return ""
}
