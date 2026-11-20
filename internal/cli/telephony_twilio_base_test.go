package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teamlead-com/cerbix/internal/telephony"
	"gopkg.in/yaml.v3"
)

// FR-041b §11 (E2E (b)): the dev stack's provider stub stands for Twilio, so a process may replace
// the Twilio API root from its environment — read once at start, logged as one WARN, never a YAML key
// or a setting. Signature verification is untouched: only where the outbound requests go changes.

func keepTwilioBaseURL(t *testing.T) {
	t.Helper()
	orig := telephony.TwilioBaseURL
	t.Cleanup(func() { telephony.TwilioBaseURL = orig })
}

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func TestTwilioAPIBaseDefaultStaysWhenUnset(t *testing.T) {
	keepTwilioBaseURL(t)
	for name, env := range map[string]map[string]string{
		"unset": {},
		"blank": {twilioAPIBaseEnv: "  "},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := applyTwilioAPIBaseOverride(envOf(env), slog.New(slog.NewJSONHandler(&buf, nil))); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if telephony.TwilioBaseURL != "https://api.twilio.com" {
				t.Errorf("TwilioBaseURL = %q, want the real API root", telephony.TwilioBaseURL)
			}
			if buf.Len() != 0 {
				t.Errorf("logged %q without an override", buf.String())
			}
		})
	}
}

func TestTwilioAPIBaseOverrideAppliedAndWarnedOnce(t *testing.T) {
	keepTwilioBaseURL(t)
	var hits atomic.Int32
	var path atomic.Value
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		path.Store(r.URL.Path)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"sid":"SM1"}`))
	}))
	defer stub.Close()

	var buf bytes.Buffer
	if err := applyTwilioAPIBaseOverride(envOf(map[string]string{twilioAPIBaseEnv: " " + stub.URL + " "}),
		slog.New(slog.NewJSONHandler(&buf, nil))); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if telephony.TwilioBaseURL != stub.URL {
		t.Fatalf("TwilioBaseURL = %q, want %q", telephony.TwilioBaseURL, stub.URL)
	}

	lines := logLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("log lines = %d (%q), want exactly one", len(lines), buf.String())
	}
	l := lines[0]
	if l["level"] != "WARN" || l["msg"] != "telephony_twilio_api_base_overridden" || l["url"] != stub.URL {
		t.Errorf("log line = %v, want WARN telephony_twilio_api_base_overridden url=%s", l, stub.URL)
	}
	for k := range l {
		if k != "time" && k != "level" && k != "msg" && k != "url" {
			t.Errorf("log line carries %q; the URL is the only attribute", k)
		}
	}

	// A provider built after the override talks to the new root.
	sid := "AC" + strings.Repeat("0f", 16)
	res := telephony.NewTwilio(telephony.TwilioConfig{AccountSID: sid, AuthToken: "t", From: "+15005550006"}, nil).
		SendSMS(context.Background(), "+905551236869", "x", telephony.SendOptions{})
	if res.Outcome != telephony.Sent || hits.Load() != 1 {
		t.Fatalf("send = %+v, hits = %d; want one request at the overridden root", res, hits.Load())
	}
	if got, want := path.Load(), "/2010-04-01/Accounts/"+sid+"/Messages.json"; got != want {
		t.Errorf("path = %v, want %s", got, want)
	}
}

func TestTwilioAPIBaseOverrideRefusesWhatIsNoAPIRoot(t *testing.T) {
	keepTwilioBaseURL(t)
	for _, bad := range []string{
		"phonestub:8026",
		"ftp://phonestub:8026",
		"http://",
		"http://user:pw@phonestub:8026",
		"http://phonestub:8026?x=1",
		"http://phonestub:8026#x",
		"http://phone stub:8026",
	} {
		var buf bytes.Buffer
		err := applyTwilioAPIBaseOverride(envOf(map[string]string{twilioAPIBaseEnv: bad}), slog.New(slog.NewJSONHandler(&buf, nil)))
		if err == nil {
			t.Errorf("%q accepted", bad)
		}
		if telephony.TwilioBaseURL != "https://api.twilio.com" {
			t.Errorf("%q changed TwilioBaseURL to %q", bad, telephony.TwilioBaseURL)
		}
		if err != nil && strings.Contains(err.Error(), "pw") {
			t.Errorf("error %q repeats the user info", err)
		}
	}
}

// The dev stack points every role that builds a provider (all, api, scheduler) at the stub; the
// worker builds none; production compose never names the variable.
func TestComposeTwilioAPIBaseOnlyInTheDevStack(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "docker", "docker-compose.yml"))
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	var compose struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(body, &compose); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}
	for _, svc := range []string{"cerbix", "api", "scheduler"} {
		if got := compose.Services[svc].Environment[twilioAPIBaseEnv]; got != "http://phonestub:8026" {
			t.Errorf("service %q %s = %q, want http://phonestub:8026", svc, twilioAPIBaseEnv, got)
		}
	}
	if _, ok := compose.Services["worker"].Environment[twilioAPIBaseEnv]; ok {
		t.Errorf("worker sets %s; it builds no provider", twilioAPIBaseEnv)
	}

	for _, f := range []string{"docker-compose.prod.yml", "config.dev.yaml"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "docker", f))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if bytes.Contains(b, []byte(twilioAPIBaseEnv)) {
			t.Errorf("%s names %s; the override is a dev-compose environment variable only", f, twilioAPIBaseEnv)
		}
	}
}

// The call site: a role that builds providers reads the variable at start, and a value that is no API
// root stops the process before anything is wired — it never falls back to the real API.
func TestServeRefusesAnInvalidTwilioAPIBase(t *testing.T) {
	keepTwilioBaseURL(t)
	t.Setenv(twilioAPIBaseEnv, "phonestub:8026")
	// The port is held, so a process that did not stop at the check fails on the bind instead of
	// serving.
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := "server:\n  listen: \"" + held.Addr().String() + "\"\nlog:\n  format: json\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"all", "api", "scheduler"} {
		var stdout, stderr bytes.Buffer
		if code := serveRuntime(serveOptions{ConfigPath: cfgPath, Role: role}, &stdout, &stderr); code != 1 {
			t.Errorf("role %s: exit %d, want 1 (stdout %q stderr %q)", role, code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "telephony_twilio_api_base_invalid") {
			t.Errorf("role %s: stdout %q stderr %q does not name the refusal", role, stdout.String(), stderr.String())
		}
		if telephony.TwilioBaseURL != "https://api.twilio.com" {
			t.Errorf("role %s: TwilioBaseURL = %q", role, telephony.TwilioBaseURL)
		}
	}
}
