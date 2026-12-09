package outbox

// FR-048's rig (docs/specs/func-incident-order-per-target.md §6): the REAL worker on the REAL store
// (newPhoneDB: a database of its own, in whichever storage mode the test database runs), the REAL
// incident fan-out with webhook.Dispatcher and subscribe.Notifier, an httptest receiver for the
// webhooks and a recording mailer for the subscribers. Every receiver records what it was sent and in
// what order — the incident's `seq` of each request and of each mail — so order is read at the edge,
// never inferred from a fake deliverer. The metrics are the real registry, scraped.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/incidentfanout"
	"github.com/teamlead-com/cerbix/internal/metrics"
	"github.com/teamlead-com/cerbix/internal/subscribe"
	"github.com/teamlead-com/cerbix/internal/webhook"
)

// fr048Got is one send a receiver saw: the event's seq and whether the receiver accepted it.
type fr048Got struct {
	seq      int64
	accepted bool
}

// fr048Receivers is the edge: one httptest server whose path is the webhook's name, and the
// subscribe.Sender. Both refuse the targets they are told to.
type fr048Receivers struct {
	srv    *httptest.Server
	mu     sync.Mutex
	got    map[string][]fr048Got // webhook name or address → sends in arrival order
	refuse map[string]bool
}

var fr048SeqInBody = regexp.MustCompile(`fr048-seq-(\d+)`)

func newFR048Receivers(t *testing.T) *fr048Receivers {
	r := &fr048Receivers{got: map[string][]fr048Got{}, refuse: map[string]bool{}}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body struct {
			Seq int64 `json:"seq"`
		}
		_ = json.Unmarshal(raw, &body)
		name := strings.TrimPrefix(req.URL.Path, "/")
		ok := r.note(name, body.Seq)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// note records one send to name and answers whether it was accepted.
func (r *fr048Receivers) note(name string, seq int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ok := !r.refuse[name]
	r.got[name] = append(r.got[name], fr048Got{seq: seq, accepted: ok})
	return ok
}

// Send is subscribe.Sender: the seq is the update body's marker every event of the rig carries.
func (r *fr048Receivers) Send(to, _, body string) error {
	var seq int64
	if m := fr048SeqInBody.FindStringSubmatch(body); m != nil {
		seq, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if !r.note(to, seq) {
		return fmt.Errorf("smtp: 550 mailbox unavailable") // names no address
	}
	return nil
}

func (r *fr048Receivers) BaseURL() string { return "https://status.example.test" }

func (r *fr048Receivers) setRefuse(name string, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refuse[name] = on
}

// sent is every seq name was sent, in order, accepted or not.
func (r *fr048Receivers) sent(name string) []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []int64
	for _, g := range r.got[name] {
		out = append(out, g.seq)
	}
	return out
}

// accepted is every seq name accepted, in order.
func (r *fr048Receivers) accepted(name string) []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []int64
	for _, g := range r.got[name] {
		if g.accepted {
			out = append(out, g.seq)
		}
	}
	return out
}

// inOrder fails the test when any receiver was sent an event before it accepted every earlier one of
// the incident (D4: dispatch order per target): each send of seq s needs an accepted send of every
// seq below s, among the seqs the test enqueued, before it.
func (r *fr048Receivers) inOrder(t *testing.T, seqs ...int64) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, gots := range r.got {
		acc := map[int64]bool{}
		for _, g := range gots {
			for _, earlier := range seqs {
				if earlier < g.seq && !acc[earlier] {
					t.Fatalf("%s was sent seq %d before it accepted seq %d: %v — an ending before its beginning (D1)", name, g.seq, earlier, gots)
				}
			}
			if g.accepted {
				acc[g.seq] = true
			}
		}
	}
}

// fr048Rig is one database, one project, its webhooks and subscribers, and a worker.
type fr048Rig struct {
	t        *testing.T
	p        *phoneDB
	rx       *fr048Receivers
	reg      *metrics.Registry
	logs     *lockedBuffer
	logger   *slog.Logger
	orgID    string
	pageID   string
	hookIDs  map[string]string // name → id
	hookName map[string]string // id → name
	incident string
	n        int // subscribers created, for unique tokens
}

func newFR048Rig(t *testing.T) *fr048Rig {
	t.Helper()
	p := newPhoneDB(t)
	proj, err := p.st.GetProject(p.ctx, p.project)
	if err != nil {
		t.Fatal(err)
	}
	r := &fr048Rig{t: t, p: p, rx: newFR048Receivers(t), reg: metrics.New(buildinfo.Info{}, "all"), logs: &lockedBuffer{},
		orgID: proj.OrgID, hookIDs: map[string]string{}, hookName: map[string]string{},
		incident: "00000000-0000-0000-0000-0000000f0481"}
	r.logger = slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	page, err := p.st.CreateStatusPage(p.ctx, domain.StatusPage{OrgID: proj.OrgID, ProjectID: p.project, Slug: "fr048",
		Title: "Status", Visibility: domain.VisibilityPublic}, fixtureAuditActor)
	if err != nil {
		t.Fatal(err)
	}
	r.pageID = page.ID
	p.w = r.worker(p.st, p.st)
	return r
}

// worker is a worker over st, its subscriber list read through subs — a second process when called
// again.
func (r *fr048Rig) worker(st Store, subs subscribe.Store) *Worker {
	fan := incidentfanout.New(webhook.New(r.p.st, nil), subscribe.New(subs, r.rx), r.logger)
	return New(st, fan, r.p.d, r.reg, r.logger)
}

