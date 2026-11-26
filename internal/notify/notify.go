// Package notify delivers monitor up/down transition notifications to a
// monitor's linked channels (webhook, Slack, Telegram, email). Deliver reports an
// error if any channel fails so the transactional outbox can retry the event.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/smtp"
	"strings"
	"time"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/mailer"
	"github.com/teamlead-com/cerbix/internal/prober"
)

// telegramAPI is the Telegram Bot API base; a var so tests can point it at a stub.
var telegramAPI = "https://api.telegram.org"

// sendMailFunc is the SMTP sender (a var so tests can capture messages without a
// real mail server).
// Timeout-bounded so a dead SMTP endpoint fails fast instead of hanging the
// single outbox worker (which would freeze the whole alert pipeline). Stdlib
// smtp.SendMail has no dial timeout; mailer.SendMailTimeout adds one.
var sendMailFunc = mailer.SendMailContext

// Store is the persistence surface the dispatcher needs.
type Store interface {
	ListEnabledChannelsForMonitor(ctx context.Context, monitorID string) ([]domain.NotificationChannel, error)
	ListEnabledChannelsByProject(ctx context.Context, projectID string) ([]domain.NotificationChannel, error)
	EnabledChannelsByIDs(ctx context.Context, ids []string) ([]domain.NotificationChannel, error)
}

// Dispatcher delivers a monitor transition to the monitor's channels.
type Dispatcher struct {
	store   *dispatchStore // the Store, read without phone channels by the text paths (phone.go)
	client  *http.Client
	timeout time.Duration
}

// New builds a dispatcher. A nil client gets a default with a short timeout.
func New(store Store, client *http.Client) *Dispatcher {
	if client == nil {
		// The fallback refuses redirects exactly as the guard's client does (sec-hardening-3 S17),
		// so a caller that passes nil never gets a laxer client than production.
		client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: prober.RefuseRedirects}
	}
	return &Dispatcher{store: &dispatchStore{Store: store}, client: client, timeout: 10 * time.Second}
}

