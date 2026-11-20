package cli

import (
	"errors"
	"log/slog"
	"net/url"
	"strings"

	"github.com/teamlead-com/cerbix/internal/telephony"
)

// twilioAPIBaseEnv names the process environment variable that replaces the Twilio API root
// (telephony.TwilioBaseURL) for every provider this process builds. It exists for the dev stack, whose
// provider stub stands for Twilio (docker/docker-compose.yml, docker/phone-stub) so the inbound loop of
// FR-041b can run end to end without a real provider. It is deliberately NOT a YAML key and NOT a
// setting: telephony has no YAML seed (func-phone-alerts §11), and an admin must not be able to
// redirect the account's credentials from the UI. Production compose never sets it.
//
// Only the OUTBOUND root moves. Inbound signature verification is unchanged: it still uses the
// configured auth token over the URL rebuilt from public_base_url.
const twilioAPIBaseEnv = "CERBIX_TELEPHONY_TWILIO_API_BASE"

// applyTwilioAPIBaseOverride reads twilioAPIBaseEnv once, at process start, in every role that builds
// telephony providers. Unset or blank leaves the real API root. A value replaces it and logs ONE WARN
// line carrying the URL and nothing else, so an overridden process is never silent about where an
// account's credentials go. A value that is not an http(s) URL with a host — user info, a query or a
// fragment included — is an error and the process refuses to start: falling back to the real API
// would send real messages from a stack that asked not to.
func applyTwilioAPIBaseOverride(getenv func(string) string, logger *slog.Logger) error {
	raw := strings.TrimSpace(getenv(twilioAPIBaseEnv))
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		// The value is not repeated: it could carry user info.
		return errors.New(twilioAPIBaseEnv + " must be an http(s) URL with a host and no user info, query or fragment")
	}
	telephony.TwilioBaseURL = raw
	if logger != nil {
		logger.Warn("telephony_twilio_api_base_overridden", "url", raw)
	}
	return nil
}
