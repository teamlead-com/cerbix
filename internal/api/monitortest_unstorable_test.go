package api_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// recordingProbe is a check executor that keeps every monitor it is handed.
type recordingProbe struct {
	mu   sync.Mutex
	seen []domain.Monitor
}

func (p *recordingProbe) RunTest(_ context.Context, m domain.Monitor) (domain.Heartbeat, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = append(p.seen, m)
	return domain.Heartbeat{Up: true}, nil
}

func (p *recordingProbe) runs() []domain.Monitor {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]domain.Monitor(nil), p.seen...)
}

// POST …/monitors/test writes nothing, but every text of its spec reaches the check executor — the
// target, the method, the region, a condition, a config key and value — or the database (a pull
// region's queued test, a secret named by a reference). A text with a NUL character is refused with
// the shared 400 before the executor is handed anything, as a monitor's create refuses it (iter-0232
// round 6, the reviewer's clarification; round 5's default 10 had left this route out). A JSON body
// cannot carry bytes that are not UTF-8: encoding/json reads each as U+FFFD, valid text, which is
// what reaches the executor.
func TestATestSpecTextThatCannotBeStoredIsRefusedBeforeTheExecutor(t *testing.T) {
	const path = "/api/v1/projects/p1/monitors/test"
	const nul = "a text value contains a NUL character or is not valid UTF-8"
	for _, tc := range []struct{ field, body string }{
		{"type", `{"type":"http\u0000","target":"https://x"}`},
		{"target", `{"type":"http","target":"https://x/\u0000"}`},
		{"method", `{"type":"http","target":"https://x","method":"GET\u0000"}`},
		{"region", `{"type":"http","target":"https://x","region":"core\u0000"}`},
		{"conditions[]", `{"type":"http","target":"https://x","conditions":["[BODY] == a\u0000b"]}`},
		{"a config value", `{"type":"http","target":"https://x","config":{"keyword":"a\u0000b"}}`},
		{"a config key", `{"type":"http","target":"https://x","config":{"key\u0000word":"a"}}`},
	} {
		probe := &recordingProbe{}
		h := api.New(seededStore(), slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithTester(probe).Router()
		rec := do(h, o1Admin, http.MethodPost, path, tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), nul) {
			t.Errorf("a NUL in %s = %d %s, want 400 %q", tc.field, rec.Code, strings.TrimSpace(rec.Body.String()), nul)
		}
		if n := len(probe.runs()); n != 0 {
			t.Errorf("a NUL in %s reached the check executor (%d run(s)): a text that cannot be stored is refused before it", tc.field, n)
		}
	}

	// Bytes that are not UTF-8 arrive as U+FFFD: the spec is valid text, and is tested.
	probe := &recordingProbe{}
	h := api.New(seededStore(), slog.New(slog.NewTextHandler(io.Discard, nil)), 8).WithTester(probe).Router()
	rec := do(h, o1Admin, http.MethodPost, path, "{\"type\":\"http\",\"target\":\"https://x\",\"config\":{\"keyword\":\"a\xffb\"}}")
	if rec.Code != http.StatusOK {
		t.Fatalf("a spec with a byte that is not UTF-8 = %d %s, want 200: the decoder reads it as U+FFFD", rec.Code, rec.Body.String())
	}
	if runs := probe.runs(); len(runs) != 1 || runs[0].Config["keyword"] != "a�b" {
		t.Fatalf("the executor was handed %+v, want one run with keyword \"a\\uFFFDb\"", runs)
	}
}
