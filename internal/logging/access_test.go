package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAccessLogLevelsAndFields(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("ok"))
	}))

	// API path → INFO with the full field set.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/monitors", nil))
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line: %v (%q)", err, buf.String())
	}
	if line["msg"] != "http_request" || line["level"] != "INFO" ||
		line["path"] != "/api/v1/monitors" || line["status"] != float64(418) || line["bytes"] != float64(2) {
		t.Fatalf("unexpected line: %v", line)
	}

	// Static catch-all → DEBUG.
	buf.Reset()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if !strings.Contains(buf.String(), `"level":"DEBUG"`) {
		t.Fatalf("static request not at DEBUG: %q", buf.String())
	}

	// The SSE stream is skipped entirely.
	buf.Reset()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/events", nil))
	if buf.Len() != 0 {
		t.Fatalf("SSE request must not be logged: %q", buf.String())
	}
}

// FR-041b §5.1: the telephony routes carry the route key in the path; the access log never writes it.
func TestAccessLogRedactsTheTelephonyRouteKey(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	key := "Rk" + strings.Repeat("a1B2", 5)
	for path, want := range map[string]string{
		"/api/v1/telephony/" + key + "/sms":          "/api/v1/telephony/<redacted>/sms",
		"/api/v1/telephony/" + key + "/voice/gather": "/api/v1/telephony/<redacted>/voice/gather",
		"/api/v1/telephony/" + key + "/status":       "/api/v1/telephony/<redacted>/status",
		"/api/v1/telephony/" + key:                   "/api/v1/telephony/<redacted>",
		"/api/v1/telephony/" + key + "/":             "/api/v1/telephony/<redacted>",
		"/api/v1/monitors":                           "/api/v1/monitors",
	} {
		buf.Reset()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path+"?d=x", nil))
		var line map[string]any
		if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
			t.Fatalf("log line: %v (%q)", err, buf.String())
		}
		if line["path"] != want {
			t.Errorf("%s logged as %v, want %s", path, line["path"], want)
		}
		if strings.Contains(buf.String(), key) {
			t.Errorf("%s: the key is in the log line: %s", path, buf.String())
		}
	}
}

// R13 P2-5: for ANY path under the telephony prefix only a known ending survives; the key text is
// nowhere in the line, whatever the shape of the path.
func TestAccessLogTelephonyPathKeepsOnlyAKnownEnding(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	const pre = "/api/v1/telephony/"
	key := "Rk" + strings.Repeat("a1B2", 5)
	for _, c := range []struct{ name, path, want string }{
		{"sms", pre + key + "/sms", pre + "<redacted>/sms"},
		{"gather", pre + key + "/voice/gather", pre + "<redacted>/voice/gather"},
		{"status", pre + key + "/status", pre + "<redacted>/status"},
		{"empty segment sms", pre + "/sms/" + key, pre + "<redacted>"},
		{"empty segment, key after", pre + "/" + key + "/sms", pre + "<redacted>/sms"},
		{"empty segment, key last", pre + "/sms/" + key + "/status", pre + "<redacted>/status"},
		{"double slash before suffix", pre + key + "//sms", pre + "<redacted>/sms"},
		{"extra slashes", pre + "//" + key + "///status", pre + "<redacted>/status"},
		{"extra segment before suffix", pre + key + "/x/sms", pre + "<redacted>/sms"},
		{"no suffix", pre + key, pre + "<redacted>"},
		{"trailing slash", pre + key + "/", pre + "<redacted>"},
		{"unknown suffix", pre + key + "/other", pre + "<redacted>"},
		{"unknown deeper suffix", pre + key + "/voice/other", pre + "<redacted>"},
		{"known name inside", pre + key + "/sms/extra", pre + "<redacted>"},
		{"suffix as key", pre + "sms", pre + "<redacted>"},
		{"voice gather as key", pre + "voice/gather", pre + "<redacted>"},
		{"prefix only", pre, pre + "<redacted>"},
		{"case differs", pre + key + "/SMS", pre + "<redacted>"},
	} {
		buf.Reset()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, c.path+"?d="+key, nil))
		var line map[string]any
		if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
			t.Fatalf("%s: log line: %v (%q)", c.name, err, buf.String())
		}
		if line["path"] != c.want {
			t.Errorf("%s: %s logged as %v, want %s", c.name, c.path, line["path"], c.want)
		}
		if strings.Contains(buf.String(), key) {
			t.Errorf("%s: the key is in the log line: %s", c.name, buf.String())
		}
	}
}