// webhook creates an enabled webhook posting to /<name>: the project's, or the organisation's.
func (r *fr048Rig) webhook(name string, orgWide bool) string {
	r.t.Helper()
	h := domain.Webhook{OrgID: r.orgID, ProjectID: r.p.project, URL: r.rx.srv.URL + "/" + name, Secret: "secret-" + name, Enabled: true}
	if orgWide {
		h.ProjectID = ""
	}
	created, err := r.p.st.CreateWebhook(r.p.ctx, h, fixtureAuditActor)
	if err != nil {
		r.t.Fatal(err)
	}
	r.hookIDs[name], r.hookName[created.ID] = created.ID, name
	return created.ID
}

// subscriber creates a confirmed subscriber of the project's status page.
func (r *fr048Rig) subscriber(addr string) {
	r.t.Helper()
	r.n++
	token := fmt.Sprintf("fr048-confirm-%d", r.n)
	if _, err := r.p.st.CreateSubscriber(r.p.ctx, domain.Subscriber{StatusPageID: r.pageID, Email: addr, ConfirmToken: token}); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.p.st.ConfirmSubscriber(r.p.ctx, token); err != nil {
		r.t.Fatal(err)
	}
}

// event is an incident event of the rig's incident; its update body carries the seq for the mailer.
func (r *fr048Rig) event(typ string, seq int64, rise *domain.ImpactRaise) domain.IncidentEvent {
	status := domain.IncidentInvestigating
	if typ == domain.EventIncidentResolved {
		status = domain.IncidentResolved
	}
	return domain.IncidentEvent{Type: typ, Seq: seq, ImpactRaised: rise,
		Incident: domain.Incident{ID: r.incident, ProjectID: r.p.project, Title: "Payments API is degraded", Status: status,
			Impact: domain.ImpactMajor, Source: domain.SourceManual},
		Update: &domain.IncidentUpdate{IncidentID: r.incident, Status: status, Body: fmt.Sprintf("fr048-seq-%d", seq)}}
}

// enqueue writes the event as the producers do — due at once — and returns its id.
func (r *fr048Rig) enqueue(ev domain.IncidentEvent) string {
	r.t.Helper()
	return r.p.enqueue(domain.TopicIncidentEvent, ev, 0)
}

// attempt runs one drain of the rig's worker on what is due now.
func (r *fr048Rig) attempt() {
	r.t.Helper()
	r.p.w.drain(r.p.ctx)
}

// due makes the event due now (its backoff, or its held wait, run out).
func (r *fr048Rig) due(id string) {
	r.t.Helper()
	r.p.exec(`UPDATE outbox_events SET next_attempt_at = now() WHERE id = $1 AND status IN ('pending', 'pending_fenced')`, id)
}

// kill makes the event's next failed attempt its tenth.
func (r *fr048Rig) kill(id string) {
	r.t.Helper()
	r.p.exec(`UPDATE outbox_events SET attempts = $2 - 1 WHERE id = $1`, id, maxAttempts)
}

// fr048Row is an outbox row as the tests read it.
type fr048Row struct {
	status   string
	attempts int
	noToken  bool
	lastErr  string
	dueNow   bool    // next_attempt_at <= now()
	waitSecs float64 // next_attempt_at - now(), seconds
}

func (r *fr048Rig) row(id string) fr048Row {
	r.t.Helper()
	var w fr048Row
	if err := r.p.conn.QueryRow(r.p.ctx, `SELECT status, attempts, claim_token IS NULL, last_error, next_attempt_at <= now(),
		       EXTRACT(EPOCH FROM next_attempt_at - now())::float8
		  FROM outbox_events WHERE id = $1`, id).Scan(&w.status, &w.attempts, &w.noToken, &w.lastErr, &w.dueNow, &w.waitSecs); err != nil {
		r.t.Fatal(err)
	}
	return w
}

func (w fr048Row) pending() bool { return w.status == "pending" || w.status == "pending_fenced" }

// heldSentence and deadSentence are D5's last_error, exactly.
func heldSentence(n int, id string, seq int64) string {
	return fmt.Sprintf("held: targets waiting: %d; earliest event holding them: %s (seq %d)", n, id, seq)
}

func deadSentence(n int, id string, seq int64) string {
	return fmt.Sprintf("held: targets waiting: %d; dead event holding them: %s (seq %d) — replay it", n, id, seq)
}

// scrape returns the value of one sample line of the registry's scrape ("name{labels}" exactly).
func (r *fr048Rig) scrape(series string) int {
	r.t.Helper()
	var out bytes.Buffer
	r.reg.WritePrometheus(&out)
	for _, line := range strings.Split(out.String(), "\n") {
		if v, ok := strings.CutPrefix(line, series+" "); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				r.t.Fatalf("%s: %v", line, err)
			}
			return n
		}
	}
	r.t.Fatalf("no series %s in the scrape", series)
	return 0
}

// logLines returns the decoded log lines whose msg is msg.
func (r *fr048Rig) logLines(msg string) []map[string]any {
	r.t.Helper()
	var out []map[string]any
	for _, l := range r.logs.lines(msg) {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			r.t.Fatalf("log line %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

// deadView is the event's row in the dead-letter list.
func (r *fr048Rig) deadView(id string) domain.OutboxEventView {
	r.t.Helper()
	dead, err := r.p.st.ListDeadOutbox(r.p.ctx, 100)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, v := range dead {
		if v.ID == id {
			return v
		}
	}
	r.t.Fatalf("%s is not in the dead-letter list", id)
	return domain.OutboxEventView{}
}

func (r *fr048Rig) deadCount() int {
	r.t.Helper()
	var n int
	if err := r.p.conn.QueryRow(r.p.ctx, `SELECT count(*) FROM outbox_events WHERE status = 'dead'`).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func seqs(s ...int64) []int64 { return s }

func sameSeqs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// fr048Ctx is a context for a store call made by the test itself.
func (r *fr048Rig) ctx() context.Context { return r.p.ctx }
