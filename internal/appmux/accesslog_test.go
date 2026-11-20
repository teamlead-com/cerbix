package appmux

// Revision 14, second pass P2 (FR-041b §5.1): the access log writes no telephony route key for ANY
// spelling of a path. The server is the production one — httpsrv's outer ServeMux in front of the
// AccessLog middleware in front of the application mux — listening on a real socket, and each request
// is a raw request line written to a TCP connection, so no client normalises, decodes or rejects the
// path before the server sees it.

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/httpsrv"
	"github.com/teamlead-com/cerbix/internal/logging"
	"github.com/teamlead-com/cerbix/internal/metrics"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestAccessLogWritesNoTelephonyKeyForAnySpellingThroughTheServer(t *testing.T) {
	s := newStack(t)
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	srv := httpsrv.New(config.ServerConfig{Listen: addr, HealthzPath: "/healthz", ReadyzPath: "/readyz", MetricsPath: "/metrics"},
		metrics.New(buildinfo.Current(), "all"), logging.AccessLog(logger, s.h))
	go func() { _ = srv.ListenAndServe() }()
	t.Cleanup(func() { _ = srv.Shutdown(s.ctx) })
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			_ = c.Close()
			break
		}
		if i > 100 {
			t.Fatalf("server did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	const pre = "/api/v1/telephony/"
	key := "Rk" + strings.Repeat("a1B2", 5)
	targets := []string{
		pre + key + "/sms",
		pre + key + "/../../monitors",
		pre + key + "/../../../../etc/passwd",
		pre + key + "/sms/../../monitors",
		pre + "./" + key + "/./../../x",
		pre + "/" + key + "//../../monitors",
		pre + key + "/%2e%2e/%2e%2e/monitors",
		pre + key + "/%2E%2E/%2E%2E/monitors",
		pre + key + "/%2e./.%2E/monitors",
		"/api/v1/telephony%2f" + key + "%2f..%2f..%2fmonitors",
		"/api/v1/telephony%2F" + key + "%2F..%2F..%2Fmonitors",
		pre + key + "%2f%2e%2e%2f%2e%2e%2fmonitors",
		"/api/v1/%74elephony/" + key + "/../../monitors",
		pre + key + "/../../monitors/",
		"/api/v1/x/../telephony/" + key + "/../../monitors",
		"/api/v1/x/%2e%2e/telephony/" + key + "/sms",
		"/api//v1/telephony/" + key + "/sms",
		"//api/v1/telephony/" + key + "/status",
		pre + key + "/../../monitors?d=" + key,
	}
	send := func(method, target string) {
		t.Helper()
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(c, method+" "+target+" HTTP/1.1\r\nHost: cerbix.example.com\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		// No wait for the request's line: the outer ServeMux answers an unclean path with a redirect of
		// its own before the middleware runs (CONNECT is never cleaned), so a line is not guaranteed, and
		// the Shutdown below waits for every handler still running before the log is read.
	}
	for _, target := range targets {
		for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodConnect} {
			send(method, target)
		}
	}
	// CONNECT in its authority form carries no path at all; its line must hold no key either.
	send(http.MethodConnect, key+".example.com:443")

	// Shutdown returns once every active connection's handler has returned, so every request's
	// completion line — written by AccessLog after its handler — is in the buffer before it is read.
	stop, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(stop); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	got := logs.String()
	if strings.Contains(got, key) {
		t.Fatalf("the route key is in the access log:\n%s", got)
	}
	if !strings.Contains(got, "http_request") {
		t.Fatal("no request reached the access log: the test observes nothing")
	}
}