// Wave review M-1 (revision 13): the application's ServeMux answers an unclean spelling of a path with
// a redirect to its clean form, and the access log sees the spelling as sent. The telephony prefix is
// judged on the cleaned path, so no spelling of it — repeated slashes, dot segments — carries the key
// into a log line.
func TestAccessLogTelephonyPrefixIsJudgedOnTheCleanedPath(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMovedPermanently)
	}))
	const pre = "/api/v1/telephony/"
	key := "Rk" + strings.Repeat("a1B2", 5)
	for _, c := range []struct{ name, path, want string }{
		{"double slash after api", "/api//v1/telephony/" + key + "/sms", pre + "<redacted>/sms"},
		{"leading double slash", "//api/v1/telephony/" + key + "/status", pre + "<redacted>/status"},
		{"double slash before telephony", "/api/v1//telephony/" + key + "/voice/gather", pre + "<redacted>/voice/gather"},
		{"dot segment first", "/./api/v1/telephony/" + key + "/sms", pre + "<redacted>/sms"},
		{"dot segment inside", "/api/v1/./telephony/" + key + "/sms", pre + "<redacted>/sms"},
		{"dot-dot into the prefix", "/api/v1/x/../telephony/" + key + "/status", pre + "<redacted>/status"},
		{"dot-dot out and back", "/api/v1/telephony/../telephony/" + key + "/sms", pre + "<redacted>/sms"},
		{"dot segment after the prefix", "/api/v1/telephony/./" + key, pre + "<redacted>"},
		{"dot-dot after the key", "/api/v1/telephony/" + key + "/x/../sms", pre + "<redacted>/sms"},
		{"no key, unclean", "/api//v1/telephony/", pre + "<redacted>"},
		{"another path stays as sent", "/api//v1/monitors", "/api//v1/monitors"},
	} {
		buf.Reset()
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.URL.Path = c.path // httptest would reject or rewrite some spellings; set the path as sent
		h.ServeHTTP(httptest.NewRecorder(), r)
		var line map[string]any
		if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
			t.Fatalf("%s: log line: %v (%q)", c.name, err, buf.String())
		}
		if line["path"] != c.want {
			t.Errorf("%s: %s logged as %v, want %s", c.name, c.path, line["path"], c.want)
		}
		if strings.Contains(buf.String(), key) {
			t.Errorf("%s: the key is in the log line: %s", c.name, buf.String())
		}
	}
}

// Revision 14, second pass P2: the key is redacted when the path AS SENT or AS CLEANED lies under the
// telephony prefix. A path that climbs out of the prefix through `..` segments — written plainly,
// percent-encoded in any case, or with the slashes encoded — is logged without the key.
func TestAccessLogTelephonyKeyIsRedactedForEverySpellingOfAClimb(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	const pre = "/api/v1/telephony/"
	key := "Rk" + strings.Repeat("a1B2", 5)
	for _, c := range []struct{ name, sent, want string }{
		{"climb out", pre + key + "/../../monitors", pre + "<redacted>"},
		{"climb out, far", pre + key + "/../../../../etc/passwd", pre + "<redacted>"},
		{"climb out to a sibling", pre + key + "/../x", pre + "<redacted>"},
		{"climb out after a known ending", pre + key + "/sms/../../monitors", pre + "<redacted>"},
		{"climb out and back in", pre + key + "/../../telephony/" + key + "/sms", pre + "<redacted>/sms"},
		{"dot segments then climb", pre + "./" + key + "/./../../x", pre + "<redacted>"},
		{"repeated slashes then climb", pre + "/" + key + "//../../monitors", pre + "<redacted>"},
		{"encoded dots, lower", pre + key + "/%2e%2e/%2e%2e/monitors", pre + "<redacted>"},
		{"encoded dots, upper", pre + key + "/%2E%2E/%2E%2E/monitors", pre + "<redacted>"},
		{"encoded dots, mixed", pre + key + "/%2e./.%2E/monitors", pre + "<redacted>"},
		{"encoded slashes, lower", "/api/v1/telephony%2f" + key + "%2f..%2f..%2fmonitors", pre + "<redacted>"},
		{"encoded slashes, upper", "/api/v1/telephony%2F" + key + "%2F..%2F..%2Fmonitors", pre + "<redacted>"},
		{"encoded dots and slashes", pre + key + "%2f%2e%2e%2f%2e%2e%2fmonitors", pre + "<redacted>"},
		{"encoded letters in the prefix", "/api/v1/%74elephony/" + key + "/../../monitors", pre + "<redacted>"},
		{"trailing slash after the climb", pre + key + "/../../monitors/", pre + "<redacted>"},
		{"climb in from outside", "/api/v1/x/../telephony/" + key + "/../../monitors", pre + "<redacted>"},
		{"encoded climb in from outside", "/api/v1/x/%2e%2e/telephony/" + key + "/sms", pre + "<redacted>/sms"},
	} {
		buf.Reset()
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		u, err := url.ParseRequestURI(c.sent + "?d=" + key)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		r.URL = u
		h.ServeHTTP(httptest.NewRecorder(), r)
		var line map[string]any
		if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
			t.Fatalf("%s: log line: %v (%q)", c.name, err, buf.String())
		}
		if line["path"] != c.want {
			t.Errorf("%s: %s logged as %v, want %s", c.name, c.sent, line["path"], c.want)
		}
		if strings.Contains(buf.String(), key) {
			t.Errorf("%s: the key is in the log line: %s", c.name, buf.String())
		}
	}
}

// A path that never touches the prefix, as sent or cleaned, is logged unchanged — also when it
// carries dot segments or encoded characters.
func TestAccessLogNonTelephonyPathsAreUnchanged(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	for _, p := range []string{"/api/v1/monitors", "/api/v1/x/../monitors", "/api/v1/telephonyx/abc", "/api/v1/settings/telephony"} {
		buf.Reset()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.URL = &url.URL{Path: p}
		h.ServeHTTP(httptest.NewRecorder(), r)
		var line map[string]any
		if err := json.Unmarshal(buf.Bytes(), &line); err != nil || line["path"] != p {
			t.Errorf("%s logged as %v (%v)", p, line["path"], err)
		}
	}
}
