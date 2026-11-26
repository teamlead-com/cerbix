package outbox

// FR-044 I4 (docs/specs/func-alert-text-bounds.md §1, D4, D5), through the worker: a monitor named with
// 5,000 emoji has a Telegram and a Slack channel whose providers refuse an over-long text. One event is
// claimed once, each provider gets ONE request and accepts it, and the event is marked delivered — it
// is not failed, so it is not rescheduled and no channel receives the alert a second time.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/notify"
)

// fr044Providers stands in for Telegram (refuses a text over 4,096 UTF-16 code units, "message is too
// long") and Slack (refused here over 4,000 characters), counting what each accepted and refused.
type fr044Providers struct {
	mu                       sync.Mutex
	tgAccepted, tgRefused    int
	slackAccepted, slackRefd int
}

func (p *fr044Providers) RoundTrip(r *http.Request) (*http.Response, error) {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	text := body["text"]
	p.mu.Lock()
	defer p.mu.Unlock()
	refuse := false
	switch r.URL.Host {
	case "api.telegram.org":
		refuse = len(utf16.Encode([]rune(text))) > 4096 || text == ""
		if refuse {
			p.tgRefused++
		} else {
			p.tgAccepted++
		}
	default:
		refuse = utf8.RuneCountInString(text) > 4000 || text == ""
		if refuse {
			p.slackRefd++
		} else {
			p.slackAccepted++
		}
	}
	status, answer := http.StatusOK, `{"ok":true}`
	if refuse {
		status, answer = http.StatusBadRequest, `{"ok":false,"description":"Bad Request: message is too long"}`
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader([]byte(answer))), Header: http.Header{}}, nil
}

func TestFR044I4WorkerDeliversOnceAndDoesNotRetry(t *testing.T) {
	name := strings.Repeat("😀", 5000)
	monitor := domain.Monitor{ID: "m1", ProjectID: "p1", Name: name, Status: domain.StatusDown}
	burn, err := json.Marshal(domain.SLOBurnAlert{MonitorID: "m1", WindowSeconds: 3600, ShortWindowSeconds: 300,
		Objective: 99.9, BurnRate: 14.4, Threshold: 14.4, Firing: true, Severity: domain.BurnSeverityPage})
	if err != nil {
		t.Fatal(err)
	}
	step, err := json.Marshal(domain.EscalationStepAlert{IncidentID: "i1", MonitorID: "m1", MonitorName: name,
		SubjectName: name, Step: 0, ChannelIDs: []string{"tg", "sl"}})
	if err != nil {
		t.Fatal(err)
	}
	events := map[string]domain.OutboxEvent{
		"monitor_transition": {ID: "e1", Topic: domain.TopicMonitorTransition, Payload: transition(t, "m1", domain.StatusUp, domain.StatusDown), Attempts: 1},
		"slo_burn_alert":     {ID: "e1", Topic: domain.TopicSLOBurnAlert, Payload: burn, Attempts: 1},
		"escalation_step":    {ID: "e1", Topic: domain.TopicEscalationStep, Payload: step, Attempts: 1},
	}
	for topic, ev := range events {
		t.Run(topic, func(t *testing.T) {
			providers := &fr044Providers{}
			channels := channelStore{channels: []domain.NotificationChannel{
				{ID: "tg", Type: domain.ChannelTelegram, Enabled: true, ProjectID: "p1", Config: map[string]string{"bot_token": "BOT", "chat_id": "42"}},
				{ID: "sl", Type: domain.ChannelSlack, Enabled: true, ProjectID: "p1", Config: map[string]string{"url": "https://hooks.slack.test/services/x"}},
			}}
			fs := &fakeStore{monitors: map[string]domain.Monitor{"m1": monitor}, pending: []domain.OutboxEvent{ev}}
			w := New(fs, nil, notify.New(channels, &http.Client{Transport: providers}), &fakeMetrics{},
				slog.New(slog.NewTextHandler(io.Discard, nil)))
			w.drain(context.Background())
			// A second pass finds nothing due: the event was settled, not put back for a retry.
			w.drain(context.Background())

			if len(fs.delivered) != 1 || fs.delivered[0] != "e1" || len(fs.failed) != 0 || len(fs.released) != 0 || len(fs.pending) != 0 {
				t.Errorf("delivered=%v failed=%v (reasons %q) released=%v pending=%d; want e1 delivered on its first attempt, never failed or rescheduled",
					fs.delivered, fs.failed, fs.failReasons, fs.released, len(fs.pending))
			}
			if providers.tgAccepted != 1 || providers.tgRefused != 0 || providers.slackAccepted != 1 || providers.slackRefd != 0 {
				t.Errorf("Telegram accepted %d / refused %d, Slack accepted %d / refused %d; want exactly one accepted request each",
					providers.tgAccepted, providers.tgRefused, providers.slackAccepted, providers.slackRefd)
			}
		})
	}
}
