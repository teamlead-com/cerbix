package logging

import (
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// statusRecorder captures the status code and body size a handler writes.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

// Flush keeps SSE and other streaming handlers working through the wrapper.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// AccessLog logs every completed request as `http_request`: API and auth
// traffic at INFO, the SPA/static catch-all at DEBUG (visible with
// log.level: debug). The SSE stream is skipped — its requests live for hours
// and a completion line would only mark disconnects.
func AccessLog(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events" {
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w}
		start := time.Now()
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		ip := r.RemoteAddr
		if host, _, err := net.SplitHostPort(ip); err == nil {
			ip = host
		}
		level := slog.LevelDebug
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/auth/") {
			level = slog.LevelInfo
		}
		logger.Log(r.Context(), level, "http_request",
			"method", r.Method,
			"path", logPath(r.URL),
			"status", rec.status,
			"bytes", rec.bytes,
			"dur_ms", time.Since(start).Milliseconds(),
			"ip", ip,
		)
	})
}

// telephonyPrefix is the telephony router's (FR-041b §5.1): the segment after it is a route key, which
// selects a provider configuration and is never written to a log line.
const telephonyPrefix = "/api/v1/telephony/"

// telephonyEndings are the endings of the inbound router's three routes (handlers_telephony_inbound.go);
// they are the only part of a telephony path an access-log line keeps.
var telephonyEndings = []string{"/sms", "/voice/gather", "/status"}

// logPath is the path as the access log writes it. Under the telephony prefix everything but a KNOWN
// ending is replaced by <redacted>, whatever the shape of the path (an empty segment, extra slashes,
// no suffix, an unknown suffix): a path whose ending is not known logs the prefix and the placeholder
// only, so a route key can never reach a log line.
//
// The prefix is judged on the DECODED path (u.Path: percent-encoded dots, slashes and letters are
// already resolved, so %2e%2e, %2E%2E and %2f spell what they mean) in two ways, and either redacts:
// as cleaned (repeated slashes collapsed, dot segments resolved — the application's ServeMux
// redirects an unclean spelling to that form, and the line it logs for the redirect carries the
// spelling as sent), and as sent, segment by segment, so a path that reaches the prefix and then
// climbs out of it through ".." (or reaches it from outside and climbs on) never keeps the key.
// The ending that survives is the cleaned path's, when that lies under the prefix. Any other path is
// logged as sent.
func logPath(u *url.URL) string {
	p := u.Path
	clean := path.Clean("/" + p)
	if clean != strings.TrimSuffix(telephonyPrefix, "/") && !strings.HasPrefix(clean, telephonyPrefix) {
		if !passesThroughTelephonyPrefix(p) {
			return p
		}
		return telephonyPrefix + "<redacted>"
	}
	rest := strings.TrimPrefix(clean, telephonyPrefix)
	for _, e := range telephonyEndings {
		if strings.HasSuffix(rest, e) {
			return telephonyPrefix + "<redacted>" + e
		}
	}
	return telephonyPrefix + "<redacted>"
}

// passesThroughTelephonyPrefix reports whether walking the path's segments from the root ever stands
// under /api/v1/telephony/ with anything (even an empty or ".." segment) left to read.
func passesThroughTelephonyPrefix(p string) bool {
	var stack []string
	segs := strings.Split(p, "/")
	for _, seg := range segs {
		if len(stack) >= 3 && stack[0] == "api" && stack[1] == "v1" && stack[2] == "telephony" {
			return true // a further segment follows: under the prefix
		}
		switch seg {
		case "", ".":
		case "..":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		default:
			stack = append(stack, seg)
		}
	}
	return false
}