// Deliver sends the transition to every enabled channel linked to the monitor.
// It returns a joined error if any channel fails (or channels can't be listed) so
// the outbox retries the whole event; nil means every channel was delivered. A
// monitor with no channels is a successful no-op.
//
// recovery is the event's snapshot of a confirmed down→up (FR-043 §4.6), nil for every other
// transition and for every event enqueued before the upgrade. A run of more than one success adds its
// sentence to the text on every channel; the webhook's keys and the email Subject do not change, which
// is why a recovery keeps coming through here and never through DeliverText.
func (d *Dispatcher) Deliver(ctx context.Context, monitor domain.Monitor, up bool, recovery *domain.RecoverySnapshot) error {
	channels, err := d.store.ListEnabledChannelsForMonitor(ctx, monitor.ID)
	if err != nil {
		return fmt.Errorf("notify: list channels for %s: %w", monitor.ID, err)
	}
	var errs []error
	rec := domain.DeliveryRecorderFrom(ctx)
	for _, ch := range channels {
		if rec != nil && rec.Skip(domain.TargetChannel, ch.ID) {
			continue // FR-045: it accepted this event at an earlier attempt
		}
		err := d.sendTo(ctx, ch, func() error { return d.sendEmail(ctx, ch, monitor, up, recovery) },
			func() (string, []byte, string, error) { return render(ch, monitor, up, recovery) })
		tell(rec, ch, err)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sendTo sends to one channel: a mail channel through mail, any other through the request render
// builds. Its error names the channel, as the loops always did.
func (d *Dispatcher) sendTo(ctx context.Context, ch domain.NotificationChannel, mail func() error,
	render func() (string, []byte, string, error)) error {
	if ch.Type == domain.ChannelEmail {
		if err := mail(); err != nil {
			return fmt.Errorf("channel %s: %w", ch.ID, err)
		}
		return nil
	}
	target, body, contentType, err := render()
	if err != nil {
		return fmt.Errorf("channel %s render: %w", ch.ID, err)
	}
	if err := d.post(ctx, ch, target, contentType, body); err != nil {
		return fmt.Errorf("channel %s: %w", ch.ID, err)
	}
	return nil
}

// tell reports a channel's outcome to the attempt's recorder (FR-045 §4.3), when the context carries
// one: accepted — a completed SMTP send, a status below 300 — or failed, a render error included. A
// mail channel is one target, told once for its whole recipient list.
func tell(rec domain.DeliveryRecorder, ch domain.NotificationChannel, err error) {
	switch {
	case rec == nil:
	case err != nil:
		rec.Failed(domain.TargetChannel)
	default:
		rec.Accepted(domain.TargetChannel, ch.ID)
	}
}

// DeliverText sends an arbitrary text message (e.g. an SLO burn-rate alert) to
// every enabled channel linked to the monitor, with the same per-channel error
// aggregation as Deliver so the outbox can retry the whole event.
func (d *Dispatcher) DeliverText(ctx context.Context, monitor domain.Monitor, text string) error {
	channels, err := d.store.ListEnabledChannelsForMonitor(ctx, monitor.ID)
	if err != nil {
		return fmt.Errorf("notify: list channels for %s: %w", monitor.ID, err)
	}
	var errs []error
	rec := domain.DeliveryRecorderFrom(ctx)
	for _, ch := range channels {
		if rec != nil && rec.Skip(domain.TargetChannel, ch.ID) {
			continue // FR-045: it accepted this event at an earlier attempt
		}
		err := d.sendTo(ctx, ch, func() error { return d.sendMail(ctx, ch, text) },
			func() (string, []byte, string, error) { return renderText(ch, monitor, text) })
		tell(rec, ch, err)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DeliverProjectText sends a free-text message (e.g. a weekly SLA report) to every
// enabled channel in the project, aggregating per-channel errors for outbox retry.
func (d *Dispatcher) DeliverProjectText(ctx context.Context, projectID, text string) error {
	channels, err := d.store.ListEnabledChannelsByProject(ctx, projectID)
	if err != nil {
		return fmt.Errorf("notify: list channels for project %s: %w", projectID, err)
	}
	var errs []error
	rec := domain.DeliveryRecorderFrom(ctx)
	for _, ch := range channels {
		if rec != nil && rec.Skip(domain.TargetChannel, ch.ID) {
			continue // FR-045: it accepted this event at an earlier attempt
		}
		err := d.sendTo(ctx, ch, func() error { return d.sendMail(ctx, ch, text) },
			func() (string, []byte, string, error) { return renderProjectText(ch, projectID, text) })
		tell(rec, ch, err)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DeliverChannels sends a free-text message (an on-call escalation step) to a specific
// set of enabled channels (resolved by the scheduler at fire time), with the same
// per-channel error aggregation as the other Deliver methods for outbox retry.
func (d *Dispatcher) DeliverChannels(ctx context.Context, channelIDs []string, text string) error {
	_, err := d.DeliverChannelsReporting(ctx, channelIDs, text)
	return err
}

// DeliverChannelsReporting is DeliverChannels plus what it reached.
func (d *Dispatcher) DeliverChannelsReporting(
	ctx context.Context, channelIDs []string, text string,
) (domain.ChannelDelivery, error) {
	out := domain.ChannelDelivery{Requested: len(channelIDs)}
	channels, err := d.store.EnabledChannelsByIDs(ctx, channelIDs)
	if err != nil {
		return out, fmt.Errorf("notify: channels by ids: %w", err)
	}
	out.Resolved = len(channels)
	var errs []error
	rec := domain.DeliveryRecorderFrom(ctx)
	for _, ch := range channels {
		if rec != nil && rec.Skip(domain.TargetChannel, ch.ID) {
			out.Delivered++ // FR-045 D6: it received this announcement at an earlier attempt
			continue
		}
		err := d.sendTo(ctx, ch, func() error { return d.sendMail(ctx, ch, text) },
			func() (string, []byte, string, error) { return renderAlertText(ch, text) })
		tell(rec, ch, err)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out.Delivered++
	}
	if rec != nil {
		recordedNotRead(rec, channelIDs, channels, &out)
	}
	return out, errors.Join(errs...)
}

// recordedNotRead is FR-045 D6 for the requested ids the read did not return — a channel disabled or
// deleted since it accepted this announcement at an earlier attempt: each distinct one that has a
// record is counted resolved and delivered, so the counts are those of one clean attempt. It asks
// the bare question, which moves no counter and writes no line.
func recordedNotRead(rec domain.DeliveryRecorder, requested []string, read []domain.NotificationChannel, out *domain.ChannelDelivery) {
	seen := make(map[string]bool, len(requested)+len(read))
	for _, ch := range read {
		seen[ch.ID] = true
	}
	for _, id := range requested {
		if seen[id] {
			continue
		}
		seen[id] = true
		if rec.HasRecord(domain.TargetChannel, id) {
			out.Resolved++
			out.Delivered++
		}
	}
}

// renderAlertText produces the (url, body, content-type) for a context-free alert
// text (e.g. an escalation step) delivered to a specific channel.
func renderAlertText(ch domain.NotificationChannel, text string) (string, []byte, string, error) {
	text = boundText(ch.Type, text) // FR-044 D5
	switch ch.Type {
	case domain.ChannelWebhook:
		body, err := json.Marshal(map[string]any{"event": "escalation", "text": text})
		return ch.Config["url"], body, "application/json", err
	case domain.ChannelSlack:
		body, err := json.Marshal(map[string]string{"text": text})
		return ch.Config["url"], body, "application/json", err
	case domain.ChannelTelegram:
		target := fmt.Sprintf("%s/bot%s/sendMessage", telegramAPI, ch.Config["bot_token"])
		body, err := json.Marshal(map[string]string{"chat_id": ch.Config["chat_id"], "text": text})
		return target, body, "application/json", err
	default:
		return "", nil, "", fmt.Errorf("notify: unknown channel type %q", ch.Type)
	}
}

// sendEmail delivers a monitor transition email via SMTP. The Subject is today's transition line and
// stays so; the recovery sentence goes into the body only (FR-043 §4.6).
func (d *Dispatcher) sendEmail(
	ctx context.Context, ch domain.NotificationChannel, monitor domain.Monitor, up bool, recovery *domain.RecoverySnapshot,
) error {
	return d.sendMailParts(ctx, ch, Message(monitor, up), transitionText(monitor, up, recovery))
}

// sendMail delivers a plain-text email (subject == body == text) via SMTP.
func (d *Dispatcher) sendMail(ctx context.Context, ch domain.NotificationChannel, text string) error {
	return d.sendMailParts(ctx, ch, text, text)
}

// sendMailParts delivers a plain-text email whose subject text and body differ.
func (d *Dispatcher) sendMailParts(ctx context.Context, ch domain.NotificationChannel, subject, text string) error {
	host := ch.Config["smtp_host"]
	port := ch.Config["smtp_port"]
	if port == "" {
		port = "587"
	}
	// Trimmed, as the `to` elements always were and as the write surface judged it, so write and send
	// give one answer for the same value (sec-hardening-3 §4.2).
	from := strings.TrimSpace(ch.Config["from"])
	var to []string
	for _, addr := range strings.Split(ch.Config["to"], ",") {
		if a := strings.TrimSpace(addr); a != "" {
			to = append(to, a)
		}
	}
	if len(to) == 0 {
		return fmt.Errorf("no recipients")
	}
	var auth smtp.Auth
	if user := ch.Config["smtp_username"]; user != "" {
		auth = smtp.PlainAuth("", user, ch.Config["smtp_password"], host)
	}
	// One builder for every mail (sec-hardening-3 T-3, S18): the subject is the alert's first line,
	// encoded; the body is the whole alert text; a refused address ends the delivery before any
	// SMTP session, naming the field and its position.
	msg, err := mailer.BuildMessage(from, to, subject, text)
	if err != nil {
		return err
	}
	if err := sendMailFunc(ctx, host+":"+port, auth, from, to, msg); err != nil {
		return fmt.Errorf("smtp: %w", err)
	}
	return nil
}

func (d *Dispatcher) post(ctx context.Context, _ domain.NotificationChannel, target, contentType string, body []byte) error {
	reqCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return ErrInvalidURL // never the parse error: it quotes the URL (sec-hardening-3 T-4)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := d.client.Do(req)
	if err != nil {
		return DeliveryFailure(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("non-2xx status %d", resp.StatusCode)
	}
	return nil
}

// Message returns the human-readable transition text. The monitor's name is cleaned to one line and
// cut to alerttext.NameMax characters (FR-044 D4): a stored name has no length a text can rely on.
func Message(monitor domain.Monitor, up bool) string {
	name := alerttext.Name(monitor.Name, alerttext.NameMax)
	if up {
		return fmt.Sprintf("🟢 %s recovered — it is back UP.", name)
	}
	return fmt.Sprintf("🔴 %s is DOWN.", name)
}

// boundText is the belt of FR-044 D5: a finished text, over the limit of the channel type that carries
// it, loses its tail and ends in "…" — Telegram at 4,096 UTF-16 code units, Slack and a webhook's `text`
// at 4,000 characters. Every chat and webhook text passes it in the four render functions below, a
// phone fallback's message included, which is bounded as one text: its reason lines open it, so a cut
// takes the end of the event's text and never a reason.
func boundText(t domain.ChannelType, text string) string {
	switch t {
	case domain.ChannelTelegram:
		return alerttext.BoundUTF16(text, alerttext.TelegramMaxUTF16)
	case domain.ChannelSlack:
		return alerttext.BoundChars(text, alerttext.SlackMaxChars)
	case domain.ChannelWebhook:
		return alerttext.BoundChars(text, alerttext.WebhookTextMaxChars)
	}
	return text
}

// transitionText is the notification text of a transition: Message, plus — for a confirmed recovery
// run of more than one success — ONE space and the snapshot's sentence (FR-043 §4.6). The sentence is
// rendered by domain.RecoverySnapshot.Sentence, the same call the auto-incident's resolving update
// makes, so the two read the same character for character (I14). Without a snapshot, or after a run
// of one, it is Message exactly (I1).
func transitionText(monitor domain.Monitor, up bool, recovery *domain.RecoverySnapshot) string {
	text := Message(monitor, up)
	if !up {
		return text // a snapshot belongs to a recovery only; a DOWN text is never extended
	}
	if s := recovery.Sentence(); s != "" {
		text += " " + s
	}
	return text
}

// render produces the (url, body, content-type) for a monitor transition.
func render(ch domain.NotificationChannel, monitor domain.Monitor, up bool, recovery *domain.RecoverySnapshot) (string, []byte, string, error) {
	return renderTransition(ch, monitor, up, transitionText(monitor, up, recovery))
}

// renderTransition is render with the text given: a phone channel's fallback (FR-041c §6.3) keeps the
// transition's body and puts its reason lines inside `text` only.
func renderTransition(ch domain.NotificationChannel, monitor domain.Monitor, up bool, text string) (string, []byte, string, error) {
	text = boundText(ch.Type, text) // FR-044 D5
	switch ch.Type {
	case domain.ChannelWebhook:
		body, err := json.Marshal(map[string]any{
			"event":      "monitor.transition",
			"monitor_id": monitor.ID,
			"monitor":    monitor.Name, // the stored name: a machine-readable value is never changed (FR-044 D4)
			"project_id": monitor.ProjectID,
			"up":         up,
			"text":       text,
		})
		return ch.Config["url"], body, "application/json", err
	case domain.ChannelSlack:
		body, err := json.Marshal(map[string]string{"text": text})
		return ch.Config["url"], body, "application/json", err
	case domain.ChannelTelegram:
		target := fmt.Sprintf("%s/bot%s/sendMessage", telegramAPI, ch.Config["bot_token"])
		body, err := json.Marshal(map[string]string{"chat_id": ch.Config["chat_id"], "text": text})
		return target, body, "application/json", err
	default:
		return "", nil, "", fmt.Errorf("notify: unknown channel type %q", ch.Type)
	}
}

// renderText produces the (url, body, content-type) for a free-text alert
// (e.g. an SLO burn-rate alert) that carries no up/down transition.
func renderText(ch domain.NotificationChannel, monitor domain.Monitor, text string) (string, []byte, string, error) {
	text = boundText(ch.Type, text) // FR-044 D5
	switch ch.Type {
	case domain.ChannelWebhook:
		body, err := json.Marshal(map[string]any{
			"event":      "monitor.alert",
			"monitor_id": monitor.ID,
			"monitor":    monitor.Name, // the stored name, as in renderTransition (FR-044 D4)
			"project_id": monitor.ProjectID,
			"text":       text,
		})
		return ch.Config["url"], body, "application/json", err
	case domain.ChannelSlack:
		body, err := json.Marshal(map[string]string{"text": text})
		return ch.Config["url"], body, "application/json", err
	case domain.ChannelTelegram:
		target := fmt.Sprintf("%s/bot%s/sendMessage", telegramAPI, ch.Config["bot_token"])
		body, err := json.Marshal(map[string]string{"chat_id": ch.Config["chat_id"], "text": text})
		return target, body, "application/json", err
	default:
		return "", nil, "", fmt.Errorf("notify: unknown channel type %q", ch.Type)
	}
}

// renderProjectText produces the (url, body, content-type) for a project-level
// free-text message (e.g. an SLA report) that has no monitor context.
func renderProjectText(ch domain.NotificationChannel, projectID, text string) (string, []byte, string, error) {
	text = boundText(ch.Type, text) // FR-044 D5
	switch ch.Type {
	case domain.ChannelWebhook:
		body, err := json.Marshal(map[string]any{
			"event":      "sla.report",
			"project_id": projectID,
			"text":       text,
		})
		return ch.Config["url"], body, "application/json", err
	case domain.ChannelSlack:
		body, err := json.Marshal(map[string]string{"text": text})
		return ch.Config["url"], body, "application/json", err
	case domain.ChannelTelegram:
		target := fmt.Sprintf("%s/bot%s/sendMessage", telegramAPI, ch.Config["bot_token"])
		body, err := json.Marshal(map[string]string{"chat_id": ch.Config["chat_id"], "text": text})
		return target, body, "application/json", err
	default:
		return "", nil, "", fmt.Errorf("notify: unknown channel type %q", ch.Type)
	}
}
