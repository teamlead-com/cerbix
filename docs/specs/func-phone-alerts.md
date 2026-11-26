# func-phone-alerts — an alert that reaches a person: SMS and voice calls (FR-041 / NFR-034)

> **STATUS: revision 15 — APPROVED by the owner on 2026-11-23. FR-041a is implemented in
> [iter-0216](../iterations/iter-0216.md) / [D-0283](../decisions.md), FR-041b in
> [iter-0218](../iterations/iter-0218.md) / [D-0284](../decisions.md), FR-041c in
> [iter-0219](../iterations/iter-0219.md) / [D-0285](../decisions.md).** Revision 15 answers
> what drawing the mock of FR-041c found unsaid or said twice (§14, "Mock of FR-041c"; the mock
> itself was approved by the owner on 2026-11-23). Six answers are the owner's and change what
> the product does: the instance's switch is the master switch of every project's telephony
> (§6.5, D31 rule 1); a delivery the provider refused, or whose outcome is unknown, goes to the
> fallback channel too (§6.3, D31 rule 3); one fallback message per event and fallback channel
> (§6.3); a channel that is a fallback is not deleted (§6.3); the fallback's line does not say
> whose quiet hours are in force (§6.3); and who sets the quotas (§6.1). P19 is narrowed to the
> payload of an incident event's webhook.
>
> Revision 14 (2026-11-20, approved by the owner) answered
> the second pass of the external code review of the backend of FR-041b (CHANGES REQUIRED, P0 0 /
> P1 2 / P2 1 — dispositions in §14). One finding needed the text to change: a monitor that
> fails again while the incident of its earlier outage is still open. D32 now attaches a DOWN
> row at reservation only to the incident of **its own outage**, by the monitor's sequence, and
> an open incident that goes on covering a new outage takes that outage's number. This amends
> D32 of §3, with the owner's approval; no other decision of §3 changed. Correcting the code
settled one more rule with the owner (§5.2, §14): an acknowledgement from a phone closes the
code it was made through, and a snooze closes none.
>
> Revision 13 (2026-11-19, approved by the owner) answered
> the external code review of the backend of FR-041b (CHANGES REQUIRED, P0 0 / P1 3 / P2 3 / P3 1
> — dispositions in §14). Four things needed the text to say something it did not: what
> `duration_s` reads for a call nobody answered, a late retry of a settled incident, no code for
> an incident already acknowledged, and which outage an unattached code belongs to — by the
> monitor's sequence, replacing revision 12's time bound. No decision of §3 changed.
>
> Revision 12 (2026-11-19, approved by the owner) answered
> what writing the backend of FR-041b left open (§14, "Backend of FR-041b"): four replies without
> a decision, which codes the end of an outage closes, how late a second call may be placed, and a
> bare `ACK` from a person holding several codes of one incident. No decision of §3 changed.
>
> Revision 11 (2026-11-19, approved by the owner) answered
> the five questions planning the backend of FR-041b raised (§14, "Backend plan of FR-041b"): a
> call carries no ACK code, what the inbound state is before any provider is chosen, the replies
> the text had left unworded, the spoken sentence of an escalation step, and when a second call is
> scheduled at all. No decision of §3 changed.
>
> Revision 10 (2026-11-19, approved by the owner) added
> what drawing the mock of FR-041b showed the specification lacks (§14, "Mock of FR-041b"): which
> of the three inbound URLs an admin pastes into the provider's console, what the settings and the
> two delivery reads return for the inbound state, the provider's status, the retry, the open code
> and the snooze, who gets no reply at all, and three changes the owner made to what was drawn.
> The mock `docs/design/mock-phone-alerts-b.html` is approved with those changes. No decision of
> §3 changed.
>
> Revision 9 (2026-11-18, approved by the owner) added one thing the
> owner asked for (§14, "Verification by a call"): a verification code can be **spoken by a call**
> instead of sent by SMS, so that a number in a country the provider does not deliver SMS to can
> still be verified and rung. Nothing else changed.
>
> Revision 8 (2026-11-18, approved by the owner) answers the external code review of that
> backend (CHANGES REQUIRED, P0 0 / P1 3 / P2 9 / P3 4 — dispositions in §14). Three of its
> findings need the specification to say something it did not: a `voice` channel is not a route
> while Twilio's `from` is a Messaging Service SID (D31), the hourly limit on verification codes is
> counted on the person who sends them, and the test SMS reports the class of a transport failure.
> The rest are corrections of the code against the text as it stood.
>
> Revision 7 (2026-11-18, approved by the owner) added what planning the SPA of FR-041a showed
> the built API lacks to draw the approved mock (§14, "SPA plan of FR-041a"): the recipient's name
> and `only_route_for` on a channel, the subject, service state, escalation step and recipient's
> name on a delivery, which storm limit refused it, the instance's voice language on
> `GET /api/v1/me`, and a way to send a new code to a stored number. It also records what the
> delivery record does **not** hold, so the SPA does not claim it. No decision changed.
>
> Revision 6 (2026-11-17, approved by the owner) added
> what drawing the mock of FR-041a showed the API lacks (§14, "Mock of FR-041a"): a flag that the
> at-rest key is configured, an explicit way to remove stored gateway headers, a confirmed save
> when telephony settings would leave services without a route, `telephony_enabled` on
> `GET /api/v1/me`, when the Phone panel is shown, and the return address through SSO login.
> Nothing else changed; the mock `docs/design/mock-phone-alerts-a.html` is approved. The approval
> covers the author's calls as well (D12, D14–D16, D18–D21, D31–D36, the snooze model). Implementation
> follows FR-042 and starts with the mock of FR-041a. The confirming review pass
> (2026-11-17, at `23184bf`) is APPROVED with no findings (§14). Revision 5 (2026-11-17) answers the third external
> review, of revision 4 (CHANGES REQUIRED, P0 0 / P1 3 / P2 4 / P3 1 — dispositions in §14). No
> decision changed; the
> corrections are local: D32 no longer reads a payload field that is never set and closes the race
> with a lock; a phone channel kept a route by its fallback is described the same way everywhere;
> a collision of `incidents.ref` is left to the retries that already exist (§8).
>
> Revision 4 (2026-11-17) answered the second external review, of revision 3 (CHANGES REQUIRED,
> P0 0 / P1 10 / P2 6 / P3 2). No owner decision changed. What changed in substance then: whether telephony is in effect for a project
> is now part of what makes a phone channel a route, and telephony settings live in the database
> only (D31, D36); the cost of D31 is restated — it can be a whole outage, not a first alert; a
> monitor's delivery is attached to its incident when the incident opens, and a recovery no longer
> assumes the reconciler ran first (D32); a `sending` row met by an early retry, the storm guard's
> count and the `repeat_last` formula are closed (D33, §6.2, §5.3); the keyed hash is specified
> against `internal/secret` as it is (D35).
>
> Revision 3 (2026-11-16) answered the first external review of revision 2 (CHANGES REQUIRED,
> P0 4 / P1 14 / P2 6 / P3 2) and recorded the owner's decisions of 2026-11-16 (D13, D17 and
> D22–D30). What changed in substance then:
> phone events are no longer written to the incident timeline, which is public (D22, §5.5); a phone
> channel that cannot deliver no longer counts as a route, and a delivery nobody received neither
> credits coverage nor loops (D31, §4.6); a monitor's incident is no longer raced (D32); a delivery
> is reserved before the provider is called (D33); the Twilio protocol, the inbound responses and
> their correlation are specified (§5.1); snooze has a model that survives replacement and
> `repeat_last` (§5.3); quotas are atomic and the storm guard moved to FR-041a (D26, §6); numbers
> are stored as ciphertext plus a keyed hash and shown masked to everyone (D35); the schema, the
> route table and the test matrix are complete (§8, §9, §11).
>
> Revision 1 went through a builder check against the code (2026-11-13): seven planning questions
> and five code contradictions, folded into revision 2 as D15–D21, §4.5, §5.1, §5.3, §7 and
> P15–P18. Written 2026-11-13 from the owner's answers to twelve design questions (recorded in §3
> as OWNER decisions). Decisions the author took without an owner answer are marked **AUTHOR'S
> CALL**; they were open to change at review and are approved with this revision. The SPA surfaces in §9 need an approved mock before any frontend code (CLAUDE.md,
> spec-before-code).
>
> Invariants are numbered **within this document** (P1, P2, …), so they never collide with FR-021's
> or FR-023's numbering.

## 1. Why

cerbix can decide precisely WHEN a person must act — a confirmed DOWN, a burning budget, an escalation
step on a service's own incident (FR-023) — and then delivers that decision only to email, a webhook,
Slack or Telegram (`internal/domain/notification.go`, four `ChannelType`s). None of those wakes anyone
at 03:00. The escalation ladder is therefore only as loud as the quietest channel on its last rung:
the product's most carefully specified paging logic ends in a chat message.

What is missing is the **last mile**: a channel that rings a phone, and a way for the person who
answered to stop the ladder without opening a laptop.

## 2. Requirements

- **FR-041**: A notification can be delivered as an **SMS** or a **voice call** to a **verified** phone
  number, through an operator-configured telephony provider; a person reached that way can
  **acknowledge** or **snooze** the incident from the phone; phone delivery is **bounded** in cost and
  volume and never drops an alert silently.
  - **FR-041a** — the two channel types, verified numbers, the provider abstraction, instance
    settings, the delivery record, the incident short reference, and the **storm guard** (D26).
  - **FR-041b** — inbound endpoints; acknowledgement and snooze by SMS reply and by keypress; voice
    retry on no answer.
  - **FR-041c** — monthly quotas, fallback channel, per-person quiet hours, per-project provider
    override.
- **NFR-034**: Every existing channel, every existing suppression rule and every existing escalation
  ladder behaves **identically** before and after FR-041 for a project that has no phone channel,
  proven by regression (P14 states exactly what is compared); telephony credentials and phone
  numbers are secrets-grade data (never in an API response in full, never in a log line, never in a
  dispatch carrier); the inbound endpoints accept **only** provider-signed requests.

Each lettered part is its own iteration (OWNER, Q12), in the order a → b → c, all three **after**
FR-042 ([`func-incident-impact.md`](func-incident-impact.md)) — OWNER, 2026-11-13, option A. Each
ships alone and is useful alone: after (a) the phone rings, carries a link, and cannot be made to
ring sixty times an hour; after (b) it can stop the ladder; after (c) it has a budget, a fallback
and a night. FR-041a is large — migrations, two providers, settings, verification, the short
reference, the delivery path and five SPA surfaces (§9, items 1–5) — and the builder may split it
into a backend iteration and an SPA iteration.

## 3. The decisions

### Owner decisions (answers of 2026-11-13)

**D1 — the audience is any operator of a cerbix instance, not a single hosted deployment. OWNER (Q1).**
Each instance connects its own provider account. cerbix ships no telephony account, no shared sender
number and no billing.

**D2 — phone is a CHANNEL TYPE, usable everywhere a channel is. OWNER (Q2).**
`sms` and `voice` are new `ChannelType`s. A monitor can link them, a service alert can route to them,
an escalation step can target them, an on-call schedule can rotate them. The routing, suppression
and escalation code delivers to a channel, as today; what it must learn is narrow and listed in D31
(a phone channel that cannot deliver is not a route).

**D3 — one provider interface; Twilio first, plus a generic HTTP SMS gateway. OWNER (Q3).**
`internal/telephony` defines a `Provider` with `SendSMS`, `PlaceCall`, and (FR-041b) `VerifyInbound`.
Two implementations ship:
- `twilio` — SMS and voice (TTS via TwiML `<Say>`), inbound replies, keypress, status callbacks. The
  exact protocol is §5.1.
- `generic_http` — **SMS only**: an operator-defined request (method `POST` or `PUT`, URL, headers,
  a body with the placeholders `{{to}}`, `{{from}}`, `{{text}}`) for regional SMS gateways. It
  cannot place calls and cannot receive replies; a `voice` channel cannot be created while the
  **effective** provider of its project is `generic_http` (400 with that reason), and FR-041b reply
  features report themselves unavailable rather than broken. Placeholder encoding is fixed by the
  body's content type (§4.4) — never raw concatenation.

A provider **cannot place calls** in two cases, and every rule below that names "`voice` under
`generic_http`" means both: the provider is `generic_http`, or it is `twilio` with a Messaging
Service SID as `from` — a Messaging Service sends messages only, so such a call is refused before
any request. The reason is the same, `voice_unsupported_by_provider`, in the channel's creation
and enabling, in `deliverable`, in the route predicates (D31), in the 409 of §4.1 and at send. It
is one condition held in the database beside `telephony_provider`, not a test repeated in each
place.

Further providers are added by implementing the interface; none is promised here.

**D4 — no country is privileged. OWNER (Q4, no constraint given).** Numbers are stored and validated
as E.164. Whether a destination is reachable is the provider's answer — cerbix keeps no country
allow-list of its own. What is kept of that answer is its **code**, not its text (D34).

**D5 — acknowledgement by reply and by keypress is in scope, and off until a public URL exists.
OWNER (Q5).** Every phone message carries a link to the incident when one exists. Reply-to-ack
(`ACK <code>`) and press-1-to-ack additionally need the provider to reach cerbix, so they activate
only when the telephony settings hold a `public_base_url` AND the provider supports inbound. When
they are inactive, the message **does not mention them** (P9: a message never instructs an action
that cannot work).

**D6 — snooze is in scope. OWNER (Q6).** `SNOOZE <code> <minutes>` (SMS) or keypress 2 (voice,
fixed 30 minutes) defers the incident's escalation ladder; it does not acknowledge. §5.3 gives the exact
semantics.

**D7 — the number belongs to a USER, verified by code; a shared number lives on the channel and is
verified too. OWNER (Q7).** See D12 for how this meets the on-call model.

**D8 — per-person quiet hours. OWNER (Q8).** In FR-041c. §6.4.

**D9 — voice speaks a TTS message; one retry on no answer. OWNER (Q9).** Language is an instance
setting (default `en-US`) with a per-user override. The retry is placed 120 s after a `no-answer`,
`busy` or `failed` status callback, once per delivery, and is independent of the next ladder step.
The retry needs status callbacks, so it is FR-041b, not FR-041a.

**D10 — limits with fallback, never a silent drop. OWNER (Q10).** §6. The storm guard is in
FR-041a (D26); monthly quotas and the fallback channel in FR-041c.

**D11 — provider credentials live in instance settings, encrypted, with a per-project override.
OWNER (Q11).** Instance settings in FR-041a; the per-project override in FR-041c. Encryption: D29.

### Owner decisions (2026-11-16, on the first external review)

**D13 — acknowledgement by phone is attributed, so only USER-BOUND deliveries can acknowledge or
snooze. OWNER (2026-11-16; proposed by the author, supported by the review).** `acknowledged_by` is
a user id and incident writes are audited by principal (FR-026). A shared `number`-mode phone is
passed from shift to shift and names nobody: it gets the incident link but **no ACK code**, and its
replies are ignored (with a metric). Mapping such a phone to a user in the channel config was
considered and refused — it would write one person's name over whoever held the phone. A reply from
a `user`-mode delivery acts as that user, through the principal door of the store (§5.2), and only
if that user **still** holds the permission the HTTP endpoint requires on that project at reply
time.

**D17 — what breaks quiet hours. OWNER (2026-11-16).** During a user's quiet hours a `user`-mode
phone channel delivers an alert only when one of these holds; everything else goes to the fallback
channel (§6.3, §6.4):

1. the alert belongs to an **open** incident whose impact is `critical`
   ([`func-incident-impact.md`](func-incident-impact.md): declared by the service, only rises, no
   person edits it);
2. the alert is an **escalation step**, whatever the incident's impact — a ladder is the owner's
   statement "if nobody answered, wake the next person", and a ladder that stops at the bedroom
   door is not one;
3. the alert is a service alert for state `unknown`, and the service's mapping frozen on the
   incident grades `down` as `critical` (D23).

For a monitor's DOWN the impact is the project's `default_incident_impact` when the monitor has
`auto_incident` on (FR-042: a monitor's incident opens with it and never rises), read directly —
not from the incident row, which may not exist yet (D32). A monitor without `auto_incident` has no
incident and never breaks quiet hours.

Never breaking quiet hours: a recovery message (a good-news SMS does not wake anyone, even for an
incident that was `critical`), and an SLO burn alert (D24).

**D22 — phone events are not written to the incident timeline. OWNER (2026-11-16, review P0-2).**
`incident_updates` is public: the status page and the incident history serve every update's body to
anonymous visitors, and `IncidentUpdate.PublicRedacted` (`internal/domain/incident.go`) strips the
author but keeps the text. Notes such as "acknowledged by phone", "snoozed" or "not phoned: quota
exceeded" would publish who is on call, whose quiet hours are in force and that a quota ran out.
They are recorded instead in `phone_deliveries` and `phone_actions` (§8) and shown to operators on
the incident page as a **Phone** panel (§5.5, §9), behind `project:read`. A visibility flag on
`incident_updates` was considered and refused: it would touch the public page, the feeds, webhooks
and subscriber mail to keep three kinds of note out of them.

**D23 — the night call for `unknown` follows the service's own grade for `down`. OWNER
(2026-11-16; proposed by the review).** FR-042 opens an incident for state `unknown` with impact
`none` by default, so rule 1 of D17 would never ring for a service that set `page_on_unknown`. The
two options of revision 2 were both refused: "use an escalation policy" hides a switch the operator
already flipped behind a second one, and "a paged `unknown` always breaks through" would wake a
person for lost visibility of a service whose full outage is graded `major` and would not. The
rule: a paged `unknown` breaks quiet hours exactly when that service grades `down` as `critical` —
read from the mapping frozen on the incident (`impact_basis.mapping.down`, FR-042 D8). The public
impact stays `none`; there is no new setting; losing sight of a service never rings louder than
the service going down.

**D24 — an SLO burn alert does not break quiet hours. OWNER (2026-11-16, review P1-13).** Neither
the monitor burn alert (`slo_burn_alert`) nor a service alert with signal `burn` opens an incident
or starts a ladder, so neither rule 1 nor rule 2 of D17 can apply to it. That is accepted, not
patched: during quiet hours a burn alert goes to the fallback channel. A fast burn that matters is
normally an outage, and the outage opens its own incident.

**D25 — SMS encoding is an instance setting. OWNER (2026-11-16, review §13 Q3).**
`sms_encoding: transliterate | unicode`, default `transliterate`. Revision 2 dropped every
character outside GSM-7, which turns a monitor named in Cyrillic, Greek, Arabic or CJK into empty
brackets. `transliterate` converts names to ASCII and keeps the message in GSM-7; `unicode` sends
names as written, in UCS-2, at 70 characters a segment — and the segments are counted as they are
(§4.4, §6.1). The message frame is ASCII in both.

**D26 — the storm guard is part of FR-041a. OWNER (2026-11-16, review §19).** Between FR-041a and
FR-041c an instance would otherwise place paid calls with no limit; a flapping monitor without a
ladder could ring one phone all night. §6.2. In FR-041a a storm-limited delivery has no fallback
channel to go to (that is FR-041c): it is recorded and counted, and nothing else.

**D27 — mixed versions and rollback: a barrier and a runbook, no mechanism. OWNER (2026-11-16,
review P1-14).** A process that predates FR-041 and delivers the outbox does not know the channel
types `sms` and `voice`: its dispatcher fails the whole event, so the event's other channels are
re-delivered on every outbox retry and the event is finally dead-lettered. The harm is duplicate
messages, not lost ones. So:

- a phone channel cannot be **created** while telephony is not enabled for its project (the
  instance settings in FR-041a; the project's effective settings once FR-041c adds the override);
- the runbook and the CHANGELOG upgrade note say: enable telephony only after every role that
  delivers the outbox (`all`, `api`, `scheduler`) runs this release; before rolling back, disable
  the phone channels. The same note covers snooze: an older scheduler leader ignores it and fires
  the deferred steps at once;
- what must not depend on that discipline is made safe in the schema: `incidents.ref` has a
  database DEFAULT, so an older binary's `INSERT INTO incidents` keeps working from the moment the
  migration runs (§8).

**D28 — who may create a phone channel. OWNER (2026-11-16, review P1-6).**

| Caller | `user` mode | `number` mode |
| --- | --- | --- |
| project editor (`project:write`), signed in | only with `recipient_user_id` = themselves | no |
| project admin (`project:manage`), org admin, global admin | any eligible recipient (§4.3) | yes |
| API token | no — a token is not a person and has no number | yes, with `project:manage` |
| project viewer | no (the existing rule for every channel) | no |

Update and delete follow the same table, judged against the channel **as stored** and as patched: an
editor cannot retarget someone else's channel to themselves or theirs to someone else.

**D29 — telephony needs the at-rest key. OWNER (2026-11-16; author's proposal).** cerbix starts
without `security.encryption_key` when `secrets.enabled` is false, and the legacy settings path
then stores secrets as plaintext (`internal/secret/secret.go`). Telephony does not follow it:
enabling telephony, storing a provider credential or storing a phone number is refused with a clear
error while no key is configured. Provider credentials, user numbers and channel numbers are all
encrypted (D35), and `cerbix reencrypt` (`internal/cli/reencrypt.go`,
`internal/store/reencrypt.go`) covers them.

**D30 — manual and Alertmanager incidents do not phone. OWNER (2026-11-16; author's proposal,
correcting revision 2).** Revision 2 said the Alertmanager receiver's incidents "page by phone like
any other incident". They page nothing today: such an incident is created through the principal
door with no monitor or service anchor, enqueues only `incident_event` (webhooks and subscriber
mail), and the escalation queries select `source = 'auto'` (`internal/store/escalation.go`). FR-041
does not change that.

### Author's calls (approved with revision 5)

**D12 — a user's phone reaches an on-call schedule through a USER-BOUND CHANNEL. AUTHOR'S CALL.**
`OnCallSchedule.Participants` are **channel ids**, and overrides name a `channel_id`
(`internal/domain/escalation.go`, `oncall_overrides`). Schedules rotate channels, not users. Rather
than teach schedules about users (a model change across schedules, overrides, tenancy checks and the
SPA), a phone channel has one of two **recipient modes**:
- `user` — the channel holds `recipient_user_id`; the number is resolved **at send time** from that
  user's verified number. Alice's phone is the channel "SMS — Alice"; the schedule rotates it like
  any other.
- `number` — the channel holds an E.164 number (a shared duty phone, a NOC line), verified before
  the channel can be enabled.

Resolving at send time means a user who changes or loses a number never leaves a stale copy inside
channels. A `user` channel whose user has no verified number, or is no longer an eligible recipient
of the channel's project (§4.3), is **not a route** (D31) — it never falls back to an old number.

**D14 — the provider HTTP calls go through the notification egress guard. AUTHOR'S CALL.**
Same `notification_egress` policy as webhook/Slack/Telegram (`internal/cli/cli.go`, egress client).
`generic_http` is an operator-chosen URL and gets exactly the webhook treatment, including the
redirect refusal sec-hardening-3 added to delivery (`prober.RefuseRedirects`): a 3xx from a gateway
is a configuration answer, recorded as `provider_rejected` and not retried. The full classification
of provider answers is in §4.5.

**D15 — phone delivery runs where the outbox runs: every role with `coreDelivery` (`all`, `api` AND
`scheduler`, `internal/cli/cli.go` `servicesForRole`). AUTHOR'S CALL.** All three load the telephony
settings and credentials. No prober involvement, no dispatch carrier: telephony credentials never
leave core (consistent with the two-keyring rule — a prober never holds a notification credential).
The inbound endpoints are served by the roles that serve the API (`all`, `api`). So in a distributed
topology the process that places a call and the process that receives its callback differ; §5.1
correlates them through a row committed **before** the call (D33), never through memory.

**D16 — no new outbox topic and no outbox payload change; phone gets its own delivery method.
AUTHOR'S CALL (revised after the builder check and the review).** Suppression (silence,
maintenance, dependency `DownAncestors`, escalation flat-down) is decided per topic before channel
fan-out and applies unchanged. But `notify` today receives only a pre-rendered string (`Deliver`,
`DeliverText`, `DeliverProjectText`, `DeliverChannels`, `DeliverChannelsReporting` in
`internal/notify/notify.go`), and a phone message needs facts that string does not carry. So:
- The text paths **skip** `sms`/`voice` channels; they keep delivering every other channel exactly
  as today (P14).
- The outbox worker, for the alerts phone receives (D18), builds a structured `PhoneAlert` — kind,
  subject name, project, the monitor or service it is about, the incident when one is known, the
  outbox event id — and calls a new `DeliverPhone(ctx, channelIDs, PhoneAlert)
  (domain.ChannelDelivery, error)` on the `NotifyDeliverer` interface. Where the counts are
  consumed — today the service-alert path only (`deliverServiceAlert`,
  `internal/outbox/outbox.go`) — `Resolved` and `Delivered` of the two calls are **added**, and
  `Requested` is **not**: both calls are handed the same recipient snapshot and
  `DeliverChannelsReporting` already sets `Requested` to its length (`internal/notify/notify.go`).
  Adding it twice would make `Requested - Resolved` positive on every service alert with a phone
  recipient and raise `service_alert_recipient_missing` for recipients that are all there. D31
  says what the counts mean.
- Outbox rows and payloads are unchanged; the interface grows, so every fake that implements it or
  the store interfaces breaks compilation by design (CLAUDE.md): the fakeStores of
  `internal/outbox`, `internal/api` and `internal/scheduler`, and those of `internal/notify` and
  `internal/settings`.

Only the voice retry (FR-041b) needs its own durable schedule, and it uses `phone_deliveries` (§8),
not the outbox.

**D18 — phone receives only alerts that ask a person to act. AUTHOR'S CALL (builder check Q2;
predicates made exact after the review).** "Usable everywhere a channel is" would otherwise include
the weekly SLA report and region-worker alerts (both fan out to every enabled project channel via
`DeliverProjectText`), DOWN reminders and burn CLEAR messages — a weekly phone call reading an SLA
report. The table is by outbox topic and the payload fields that split it; a row not listed here is
not phoned.

| Topic | Predicate | `sms` | `voice` |
| --- | --- | --- | --- |
| `monitor_transition` | not `Reminder`, current status `down` | yes | yes |
| `monitor_transition` | not `Reminder`, current status `up` (recovery) | yes | no |
| `monitor_transition` | `Reminder` (renotify) | no | no |
| `service_alert` | signal `health`, firing | yes | yes |
| `service_alert` | signal `health`, not firing, close reason `recovered` | yes | no |
| `service_alert` | signal `health`, not firing, any other close reason | no | no |
| `service_alert` | signal `burn`, firing | yes | yes |
| `service_alert` | signal `burn`, not firing (CLEAR) | no | no |
| `slo_burn_alert` | firing | yes | yes |
| `slo_burn_alert` | CLEAR | no | no |
| `escalation_step` | any step, including `repeat_last` | yes | yes |
| `sla_report`, `region_worker_alert`, `incident_event`, `subscriber_confirm`, every other topic | — | no | no |

A service alert that closes for a reason other than `recovered` — `visibility_lost`,
`entered_maintenance`, `ownership_disabled`, `policy_changed`, `burn_disabled`, `rule_removed`,
`service_deleted`, `undelivered` (`internal/domain/servicealert.go`) — did not recover, and an SMS
saying "RESOLVED" would be false. The text channels keep receiving those closes as today.

**D19 — one accepted provider call per (outbox event, channel), whatever the outbox retries.
AUTHOR'S CALL (builder check Q3; mechanism replaced after the review).** The outbox retries the
WHOLE event when any channel errors, re-delivering to every channel — harmless for Slack, a second
charge and a fresh ACK code for a phone. The mechanism is D33's reserved row: a retry finds the row
and does not call the provider again unless the row says the provider was never reached. A provider
**rejection** is final: it is recorded and returned to the outbox as success-for-retry-purposes,
and it is NOT counted as `Delivered` (D20). Three things return an error and let the outbox retry:
`provider_unreachable`, a failed fallback (§6.3), and a row still in `sending` that is too young to
be judged (D33). Such a retry re-delivers the event's text channels, as a failing webhook does
today.

**D20 — what counts as `Delivered` for service coverage. AUTHOR'S CALL (builder check Q7).**
`ChannelDelivery.Delivered > 0` credits service coverage and silences the members' own alerts
(D-0179). A phone delivery counts as delivered only when the provider accepted it, OR its fallback
channel (§6.3) accepted the redirected alert. Everything else is NOT delivered — so the members
keep paging on their own channels. The polarity is deliberate: when in doubt, page.

**D21 — incidents get a short reference for the phone. AUTHOR'S CALL (builder check, §4.4).** Incident
ids are UUIDs and the SPA route is `/incidents/:id`; a UUID link spends ~60 of 160 characters.
`incidents.ref` — 8 characters, Crockford base32, unique, generated by a database DEFAULT (D27)
that does not hand out a value already in use (§8), backfilled by the migration — plus an SPA route
`/i/:ref`. The route needs a server resolver, which
revision 2 did not have: `GET /api/v1/incidents/by-ref/{ref}` returns the incident's id, project
and organization under the same two-step as `getIncident` (invisible → 404, visible without
`project:read` → 403); the SPA switches its active organization and project to them and redirects
to `/incidents/:id`. An unauthenticated visitor gets the login page first, never an answer that
confirms existence, and lands on the link after signing in — **by SSO as well as by password**.
Today only the password path returns: `frontend/src/views/LoginView.vue` sends the browser to
`/auth/login?redirect=/` with the path fixed, although the server already accepts and sanitises
the parameter (`sanitizeRedirect`, `internal/auth/handlers.go`). FR-041a passes the requested
path there; without it the link in an SMS takes every SSO user to the home page. `ref` is **not** a field of `domain.Incident`: that struct is the `incident`
object of every webhook payload and of `outbox_events.payload`, and adding a field there would
change those bytes for every project (P14). It is returned by the authenticated incident detail and
list responses only, the way FR-042 returns `impact_basis`.

**D31 — a phone channel that cannot deliver is not a route; a delivery nobody received neither
credits nor loops. AUTHOR'S CALL (review P0-3).** Today a channel that exists and is enabled is a
route, and "resolved but not delivered with no error" cannot happen. Phone makes it happen, and two
pieces of code decide on it:

- `routablePredicate` and `resolveServiceRecipientsTx` (`internal/store/alertdelegation.go`,
  `internal/store/servicealerteval.go`) decide whether a service has anywhere to announce to. If
  the answer is yes, the service covers its members and their own DOWN alerts are held while the
  service confirms;
- the outbox worker condemns a service alert that resolved **no** channel
  (`MarkServiceAlertUndeliverable`), and the evaluator then **re-announces on every pass** while the
  service is still routable (D-0187).

So the rules are:

1. **Deliverable by configuration.** A phone channel counts as a route only when all of this
   holds:
   - it is enabled and its recipient exists: in `number` mode the number is verified; in `user`
     mode the recipient is a human user who is an eligible recipient of the project (§4.3) and has
     a verified number;
   - **telephony is in effect** for its project: the instance's telephony is enabled, the
     project's own block — when FR-041c gives it one — is enabled too, and for a `voice` channel
     the provider of the effective settings (the project's block when it has one, the instance's
     otherwise, §6.5) can place calls (D3: not `generic_http`, and not `twilio` with a
     Messaging Service SID as `from`). A channel that fails only this clause is still a
     route when (FR-041c) it names a live non-phone fallback channel — the fallback is where its
     alerts go (§6.3). A fallback is **live** when it exists, is enabled and is not a phone
     channel; nothing else is asked of it.

   All of it is in typed columns and in the database (§8, D36), so the predicates stay SQL. The
   rule is applied in three places and only to rows of type `sms` or `voice`: both SQL predicates;
   the resolution of an escalation step's channels; and `ChannelDelivery.Resolved` at send. A
   service whose only channel is an unverified phone — or any phone while telephony is switched
   off — is therefore *unroutable*, exactly as a service with no channel is: its onset is withheld,
   coverage is not armed, its members page for themselves on their own channels, and fixing the
   channel or switching telephony on produces the announcement.
2. **Not credited.** A phone delivery credits coverage only as D20 says.
3. **Not condemned either.** A channel that is a route but was not phoned — `storm_limited`,
   `quota_exceeded`, `quiet_hours_deferred`, `provider_rejected`, `outcome_unknown` — leaves the
   service alert *announced and uncredited*: no `MarkServiceAlertDelivered`, no
   `MarkServiceAlertUndeliverable`. Condemning it would make the evaluator re-announce on its next
   pass, fifteen seconds later, to the same channel with the same answer, all night — and §6.4
   refuses even one morning replay. The existing condition (`err == nil && res.Resolved == 0`)
   stays as it is and keeps meaning "there was nobody to tell"; rule 1 is what makes it true for
   phone. From FR-041c each of the five is handed to the channel's fallback (§6.3), and a fallback
   that accepts it makes the delivery `Delivered` (D20); without one the rule stands as written.

**A snapshot taken before a channel stopped being a route.** A service alert carries the recipients
resolved when it was enqueued. A phone channel in that snapshot which is no longer a route at send
is not counted in `Resolved`, and its row says why (`not_deliverable`, `telephony_disabled` or
`voice_unsupported_by_provider`, §4.5). `Resolved` follows **rule 1 and nothing else** — never the
row's reason: a channel that telephony being off would have disqualified, but that a live fallback
keeps a route (FR-041c), is counted in `Resolved`, carries one of the same two reasons, and is
`Delivered` when the fallback accepts it. Deciding `Resolved` from the reason would report such a
recipient as missing on every alert. If nothing else resolved, the existing condition condemns
the alert; the evaluator's next pass finds no route, withholds, and the members page for
themselves. There is no loop: an unroutable service is not re-announced.

**The cost, as it is.** While a service is healthy and routable it covers its members: a member's
own DOWN is dropped at delivery, in favour of the announcement the service is about to make
(`liveOnsetDeliveredSQL`). If that announcement then goes to a phone channel that is the service's
**only** route and is not phoned under rule 3, nobody has been told, and nothing is re-sent when
the obstacle goes away. What follows depends on what else is configured:

- a monitor's `renotify_seconds` is `0` by default (`internal/settings/service.go`), so there are no
  reminders unless the operator set them; with them, the reminders are delivered, because coverage
  was never credited;
- a service incident with an escalation ladder still fires its steps, and steps break quiet hours
  (D17);
- an SLO burn alert has no reminder and no ladder at all (`EvaluateBurnAlerts`,
  `internal/store/sla.go`).

So with a phone as the only route, no fallback, no reminders and no ladder, a storm-limited,
over-quota, rejected or quiet-hours-deferred announcement can mean **silence for the whole outage
or the whole burn episode**. Revision 3 said only the first alert was at stake; that was wrong.
What bounds it: in each of these cases the member's own page to the same phone would have been
refused for the same reason, so the loss is real only where the member links a different channel.
Telephony switched off and a voice channel under `generic_http` are no longer among these cases —
rule 1 makes them non-routes, and the members page from the start. The remedies are a fallback
channel (FR-041c), a second channel, `renotify_seconds`, or a ladder; the SPA warns where a phone
channel is a service's only route and has no fallback (§9).

**D32 — a monitor's incident is not raced. AUTHOR'S CALL (review P0-4).** `monitor_transition` is
enqueued in the transaction that records the result; the reconciler opens and resolves the
monitor's auto-incident **afterwards**, outside it, with a 250 ms retry (`internal/ingest`). The
outbox worker — possibly another process — can deliver before the incident exists. Nothing in the
phone path may depend on winning that race:

- **quiet hours** read the project's `default_incident_impact` for a monitor with `auto_incident`
  (D17), not the incident row;
- **the ACK code** is bound to the delivery, and the delivery to the monitor; the incident is
  resolved when the reply arrives — "the open auto-incident of that monitor" (§5.2) — not when the
  message is sent;
- **the link** needs the incident's `ref`. On a DOWN for a monitor with `auto_incident`, when no
  open auto-incident is found, the phone path waits for it up to 1 s (four tries, 250 ms apart,
  inside the delivery's time budget) and then sends **without** a link, recording `no_incident_ref`
  on the delivery row. The message is still sent; the code still works;
- **the row finds its incident either way**, and the two sides are serialised, because under READ
  COMMITTED neither can see the other's uncommitted work. Both take the same transaction-scoped
  lock for the monitor — an advisory lock keyed by the monitor id, not the monitor's row, which
  every check result updates:
  - the **reservation** of a monitor-DOWN delivery (D33) takes the lock, looks for the monitor's
    open auto-incident **of the row's own outage**, inserts the row with that `incident_id` or
    with NULL, and commits. The row also stores `monitor_seq`, the `Seq` its event carries; the
    incident is of the row's outage when its `incidents.monitor_seq` (§8) equals that number, or
    when it has none (opened before the column existed). Revision 14: before it, any open
    auto-incident of the monitor was taken, and a monitor that failed again while the incident
    of its earlier outage was still open — its resolve late, or failed — had the new outage's row
    attached to the old incident, to lose its code when that incident was resolved or to get
    none because it was acknowledged. The same holds where the link is looked for (above): an
    open incident of another outage is not the one to wait for or to link;
  - an incident the reservation found open may be resolved by the time its row lock is granted
    — the resolve was committing. It is judged as it is **then**: for a monitor-DOWN row a
    resolved incident is no incident, and the row is written unattached, with its code;
  - the transaction that **opens** a monitor's auto-incident — and only that one: not a manual
    incident, not an Alertmanager one, not a service's — takes the lock, inserts the incident,
    and sets `incident_id` on that monitor's rows that have none, are of the monitor-DOWN alert
    kind, and whose `monitor_seq` equals the monitor's current `state_sequence`;
  - when the opener finds the monitor's auto-incident **already open** and opens no second one —
    a monitor disabled and enabled again while failing, an earlier outage whose resolve never
    happened — that incident goes on covering the new outage: under the same lock its
    `monitor_seq` is raised to the monitor's current `state_sequence` and the rows of that
    number are attached as above. Without this the rows of such an outage would never find the
    one incident there is. That an out-of-order resolve can then close an incident over a
    monitor that is down is the reconciler's behaviour before this feature and is not changed.

  Whichever commits first, the other sees it. The sequence replaces a time bound: the opener is
  not told when the transition happened, and the result's own timestamp comes from the prober's
  clock, which may run ahead of the database's (`result.allowed_skew`). It also keeps out what
  must not be attached — a row of an earlier outage that never got an incident, and a burn alert
  of the same monitor, which has no incident and must not gain a voice retry (§5.4). The 1 s wait
  above is then only about the link. Without the attachment the row would stay out of the
  incident's Phone panel (P7), out of the voice retry, and its ACK code would not be closed with
  the incident (§5.2) — and would still be open when the monitor next went down;
- **a recovery is raced in the same way.** The UP event commits with the result; the reconciler
  resolves the incident afterwards, so the worker may see the incident still open. The link of a
  recovery SMS is the monitor's **open** auto-incident when there is one; otherwise its latest
  auto-incident, if that was resolved at or after the time the recovery event was enqueued;
  otherwise there is no link, and the row says `no_incident_ref` when the monitor has
  `auto_incident` on (without it, having no incident is the normal case and is not noted). The
  time is `outbox_events.created_at`, which the claim already reads (`ClaimDueOutbox`) and which is
  handed to the phone path beside the payload. It is **not** `MonitorTransition.At`: no writer of
  that payload sets the field, it is the zero time in every stored event, and starting to set it
  would change payload bytes for every project (P14). Revision 3 took "the most recently resolved
  auto-incident", which during the race is the previous outage's. The price of the rule: an
  auto-incident a person resolved by hand before the monitor recovered is not linked. A recovery
  carries no ACK code. (During an FR-043 recovery run the monitor stays `down` and no UP is
  enqueued, so the race exists only on the confirmed recovery.)

A service alert has no such race — the service incident opens in the evaluator's transaction, with
the alert.

**D33 — a delivery is reserved before the provider is called. AUTHOR'S CALL (review P1-2).** A row
is inserted into `phone_deliveries` with state `sending` — `INSERT … ON CONFLICT DO NOTHING` on
`(outbox_event_id, channel_id)` — and **committed** before any HTTP request; the provider's answer
then updates it. Consequences:

- a callback that arrives before the worker has stored the provider's reference still finds its
  row, because the callback URL carries the delivery id (§5.1);
- a process that dies after the provider accepted and before the update leaves a row in `sending`.
  A retry that finds such a row older than 60 s does **not** call again: it closes the row as
  `outcome_unknown` — not delivered (D20), visible (P7). One uncertain message is cheaper than a
  duplicate call at 03:00, and the members keep paging (D31);
- a retry that finds a `sending` row **younger** than 60 s does not call the provider either, and
  returns a retryable error for the event. The outbox's first two leases are 10 s and 20 s
  (`ClaimDueOutbox`, `internal/store/outbox.go`), so the retries after a crash arrive about 10 s
  and 30 s after the reservation — both too early to judge. Returning success there would mark the
  event delivered and leave the row in `sending` for ever; the error brings the attempt at about
  70 s, which closes it. The text channels of the event are re-delivered by those retries, as they
  are after any worker crash;
- the scheduler leader also closes `sending` rows older than 60 s as `outcome_unknown` in its
  periodic pass, for the rows no retry will come back to (a dead-lettered event, a voice retry of
  §5.4);
- a retry that finds a final row does nothing for that channel; one that finds
  `provider_unreachable` sets the same row back to `sending` — committed, `updated_at = now()`,
  `attempts` grown — and calls again;
- the 60 s are measured from `updated_at`, by the retry and by the leader's pass alike. Measured
  from `created_at`, a row on its fourth attempt is already 70 s old and the leader would close a
  call that is in flight. (The storm guard's hour and the quota's month read `created_at`.)
- the unique key is `(outbox_event_id, channel_id) WHERE outbox_event_id IS NOT NULL`. It needs no
  step or repeat ordinal — every ladder step and every `repeat_last` is its own outbox row
  (`AdvanceEscalations`) — and `outbox_event_id` is **not** a foreign key: delivered outbox rows are
  purged long before the 90 days a delivery row is kept;
- each provider request is bounded by what is left of the delivery's budget. The first outbox
  attempt has about 8 s (a 10 s lease less `leaseHeadroom`, `internal/outbox/outbox.go`), which a
  10 s HTTP timeout per channel would overrun on the second channel. A provider call gets at most
  5 s and never more than the remaining budget; phone channels of one event are called
  concurrently, at most four at a time; a channel not reached before the budget ends is
  `provider_unreachable`.

**D34 — of a provider's refusal, cerbix keeps the code, not the text. AUTHOR'S CALL (review
P1-10).** Revision 2 passed provider error text through "the existing failure-message redaction".
There is none for response bodies: `notify.DeliveryFailure` (`internal/notify/deliveryfailure.go`)
never reads a body — it replaces a transport error with a class so that no URL is quoted. Provider
error bodies routinely quote the destination number, and the delivery report is readable by every
project viewer. So a delivery row stores the HTTP status and a short provider code, validated as
`[A-Za-z0-9_.-]{1,32}`, and no free text. For Twilio the code is its numeric error code. For
`generic_http` it is read from the response only when the settings name a
`generic_http.response_code_field` — one top-level key of a JSON response body, string or number;
a value that does not match the pattern is dropped. Without that setting a gateway's refusal is its
HTTP status alone, which cannot tell a bad template from an empty balance; the settings say so
beside the field. Transport failures use `notify.DeliveryFailure` as every other channel does.

**D35 — numbers are stored as ciphertext and a keyed hash, and shown masked to everyone. AUTHOR'S
CALL (review P1-11, P1-13).** A number is kept in three forms: AEAD ciphertext (to send), a keyed
hash derived from the at-rest key (to match an inbound sender and to enforce uniqueness and the
storm guard without decrypting), and a mask (`+90•••••6869`) stored at write time (to display).
Reads are decrypt-free: no API response carries a number in full, the owner's own `GET /api/v1/me`
included — revision 2 promised the owner the full number in one section and a mask in another, and
the mask wins; a user who needs to change the number re-enters it. `phone_deliveries` stores the
hash and the mask, never the ciphertext.

**The hash needs a primitive `internal/secret` does not have.** `secret.Cipher` keeps only the AEAD
of each key and drops the key bytes (`secret.New`). It gains a keyed hash: HMAC-SHA-256 under a
sub-key derived from each at-rest key with a fixed domain label, so the AES-GCM key itself is never
used as a MAC key. Two operations: the hash under the **primary** key, used for every write; and
the list of hashes under **every configured key**, used for every lookup.

**Rotation is two steps in cerbix**, and both are covered. First the processes restart with the new
primary and the old key in `previous_keys`; then `cerbix reencrypt` runs
(`internal/cli/reencrypt.go`, `internal/store/reencrypt.go`).

- Between the two, stored hashes are under the old key. Lookups — the inbound sender, the storm
  guard, the uniqueness check of a number at write — therefore match against the hashes of all
  configured keys.
- `cerbix reencrypt` re-encrypts the ciphertexts and recomputes the hashes of `user_phones` and of
  channels, and closes every open ACK code (`UPDATE phone_deliveries SET ack_open = false WHERE
  ack_open`) in the same run. Delivery rows hold no ciphertext, so their hashes cannot be
  recomputed; a code issued under the old key could no longer be matched once that key is removed,
  and closing it is the honest end. The link in the message still works.
- Once the old key is removed from the configuration, delivery rows hashed under it no longer
  count for the storm guard. That is at most one hour of history, once per rotation.

**D36 — telephony settings live in the database only. AUTHOR'S CALL (second review, P1-2).** The
blocks that hold credentials — mail, OIDC, the auth policy — resolve database → YAML → defaults;
branding, alerting and monitor defaults already resolve database → defaults with no YAML
(`internal/settings`). Telephony joins the second group. D31's rule 1 has to
know, inside SQL, whether telephony is enabled and which provider is in force, and a predicate
cannot read a YAML file. Passing the resolved values into every query that embeds the predicate was
considered and refused: the predicate is a constant shared by the evaluator, the coverage verdict
and the burn rules, and a value cached per process would differ between the process that evaluates
and the one that delivers. So the `telephony` block has **no** YAML counterpart: it is absent until
a global admin saves it, and absent means disabled. Nothing is lost by it — telephony cannot work
before a person has verified a number in the UI anyway.

## 4. FR-041a — the channels

### 4.1 Instance telephony settings

A new `telephony` block in `instance_settings`. Global-admin only, live-reconfigurable, and —
unlike `mail` — **database only**: there is no YAML seed, and an absent block means telephony is
disabled (D36).

| Field | Meaning |
| --- | --- |
| `enabled` | master switch. Off: no phone channel can be created (D27), existing ones are not phoned (`telephony_disabled`) and are not routes unless a fallback keeps them one (D31) |
| `provider` | `twilio` \| `generic_http` |
| `twilio.account_sid`, `twilio.auth_token`*, `twilio.from` | `from` is an E.164 number or a Messaging Service SID |
| `generic_http.method`, `.url`, `.headers`*, `.content_type`, `.body_template`, `.from` | method `POST` \| `PUT`; URL validated as a webhook URL is; `content_type` is `application/json` or `application/x-www-form-urlencoded` and fixes the placeholder encoding (§4.4); headers may carry credentials, so the whole map is secret |
| `generic_http.response_code_field` | optional; the top-level JSON key of the gateway's response that holds its error code (D34) |
| `public_base_url` | the URL the provider can reach (FR-041b); also builds the incident link. `https` unless the host is loopback |
| `voice_language` | BCP-47, default `en-US` |
| `sms_encoding` | `transliterate` (default) \| `unicode` (D25) |
| `sms_max_segments` | 1–4, default 2 (§4.4) |
| `storm.per_incident_per_hour`, `storm.per_number_per_hour` | defaults 5 and 20 (§6.2) |

`*` secret: encrypted at rest (D29) and never emitted. The read returns `auth_token_set` /
`headers_set` booleans, and a write that omits a secret or sends it empty **keeps** the stored
value — the contract `putMail` already has for `smtp_password` (`internal/api/handlers_settings.go`,
`password_set`). Revision 2 described the opposite ("the form re-collects them").
`public_base_url` falls back to `mail.public_base_url` when unset; with neither, messages carry no
link and the delivery row says so (`no_public_url`).

"Blank keeps" leaves no way to remove stored headers from a gateway that no longer needs any. A
write may therefore carry `generic_http.headers_clear: true`, which removes the stored map; sent
together with a non-empty `headers` it is refused (400).

The read also returns `encryption_key_configured`. Without it the form could learn that saving is
impossible (D29) only from the refusal, after everything was typed.

Saving the settings is refused while `security.encryption_key` is unset (D29). Switching `provider`
to `generic_http` while `voice` channels exist is allowed and warned about: they stay, stop being
routes (D31) and are not phoned (`voice_unsupported_by_provider`). Switching `enabled` off is
warned about in the same way. Both warnings name the services that the change leaves with **no
route** — computed with rule 1, so from FR-041c a phone channel with a live fallback is not among
the reasons: those services become unroutable and their members page for themselves.

**The warning is the save's own answer.** A `PUT` that would leave at least one service without a
route, and does not carry `confirm_unroutable: true`, changes nothing and answers 409 with
`services_without_route: [{ project, service, slug }]` (at most 50, and the total). The same
request with the flag is saved. The list is computed in the transaction that would write the
settings, so what the admin confirms is what is true at that moment; a separate "what would
happen" read was refused because the answer could change between the read and the save.

A **"Send test SMS"** action sends a fixed text to the calling admin's own **verified** number only.
Its answer carries the outcome, the provider's HTTP status and code (D34) and, when the provider
was not reached, `transport_class` — the class of the failure from the closed set the delivery
classifier already has (a timeout, a DNS failure, a destination the egress policy refuses), never
free text. The answer is synchronous, so the class is known here; a delivery row does not hold it
(§4.5).

**Quota fields (FR-041c, §6.1).** The settings gain four limits, each a whole number from 1 to
1,000,000,000 or `null` for "no limit" (a larger number is refused with 400: it is no limit, and
the arithmetic on it overflows): `quota_sms_segments` and `quota_call_minutes` for the instance, and
`project_quota_sms_segments` and `project_quota_call_minutes` — **one pair for every project that
sends through the instance's provider**, not a pair per project. `0` is refused with 400: it would
stop every phone alert without the 409 that switching telephony off asks for. A limit may be set
below what the month has already used; delivery then stops at once and the usage reads above it.

### 4.2 Verified numbers

- `PUT /api/v1/me/phone` `{ "number": "+905…", "via"? }` stores it **unverified** and sends a
  6-digit code — by SMS, or spoken by a call when `via` is `voice` (below). `POST /api/v1/me/phone/verify` `{ "code": "…" }` marks it verified.
  `DELETE /api/v1/me/phone` removes it. `GET /api/v1/me` gains
  `phone: { number_masked, verified, language }` (D35), or `phone: null` without a number;
  FR-041c adds `quiet_hours` to it. It also gains `telephony_enabled` — whether the instance's
  telephony is on — so that the Phone page and the incident page can say "phone alerts are off"
  without waiting for a refusal. It is a boolean about the instance and says nothing about any
  project. Beside it, `telephony_voice_language` is the instance's `voice_language` (§4.1), so the
  language choice can say what "instance default" means to someone who cannot read the settings.
- `POST /api/v1/me/phone/verify/send` sends a new code to the **stored** unverified number — the
  API never returns a number, so after a page reload the caller has nothing to `PUT` again. Its
  body is empty or `{ "via" }`; it is under the same limits as the first send, and answers 409
  when there is no stored number or it is already verified.
- **The code by a call.** Every send of a code — the `PUT`, `verify/send` here and a channel's
  `verify/send` below — takes `via: "sms" | "voice"`, `sms` when absent. With `voice` the provider
  calls the number and the code is **spoken**, digit by digit, twice, after one sentence saying
  what it is; nothing is asked of the listener and no key is read (P9). The language is the
  person's `language` when the code is for their own number and they have set one, otherwise the
  instance's `voice_language`. It is the same code in every other respect — one hash, 10 minutes,
  5 attempts — and it spends the same allowances: the limits count codes, not messages, so
  choosing the other way is not a second allowance. `via: "voice"` is refused with
  `voice_unsupported_by_provider` (400) while the provider cannot place calls (D3). There is no
  fallback from one way to the other: the person chooses, and the answer says what happened to
  that one send. Why it exists: an SMS is not deliverable everywhere a call is — a provider may
  have a country's messaging switched off, or the country's operators may drop a foreign sender —
  and a `voice` channel to such a number could never become a route (D31) if its number could only
  be verified by SMS. `GET /api/v1/me` gains `telephony_can_call`, the instance's "can place
  calls" (D3), so the form offers the call only when it can be made.
- Language and quiet hours are **not** part of that write — replacing the number clears
  verification, and changing a language must not. `PATCH /api/v1/me/phone/preferences`
  `{ "language"?, "quiet_hours"? }` (quiet hours: FR-041c, §6.4).
- One number per user (a second `PUT` replaces it and clears verification). Machine users
  (`users.kind = 'machine'`) have no phone: the routes answer 403 for a token or a
  client-credentials principal.
- Code: 6 digits, stored as a hash, valid 10 min, 5 attempts, then invalid; sending is limited to
  3 codes per user per hour and 10 per number per day (a number cannot be bombed through many
  accounts). "Per user" is the person who **asks for the code**, across everything they verify —
  their own number and every `number` channel: counted per channel, a new channel would be a new
  allowance, and one account could spend a stranger's whole day of codes in seconds. A principal
  that is not a person (an API token) is counted as itself. A code already used up by 5 wrong
  attempts is not a running code: it neither holds a number against a new owner nor counts as one
  in `cerbix reencrypt`.
- A shared `number`-mode channel is verified the same way, by the person creating it:
  `POST /api/v1/notification-channels/{channelID}/verify/send` and
  `POST /api/v1/notification-channels/{channelID}/verify`. Such a channel is **created
  disabled** whatever the request says — the create endpoint's default of `enabled: true`
  (`internal/api/handlers_notifications.go`) does not apply to it — and cannot be enabled before it
  is verified. Changing its number clears the verification and disables it in the same statement.
  A channel that is already verified is sent no code (409). Its `verify/send` takes `via` as
  above; the spoken code is in the instance's `voice_language`.
- A verification code, sent or spoken, is the **only** thing cerbix delivers to an unverified
  number (P1). A code is not an alert: it writes no `phone_deliveries` row and is outside the
  storm guard, whichever way it goes; its own limits are the ones above.
- There is no "test call" beside the test SMS of §4.1: an admin whose number takes no SMS verifies
  it by a call, and that call is the proof that calls work.

### 4.3 The channel types

`ChannelType` gains `sms` and `voice`. What a phone channel holds is **not** in the `config` map,
which is a string map round-tripped by every client (`MergeChannelConfig`): a read-only key in it
would make the ordinary read-modify-write PATCH fail, and a reference in it has no foreign key.
Typed fields on the channel instead (§8), surfaced at the top level of the channel DTO:

| Field | Mode | Write | Read |
| --- | --- | --- | --- |
| `recipient` | both | `user` \| `number`, fixed at creation | as written |
| `recipient_user_id` | user | an eligible recipient; D28 says who may name whom | as written |
| `number` | number | E.164, write-only | never; `number_masked` and `number_verified` instead |
| `fallback_channel_id` | both | FR-041c, §6.3 | as written |
| `disabled_reason` | both | server only | `recipient_deleted`, `number_unverified`, or absent |
| `deliverable` | both | server only | whether the channel is a route (D31), with the reason when it is not |
| `recipient_display_name` | user | server only | the recipient's display name — never an email; `null` once the user is deleted |
| `only_route_for` | both | server only | the paging services for which this channel is the **only** route, in the item shape of `services_without_route` (§4.1), at most 50, with `only_route_for_total` |

`recipient_display_name` is returned to everyone who can read the channel, a project viewer
included, and for a recipient who can no longer open the project too: the channel list has to say
whose phone a channel rings and whose number is missing, and the recipients endpoint below cannot
serve that — it needs `project:write`, shows an editor only themselves and lists nobody who lost
access. `only_route_for` is computed by the route predicate of D31, in SQL, so the warning of §9
and the routing itself cannot disagree; the SPA does not recompute it.

**Eligible recipient.** A user of kind `human` who reaches the channel's project in one of the
three ways access is granted: a membership on the project, an organization-level membership of its
organization, or global admin. Checking project memberships alone would bar organization admins
from being on call. The check runs at create, at update and — through the D31 predicate — at every
send.

**Choosing a recipient.** The members endpoint needs `project:manage` and does not return inherited
members' ids (`internal/store/projectmembers.go`), so an editor's form has nothing to list. A new
`GET /api/v1/projects/{projectID}/phone-recipients` (`project:write`) returns the eligible
recipients as `{ user_id, display_name, email, phone_verified }` — never a number, not even
masked. For an editor it returns only the editor themselves (D28).

**Deleting a user.** `recipient_user_id` references `users` with `ON DELETE SET NULL`.
`DeleteUser` (`internal/store/users_admin.go`) is one statement on the pool today; it becomes a
transaction that **first** disables the user's channels with `disabled_reason = recipient_deleted`
and **then** deletes the user — in the other order the foreign key has already cleared
`recipient_user_id` and the update finds no row. A disabled channel is skipped by every resolver,
as any disabled channel is today; the trace is the reason on the channel, shown in the channel
list.

### 4.4 The message

SMS text, rendered by `notify` from the `PhoneAlert` (D16):

```
[cerbix] DOWN payments-api (prod) - incident X7K2P9QM https://cerbix.example/i/X7K2P9QM ACK 482193
```

- **The frame is ASCII**: the tag, the verbs, the separators, the link, the code. Revision 2's
  example used an em dash, which is outside GSM-7 and would have forced the whole message into
  UCS-2.
- **Names** (monitor, service, project) are user-chosen text and are **normalised** before they are
  rendered anywhere: control characters and line breaks removed, runs of white space collapsed.
  A name can then not start a new line that imitates the frame ("… ACK 000000").
  With `sms_encoding: transliterate` they are converted to ASCII (a character with no
  transliteration becomes `?`, so a name is never silently emptied); with `unicode` they are sent
  as written and the message is UCS-2.
- **Length is counted in the encoding's own units**: GSM-7 septets — 160 in one segment, 153 per
  segment in a multi-part message, and two septets for each of `^ { } \ [ ~ ] | €`, which includes
  the brackets of the tag — or UTF-16 code units, 70 and 67. A character outside the Basic
  Multilingual Plane is two code units (`len(utf16.Encode(...))`), not one rune.
- **Truncation order**, to fit `sms_max_segments`: the monitor or service name first (to no fewer
  than 12 characters, with `...`), then the project name, then the project is dropped. The link and
  the code are never truncated; if they alone do not fit, the link is dropped and the row records
  `link_omitted`. The number of segments actually sent is stored and is what quotas count (§6.1).
- The `ACK <code>` suffix appears only when D5 and D13 both allow it (P9). It stands at the end of
  the message. It names `SNOOZE` beside `ACK` only when the alert's subject has a ladder at send
  time (§5.3) — the rule the spoken "Press 2" follows below — so that snooze is not a command a
  person learns of only from the help reply. The mention of `SNOOZE` is the first thing dropped
  when the message does not fit `sms_max_segments`, before any name is shortened; the code is
  still never dropped.
- Content is limited to what a project viewer may already see. No heartbeat message bodies, no URLs
  of monitored targets, no secret values — probe `msg` text can echo target responses and is
  excluded.

Voice: TTS reads the same facts in words ("cerbix alert. payments A P I in prod is down.")
twice, then (FR-041b, when active) "Press 1 to acknowledge. Press 2 to snooze for 30 minutes."
The second sentence is spoken only when the alert's subject has a ladder at send time (§5.3):
offering a snooze that will be refused breaks P9. FR-041b adds those sentences and changes no
other: an escalation step is still announced as FR-041a announces it ("escalation step 2 for
payments-api in prod."), without a state — the step's data holds none, and "is down" would be a
guess. Names are XML-escaped inside `<Say>`; a name
containing markup is spoken, never interpreted.

**A call is bounded** (FR-044, [`func-alert-text-bounds.md`](func-alert-text-bounds.md) D4, D5;
corrected with that feature). The subject's name and the project's are each cut to 60 characters,
and each spoken sentence to 250 characters before XML escaping, both **without** `…`, which would
be read aloud. The facts are said twice and the keys are offered **unless** the finished XML would
pass the provider's 4,000 characters: then the facts are said once; and when even that does not
fit — only a public address of thousands of characters can cause it — the keypress offer is left
out and the call is placed as a call without keys, saying the alert. A call's XML therefore always
fits.

**`generic_http`.** The destination is taken from the verified number and from nowhere else.
Placeholders are substituted as **values** in the body's content type: JSON string escaping for
`application/json`, percent-encoding for form bodies. A monitor named
`x","to":"+12025550199","x":"` therefore stays one string — with raw substitution it would have
rewritten the recipient and broken P1. A template that places a placeholder outside a JSON string
or a form value is refused when the settings are saved.

### 4.5 The delivery record

There is no per-channel delivery report today (`ChannelDelivery` in `internal/domain/servicealert.go`
holds three counts, and only the `service_alert` path returns it). The record of a phone delivery is
its **`phone_deliveries` row** (D33). Its `reason` is from a closed set, grouped by what D31 does
with it:

| Reason | Meaning | Part |
| --- | --- | --- |
| `sending` | reserved, provider not answered yet | a |
| `sent` | the provider accepted it | a |
| `provider_unreachable` | no usable answer; the outbox retries | a |
| `provider_rejected` | the provider answered no; final | a |
| `outcome_unknown` | a `sending` row found stale (D33) | a |
| `not_deliverable` | the channel's recipient is gone or unverified at send; the cause (`no_verified_number`, `recipient_not_eligible`) is in `notes` | a |
| `voice_unsupported_by_provider` | a `voice` channel under `generic_http` | a |
| `telephony_disabled` | telephony is not in effect for the project | a |
| `storm_limited` | the storm guard refused it (§6.2) | a |
| `incident_settled` | a voice retry whose incident was acknowledged or resolved before it was due (§5.4) | b |
| `quota_exceeded` | a monthly quota is spent (§6.1) | c |
| `quiet_hours_deferred` | the recipient's quiet hours, non-critical alert (§6.4) | c |

The table is the whole set (P6); nothing outside it is a `reason`.

**When a row is written.** A row exists for every alert a phone channel was **handed**: a monitor's
linked channel, a recipient in a service alert's snapshot, a target of an enqueued escalation step.
A channel that the route predicates left out (D31 rule 1) was never handed the alert and has no row
for it; its trace is the channel's own `deliverable` field with its reason (§4.3) and the warnings
of §9. So the three reasons `not_deliverable`, `telephony_disabled` and
`voice_unsupported_by_provider` appear: on a monitor's linked channel; on a snapshot recipient or
step target that stopped being a route after it was chosen; and, for the last two, from FR-041c on
a channel that **is** a route because a live fallback keeps it one (D31 rule 1) — chosen, counted
in `Resolved`, and delivered through the fallback (§6.3).

**How a provider's answer is classified**, for both providers:

| Answer | Reason |
| --- | --- |
| HTTP 2xx | `sent` |
| HTTP 408, 429, 5xx; a network error; no answer within the budget (D33) | `provider_unreachable` — retried |
| any other status, a 3xx included (D14) | `provider_rejected` — final |

For `generic_http`, 2xx **is** success: a gateway that reports a failure inside a 200 response is
not supported, and the settings say so. Retrying a 5xx can send a message twice when the gateway
accepted it and then failed; that is the same trade every webhook retry makes.

**Separate columns**, so that one fact never overwrites another: `fallback_status` (`none`,
`delivered`, `failed`, `unavailable`, or NULL — FR-041c, §6.3), `notes` (`no_incident_ref`, `no_public_url`,
`link_omitted`, the cause of `not_deliverable`, and from FR-041c `quota_project` or `quota_instance`
on a `quota_exceeded` row and `quiet_hours_broken` with its rule on a call or an SMS that rang through quiet
hours, §6.4), `provider_status` and `provider_code` (D34),
`callback_status` (FR-041b), `segments`, `duration_s`, `attempts`.

`reason = 'sent'` is the fact that the provider accepted the request, and a later status callback
never rewrites it. What the provider reports afterwards — `delivered`, `undelivered`, `failed`,
`busy`, `no-answer`, `completed`, `canceled` — is stored in `callback_status`, with the callback's
error code in `provider_code`. The voice retry (§5.4) and the Phone panel read `callback_status`.

Read through `GET /api/v1/incidents/{incidentID}/phone-activity` (§5.5) and
`GET /api/v1/notification-channels/{channelID}/phone-deliveries` (last 50; `project:read`; reasons
and masked numbers only).

**What a delivery says it was about.** A list of deliveries has to be readable without the
incident beside it, so each delivery in both reads also carries:

| Field | Value |
| --- | --- |
| `subject` | `{ kind: monitor \| service, name }`, resolved at read from the row's `monitor_id` / `service_id`; `null` when there is none or it was deleted |
| `service_state` | the paging state a service alert announced; stored on the row at reservation, `null` otherwise |
| `escalation_step` | the 1-based number of the escalation step that handed the alert over; stored on the row at reservation, `null` otherwise |
| `recipient_display_name` | resolved at read from the row's `user_id`, as on the channel (§4.3); `null` for a `number` channel or a deleted user |

A `storm_limited` row names the limit that refused it in `notes`: `storm_per_incident` (the
monitor-counted form of §6.2 included) or `storm_per_number`. The limit's **value** is not
recorded and not shown: it is a setting only a global admin reads, and it may have changed since.

**What a delivery says from FR-041b.** Both reads also carry, on each delivery:

| Field | Value |
| --- | --- |
| `callback_status` | the provider's last reported status (§5.1), as the provider spelled it; `null` until one arrives. The SPA shows only a terminal one, and an unknown one as it is |
| `duration_s` | the seconds of a call whose `callback_status` is `completed`; `null` otherwise — the row may hold `0` for a call nobody answered (§5.1, §6.1), and the reads do not return it |
| `retry_at` | when the second call is due, while it has not been placed or closed; `null` otherwise |
| `retry_of` | the id of the first call on the row that is its retry (§5.4); `null` otherwise |
| `ack` | `none` — no code was issued; `open`; `closed`. **The code itself is never returned**: it is the recipient's, and whoever reads it could acknowledge as them from nowhere |
| `recipient_kind` | `user` — the delivery went to a person's own verified number; `number` — to a fixed number, which names nobody and so never carries a reply code (D13). It is the channel's recipient mode, which cannot change after the channel is created, so it reads the same after the person is deleted. The incident's Phone panel uses it to say, on an SMS that went out to a fixed number, why the message has no reply code |
| `fallback_status` | from FR-041c (§6.3): `none`, `delivered`, `failed`, `unavailable` on a row whose reason is one that is handed to the fallback; `null` on every other row — a row that was phoned has no fallback outcome |
| `fallback_channel_name` | from FR-041c: the name of the channel that took the fallback, as it is at the read; `null` when none did or the channel is gone. The row stores the channel's id (§8), because the phone channel may name another fallback later |

`reason` gains `incident_settled` (§5.4). The channel's read carries no actions: an action belongs
to an incident and is read there (§5.5).

**What the record does not hold.** Neither the class of a transport failure (a timeout is a
`provider_unreachable` like any other) nor whether the outbox will try the event again. The SPA
therefore shows the provider's HTTP status and code and the number of attempts, and says neither
"timeout" nor "retrying".

### 4.6 What the rest of the system sees

One place for the consequences of D31, D20 and D33, because they are spread over three packages:

| Where | Change |
| --- | --- |
| `routablePredicate` (both halves: the schedule's participants and the project's channels), `resolveServiceRecipientsTx` | a row of type `sms`/`voice` counts only under D31 rule 1; rows of the four existing types are judged exactly as today |
| escalation step channel resolution (`channelInProject`, `internal/store/escalation.go`) | the D31 rule 1 condition is added **for `sms`/`voice` rows only**. The existing check does not look at `enabled` — a disabled Slack channel on a step is still enqueued and still moves `last_escalated_at`, and is dropped only at send — and that stays so, or P14 breaks. A step whose channels are all non-route phones behaves as a step with no channel does today: nothing enqueued, the ladder advances |
| `ChannelDelivery.Requested` | the length of the snapshot, counted once (D16) |
| `ChannelDelivery.Resolved` | counts a phone channel only when it is a route at send |
| `ChannelDelivery.Delivered` | counts a phone channel only as D20 says |
| `deliverServiceAlert` | adds `Resolved` and `Delivered` of the phone call to those of the text call; its two conditions are unchanged |
| monitor, burn and step deliveries | no coverage accounting today, none added; an error from `DeliverPhone` — `provider_unreachable`, a failed fallback (§6.3), or a young `sending` row (D33) — fails the event as a text channel's error does |
| scheduler leader | a periodic pass closes stale `sending` rows (D33) |

## 5. FR-041b — acknowledge, snooze, retry

### 5.1 The provider protocol and the inbound endpoints

**Outbound, Twilio.** Revision 2 named the provider and not the calls.

- SMS: the Messages resource, with `StatusCallback` set when inbound is active.
- Voice: the Calls resource with the call's TwiML passed **inline** in the `Twiml` parameter — no
  URL for the provider to fetch, so no fourth endpoint and no window in which the script is missing.
  The script is `<Say>` twice; when inbound is active it is wrapped in
  `<Gather numDigits="1" action="…/voice/gather?d=<delivery id>">`, **unless** the XML would not
  fit the provider's 4,000 characters: then `<Say>` once, and when even that does not fit, no
  `<Gather>` (FR-044 D5; §4.4). `StatusCallback` is `…/status?d=<delivery id>`.
- Every callback URL carries `d`, the id of the delivery row reserved before the call (D33). The
  signature covers the full URL, so `d` cannot be altered; and because the row is committed first,
  a `failed` or `busy` callback that reaches the API before the delivering process has stored the
  provider's reference still finds it. `provider_ref` (the SID) is stored for the operator, not
  used for correlation.

**Inbound.** Mounted on a new `TelephonyRouter` beside `PublicRouter` (no session auth):

- `POST /api/v1/telephony/{route_key}/sms` — an inbound SMS
- `POST /api/v1/telephony/{route_key}/voice/gather` — a keypress
- `POST /api/v1/telephony/{route_key}/status` — a call or message status

`route_key` is an opaque random id (22 chars) generated per provider configuration — the instance
one now, each project override in FR-041c — and shown in the settings inside the three URLs. **Only
the `/sms` URL is pasted into the provider console** (the number's incoming-message webhook): the
`/voice/gather` and `/status` URLs are handed to the provider by cerbix itself with every call and
message (above), and the settings show them for the admin's firewall and proxy rules, marked as
needing no entry anywhere. Revisions up to 9 called all three "URLs to paste". It exists from FR-041b so that FR-041c's per-project accounts never force
operators to reconfigure their providers (builder check Q6). Rotating a credential set keeps its
key; "regenerate URLs" is an explicit admin action.

**When inbound is active, and what the settings say about it.** Inbound is active when telephony
is enabled, the provider supports inbound (Twilio does, `generic_http` does not) and the telephony
settings hold **their own** `public_base_url` (D5). The fallback to `mail.public_base_url` (§4.1)
builds the incident link and nothing else: the provider's signature is computed over the exact URL
it called, and the address mail links use may be another host. From FR-041b
`GET /api/v1/settings/telephony` returns

```
inbound: { state, sms_url, gather_url, status_url }
```

- `state` is one of `active`, `unsupported_by_provider`, `no_public_url`, `telephony_disabled`:
  the first obstacle found, checking the provider, then the URL, then the switch.
- **Before any provider was chosen** — the telephony group was never saved — the provider check
  is skipped and the state is what the next two checks give: `no_public_url` or
  `telephony_disabled`. `unsupported_by_provider` is said only of a provider that exists.
  `regenerate-routes` answers 409 `telephony_not_configured` in that case and in no other: there
  is no key yet to replace.
- The three URLs are complete, route key included (a global admin reads the whole key: the key
  selects a configuration, the signature is what authenticates), and are `null` in
  `no_public_url` and `unsupported_by_provider`, where there is nothing to build or to paste.
  In `telephony_disabled` they are returned, so that the console can be set up before the switch.
- `POST /api/v1/settings/telephony/regenerate-routes` answers 200 with the same `inbound` object
  holding the new URLs; the old key stops selecting anything in the same transaction. Its audit
  row is `telephony.routes.regenerate` with the target `telephony routes · instance` — never the
  key, old or new.

Order of handling, and nothing before step 2 is trusted:

1. The body is read with a size limit (64 KiB) and parsed as
   `application/x-www-form-urlencoded` — these routes are not JSON and are exempt from the JSON
   content-type guard by name.
2. The key selects ONE credential set, and the request is verified with it by
   `Provider.VerifyInbound` (Twilio: `X-Twilio-Signature` over the URL and the sorted parameters,
   with that account's auth token). The URL that is signed is rebuilt from the configured
   `public_base_url` plus the request's path and query — **never** from the `Host` or
   `X-Forwarded-*` headers, which a client controls and a proxy rewrites.
3. A key that is unknown, a configuration that is disabled or has no inbound support, and a
   signature that does not verify all get the **same** 403 and touch no row (P10). Revision 2
   answered 404 for some of these, which tells a scanner which keys exist; and it tied the routes'
   existence to the *instance* settings, which would have cut off a project whose own Twilio
   account is active while the instance's is not.

Rate limits: requests that **fail** verification are limited per client address (as the existing
limiter resolves it behind a proxy); verified requests are limited per route key. A provider sends
from a small shared address pool, so a per-address limit applied before verification would refuse
its legitimate callbacks during exactly the burst they belong to.

**Responses** are `200` with `Content-Type: text/xml` and TwiML, never JSON:

| Route | Response |
| --- | --- |
| `/sms` | `<Response><Message>…</Message></Response>` with the reply text, or an empty `<Response/>` when no reply is due |
| `/voice/gather` | `<Response><Say>…</Say></Response>` — "Acknowledged.", "Snoozed for 30 minutes.", or why not |
| `/status` | an empty `<Response/>` |

`/status` writes `callback_status` (and the error code when there is one) on the row `d` names; it
never changes `reason` (§4.5). Calls are placed **without** subscribing to intermediate status
events, so the provider reports only the terminal status of a call; a status that is not terminal
is stored and changes nothing else — not the duration either: `duration_s` is written only by a
callback whose status is terminal and was recorded, and a call nobody answered stores `0`, which
is what gives its reserved minute back (§6.1). A row whose recorded status is `completed` or
`canceled` takes nothing from a later `no-answer`, `busy` or `failed` — no status, no duration,
no retry: that is a late copy from an earlier attempt, and the call was answered or withdrawn.
`duration_s` is written once: the handler's
`UPDATE … WHERE id = $1 AND duration_s IS NULL` and the quota adjustment of §6.1 are one
transaction, and the adjustment is made only when that update changed the row. Providers repeat
callbacks, and two copies arriving together must not adjust twice.

A reply SMS is therefore the provider's response to its own request — no second outbound call, no
second delivery row. Replies are counted (§6.1) and bounded by their own rules (§5.2), not by the
storm guard.

### 5.2 The ACK code

- Issued per **user-bound SMS** delivery (D13) of a kind a person can act on: a monitor DOWN, a service
  alert firing, an escalation step. Not on a recovery, not on a burn alert. 6 digits, unique among
  the codes still **open** for that number, stored on the delivery row with `ack_open = true`.
  **No code is issued when the incident the delivery belongs to at reservation is already
  acknowledged or resolved** — a repeated DOWN of an acknowledged incident, a re-sent event: the
  message then carries no `ACK` suffix (P9), and no code is left open to make a bare `ACK` about
  another incident answer with a list.
  **A call carries no code** — its `ack` is `none` (§4.5): nothing speaks a code, a keypress is
  tied to its call by `d` in the Gather URL (§5.1), and a code nobody was told would make a bare
  `ACK` from a person holding one SMS and one call answer with a list of two.
- **What it points at** is the delivery's subject — a monitor or a service — or its incident when
  the alert carries one (an escalation step). The incident is resolved when the reply arrives: the
  open auto-incident of that monitor or service (D32). No open incident then — a monitor without
  `auto_incident`, or one that already recovered — and the reply says there is nothing to
  acknowledge.
- **Open** until the incident is acknowledged or resolved, or 24 h pass. "Open" is a column
  (`ack_open`), closed by the acknowledge and resolve paths — for the rows of that incident and,
  for a monitor's auto-incident, also for that monitor's rows that never got an `incident_id`
  (D32 attaches them; this is the second lock on the same door) — and by the scheduler's purge
  pass. **Of the rows without an `incident_id`, only those of the incident's own outage or an
  earlier one are closed**: the incident of a monitor stores the monitor's `state_sequence` at
  its opening (`incidents.monitor_seq`, §8), and a row is closed when its `monitor_seq` is not
  greater — the number D32 already attaches rows by. A monitor that recovered and fell again has
  DOWN rows of the new outage that are not attached yet, and the old incident may be resolved
  after they were written, by hand or by the leader's catch-up pass; a bound by time (revision
  12) closed them then. An incident opened before this column existed has none and keeps the
  time bound: rows created no later than its acknowledgement or resolve. The resolve paths are two: an incident update that resolves (`addIncidentUpdate`), and the
  service incident's own close (`resolveServiceIncidentTx`, `internal/store/serviceincidents.go`),
  which does not go through the first. A
  partial index cannot call `now()` or look at another table, so revision 2's
  `UNIQUE … WHERE the code is open` was not DDL.
- `ACK 482193` acknowledges. `ACK` alone works when the codes open for the sender's number leave
  no doubt what is meant: exactly one code, or several that all point at **one incident** when the
  reply arrives — an alert and its escalation steps each carry a code, and a person who holds
  three messages about one outage has one thing to acknowledge. The action is recorded against
  the newest of those deliveries. Codes that point at more than one incident, or at none that is
  open, are listed (`2 open: ACK 482193 payments-api, ACK 551020 checkout`) and nothing is
  acknowledged.
- **The sender** is matched by the keyed hash of the number the provider reports, which must equal
  the hash the code was issued to **and** still be that user's verified number at reply time (P11).
- Replies are case-insensitive, trimmed; anything unrecognised gets one help reply per number per
  10 minutes (a reply loop with another automated responder must not amplify).
- **A number that is nobody's current verified number gets no reply at all** — no help, no "wrong
  code", an empty `<Response/>` — and a metric. Every reply is a message the instance pays for,
  and the inbound number is reachable by anyone who learns it. This covers the person whose
  number was removed or replaced after the code was issued (P11): they are a stranger to the
  instance now.
- From a current verified number: a code that is not open for that number gets its own reply and
  counts towards the guessing limit below; when no code is open for the number at all, the reply
  says there is no open alert. A code issued to that number while it belonged to someone else is
  not open for its present holder.
- **What a reply says.** Every reply that concerns an alert names it — the incident's reference
  and the monitor or service. A person whose permission was withdrawn since the alert is told
  only that they may no longer acknowledge it: **no project name**, nothing they could not read
  in the alert they already hold. Replies are ASCII only, so that one never turns a GSM-7 message
  into UCS-2 (the sentence of §5.3 about the limit is sent with a hyphen where this document
  writes a dash), and they state durations, never a time of day: the person's time zone is not
  known here.
- **Wordings the cases above leave open.**
  - A command that is malformed — `ACK 12345`, `ACK 482193 extra` — is unrecognised and gets the
    help reply under its 10-minute limit. Minutes outside 1–120 or not a number (`SNOOZE 0`,
    `SNOOZE 482193 abc`, `SNOOZE 240`) get a reply that states the range; when exactly one code
    is open its example names that code, and with none open the reply is the "no open alert" one.
    With several codes open the reply states the range and the form of the command and names no
    code (`Minutes must be 1-120. Reply SNOOZE <code> <minutes>.`). The code is judged before the
    minutes: a code that is not open for the number gets the wrong-code reply and counts towards
    the guessing limit, whatever the minutes say.
  - One minute is "1 minute".
  - "Already acknowledged" names who did it only when that person still exists and has a name;
    otherwise it says only that. The person's name is **at most 60 characters** (FR-044 D4): in an
    SMS reply it is cut after transliteration and ends in ASCII `...`, so the reply stays GSM-7; in
    a spoken answer it is cut without `…`, which would be read aloud.
  - A list of open codes holds at most three, newest first, then "and N more": a provider caps
    one message at 1600 characters. Each name in the list is **at most 60 characters** (FR-044
    D4), the one the alert SMS recorded too, cut ending in ASCII `...`.
  - A monitor or a service is named in a reply exactly as the alert SMS named it (§4.4), so that
    the reply can be matched against the message on the person's screen. A name that SMS
    shortened is shortened the same way in the reply. With `sms_encoding: unicode` a name that is
    not ASCII is **left out**, not transliterated: the reply then names the incident's reference
    alone, and an entry of a list its code alone — a transliteration is a name the person never
    saw, and replies stay ASCII. When the delivery recorded no name of its own, the reply renders
    the current name itself; that name is **at most 60 characters** (FR-044 D4), cut after
    transliteration and ending in ASCII `...`.
  - **A reply is at most 1,600 characters** (FR-044 D4), the provider's limit for one message; a
    reply over it is cut there, ending in ASCII `...`, and stays GSM-7. The segments it is charged
    are those of the text sent.
  - A person whose permission was withdrawn, replying about an alert that has **no open
    incident**, gets the reply a person with the permission gets — there is nothing to
    acknowledge, or to snooze. It names nothing beyond the alert they hold, and silence reads as
    a fault.
- **A keypress** follows the same rules with spoken sentences: key 2 refused says "Not snoozed."
  and why — the person may no longer snooze this incident, or there is nothing to snooze. A
  keypress on a call to a number that is no longer that person's verified number changes nothing
  and is answered "Goodbye." — the person is on the line, a silent hang-up reads as a fault, and
  unlike an SMS reply the sentence costs nothing.
- **A reply that is refused writes nothing** — no `phone_actions` row, no audit row — and is shown
  to no operator; the guessing metric is its only trace.
- **Guessing.** Ten wrong codes from one number within 10 minutes and further `ACK`/`SNOOZE`
  messages from it are ignored for 10 minutes, with a metric. A verification code already had such
  a limit; a code that stays open for 24 h needs one more.
- **The write.** Acknowledgement goes through the principal door with the user as principal — the
  inbound handlers live in `internal/api`, and `TestTheAPINeverCallsASystemDoor`
  (`internal/api/incidentdoors_test.go`) forbids them the system door. The permission checked is
  the acknowledge endpoint's. Four things the present door does not give, and the phone path
  needs:
  - **the audit row must say it came from a phone.** `insertProjectAudit` stores
    `actor_user_id`, `via_token`, `action` and `target`, and `incidentAuditTarget`
    (`internal/store/incidentaudit.go`) appends the actor's label to the target only for a token;
    a "fourth actor shape", as revision 2 proposed, would be validated and then stored nowhere. The
    channel is appended to the **target** the action already writes
    (`IncidentAcknowledgeTarget`): `incident <id> · acknowledged · via=sms` / `· via=voice`;
  - **the result must be told apart.** `AcknowledgeIncidentByPrincipal` returns one `ErrNotFound`
    for a missing incident and for a resolved one, and no word on whether this call was the first
    acknowledgement. The phone path gets a result — acknowledged now; already acknowledged, and by
    whom (display name); already resolved — so the reply can say which;
  - an `incident.acknowledge` by phone also inserts a `phone_actions` row (§5.5) in the same
    transaction;
  - **an acknowledgement from a phone closes the code it was made through**, in the same
    transaction, whichever outage that code was issued for. A code of a later outage that is
    not attached yet acts on the monitor's open incident, which may still be the earlier
    outage's; the close by the monitor's sequence would leave that code open until the
    leader's catch-up, and a second `ACK` with it would be answered "already acknowledged" by
    a code that should be gone. **A snooze closes no code**: the person acknowledges later with
    the code they hold, or snoozes again with it.

### 5.3 Snooze

`SNOOZE <code> <minutes>` (1–120) or keypress 2 (30 min) **pauses the ladder's clock** (AUTHOR'S
CALL, builder check Q4). The code may be left out when exactly one code is open for the sender's
number, as with `ACK` — one code, or several that all point at one incident (§5.2): `SNOOZE 45`
then means 45 minutes — a code has six digits and minutes at
most three, so the two cannot be confused — and `SNOOZE` alone means 30. With open codes of more
than one incident the reply lists them and snoozes nothing. `AdvanceEscalations` measures every step offset from `dueBase` and fires
all steps that have come due in one pass, so "skip while snoozed" would dump every step that fell
inside the snooze at its end.

**Who and when.** The rules of acknowledgement: a user-bound delivery, the sender's current
verified number, the acknowledge permission at reply time (P11), the principal door
(`SnoozeIncidentByPrincipal`), an audit row `incident.snooze` with the target
`incident <id> · snoozed <m>m · via=sms|voice` (the minutes actually granted), a `phone_actions`
row. Only an open, unacknowledged incident **that has a ladder** can be snoozed; otherwise the
reply says why not and nothing is written — no column, no audit row, no `phone_actions` row. "Has
a ladder" is what `AdvanceEscalations` itself requires (`internal/store/escalation.go`): for a
monitor's incident, the monitor has an escalation policy; for a service's incident, the snapshot
frozen at open exists **and** the service still has a policy attached and still owns paging — an
operator who detached the policy stopped the ladder, and there is nothing left to snooze.

**The model.** Four columns on the incident, all written under the incident's row lock:

- `escalation_snoozed_at`, `escalation_snoozed_until` — the current snooze, or both NULL;
- `escalation_paused_total` — the sum of every **settled** snooze;
- `escalation_paused_at_step` — the pause as it stood when `last_escalated_at` was last written
  (used by `repeat_last`, below).

The pause in force at an instant `T` is a pure function of the row:

```
pause(T) = escalation_paused_total
         + (snoozed_at IS NULL ? 0 : min(T, snoozed_until) - snoozed_at)
```

- Both candidate queries (the monitor ladder, which reads its policy live; the service ladder, which
  reads the snapshot frozen at open) skip an incident while `now() < escalation_snoozed_until`, and
  measure step offsets from `dueBase + pause(now())`.
- Nothing is accrued "on the first pass after the snooze ends" — revision 2 did that, and an
  incident that was not selected at that moment (a monitor in a recovery run under FR-043, a
  maintenance window) would have lost the pause. An expired snooze simply stays in the two columns
  and keeps counting through `pause`.
- **A new snooze settles the old one**: it adds the old one's elapsed part —
  `min(now, snoozed_until) - snoozed_at` — to `escalation_paused_total` and then sets the new pair.
  So a 30-minute snooze replaced after 20 minutes by another 30 pauses 50 minutes in all, not 30
  and not 60.
- **The cap.** The total pause of one incident is at most 4 h (**AUTHOR'S CALL**) so a ladder
  cannot be snoozed forever. A request that would exceed it is shortened to what is left and the
  reply says so ("Snoozed for 12 minutes — the 4 hour limit is reached."); with nothing left it is
  refused. What counts against the cap is `pause(now)` — the settled total and the **elapsed**
  part of a snooze still running, as the settle above adds it — not that snooze's planned end: a
  30-minute snooze replaced after 20 minutes has spent 20 minutes of the 4 hours, and 220 are
  left.
- **`repeat_last`.** A repeat is due `renotify_seconds` after `last_escalated_at`, not after
  `dueBase`, so shifting `dueBase` alone would not hold a repeat back. A repeat is due at
  `last_escalated_at + renotify_seconds + (pause(now()) - escalation_paused_at_step)`.
  `escalation_paused_at_step := pause(now)` is written **whenever, and only when,**
  `last_escalated_at := now` is: on a step that resolved at least one target, and on every repeat
  that did (`AdvanceEscalations` moves `last_escalated_at` in both branches and in neither when no
  target resolved). Written on steps only, the pause would be added again to every later repeat:
  last step at 0, a 30-minute snooze at +2, `renotify_seconds` of 10 minutes — the first repeat
  fires at +40 and the second must fire at +50, not +80.

So a ladder of 0 / +5 / +10 min snoozed for 30 minutes at +3 fires its +5 step at +35, its +10 step at
+40 — the same spacing, shifted. The step that fires re-checks FR-023's pageability predicates then,
not at snooze time. Snooze never acknowledges, never resolves, and does not suppress non-ladder
alerts. An incident with no ladder is not snoozed: the reply says "no escalation is scheduled".

### 5.4 Voice retry

On a `callback_status` of `no-answer`, `busy` or `failed` for a voice delivery, the call is placed
again 120 s later, at most once (P8). A retry is not a ladder step and does not move
`escalation_step`.

- **Only for a delivery that belongs to an incident**, judged when the retry is due — by then a
  monitor's row has been attached to its incident (D32). A burn alert and a monitor without
  `auto_incident` have nothing whose acknowledgement could cancel a retry.
- **Scheduling**: the callback sets `retry_at` on the delivery row — only when the row has an
  incident already, or its monitor opens one by itself (`auto_incident`); a burn alert's row never
  gets one. When the retry is due and there is still no incident, no retry row is written and
  `retry_at` is cleared. The scheduler leader claims due
  rows with `FOR UPDATE SKIP LOCKED`, sets `retry_claimed_at` and **commits** — and only then
  calls the provider. Holding the transaction open across a 5 s HTTP call would pin a pool
  connection per call, and a leader change during the call would let the next leader claim the
  same row.
- **The retry is its own row**, with `retry_of` naming the first (unique, so there is one). The
  first call's provider reference, duration and late callbacks stay on the first row; revision 2
  had one row and would have overwritten them.
- **A later answer cancels it.** A terminal status that is not one of the three — `completed`,
  `canceled` — arriving for a row whose retry is scheduled and not yet claimed clears `retry_at`.
  Callbacks arrive out of order and from an earlier attempt of a re-sent row (§5.1); without this
  a person who answered is called a second time.
- **Checked again at retry time**, in this order: the incident is still open and unacknowledged
  (`status <> 'resolved'` **and** `acknowledged_at IS NULL` — an auto-incident that recovered is
  resolved without ever being acknowledged, and revision 2 would have called about it); the channel
  is still a route (D31); telephony is enabled; quiet hours, the storm guard and the quota allow
  it — in that order, the order of a first delivery (§6.3). A check that fails closes the retry row with its reason and places no call: `incident_settled`
  for the first, and the ordinary reasons of §4.5 for the others. From FR-041c a retry row closed
  with a reason that is handed to the fallback is handed to it (§6.3), as its own message — a
  retry is not an outbox event and shares none; a fallback that fails is **final** for it, because
  nothing retries the scheduler's row.
- **Not later than 10 minutes.** A retry that has not been placed 10 minutes after its `retry_at`
  — the number could not be read on every pass, or no leader ran — is abandoned: `retry_at` is
  cleared, no retry row is written, no call is placed, and a metric and one log line naming the
  delivery are its trace. **A settled incident is judged first:** a late retry whose incident is
  resolved or acknowledged closes as `incident_settled` like any other, and a retry with no
  incident is cleared as above — "abandoned" counts only calls that should have been placed. A retry row carries the number's hash and mask, and here there may be
  none to write. Without the bound a number that never reads is tried every few seconds for as
  long as the incident stays open, and a second call an hour late is not the call §5.4 promises.

### 5.5 What the operator sees

Acknowledgements and snoozes made from a phone are rows of `phone_actions` (§8): who, when, `sms`
or `voice`, which delivery, the minutes of a snooze. With the incident's `phone_deliveries` they
make the **Phone** panel of the incident page: every attempt with its reason, every action with its
actor. `GET /api/v1/incidents/{incidentID}/phone-activity` (`project:read`) returns both lists.
Each action carries `id`, `action` (`ack` | `snooze`), `via` (`sms` | `voice`), `minutes` (a
snooze: the minutes granted; what was asked for is not stored — the person was told of a
shortening in the reply), `created_at`, `user_display_name` (resolved at read, as on a delivery,
§4.5) and `delivery_id`.

The same answer carries `snooze`, because the incident's own JSON does not change (P14):
`null` for an incident never snoozed, otherwise
`{ snoozed_at, snoozed_until, active, paused_seconds, granted_seconds, cap_seconds }` — `active` is
`now() < snoozed_until`, `paused_seconds` is `pause(now())` of §5.3, `granted_seconds` is the pause
granted in all — the settled snoozes and the whole of the current window, run or not, a fraction
of a second counted as a whole one, so that what the SPA says is left is never a minute the door
would refuse — and
`cap_seconds` is the 4 h. **What the SPA says about the limit it computes from `granted_seconds`,
`cap_seconds` and the two instants alone, never from the reader's clock**: the two clocks differ, and
the remainder sits on a whole minute, where a fraction of a second turns 30 minutes granted into 31
and one minute left into none. The reader's clock only decides when to read again.
When the next step fires is not returned: it depends on predicates checked only then.

Snooze is a phone action only: the SPA offers neither a snooze nor its cancellation. A snooze taken
by mistake is replaced by a shorter one from the phone (§5.3) or ended by acknowledging.

The panel is rendered when the incident has at least one delivery or action, or when
`telephony_enabled` is true (§4.2); an instance that does not use telephony sees no empty panel on
every incident page. The public
status page, the incident timeline, the feeds, webhooks and subscriber mail carry none of it (D22,
P19).

## 6. Bounds

The storm guard is FR-041a (D26); everything else in this section is FR-041c.

### 6.1 Quotas (FR-041c)

Per project and per instance, per calendar month (UTC), separately for SMS segments and call
minutes, configurable in the telephony settings (default: unlimited instance, unlimited project —
the operator opts in). Phone delivery for a scope stops, with reason `quota_exceeded`, **when the
next message does not fit**: a two-segment SMS with one segment left is refused, so delivery may
stop below 100 %, and a call's minutes are adjusted unconditionally, so usage may read above it.

- **Who sets them.** The global admin sets the instance's pair and the pair every project on the
  instance's provider gets (§4.1). A project with its own provider account sets its own pair in
  its block (§6.5). A project on the instance's provider reads its limits and cannot change them.
- **Which scopes a delivery counts in.** Through the instance's provider: the project's and the
  instance's, and it must fit in both — the project's is reserved first and given back when the
  instance's refuses. Through the project's own account: the project's only. The row's `notes`
  say which refused: `quota_project` or `quota_instance`.
- **Counted with no limit.** Usage is counted whether or not a limit is set; a limit set in the
  middle of a month does not start from zero.
- **One counter a month.** The counter is keyed by scope, month and kind, not by provider: a
  project that gains or loses its own block in the middle of a month keeps counting in the same
  row.

- **Atomic.** Several processes deliver in parallel, each with several workers; a count of delivery
  rows read before the call lets two of them spend the last unit. Usage is a counter row per
  (scope, month, kind), reserved with one statement that succeeds only if it fits
  (`UPDATE … SET used = used + $n WHERE used + $n <= limit`) — before the provider is called (P13).
- **SMS** reserves the segments the rendered message has. A rejected or unreachable delivery
  returns its reservation.
- **Voice** cannot know its length in advance. A call reserves **one minute** when it is placed;
  the status callback's duration adjusts it by `ceil(duration_s / 60) - 1`: a call that was never
  answered (`duration_s = 0`) gives its minute back. The adjustment goes to the month of the
  delivery's `created_at` (UTC), not of the callback, and is **unconditional** — the minutes were
  spoken, so it is not refused for exceeding the limit; `used` never goes below zero. Without
  callbacks (no `public_base_url`) a call counts one minute — the settings say so beside the quota.
- **What else counts.** A verification code spoken by a call (§4.2) counts as one **call**, in
  the scope its SMS would have counted in. Verification codes of users and the instance's test SMS count against the
  **instance** SMS quota; channel-number verification and a project override's test SMS (§6.5)
  against the project's. A reply to an inbound SMS counts against the scope of the route key the
  request arrived on (§5.1): the instance's, or the project's when the project has its own
  provider account. None of them is
  subject to the storm guard — they have their own limits (§4.2, §5.2).
- **A spent quota refuses more than alerts.** A verification code and a test SMS are refused with
  the server's sentence, in the scope they count in. A reply to an inbound SMS is not sent — and
  **the acknowledgement or the snooze it would have confirmed is still made**: the person acted,
  and the incident must not wait for a message the instance cannot pay for.
- **Warning.** By email, at 80 % and again at 100 %, each once per month per scope **and kind**:
  to the members who hold the project-admin role on that project for a project's quota — not
  organisation or global admins — and to the global admins for the instance's. A warning is about
  money already spent and is sent whatever the quiet hours of its readers; it is mail, not a phone.
  **A changed limit is judged anew.** Saving a limit that differs from the stored one — raised,
  lowered or removed — clears, in the same transaction, what this month's counters of that scope
  and kind remember of the old one: the mark of a refusal, and a warning sent for a threshold the
  usage does not reach under the new limit (`100` stays only while usage is at or above the new
  limit, `80` only while it is at or above 80 % of it). A refusal under a limit of 10 must not mail
  "the limit is reached" about a limit of 1,000, nor spend the month's two warnings on it.
- **The read-out.** Both usage reads (§9) answer `{ month, resets_at, sms_segments: { used, limit,
  warned }, call_minutes: { used, limit, warned } }` — `month` in UTC, `limit` `null` for none,
  `warned` the highest warning sent this month (`null`, `80` or `100`). The instance's read also
  lists `own_provider_projects: [{ project, slug, sms_segments, call_minutes }]`: a project on its
  own account is not in the instance's count, and the global admin would otherwise not know it
  exists.

### 6.2 Storm guard (FR-041a)

At most **5** phone messages per destination number per incident per hour, and at most **20** per
destination number per hour across incidents (**AUTHOR'S CALL**, both configurable in §4.1).
Beyond that the delivery is `storm_limited`. A flapping monitor must not ring one phone sixty
times.

- Counted from `phone_deliveries` by the number's hash (under every configured key, D35), inside
  the reservation transaction, over the rows that hold a slot: `sending`, `sent`,
  `provider_rejected` and `outcome_unknown`. `sending` must be in the count: the reservation
  commits before the HTTP call (D33) and its advisory lock on the hash ends with that commit, so
  for the seconds a call is in flight the reserved row is the only thing a second worker can see.
  Counting only finished rows would let every parallel worker take the last slot (P13). A call
  that ends `provider_unreachable` frees its slot.
- "Per incident" needs an incident. A delivery for a monitor whose incident is not found yet (D32)
  is counted against the **monitor**; a service's health or recovery alert whose incident is not
  found, against the **service**; one without any subject of that kind (a burn alert) only
  against the per-number limit.
- In FR-041a there is no fallback channel: a storm-limited delivery is recorded, counted in the
  metric and shown in the Phone panel, and that is all (D26).
- A project's own block carries its own two limits (§6.5, FR-041c). The **count** is over every
  slot-holding row of the number, across projects, as above — a phone does not ring less because
  two projects share it; the **limit** applied is that of the project whose delivery is being
  reserved.

### 6.3 Fallback, never silent (FR-041c)

A phone channel may name a `fallback_channel_id`: a non-phone channel of the same project. It is a
typed column with a composite foreign key on `(project_id, fallback_channel_id)`, `ON DELETE SET
NULL`, and a CHECK against self-reference; that the target is not a phone channel is checked at
write and again at send. It is a tenant reference and is registered where those are
(`internal/store/tenantreferenceowners_test.go`,
[`cross-contract-conformance.md`](cross-contract-conformance.md)).

Every delivery that is **deliberately not phoned** — `telephony_disabled`,
`voice_unsupported_by_provider`, `storm_limited`, `quota_exceeded`, `quiet_hours_deferred` — and,
by the owner's decision of 2026-11-23, every delivery **the provider did not take** —
`provider_rejected`, `outcome_unknown` — is delivered to the fallback channel with the reason
prepended. A refusal reaches nobody, and "recorded" is not "told"; an unknown outcome may have
reached the person, and a second copy in a team channel costs less than a page nobody got.
`provider_unreachable` is not handed over — the event fails and the outbox tries the phone again —
and neither is `not_deliverable`, whose channel was never a route. For the first two reasons a
live fallback is also what keeps the channel a route (D31 rule 1).

**Which obstacle is named.** When several hold at once they are judged in one order, for a first
delivery and for a retry (§5.4): telephony off or a provider that cannot call; then quiet hours;
then the storm guard; then the quota. A row has one reason, and an alert that would not ring
anyway reserves no slot and no quota.

The outcome is `fallback_status`, beside `reason` and never instead of it:

| `fallback_status` | Meaning |
| --- | --- |
| `none` | the channel names no fallback |
| `delivered` | the fallback accepted it — this is what makes the delivery count as `Delivered` (D20) |
| `failed` | the fallback's delivery failed; the event fails, the outbox retries, and the retry redoes **only** the fallback for this row |
| `unavailable` | the fallback is deleted, disabled or itself a phone channel |

Without a delivered fallback the reason is still recorded and counted (P7), and D31 says what the
service sees. A row that was phoned has no `fallback_status` at all (§4.5), and the row stores which
channel took the fallback.

**One message per event and fallback channel.** Several phone channels of one event that name the
same fallback — five people asleep, one team channel — produce **one** message there, not one
each. Every row that shares it takes that message's outcome; a retry of a failed one redoes the
fallback once. A fallback that is also a direct recipient of the event still gets the fallback
message beside its own: it says something the ordinary one does not.

**The message.** The reason lines, then a line break, then the channel's ordinary text of the
event — the text the channel would receive on its own, its names cleaned and cut as in every alert
text (FR-044 D4). The whole message is then bounded **as one text** by the channel's limit
(FR-044 D5: 4,096 UTF-16 units in Telegram, 4,000 characters in Slack and a webhook's `text`); the
reason lines are at the top, so a cut takes the end of the event's text and never a reason. One
line per phone channel, in the order of the channels' names:

| Reason | Line |
| --- | --- |
| `telephony_disabled` | `📵 Not phoned via "<name>": phone alerts are off for this project. Sent here as its fallback.` |
| `voice_unsupported_by_provider` | `📵 Not phoned via "<name>": the provider in use cannot place calls. Sent here as its fallback.` |
| `storm_limited` | `📵 Not phoned via "<name>": too many phone alerts in the last hour. Sent here as its fallback.` |
| `quota_exceeded` | `📵 Not phoned via "<name>": the monthly phone quota is spent. Sent here as its fallback.` |
| `provider_rejected` | `📵 Not phoned via "<name>": the provider refused the message. Sent here as its fallback.` |
| `outcome_unknown` | `📵 Possibly not phoned via "<name>": the provider did not confirm the message. Sent here as its fallback.` |
| `quiet_hours_deferred` | `📵 Not phoned: quiet hours. Sent here as a fallback.` — **one line however many rows, and no channel named**: phone channels are named after people, the fallback is often a team's channel, and whose night it is is nobody's business there (D22's concern) |

`<name>` is the phone channel's name, normalised as a name is in an alert text. **At most ten
lines**, then `📵 … and N more phone channels were not phoned.`: a chat channel caps one message
(4096 characters in Telegram), and a message that never fits would fail on every attempt. For the
same reason a `<name>` longer than 60 characters is cut to 60 and ends in `…`. A channel's name is
at most 120 characters at the doors since FR-044, and an older one may be longer. The quiet-hours line, when there is one, is the **first** of the ten, so
that it is never among the "N more". No line carries a
number, a window, a time zone, a quota figure or a code. The words say "for this project" and "the
provider in use", never "this instance": under a project's own block the other would be false,
and the SPA's words for the same reasons follow (§6.5).

- **A webhook fallback** keeps the keys and the `event` of the event's ordinary body; the lines
  are inside `text` only. A new key would change the payload's shape for every receiver.
- **An email fallback** keeps the event's own subject — the subject is the first line of the text
  (`internal/mailer/message.go`), and a prepended line would become the subject of every such
  mail. The lines open the body.

**On the channel.**
- `fallback_channel_id` may be set by whoever may edit the phone channel (D28), to any enabled
  non-phone channel of the project.
- **A channel that is a fallback is not deleted**: `DELETE` answers 409 `fallback_in_use` with the
  phone channels it backs (`[{ id, name }]`), and changes nothing. Revision 14's `ON DELETE SET
  NULL` would have taken a phone channel's fallback — and, with telephony off, its route — without
  a word. The foreign key keeps `SET NULL` for the cascade of a project's deletion, where every
  channel goes.
- The channel's read gains `fallback_channel_id` and `fallback_live` (false when none is named or
  the named one is not live), so that the SPA's "this is the only route" warning does not
  recompute a route rule; and `deliverable` gains `via: "fallback"` on a channel that is a route
  only through its fallback, with the reason that would otherwise disqualify it.

### 6.4 Quiet hours (FR-041c)

Per user, on `PATCH /api/v1/me/phone/preferences`: `quiet_hours: { "tz", "start", "end" }` or
`null`.

- `tz` is an IANA zone name the server can load; `start` and `end` are `HH:MM` wall-clock times in
  it. A window may cross midnight (`23:00`–`07:00`). `start = end` is refused (it would mean "never"
  or "always", and neither is what a person typing it meant). The window is evaluated in wall-clock
  time, so on a daylight-saving change it is an hour longer or shorter, as the clock on the wall is.
- During the window a `user`-mode channel delivers only what D17 lets through. Everything else is
  `quiet_hours_deferred` and goes to the fallback channel (§6.3).
- For D23, a service incident without `impact_basis` (opened before FR-042) grades `down` as not
  `critical`: a paged `unknown` on it does not break quiet hours.
- Deferred alerts are **not** queued and replayed in the morning (a stale DOWN at 08:00 is noise —
  **AUTHOR'S CALL**, supported by the review).
- A `number`-mode channel has no quiet hours: a shared phone belongs to whoever is on shift.
- **They live with the number.** Quiet hours can be set only while a number is stored; replacing
  the number keeps them; `DELETE /api/v1/me/phone` removes them with it, and the SPA's
  confirmation says so. The SPA offers the browser's time zone as the default and saves nothing
  until Save.
- **In force now.** The read carries `quiet_hours.active`, computed by the server — the reader's
  clock is not asked, for the reason §5.5 gives.
- **Whose business.** A person's quiet hours are returned to that person only. An operator learns
  of them through a `quiet_hours_deferred` row on an incident and nowhere else. A change of them
  is not audited: it is a person's own preference, as the language is.
- **A delivery that rang through** — a call or an SMS — carries `notes:
  quiet_hours_broken:<rule>` — `critical`, `escalation_step` or `unknown_critical` (D17, D23) — so
  that an operator can tell why a phone rang or buzzed at night.

### 6.5 Per-project provider override (FR-041c)

A project admin may store a project telephony block with the same fields as §4.1 (minus
`public_base_url`, which is per instance because the inbound URL is). Delivery for that project's
channels uses it — it is the project's **effective** configuration for D27's barrier, for D3's
voice rule and for the inbound routes (§5.1). **The instance's switch stays the master switch**
(the owner's decision of 2026-11-23, replacing "whatever the instance block says"): a project's
block chooses the account, and its own `enabled` can switch that project off, but no project's
telephony is in effect while the instance's is off (D31 rule 1). A person's own number is
verified through the instance's provider, `GET /api/v1/me` speaks of the instance, and the global
admin keeps one switch that stops every phone the instance pays for or answers for. The cost,
named to the owner: an instance whose projects all bring their own accounts still needs one of
its own. Quotas then count against the project only, and the block carries the project's own pair
of limits (§6.1) and its own storm limits (§6.2) — **a storm limit the block leaves empty is the
instance's**, read at delivery, not a default of its own: a project that brings an account must
not ring a number more often than the global admin allowed by leaving two fields blank. Encrypted per project, AEAD-bound to the project id like project secrets,
and covered by `cerbix reencrypt`. A "send test SMS" action exists here too, to the calling
admin's own verified number; it counts against the project's quota. A project on the instance's
provider has no test SMS of its own.

- **The read.** `GET /api/v1/projects/{projectID}/telephony` answers `{ own, effective }`.
  `effective` is `{ enabled, can_call, inbound_state, own_block }` — what a channel editor needs
  to know whether the project can ring and call, and nothing of the instance's secrets or
  figures; it is returned to `project:write`. `own` is the block in the shape of §4.1's read
  (secrets as `*_set`, `encryption_key_configured`, and `inbound` with its state and three URLs,
  §5.1) for `project:manage`, and `null` for anyone else or when there is no block —
  `effective.own_block` tells the two apart.
- **Its own inbound key.** `POST /api/v1/projects/{projectID}/telephony/regenerate-routes`
  (`project:manage`) does for the project's key what the instance's action does, audited as
  `project.telephony.routes.regenerate`.
- **A save or a removal that leaves services without a route** answers the 409 of §4.1, with the
  same `confirm_unroutable`.
- **Removing the block, or switching it to a provider without inbound**, takes its route key with
  it — a request on the old key gets the 403 of an unknown key — and closes, in the same
  transaction, the open reply codes that were issued through it.
- **A fixed number's spoken code** is in the `voice_language` of the effective configuration, not
  the instance's.
- **Audit.** `project.telephony.update` and `project.telephony.delete`, target `telephony ·
  project <name>`. A quota change is not told apart from any other save, here or in the
  instance's `settings.telephony.update`.
- **Words.** `telephony_disabled` and `voice_unsupported_by_provider` do not say whose switch or
  whose provider it is, and neither do the SPA's words for them: "for this project", "the provider
  in use".

## 7. Data protection

- **Numbers in full: nowhere on read** (D35). API responses, the owner's own included, carry a
  mask. Logs and metrics carry `channel_id`, `user_id` and a mask at most; an audit target carries
  no number.
- **At rest**: ciphertext, keyed hash, mask (D35). Telephony cannot be enabled without the at-rest
  key (D29).
- **Provider answers**: status and code, no text (D34).
- **User text in messages** is normalised and encoded for the medium it lands in (§4.4).
- **Recipients**: the recipient list shows who has a verified number, never the number (§4.3).
- **Deleting a user** deletes their number (`ON DELETE CASCADE`) and disables their channels with
  a visible reason (§4.3).

## 8. Schema (sketch — the builder owns the exact DDL)

Marked with the part that needs it.

- (a) `user_phones (user_id PK FK users ON DELETE CASCADE, number_enc, number_hash UNIQUE,
  number_masked, verified_at NULL, language NULL, quiet_hours jsonb NULL, updated_at)`.
- (a) `phone_verifications (id, subject_kind user|channel, subject_id, number_hash, code_hash,
  attempts, expires_at, created_at)` — short-lived, purged by the scheduler.
- (a) `notification_channels` gains `recipient text NULL`, `recipient_user_id uuid NULL REFERENCES
  users ON DELETE SET NULL`, `number_enc`, `number_hash`, `number_masked`, `number_verified_at`,
  `disabled_reason text NULL`, and (c) `fallback_channel_id uuid NULL` with the composite foreign
  key of §6.3. CHECKs: the phone columns are NULL for the four existing types; `recipient` is set
  for `sms`/`voice` and decides which of `recipient_user_id` / `number_*` may be set.
  `notification_channels_type_chk` is widened to add `sms`, `voice` (the 00013 pattern: drop and
  re-add the constraint; the Down refuses while phone channels exist rather than deleting them).
- (a) `phone_deliveries (id, project_id, channel_id, outbox_event_id NULL, incident_id NULL,
  monitor_id NULL, monitor_seq bigint NULL, service_id NULL, user_id NULL, number_hash,
  number_masked, kind sms|voice,
  alert_kind, reason, notes, provider_status NULL, provider_code NULL, provider_ref NULL, segments,
  attempts, service_state NULL, escalation_step int NULL, created_at, updated_at)`, and (b) `ack_code NULL`, `ack_open boolean NOT NULL DEFAULT
  false`, `callback_status NULL`, `duration_s NULL`, `retry_at NULL`, `retry_claimed_at NULL`, `retry_of uuid NULL UNIQUE`,
  and (c) `fallback_status NULL` and `fallback_channel_id uuid NULL` (`ON DELETE SET NULL`). Retention 90 days. Indexes: unique `(outbox_event_id, channel_id)
  WHERE outbox_event_id IS NOT NULL` (D33) — `outbox_event_id` is a plain uuid, not a foreign key;
  unique `(number_hash, ack_code) WHERE ack_open`; `(number_hash, created_at)` for the storm guard.
- (b) `phone_actions (id, project_id, incident_id FK ON DELETE CASCADE, user_id, delivery_id,
  action ack|snooze, via sms|voice, minutes NULL, created_at)`.
- (b) `incidents.monitor_seq bigint NULL` — the monitor's `state_sequence` when its auto-incident
  was opened, raised when the incident goes on covering a later outage, both under the lock of
  D32; NULL for every other incident and for one opened
  before the column existed. Never serialised (P14).
- (c) **The down migration of part (c) refuses while there is something to lose**, the limits
  among it: any of the four quota limits in the instance's telephony settings — a binary of part
  (b) does not read them, and its first save of those settings would erase them. A project's
  route key is not something to lose once its block is gone: after the refusals have passed, the
  Down deletes every `telephony_routes` row of scope `project` itself, so that a key removed with
  its block cannot come back when the migration is applied again.
- (b) **The down migration refuses while there is something to lose**: a `phone_actions` row, an
  incident with a snooze or an accumulated pause, a delivery row closed as `incident_settled` —
  as part (a)'s refuses. A rollback that drops what people did from their phones, and makes an
  open incident's ladder fire the steps it was holding, is done after deleting that by hand.
- (a) `incidents.ref text NOT NULL UNIQUE DEFAULT <a database function>` (D21, D27): eight Crockford
  base32 characters, generated in the database so that an `INSERT` that does not name the column —
  every insert of an older binary — still succeeds. Backfilled by the migration. The function draws
  candidates until one is not in the table, so a collision is not left to the unique constraint.
  Two inserts that draw the same value at the same moment can still meet there, and **no retry is
  added for that**. Revision 4 asked `createIncident` to retry; it cannot without a savepoint — a
  unique violation aborts the transaction it is in — and incidents are also inserted by
  `OpenServiceIncidentTx` (`internal/store/serviceincidents.go`), inside the evaluator's batch
  transaction. Every writer already has a retry above it: the reconciler tries again after 250 ms,
  the evaluator on its next pass, a person or an Alertmanager on the next request. For two
  concurrent draws of one value out of 2^40 that is enough, in the new binary and in an older one.
- (b) `incidents.escalation_snoozed_at timestamptz NULL`, `escalation_snoozed_until timestamptz
  NULL`, `escalation_paused_total interval NOT NULL DEFAULT '0'`, `escalation_paused_at_step
  interval NOT NULL DEFAULT '0'` (§5.3). With all four at their defaults `pause` is zero and both
  ladder queries compute what they compute today.
- (b) `telephony_routes (route_key PK, scope instance|project, project_id NULL)` for §5.1.
- (c) `phone_quota_usage (scope_kind instance|project, scope_id, month, kind sms_segments|
  call_minutes, used, PRIMARY KEY (scope_kind, scope_id, month, kind))`, with what the two
  warnings of §6.1 need to be sent once.
- (a) `instance_settings.telephony` (secret fields encrypted), with `enabled` and `provider`
  readable by the SQL predicates of D31 (D36); (c) `project_telephony`, the same.
- None of this touches `heartbeats`; every table is an ordinary table in both storage modes.

**An older binary on this schema** (D27): its incident inserts work (the `ref` default); its ladder
queries ignore the snooze columns and fire deferred steps early; its dispatcher fails an event that
has a phone channel among its recipients. The runbook's order — telephony on last, phone channels
off first — is what keeps the third from happening.

## 9. Surfaces

API — OpenAPI first, then `npm run gen:api`. A single channel is mounted flat, under
`/api/v1/notification-channels/{channelID}`, as its PATCH and DELETE are today; only the collection
is under the project. `internal/api/requestcontract_test.go` checks one registry today (the status
page's request contracts); the new request bodies need a registry of their own beside it.

| Part | Method and path | Permission | Notes |
| --- | --- | --- | --- |
| a | `GET`, `PUT /api/v1/settings/telephony` | global admin | secrets as `*_set` booleans; blank keeps; `headers_clear`; `encryption_key_configured` on read; 409 with `services_without_route` unless `confirm_unroutable` (§4.1) |
| a | `POST /api/v1/settings/telephony/test-sms` | global admin | to the caller's verified number |
| a | `PUT`, `DELETE /api/v1/me/phone`; `POST /api/v1/me/phone/verify`; `POST /api/v1/me/phone/verify/send` | signed-in human | `verify/send`: a new code to the stored number; `via: sms \| voice` on every send of a code (§4.2) |
| a | `PATCH /api/v1/me/phone/preferences` | signed-in human | language (a); quiet hours (c) |
| a | `GET /api/v1/me` | — | gains `phone: { number_masked, verified, language }`, `telephony_enabled`, `telephony_can_call` and `telephony_voice_language`; `quiet_hours` from (c) |
| a | `POST /api/v1/projects/{projectID}/notification-channels`; `PATCH`, `DELETE /api/v1/notification-channels/{channelID}` | D28 | the typed fields of §4.3 |
| a | `POST /api/v1/notification-channels/{channelID}/verify/send`; `POST /api/v1/notification-channels/{channelID}/verify` | `project:manage` | `number` mode; `via` on the send (§4.2) |
| a | `GET /api/v1/projects/{projectID}/phone-recipients` | `project:write` | §4.3 |
| a | `GET /api/v1/notification-channels/{channelID}/phone-deliveries` | `project:read` | last 50 |
| a | `GET /api/v1/incidents/{incidentID}/phone-activity` | `project:read` | deliveries; from (b) `actions` and `snooze` (§5.5) and the delivery fields of §4.5 |
| a | `GET /api/v1/incidents/by-ref/{ref}` | `project:read`, after the 404 step | D21 |
| b | `POST /api/v1/telephony/{route_key}/sms`, `/voice/gather`, `/status` | provider signature | form bodies, TwiML answers (§5.1) |
| b | `POST /api/v1/settings/telephony/regenerate-routes` | global admin | answers the new `inbound` object (§5.1) |
| b | `GET /api/v1/settings/telephony` | global admin | gains `inbound: { state, sms_url, gather_url, status_url }` (§5.1) |
| c | `GET /api/v1/projects/{projectID}/telephony` | `project:write`; `own` for `project:manage` | §6.5 |
| c | `PUT`, `DELETE /api/v1/projects/{projectID}/telephony`; `…/telephony/test-sms`; `…/telephony/regenerate-routes` | `project:manage` | §6.5; 409 `services_without_route` unless `confirm_unroutable` |
| c | `DELETE /api/v1/notification-channels/{channelID}` | as in (a) | 409 `fallback_in_use` for a channel some phone channel names as its fallback (§6.3) |
| c | `GET /api/v1/settings/telephony/usage`; `GET /api/v1/projects/{projectID}/telephony/usage` | global admin; `project:read` | quota read-out |

There is no "test this channel" action for a phone channel, as there is none for the other channel
types today; the test SMS of the settings is the only test send.

Audit actions added: `settings.telephony.update`, `user.phone.set`, `user.phone.verify`,
`user.phone.delete`, `incident.snooze`, `project.telephony.update`, `project.telephony.delete`, `project.telephony.routes.regenerate`,
`telephony.routes.regenerate`; `incident.acknowledge` gains the `via=` suffix (§5.2).

Channel writes are **not audited at all today** — `internal/api/handlers_notifications.go` and
`internal/store/notifications.go` write no audit row; revision 3 said otherwise. A phone channel
binds a person or a number to paging, so its writes are audited from FR-041a:
`notification_channel.create`, `.update`, `.delete` and `.verify`, for channels of type `sms` and
`voice`, with the target `channel <id> · <type>` and never a number. The four existing types stay
unaudited here: closing that gap is its own change, not a side effect of this one (AUTHOR'S CALL).

SPA — **a mock must be approved before any frontend code**; one mock per part:

1. (a) Settings → Administration → Telephony: provider form, test SMS, encoding, storm limits, the
   warnings before switching telephony off or to a provider without voice (§4.1); (b) the inbound
   URLs; (c) quotas and usage.
2. (a) Profile → Phone: add, verify, language; (c) quiet hours.
3. (a) Channel editor: `SMS` / `Voice call`, recipient mode, the recipient picker, verification
   state, "not a route" with its reason, the warning when it is a service's only route; (c) the
   fallback channel.
4. (a) Incident page: the **Phone** panel (§5.5); (b) acknowledgements and snoozes in it.
5. (a) `/i/:ref`: the redirect, what a signed-in user without access to the incident sees, and the
   return to the link after an SSO sign-in (D21).
6. (c) Project settings → Telephony: the override, its test SMS, the project's usage.

Metrics — labels are low-cardinality by rule (`internal/metrics/metrics.go`), so no project id is
one: `cerbix_phone_deliveries_total{kind,provider,reason}`,
`cerbix_phone_inbound_total{kind,result}`, `cerbix_phone_quota_events_total{scope,kind,event}`
(`scope`: `instance`, `project`, `storm`; `event`: `warn_80`, `exceeded`),
`cerbix_phone_voice_retries_total{result}` (`abandoned`, §5.4), and
`cerbix_phone_instance_quota_used{kind}` — a gauge read from the database, exported by the
scheduler leader and cleared on step-down like the other leader gauges. Per-project usage is an API
read-out, not a metric.

## 10. Acceptance invariants

- **P1** — No SMS or call is ever sent to a number that is not verified, except the verification
  code; and the destination of a `generic_http` request cannot be altered by any user-chosen text.
- **P2** — A phone delivery is subject to exactly the suppression the same alert gets on a Slack channel
  (silence, maintenance, dependency ancestors, escalation flat-down); proven by a table test that runs
  every suppression case against both channel types.
- **P3** — Telephony credentials and full numbers never appear in an API response, a log line, a
  metric label, an audit target, an export bundle or a dispatch carrier.
- **P4** — A `user`-mode channel resolves the number at send time; changing or deleting the number
  takes effect on the next delivery with no channel edit.
- **P5** — `generic_http` cannot be the provider of a `voice` channel: refused at write time against
  the project's effective provider, and not phoned at send time.
- **P6** — A delivery that cannot be made carries a reason from the closed set in §4.5; none is
  reported as `sent`.
- **P7** — No alert disappears without a trace: every alert a phone channel was handed (§4.5) and
  did not send has a row, a metric count and — when it belongs to an incident — a line in that incident's
  Phone panel.
- **P8** — A voice retry happens at most once per delivery, never for a resolved or acknowledged
  incident, never for a delivery without an incident, and never moves the ladder.
- **P9** — A message never offers an action that cannot work: no `ACK` text or keypress prompt without
  an active inbound path and a user-bound delivery.
- **P10** — An inbound request with an unknown key, an inactive configuration or a signature that
  does not verify changes nothing and gets the same 403 in all three cases; the signed URL is built
  from configuration, not from request headers.
- **P11** — Acknowledgement and snooze by phone require the sender's number to be the user's CURRENT
  verified number and the user to hold acknowledge permission on the project at reply time.
- **P12** — Snooze defers only the ladder, is capped at 4 h in total per incident, and the deferred
  step re-checks FR-023's pageability predicates when it fires.
- **P13** — Quota and storm limits are enforced before the provider is called and hold under
  concurrent deliveries from several processes: N parallel deliveries against a limit with one unit
  left produce one provider call.
- **P14** (NFR-034) — For a project with no phone channel, before and after FR-041: the rows
  enqueued in `outbox_events` (topic and payload bytes), the webhook request bodies, the text sent
  to every channel, and the escalation steps fired with their times are equal. `domain.Incident`'s
  JSON is unchanged for every project (D21). Not compared, because they are additive: new columns
  at their defaults, new API fields, new routes.
- **P15** — A phone channel receives exactly the alerts in D18's table; a test enumerates every
  outbox topic and every predicate of the table and asserts it.
- **P16** — An outbox event retried N times produces at most one **accepted** provider call per
  channel; a row left in `sending` is never answered with a second call and never stays in
  `sending` (D19, D33).
- **P17** — A snoozed ladder resumes with its step spacing preserved, including when a snooze
  replaces another and when the incident was not selectable at the moment a snooze ended; a
  `repeat_last` is held for as long as the snooze lasted; no step fires twice and none is skipped.
- **P18** — A phone delivery that reached nobody never credits service coverage (D20), and does not
  make the service re-announce: a service alert whose only route was deliberately not phoned is
  enqueued once per episode, not once per evaluation (D31).
- **P19** — No phone event appears in `incident_updates`, on the public status page, in the incident
  history, in a feed, in the payload of an incident event's webhook or in subscriber mail (D22).
  A webhook channel that is a phone channel's fallback receives the fallback's line inside `text`
  (§6.3): that is an alert delivered to an operators' channel, not a phone event published.
- **P20** — A phone channel that is not deliverable by configuration is not a route: a service whose
  only channel it is withholds its onset as an unroutable service does and does not hold its
  members' alerts; making the channel deliverable produces the announcement (D31).
- **P21** — Nothing in a monitor's phone delivery depends on the incident row existing when the
  message is sent. By part: (a) the send happens either way, only the link can be absent and then
  the row says so, and the row is attached to the incident once it opens; (b) the ACK code is
  issued and works either way, and is closed with the incident either way; (c) the quiet-hours
  decision is the same either way (D32).
- **P22** — A phone channel cannot be created while telephony is not enabled for its project, and
  telephony cannot be enabled, nor a number or credential stored, without the at-rest key (D27,
  D29).

## 11. Test matrix (written before the code)

Store tests need no storage-mode branching — every new table is an ordinary table — and run in both
modes in the ordinary suite. The fake `Provider` records calls; the E2E stub provider is a container
that accepts outbound messages and calls and can send **signed** inbound requests back.

| Part | Layer | Cases | Invariants |
| --- | --- | --- | --- |
| a | Domain — message | septet counting incl. the two-septet characters; one and several segments in both encodings; a character outside the BMP; truncation order; link omitted; transliteration never empties a name; normalisation of control characters and line breaks; XML escaping in `<Say>`; no `ACK` text in part (a) | P9 |
| a | Domain — `generic_http` | JSON and form encoding of each placeholder; the injected-recipient name stays one value; a template with a placeholder outside a value is refused | P1 |
| a | Store — routes | each way a phone channel is not a route (unverified, recipient gone or not eligible, telephony off, voice under `generic_http`) × `routablePredicate` (both halves), `resolveServiceRecipientsTx`, step resolution; a service whose only channel becomes a route announces; a step with a **disabled Slack** channel is enqueued exactly as before | P20, P14 |
| a | Store — number at send | a `user` channel after its user replaced the number, verified the new one, deleted it: the next delivery goes to the new number, or the channel is no route — with no channel edit | P4 |
| a | Outbox — coverage | service alert × {delivered, each rule-3 reason of part (a), not a route at send}: credited / neither / condemned; the neither case evaluated five more times enqueues nothing; a snapshot of one text and one phone recipient raises no `service_alert_recipient_missing` | P18 |
| a | Outbox — reasons | every row of §4.5 that belongs to part (a) produced by its cause; each answer class of the classification table for both providers; no reason outside the set; none of them reported as `sent` | P6 |
| a | Trace | each not-`sent` outcome of part (a): the row, the metric count, the line in the incident's Phone panel | P7 |
| a | Outbox — D18 | every topic and every predicate of the table, against an `sms` and a `voice` channel | P15 |
| a | Outbox — retries | an event retried five times with one phone and one text channel: one accepted provider call; a `sending` row met at 10 s and at 30 s is not called and fails the event, and at 70 s closes as `outcome_unknown`; the leader's pass closes an orphaned one and leaves alone a row on its fourth attempt whose call is in flight; `provider_unreachable` is called again on the same row; the time budget of D33 with three phone channels | P16 |
| a | Outbox — monitor race | DOWN delivered before the reconciler opens the incident, and after: same send, link present only in the second, `no_incident_ref` in the first; reservation and incident opening run concurrently on PostgreSQL in both orders: the row always ends with the incident's id; a row of an earlier outage and a burn-alert row of the same monitor are not attached; recovery delivered before and after the reconciler resolves: the same incident linked; a recovery with only an older resolved incident: no link, and no note when `auto_incident` is off; the stored event's payload bytes unchanged | P21, P14 |
| a | Suppression | the P2 table, both channel types | P2 |
| a | Storm guard | N concurrent deliveries to one number at the limit, on PostgreSQL under `-race`: exactly the allowed number of provider calls; per-incident and per-number limits; the monitor-as-subject case | P13 |
| a | API | D28's matrix, create and update; `number` channel created disabled and unenablable before verification; number change clears it; nothing but a verification code is sent to an unverified number; the recipients endpoint for an editor and an admin; by-ref 404 before 403; no response carries a number; the audit rows of a phone channel's writes and none for a Slack channel's; deleting a user disables their channels with the reason; `telephony_enabled` on `GET /api/v1/me`; (SPA) the Phone panel absent with telephony off and no deliveries; an SSO sign-in started from `/i/:ref` returns to it, and an off-site return address is refused | P1, P3, P22 |
| a | Settings | secrets kept on a blank write; `headers_clear` removes the stored headers and is refused together with new ones; `encryption_key_configured` on read; a save that would leave a service without a route answers 409 with the list and changes nothing, and is saved with `confirm_unroutable`; refusal without the at-rest key; no YAML seed; `cerbix reencrypt` covers the new ciphertexts and recomputes hashes; between the key change and the reencrypt a number is still matched and still unique | P22 |
| a | API — what the SPA draws | a channel read by a viewer carries `recipient_display_name` and no email, also for a recipient without access, and `null` after the user is deleted; `only_route_for` agrees with the route predicate for a channel that is, is not and stops being a service's only route; a delivery carries its subject, `service_state`, `escalation_step` and the recipient's name, and `subject: null` after the monitor is deleted; a `storm_limited` row names its limit in `notes` for each of the two limits; `telephony_voice_language` on `GET /api/v1/me`; `verify/send` sends to the stored number under the limits of the first send and answers 409 without a number or once verified | P3 |
| a | Code review of the backend | a `voice` channel under `twilio` with a Messaging Service SID: refused at creation and enabling, `deliverable` false with the reason, not a route in both predicates, in the 409 of the settings save and at send; a token whose list is only `project:manage` creates, updates and deletes a `number` channel; the leader's stale pass against a cascading delete of a channel, a project and an organization: no deadlock, no 500; an event with a slow text channel and a phone channel: the call is placed within the first attempt; the hourly code limit across several `number` channels of one sender; no code to a verified channel; a code spent by 5 attempts does not hold a number; a retried delivery carries the second attempt's person, number and notes; a malformed id in the channel and incident routes answers 404; the incident's phone activity oldest first; `transport_class` on the test SMS for each class | P4, P5, P7, P13, P16, P20 |
| a | Verification by a call | `via: voice` on each of the three sends: one call placed, no SMS, the code spoken twice digit by digit and no `<Gather>`; the code verifies as an SMS code does; a code by SMS and a code by a call spend one hourly and one daily allowance; refused with `voice_unsupported_by_provider` under `generic_http` and under `twilio` with a Messaging Service SID, with no code stored and no call; the person's language, then the instance's; no `phone_deliveries` row and no storm count; an unknown `via` is 400; `telephony_can_call` on `GET /api/v1/me` in both states and under a failed read; the number never in a log line of a failed call | P1, P3, P9 |
| a | Store — `ref` | the default never returns a value in use; an insert that does not name the column succeeds, through `createIncident` and through `OpenServiceIncidentTx` | — |
| a | Regression | a project without phone channels through an outage with a ladder: the P14 comparison, captured before the change and compared after | P14 |
| b | Inbound | Twilio's published signature vectors; unknown key, inactive configuration and bad signature all 403 with no row touched; the URL built from `public_base_url` behind a rewritten `Host`; form parsing and the size limit; TwiML content type of every answer | P10 |
| b | ACK | the code against the delivery's subject with the incident opened before and after the send; several open codes; a changed number; a revoked permission; ten wrong codes; already acknowledged (names who); already resolved; the audit target's `via=`; an unacknowledged incident that recovers closes its code, the row sent before the incident existed included, so the monitor's next outage has one open code; a service incident closed by `resolveServiceIncidentTx` closes its codes; `cerbix reencrypt` closes open codes; the `ACK` text and the keypress prompt present only with an active inbound path and a user-bound delivery, and "Press 2" only with a ladder | P9, P11, P21 |
| b | Snooze | 0/+5/+10 snoozed 30 at +3; replaced at +23; the incident unselectable when the snooze ends; the 4 h cap, shortened and refused; `repeat_last` with `renotify_seconds` longer than the snooze, and its **second** repeat one `renotify_seconds` after the first; a step with no target leaves `escalation_paused_at_step` alone; `SNOOZE 45` and `SNOOZE` with one open code and with two; an incident without a ladder writes nothing, a service whose policy was detached included; pageability re-checked at fire time | P12, P17 |
| b | Status | a callback never changes `reason`; a repeated callback is a no-op; (c) `duration_s = 0` returns the reserved minute, and two copies of one callback arriving together adjust the quota once | P6 |
| b | Voice retry | two leaders claiming one row; a leader change during the call; a resolved-unacknowledged incident; a delivery without an incident; the child row keeps the parent's reference | P8 |
| b | Backend of FR-041b | a bare `ACK` and a bare `SNOOZE` with three open codes of one incident act once, on the newest delivery, and with codes of two incidents list them; bad minutes with several codes open name no code, and a wrong code with bad minutes counts as a wrong code; a non-ASCII name on a `unicode` instance is absent from the reply and from a list entry, a shortened name is shortened as in the alert SMS; permission withdrawn and no open incident: the reply of a person with the permission; the cap after a 30-minute snooze replaced at 20 minutes leaves 220; a monitor that recovered and fell again keeps the new outage's code when the old incident's close runs late; a retry whose number never reads is abandoned 10 minutes after `retry_at` with no row and no call | P8, P9, P11 |
| b | Code review of the backend | `no-answer` then `completed` for one row clears the scheduled retry and no second call is placed; a non-terminal or malformed status with a duration writes no `duration_s`, and the `completed` after it does; the reads return `null` for a stored `0`; a late retry of a resolved incident closes `incident_settled` and counts nothing as abandoned; an SMS for an acknowledged incident carries no code and no `ACK` suffix; the old incident resolved by hand after the new outage's DOWN row was written leaves that row's code open when the incident has a `monitor_seq`, and an incident without one keeps the time bound; down refuses with a `phone_actions` row and with a snoozed incident; a signature over an IPv6 `public_base_url` with a port verifies; a path with an empty segment after the telephony prefix logs no key; regenerate answers 501 where the settings do | P3, P8, P9 |
| b | Code review, second pass | a monitor that fell again with the old incident still open: the new DOWN row is reserved unattached and with a code, through the real reservation, and keeps the code when the old incident is resolved by hand; the same with the old incident's resolve committing while the reservation waits for its lock; an already-open incident found by the opener takes the new sequence and the new outage's rows, and a reply with their code acknowledges it; an incident without `monitor_seq` attaches as before; the old incident's resolve arriving while the opener waits for it: nothing is raised and a new incident opens; a reply with the code of a new outage's unattached row acknowledges the still-open earlier incident and closes that code, and a snooze through a code leaves it open for a later `ACK`; a monitor's DOWN without its outage's sequence is refused; acknowledging and snoozing from a phone against a project being deleted, in both orders, on PostgreSQL: no deadlock; a path that leaves the telephony prefix through `..` segments, encoded and not, through the full server stack and for `CONNECT`, logs no key | P3, P7, P21 |
| b | Timeline | after an ACK, a snooze and a not-phoned delivery: no new `incident_updates` row; the public page JSON, each feed and a captured webhook contain none of it | P19 |
| b | API — what the SPA draws | `inbound.state` in each of its four values, and the URLs `null` exactly in two of them; the mail fallback alone leaves inbound `no_public_url`; regenerate answers new URLs, the old key is a 403, the audit target holds no key; a delivery's `ack` in its three values and no response of any endpoint contains a code; `snooze` before, during and after a snooze, with `paused_seconds` across a replaced one | P9, P10 |
| b | Replies | a number nobody holds: an empty response, no row, the metric; a wrong code from a verified number: its reply and the limit; no open code; a reply after the permission was withdrawn holds no project name; every reply is ASCII and names no time of day; the `SNOOZE` mention with and without a ladder, and dropped first when the message does not fit | P9, P11 |
| c | Quotas | N concurrent deliveries against one remaining unit; a rejected delivery returns its reservation; the one-minute rule with and without a callback; a call across a month boundary is adjusted in the month it was placed; an adjustment past the limit is applied; what the non-alert messages count against, a reply on a project's route key included | P13 |
| c | Fallback | each not-phoned reason, `voice_unsupported_by_provider` included × {delivered, failed then retried, unavailable}; the retry redoes only the fallback; a phone channel with a live fallback stays a route with telephony off | P7, P20 |
| c | Quiet hours | each rule of D17 and D23, D24; the same decision with the monitor's incident opened before and after the send; an incident without `impact_basis`; a window across midnight; both daylight-saving changes; `start = end` refused; `number` mode unaffected | P21 |
| c | Override | effective provider for the barrier, the voice rule and the inbound route; **with the instance block off no project's telephony is in effect**, its own block enabled or not | P5, P22 |
| c | Mock of FR-041c | a limit of 0 refused, a limit below the usage stops delivery and reads above 100 %; a two-segment SMS with one segment left; a delivery through the instance's provider that fits the project and not the instance gives the project's reservation back and says `quota_instance`; usage counted with no limit; a code and a test SMS refused on a spent quota, and a reply not sent while its acknowledgement is made; the 80 % and the 100 % mail once per month per scope and kind, to the project's admins only; the instance's read lists projects on their own account; `provider_rejected` and `outcome_unknown` handed to the fallback, `provider_unreachable` and `not_deliverable` not; five phone channels sharing one fallback produce one message with its lines, one quiet-hours line naming nobody, and every row takes its outcome; a retry row's fallback fails finally; quiet hours before storm before quota, for a first delivery and a retry, and a deferred alert spends neither a slot nor quota; a webhook fallback's keys unchanged and an email fallback's subject the event's own; deleting a channel that is a fallback is a 409 naming the phone channels, and deleting the project is not refused; `fallback_live`, `deliverable.via`, `fallback_status` `null` on a phoned row, `fallback_channel_name`; quiet hours gone with the number and kept across its replacement, `active` from the server, returned to their owner only; `quiet_hours_broken` with each of its three rules; the project's read for an editor and for an admin; regenerate of a project's key; removing the block closes its open codes; a project's storm limit against a count across projects | P3, P7, P13, P19, P20 |
| a–c | E2E, dev stack | (a) verify → channel → DOWN → delivery row; (b) signed inbound ACK → incident acknowledged; (c) a spent quota → fallback delivery | — |

## 12. Non-goals

- A telephony account, sender number or billing operated by cerbix.
- Two-way chat over SMS beyond `ACK`, `SNOOZE` and help.
- Resolving or reopening an incident from the phone. An acknowledgement cannot be undone either
  (there is no such operation in cerbix); resolving from a six-digit code, without looking at
  anything, invites closing an outage that is still going.
- Push notifications / a mobile app.
- Snoozing, or cancelling a snooze, from the SPA (§5.5).
- Changing on-call schedules to rotate users instead of channels (D12).
- Phoning for manual or Alertmanager incidents (D30); any change to the Alertmanager receiver.
- Queuing quiet-hours alerts for morning replay (§6.4).
- Re-sending a service alert that was deliberately not phoned once the obstacle is gone (D31).
- A visibility flag on incident updates (D22).
- A mechanism that makes a pre-FR-041 process tolerate phone channels (D27).
- A YAML seed for telephony settings (D36).
- Audit rows for writes of the four existing channel types (§9).
- A `generic_http` gateway that reports failure inside a 2xx response (§4.5).

## 13. Open questions for review

None for the owner: the four questions of revision 2 were decided on 2026-11-16 (D13, D17, D23,
D25).

The second and third review passes agreed with every author's call, D36 and the three departures
of revision 4 included. For the confirming pass, what is new in revision 5: the per-monitor lock
and `monitor_seq` in D32; `outbox_events.created_at` as the recovery's time; no retry for a `ref`
collision (§8) — a different answer from the savepoint the third pass proposed.

## 14. Review history

**Builder check of revision 1 (2026-11-13).** Seven planning questions and five code
contradictions, folded into revision 2 as D15–D21, §4.5, §5.1, §5.3, §7 and P15–P18.

**External review 1 of revision 2 (2026-11-16, against `main` at `31815ae`): CHANGES REQUIRED,
P0 4 / P1 14 / P2 6 / P3 2.** It agreed with D12–D15 and D18–D21 in direction, with D16 and D17 in
part, and judged the a → b → c split sound with the storm guard moved forward. The four blocking
findings were checked against the code by the author; the rest are accepted as described, each with
the reviewer's file and line.

| Finding | Disposition |
| --- | --- |
| P0-1 — no Twilio call protocol, no inbound response format, no correlation for `/voice/gather` and `/status` | **Accepted.** §5.1: inline TwiML, the `d` parameter over a row reserved first (D33), TwiML answers |
| P0-2 — phone notes in `incident_updates` are public, collide with the one-note marker pattern, and need a system door from `internal/api` | **Confirmed** (`IncidentUpdate.PublicRedacted` keeps the body). The owner chose not to write them there at all (D22); `phone_actions` and the Phone panel instead. §5.5, P19 |
| P0-3 — resolved-but-undelivered never re-announces; a phone channel that cannot deliver still suppresses members | **Confirmed**, and resolved differently from the proposal. Condemning on `Delivered == 0` would re-announce on every evaluation — the reviewer's own follow-up note. D31: non-deliverable channels are not routes; a not-phoned route neither credits nor condemns. §4.6, P18, P20 |
| P0-4 — `monitor_transition` can be delivered before the reconciler opens the incident | **Confirmed.** D32, P21 |
| P1-1 — D18 does not split `service_alert` by signal and close reason; §12 claimed Alertmanager incidents phone | **Accepted.** D18 by predicate; D30 |
| P1-2 — the crash window after the provider call, the 8 s first budget, the unique key | **Accepted.** D33 |
| P1-3 — no `escalation_snoozed_at`; replacement, cap and `repeat_last` wrong; no permission or audit for snooze | **Accepted**, with a model that needs no accrual pass. §5.3, §8 |
| P1-4 — voice retry: lock across HTTP, one `provider_ref`, calls about resolved incidents and without an incident | **Accepted.** §5.4 |
| P1-5 — quota race; minutes unknown before the call; `fallback_delivered` overwrites the reason; the fallback reference | **Accepted.** §6.1–§6.3, `fallback_status` |
| P1-6 — membership model, the editor's missing recipient list, create rights, user deletion | **Accepted.** §4.3; the owner decided the rights (D28) |
| P1-7 — inbound: signed URL behind a proxy, 404 under a project override, per-IP limit before verification | **Accepted.** §5.1, P10 |
| P1-8 — `AuditActor` stores no `via`; the acknowledge door returns too little; snooze has no door | **Accepted.** §5.2, §5.3 |
| P1-9 — injection through names into the `generic_http` template, TwiML and the SMS text | **Accepted.** §4.4, P1 |
| P1-10 — there is no existing redaction of provider error text | **Confirmed.** D34: code, not text |
| P1-11 — empty at-rest key, reencrypt, `number_masked` inside `config`, the `smtp_password` contract, a number channel enabled at creation | **Accepted.** D29, D35, §4.1–§4.3 |
| P1-12 — `/i/:ref` has no resolver; `ref` on `domain.Incident` breaks P14 | **Accepted.** D21, P14 |
| P1-13 — burn alerts can never break quiet hours; no API for preferences; masked or full number for the owner | **Accepted.** The owner decided burn (D24); §4.2, §6.4; mask for everyone (D35) |
| P1-14 — the partial index is not DDL; `incidents.ref` breaks an older binary's inserts; mixed versions | **Accepted.** `ack_open`, the database DEFAULT, D27 |
| P2-1 — the em dash, two-septet characters, project name and long base URL | **Accepted.** §4.4 |
| P2-2 — `cerbix_phone_quota_used{scope,kind}` against the label rule and the leader gauge model | **Accepted.** §9 |
| P2-3 — no guess limit for ACK codes; which non-alert messages count | **Accepted.** §5.2, §6.1 |
| P2-4 — redirects, method and URL validation, the effective provider in P5 | **Accepted.** D3, D14, §4.1, P5 |
| P2-5 — §9 too thin for a mock | **Accepted.** §9: routes, six surfaces, audit actions |
| P2-6 — the test matrix misses P12, P13, P15–P18 and two fakes | **Accepted.** §11, D16 |
| P3-1 — D7 points at D11; D17 out of order | **Fixed.** |
| P3-2 — "acknowledge is reversible" | **Fixed.** §12 |

The reviewer's notes on the owner's nine decisions (2026-11-16) are folded in: inbound actions have
their own table (§5.5); the re-announce loop is what D31 rule 3 exists to prevent; the storm guard
in FR-041a records without a fallback and counts against the monitor when the incident is not yet
found (§6.2); the creation barrier reads the project's effective telephony, and `incidents.ref`
has a database default independent of it (D27).

**External review 2 of revision 3 (2026-11-17, against `main` at `72411cb`): CHANGES REQUIRED,
P0 0 / P1 10 / P2 6 / P3 2.** All four blockers of the first pass were judged removed at the level
of the model; of the 26 first-pass findings 16 were closed and 10 closed in part, each remainder
being one of the findings below. The reviewer agreed with every author's call — D12, D14, D15, D18,
D20, D21 outright; D16, D19, D31–D35 and the snooze model on condition of the corrections below.
Every code claim was checked by the author against `72411cb` before it was accepted.

| Finding | Disposition |
| --- | --- |
| P1-1 — adding the phone call's counts to the text call's doubles `Requested` | **Confirmed** (`DeliverChannelsReporting` sets it to the snapshot's length). `Requested` counted once. D16, §4.6 |
| P1-2 — `voice_unsupported_by_provider` missing from the fallback list; D31's cost understated: with `renotify_seconds = 0`, and always for burn, the silence is total; telephony off silences a critical outage by day | **Confirmed.** §6.3 gains the reason. Telephony in effect is part of rule 1, so both cases become non-routes. The proposal to copy a YAML seed into the database at start was replaced by having no YAML seed (D36). The cost paragraph of D31 is rewritten |
| P1-3 — "the same predicate" in step resolution would add `enabled` for every type and break P14 | **Confirmed** (`channelInProject` does not test `enabled`). The condition is for `sms`/`voice` rows only. §4.6, and a regression case |
| P1-4 — rows with no `incident_id` leak an open ACK code into the next outage, miss the Phone panel and the voice retry; the recovery link assumes the reconciler ran first | **Confirmed** (the reconciler resolves after the UP event commits). Rows are attached when the incident opens; codes are closed by incident and by monitor; the recovery link takes the open incident first. The link rule differs from the proposal — it uses the event's own time, which the payload has, not the start of the outage, which it has not — and its price is stated. D32, §5.2, §5.4 |
| P1-5 — a retry at 10 s or 30 s meets a `sending` row younger than 60 s; returning success strands it | **Confirmed** (leases of 10 s and 20 s). A retryable error, and a leader pass for orphans. D19, D33, §4.6, P16 |
| P1-6 — the storm guard does not count `sending`, and its lock ends with the reservation's commit | **Accepted.** `sending` and `outcome_unknown` hold a slot. §6.2 |
| P1-7 — `escalation_paused_at_step` is not updated on a repeat, so the pause is added to every later repeat | **Confirmed** (`AdvanceEscalations` moves `last_escalated_at` in both branches). Written with `last_escalated_at`, always and only. §5.3 |
| P1-8 — no keyed hash in `secret.Cipher`; the command is `cerbix reencrypt`; rotation is two steps | **Confirmed.** D35: HMAC under a derived sub-key, lookups under every configured key, `reencrypt` closes open codes. D29, §6.5 |
| P1-9 — channel writes are not audited today | **Confirmed.** The false sentence is gone; phone channels are audited, the existing types are not (author's call). §9 |
| P1-10 — a part-(a) test depends on (b) and (c); reasons outside the closed table; `GET /api/v1/me` differs between §4.2 and §9 | **Accepted.** P21 by part; `not_deliverable` and `incident_settled` in the table; one shape of `phone` |
| P2-1 — what `/status` changes; the quota adjustment at a month boundary and at zero duration | **Accepted.** `callback_status`; `reason` is not rewritten; §6.1 |
| P2-2 — no classification of provider answers; a bare 400 from `generic_http` | **Accepted.** The table in §4.5; `response_code_field` (D34); a failure inside a 2xx is a non-goal |
| P2-3 — elided channel paths; the audit target of acknowledge and snooze; the request-contract registry | **Accepted.** §9, §5.2, §5.3 |
| P2-4 — a `ref` collision reaches `createIncident` as a 500 | **Accepted.** The function avoids values in use; one retry in the new binary. §8 |
| P2-5 — P4 and P6 in no test row; P7 only in part (c); P1's first half unmarked | **Accepted.** §11 |
| P2-6 — bare `SNOOZE` and a snooze without a ladder; surrogate pairs; `impact_basis IS NULL`; the order inside `DeleteUser` | **Accepted**, and a snooze without a ladder now writes nothing. §5.3, §4.4, §6.4, §4.3 |
| P3-1 — "three columns" for four | **Fixed.** §5.3 |
| P3-2 — "three SPA surfaces" for five | **Fixed.** §2 |

**External review 3 of revision 4 (2026-11-17, against `main` at `651ee92`): CHANGES REQUIRED,
P0 0 / P1 3 / P2 4 / P3 1.** Of the 18 second-pass findings 15 were closed and 3 closed in part,
each remainder being one of the findings below. The reviewer agreed in full with D36, with the
recovery-link rule and its price, and with auditing phone channels only. Every code claim was
checked by the author against `651ee92`.

| Finding | Disposition |
| --- | --- |
| P1-1 — `MonitorTransition.At` is never set; the attachment on DOWN races under READ COMMITTED, has no usable time bound and would attach a burn-alert row | **Confirmed** (no writer of the payload sets `At`). The recovery's time is `outbox_events.created_at`; `no_incident_ref` only with `auto_incident` on. Reservation and opening are serialised — by an advisory lock per monitor rather than the proposed lock on the monitor's row, which every check result updates. Rows are matched by alert kind and by `monitor_seq`, not by time. D32, §8 |
| P1-2 — a channel kept a route by its fallback contradicts §4.5, the snapshot paragraph of D31 and the warnings of §4.1 | **Accepted.** `Resolved` follows rule 1, never the reason; the three places agree |
| P1-3 — the `ref` retry misses `OpenServiceIncidentTx` and cannot work inside an aborted transaction | **Confirmed**, and resolved differently: the retry is removed, not wrapped in savepoints. Every writer already has a retry above it. §8 |
| P2-1 — the 60 s of a `sending` row must run from `updated_at` | **Accepted.** D33 |
| P2-2 — intermediate status events; two copies of one callback adjust the quota twice | **Accepted.** §5.1 |
| P2-3 — "has a ladder" for a service; "Press 2" offered without one | **Confirmed** (`AdvanceEscalations` also requires the policy still attached and `owns_paging`). §5.3, §4.4 |
| P2-4 — which quota an inbound reply counts against under a project override | **Accepted.** The scope of the route key. §6.1 |
| P3-1 — part marks in §11; D36's claim about other settings blocks | **Fixed.** |

**Confirming review pass of revision 5 (2026-11-17, against `main` at `23184bf`): APPROVED,
P0 0 / P1 0 / P2 0 / P3 0.** All eight findings of the third pass closed. The two places where
revision 5 departed from the third pass's proposals were checked against the code and agreed with:
the advisory lock with `monitor_seq` (no deadlock with the check-result transaction, which takes
only the monitor's row; `state_sequence` moves only on a transition that ends the outage, and a
row left without an incident by such a transition gets no voice retry and has its code closed by
the monitor-wide rule of §5.2), and no retry for a `ref` collision (the two inserts into
`incidents` have four callers, each with a retry above it; a failed evaluator batch rolls back
whole and is recomputed on the next pass). One note for the builder, now in D32: the lock and the
attachment belong to a monitor's auto-incident only.

**Mock of FR-041a (2026-11-17, `docs/design/mock-phone-alerts-a.html`): approved by the owner.**
The builder drew the five surfaces of part (a) and listed 23 decisions; the owner approved the
mock. Seventeen decisions stand as drawn. Six needed something the specification did not have,
and revision 6 adds it:

| Mock decision | Resolution |
| --- | --- |
| 5 — stored gateway headers cannot be removed | `generic_http.headers_clear` (§4.1) |
| 6 — the missing at-rest key is visible only as a refused save | `encryption_key_configured` on the settings read (§4.1) |
| 7 — no way to list the services a change leaves without a route | the save answers 409 with the list unless confirmed (§4.1) |
| 8 — a non-admin learns that telephony is off only from a refusal | `telephony_enabled` on `GET /api/v1/me` (§4.2) |
| 16 — the Phone panel shown on every incident | shown with deliveries or with telephony on (§5.5) |
| 19 — SSO login loses the return address | fixed in FR-041a (D21) |

**SPA plan of FR-041a (2026-11-18): nine points, decided by the owner.** With the backend built
(branch `phone-alerts`, `8ab52bd`), the builder planned the SPA against the approved mock and
stopped: the mock shows things the API does not return. The owner took the builder's proposal on
every point, and revision 7 records it. Nothing here changes a decision; the additions are read
fields, one endpoint and two columns of a migration that is not merged yet.

| Point | Resolution |
| --- | --- |
| 1 — the mock names the recipient in the channel list; the API returns only an id | `recipient_display_name` on the channel, name only, for every reader of the channel (§4.3) |
| 2 — a delivery names no monitor, service, state, step or person | `subject`, `service_state`, `escalation_step`, `recipient_display_name` on a delivery (§4.5, §8) |
| 3 — `storm_limited` does not say which limit | the limit in `notes`; the value is not shown (§4.5) |
| 4 — the mock says "timeout", "within 5 s" and "retrying" | not recorded and not shown on a delivery: HTTP status, code and attempts only (§4.5). Revision 8 restores the class of a transport failure for the **test SMS** alone, whose answer has it (§4.1) |
| 5 — the only-route warning has nothing to read | `only_route_for` on the channel, computed by the route predicate (§4.3) |
| 6 — the instance's voice language is visible to a global admin only | `telephony_voice_language` on `GET /api/v1/me` (§4.2) |
| 7 — no way to send a new code after a reload | `POST /api/v1/me/phone/verify/send` (§4.2) |
| 8 — the mock names the placeholder in a template error | the server's sentence is shown as it is; no second check in the SPA |
| 9 — answers the mock has no text for (unreadable secrets, 501/502/503 on a code send, the `reason`s of a refused number or recipient, a refused toggle, `deliverable.reason: disabled`) | the server's sentence under the action that failed, no new layout; `disabled` needs no mark beside the toggle |

Where the mock and this table disagree, the table holds; the mock is not redrawn. The owner also
allows one edit of this document at the closing of the iteration, as with FR-042: the STATUS line
saying that FR-041a is implemented and FR-041b and FR-041c are not.

**External code review of the FR-041a backend (2026-11-18, branch `phone-alerts` at `8ab52bd`):
CHANGES REQUIRED, P0 0 / P1 3 / P2 9 / P3 4.** All sixteen findings are accepted; four proposals
inside them are not taken. The owner agreed to the three that change behaviour (P1-1, P2-3, P3-3).

| Finding | Disposition |
| --- | --- |
| P1-1 — a `voice` channel counts as a route while Twilio's `from` is a Messaging Service SID, and every call is refused | **Accepted.** D3 and D31 rule 1: one condition, "the provider can place calls" |
| P1-2 — a token whose list is only `project:manage` is refused on a `number` channel's create, update and delete | **Accepted.** The code against D28 as written; no change here |
| P1-3 — the leader's stale pass can deadlock with a cascading delete, which then answers 500 | **Accepted:** the pass skips locked rows, `phone_deliveries` gets an index on `project_id`, the purge works in batches. **Not taken:** composite foreign keys (a schema change of its own) and an index on `created_at` (a daily purge of a small table) |
| P2-1 — text channels spend the event's time before the phone ones | **Accepted.** The phone half runs beside the text half, not after it. What remains is to be judged at the confirming pass: an event retried for an unreachable provider is delivered to its text channels again |
| P2-2 — a settings save with a blank secret during `cerbix reencrypt` loses the re-encryption, exit 0 | **Accepted.** |
| P2-3 — the hourly code limit is per channel, so `number` channels spend a stranger's daily allowance; a verified channel can be sent codes | **Accepted** for both, §4.2. **Not taken:** refusing a channel code while another user's verification of that number is running — the owner accepted that residual risk on 2026-11-18 |
| P2-4 — a code spent by 5 attempts still holds the number | **Accepted.** §4.2 |
| P2-5 — the verification lock takes one key's hash; a channel's re-hash moves another subject's code | **Accepted.** |
| P2-6 — a retried row keeps the first attempt's person and notes | **Accepted.** |
| P2-7 — a failed phone read is reported as a missing recipient; a service alert without an incident misses `no_incident_ref` and the per-incident limit | **Accepted.** The per-incident limit falls back to the service as it does to the monitor (§6.2) |
| P2-8 — a code send or test SMS on another replica uses settings up to 30 s old | **Accepted.** |
| P2-9 — a malformed id answers 500; edge cases of the channel PATCH | **Accepted.** |
| P3-1 — a draft `generic_http` template blocks saving another provider | **Accepted.** |
| P3-2 — the incident's phone activity is newest first, the mock oldest first | **Accepted.** Oldest first for the incident; the channel's last 50 stay newest first |
| P3-3 — the test SMS drops the class of a transport failure | **Accepted.** §4.1; amends point 4 of the SPA plan above |
| P3-4 — OpenAPI answers missing; a delivery to a channel deleted meanwhile fails the event | **Accepted.** |

**Confirming code review pass (2026-11-18, branch `phone-alerts` at `e8367eb`, range
`8ab52bd..e8367eb`): APPROVED, P0 0 / P1 0 / P2 0 / P3 0.** All sixteen findings are closed, each
with a test the reviewer saw fail without its fix; the code of revisions 7 and 8 and migration
00120 with its Down, in both storage modes, raised nothing new. Two questions were put to the
reviewer and answered:

- **Re-hashing the codes of those who no longer hold the number** (the builder's reading of P2-5)
  is safe: a live holder not yet re-encrypted keeps its old hash, a former holder's code is spent,
  superseded or ownerless, and the daily limit keeps counting each row once.
- **The remainder of P2-1** is a known limitation, not a defect of part (a): an event retried
  because the telephony provider was unreachable is delivered to its text channels again, exactly
  as an event retried for one unanswering text channel always was. Phone channels do not repeat
  (D33). Closing it means a per-channel delivery record for text channels — a change of the outbox
  for every project, outside FR-041a; the runbook and the changelog say so.
  **Removed by FR-045 ([iter-0224](../iterations/iter-0224.md), D-0289):** a text channel that accepted the event is not sent it again at a retry ([`func-outbox-per-target.md`](func-outbox-per-target.md)).

Not covered by either pass: a live provider, and the SPA.

**Verification by a call (2026-11-18): asked for by the owner.** Trying the provider against real
numbers showed a case the specification had no answer to: calls to a country were delivered while
SMS to it was not available, so a person there could be rung but could never verify the number to
be rung on. The owner chose to add the code by a call over switching that country's SMS on for the
codes alone. Revision 9 adds `via` to the three sends of a code and `telephony_can_call` to
`GET /api/v1/me` (§4.2), and nothing else: one code, the same limits, no fallback between the two
ways, no test call. The SPA gains one secondary action beside each "send code" — to be called with
the code instead — shown only while the instance can place calls; the mock is not redrawn for it.
Who gets SMS and who gets calls stays what it was: the channels created for each person (§4.3).

**Third code review pass (2026-11-18, branch `phone-alerts` at `aefb9c1`, range
`e8367eb..aefb9c1`): APPROVED, P0 0 / P1 0 / P2 0 / P3 1.** It covered what the two earlier passes
did not: the code of revision 9, the three backend edits made after the second pass, the SPA
against this specification and the mock, each deviation from the mock the iteration report lists,
the browser tests with their provider stub, and the iteration's documents. The one finding is in
the documents — the iteration report, the status and the traceability row still cite the test
count and the commits as they were before the owner's last three edits (a Remove action for an
unverified number, one wording for a recipient with no name, the developer guide) — and is
corrected when the iteration is closed. Before this pass the owner settled what the builder had
left open: an unverified number can be removed from Account → Phone, with phone alerts on or off,
which the mock does not draw; the Telephony screen's wording for a Messaging Service stays as
built. Not covered by any pass: a live provider.

**Mock of FR-041b (2026-11-19): approved by the owner with three changes.** The mock
`docs/design/mock-phone-alerts-b.html` put twenty-four decisions and seven gaps of the API to the
owner. Twenty-one decisions stand as drawn; what each of the others became, and the gaps:

| Item | Disposition |
| --- | --- |
| Which URLs are pasted (found by the mock) | **Corrected.** Only `/sms`; the other two travel with each call and message (§5.1). |
| Inbound needs the telephony settings' own `public_base_url` (found) | **Confirmed** as D5 reads; the mail fallback does not activate inbound (§5.1). |
| `SNOOZE` not mentioned in an alert SMS | **Changed by the owner.** Named beside `ACK` when the subject has a ladder; dropped first when space is short (§4.4). |
| A wrong code gets a reply | **Kept, and bounded by the owner:** a number that is nobody's current verified number gets no reply of any kind (§5.2). |
| A person whose permission was withdrawn is told the project | **Changed by the owner.** The reply names no project (§5.2). |
| The dash in the sentence about the 4 h limit is not GSM-7 (found) | **Corrected.** Replies are ASCII only (§5.2). |
| Refused replies are seen by no operator (found) | **Confirmed**: nothing is written (§5.2). |
| The audit target of "regenerate URLs" was not given (found) | **Added**: `telephony routes · instance`, no key (§5.1). |
| Snooze only from the phone (found) | **Confirmed**, and a non-goal now (§5.5, §12). |
| Gaps 1–2 — the inbound state and URLs in the settings read; the answer of regenerate | **Added** (§5.1, §9). |
| Gaps 3–5 — the fields of an action; of a delivery; where the snooze state is read | **Added** (§4.5, §5.5). |
| Gap 6 — the minutes asked for are not stored | **Not taken.** The panel shows the minutes granted (§5.5). |
| Gap 7 — the channel's delivery list has no actions | **Not taken.** Actions are read on the incident (§4.5). |

What is drawn and needs no text here — one chronological list of deliveries and actions, the
retry under its first call, the provider's status as a second chip, an unchanged incident header,
the wording of the spoken menu and of the audit actions — is the mock's, as approved.

**Backend plan of FR-041b (2026-11-19): five questions, answered by the owner.** Planning the
backend found five places where the text did not decide, and the builder stopped before writing
code.

| Question | Answer |
| --- | --- |
| Does a call get an ACK code? | **No** (§5.2). The mock drew it so; §5.2 said "every user-bound delivery". |
| The inbound state before a provider is chosen; when regenerate refuses | The provider check is skipped; 409 `telephony_not_configured` only then (§5.1). |
| Replies and spoken answers without a wording | Given in §5.2. Two differ from what the builder proposed: a keypress from a number no longer verified is answered "Goodbye.", not with silence; a service is named as the alert SMS named it, not by its slug. |
| The spoken sentence of an escalation step | FR-041a's stays (§4.4); the mock's "is down" is corrected in the mock. |
| A second call for a delivery that will have no incident | Not scheduled (§5.4). |

**Backend of FR-041b (2026-11-19): what writing it left open, answered by the owner.** The
backend was written against revision 11; the builder marked four replies as undecided and
reported three rules of the text that he built as written and would not have chosen.

| Item | Answer |
| --- | --- |
| Minutes out of range with several codes open | The range and the form of the command, no code named; a code is judged before the minutes (§5.2). |
| The name on a `unicode` instance, and a shortened name | A name that is not ASCII is left out; a shortened name is shortened as the alert SMS shortened it (§5.2). |
| The 4 h cap when a running snooze is replaced | The elapsed part counts, not the planned end (§5.3) — what the settle rule already added. |
| Permission withdrawn and no open incident | The reply a person with the permission gets (§5.2). |
| A monitor that recovered and fell again loses the new outage's code | **Changed.** Rows without an incident are closed only when created no later than the acknowledgement or the resolve (§5.2). |
| A retry whose number never reads is tried for as long as the incident is open | **Bounded.** Abandoned 10 minutes after `retry_at`, whatever held it (§5.4). |
| A bare `ACK` with several codes of one incident lists them | **Changed.** It acknowledges; so does a bare `SNOOZE` (§5.2, §5.3). |

**External code review of the backend of FR-041b (2026-11-19): CHANGES REQUIRED, P0 0 / P1 3 /
P2 3 / P3 1.** Reviewed at `5d51e46`, read against revision 12, the findings reproduced by tests
on throwaway databases in both storage modes.

| Finding | Disposition |
| --- | --- |
| P1-1 — a scheduled retry survives a later `completed` or `canceled` | **Confirmed.** A later answer cancels it (§5.4). |
| P1-2 — a non-terminal or malformed status writes `duration_s` and blocks the real one | **Confirmed.** Written only with a recorded terminal status (§5.1). |
| P1-3 — the down migration drops phone actions and snooze state without a word | **Confirmed.** It refuses (§8). |
| P2-4 — removing the port breaks an IPv6 host and a genuine signature gets 403 | **Confirmed**; a correction of the code. |
| P2-5 — an empty path segment puts the route key into the access log | **Confirmed** against P3; a correction of the code. |
| P2-6 — regenerate does not answer the 501 the contract states | **Confirmed**; a correction of the code. |
| P3-7 — three tests depend on the wall clock | **Confirmed**; corrected. |
| Question — `duration_s` of a call nobody answered: §4.5 said `null`, §5.1 and §6.1 store `0` | The row stores `0`; the reads return `null` unless `completed` (§4.5). |
| Question — a late retry of a settled incident | `incident_settled` first, "abandoned" after (§5.4). |
| Builder's decision — a code issued after the acknowledgement stays open | **Changed.** No code is issued (§5.2). |
| The open place — a new outage's code closed by the old incident's end | **By the monitor's sequence** (§5.2, §8), not the time of creation the owner had first chosen: the reviewer showed an old incident resolved after the new outage began, where no clock helps. |

Left as it is: a late callback of an earlier attempt of a re-sent row can write a duration of `0`
before the real one arrives — it needs the provider to have placed a call it did not confirm
within the budget, and telling attempts apart needs a different callback address. The builder's
other decisions the reviewer weighed — limits kept per process, callbacks matched by `d`, a code
of unknown outcome kept open, whole minutes, the name an SMS carried stored on its row, a list
for codes of mixed standing, "newest" by creation — stand; so does what the owner settled with
the builder while the findings were corrected — a recorded `completed` or `canceled` is not
replaced by a later retryable status (§5.1), and cancelling a retry only clears `retry_at`; the per-process limits are recorded
in the decisions and the runbook when the iteration is closed.

**External code review of the backend of FR-041b, second pass (2026-11-20): CHANGES REQUIRED,
P0 0 / P1 2 / P2 1.** Reviewed at `37581ba`. Of the seven findings of the first pass six are
closed; the access log was closed for the spellings tested and not for all.

| Finding | Disposition |
| --- | --- |
| P1 — acknowledging or snoozing from a phone deadlocks with the deletion of the project: the `phone_actions` row's foreign key asks for the project after the incident is locked, the cascade holds them in the other order | **Confirmed**; a correction of the code — the project is locked before the incident, the order the reservation already keeps. The reviewer's note on a re-armed row that names its incident after its own lock is corrected with it. |
| P1 — a monitor that fails again while its earlier incident is open or being resolved has the new outage's row attached to the old incident | **Confirmed, and the text changed** (D32): attachment at reservation by the monitor's sequence, an incident judged as it is once its lock is granted, and an already-open incident taking the new outage's number. The matrix row of revision 13 passed only because its test wrote the row past the reservation. |
| P2 — a path that climbs out of the telephony prefix through `..` is logged as sent, key included | **Confirmed** against P3; a correction of the code — the key is redacted when the path as sent **or** as cleaned lies under the prefix. |

The two places the builder had left and named — the monitor's sequence and the attachment read
in two statements of one transaction, and a service incident's close under REPEATABLE READ that
may not see a code just issued — the reviewer examined and agreed with.

What correcting the second pass settled, and what it left:

- **Settled with the owner.** A reply with the code of a new outage's unattached row, while the
  earlier incident is still open, acknowledges that incident, as §5.2 says; the acknowledgement
  closes the code it was made through, and a snooze closes none (§5.2).
- **The builder's, accepted.** The organisation is locked before the project on the phone paths:
  the audit row's reference to the organisation was the other half of the same deadlock, against
  the deletion of an organisation. A monitor's DOWN with no outage sequence is refused, not
  attached to whatever incident is open — every present source writes the number. The opener is
  called on every DOWN and judges under the D32 lock, so an open incident found there is locked
  and judged again before its number is raised; a project without a phone channel gains row
  locks and a number nobody reads, and nothing it can see (P14). The access log redacts a little
  more than asked: a path that passes under the prefix while it is being cleaned.
- **Left, and named.** A reply with a new outage's code when the earlier incident was already
  acknowledged elsewhere is answered "already acknowledged" and writes nothing, so that code
  stays open until the leader's catch-up — or its 24 h, under maintenance suppression. A DOWN of
  the incident's own outage that meets the incident's resolve stays unattached with an open code
  for one pass of the leader; the runbook says so. Deadlocks with the deletion of an organisation
  on paths that are not this feature's — acknowledging and resolving from the UI, deleting a
  phone channel or a monitor, each locking a child row before its audit row asks for the
  organisation — are older than FR-041b and are a separate task: correcting them here would add
  locks to a project that has no phone channel.

**External code review of the backend of FR-041b, third pass (2026-11-20): APPROVED, no
findings.** Reviewed at `2539735`, the whole branch against revision 14, with the reviewer's own
concurrent runs in both storage modes. The three findings of the second pass are closed; the
lock order of the opener, the opener called on every DOWN against P14, the refusal of a DOWN
without its outage's sequence and the close of the code an acknowledgement was made through
were examined and agreed with, and so were the three things left and named above. Not reviewed,
because not built yet: the SPA, the E2E suite and the iteration's documents; a real provider.

**What building the SPA and the E2E suite of FR-041b added (2026-11-20).** Two things the text
did not have, both settled with the owner in the builder's session. A delivery's read carries
`recipient_kind` (§4.5): the mock's sentence about a fixed number could not be drawn from
`recipient_display_name`, which is `null` for a deleted person too. And a process may be started
with `CERBIX_TELEPHONY_TWILIO_API_BASE`, which moves the **outbound** root of the Twilio API so
that the dev stack's provider stub can stand for the provider: an environment variable only — no
YAML key and no setting, so nobody can redirect an account's credentials from the UI — read once
at start, logged at WARN, refused when malformed, and absent from the production compose file,
which a test guards. Inbound signature verification is untouched by it.

**External review of the SPA, the E2E suite and the documents of FR-041b (2026-11-20): CHANGES
REQUIRED, P0 0 / P1 0 / P2 1 / P3 0.** Reviewed at `cc38f1f`. The three backend edits, the E2E
suite, the stub's signature, the documents and the builder's four decisions were agreed with; the
SPA's departures from the mock were listed and found justified, but one.

| Finding | Disposition |
| --- | --- |
| P2 — the snooze strip and the last snooze's line compute what was granted from the reader's clock, on the boundary of a whole minute, and add the running window again once the snooze has ended: a browser 200 ms behind draws "31 min granted (1 ended, 30 running)" over one 30-minute snooze, and "none left" with a minute left | **Confirmed.** The read gains `granted_seconds` (§5.5), and the SPA computes the limit from the server's numbers alone. |

Left as it is: on a `generic_http` instance the sentence about a fixed number is drawn although no
SMS there carries a code — it is true, and the incident page cannot see the inbound state.

**The same review, second pass (2026-11-20): APPROVED, no findings.** Reviewed at `3bcaef5`. The
finding is closed: no path of the SPA gives the reader's clock to a number of the limit, and the
clock decides only the countdown of the current window and the moment the strip turns from
running to ended. `granted_seconds` rounded up was checked against the door on the boundaries of
a second and of a minute: what the SPA says is left is what the door grants, neither a minute
more nor one less. Not run in this pass: the E2E suite on a live stack; a real provider.

**Closed by the owner on 2026-11-20** and merged into `main` on his order. The check of part (b)
on a live provider — the provider's own signature through a proxy, a keypress on a real call, the
status report that schedules the second call — was **not made**: the owner put it after FR-041c.

**Mock of FR-041c (2026-11-23).** The mock ([`mock-phone-alerts-c.html`](../design/mock-phone-alerts-c.html))
was drawn against revision 14 and **approved by the owner on 2026-11-23**, the six decisions of its
last section as drawn. Drawing it found 49 places where the text was silent or said two things
(G1–G53 in the mock; four numbers unused or merged). Revision 15 answers them.

Six answers are the owner's, because they change what the product does:

| Question | Answer |
| --- | --- |
| G24 — a project on its own account while the instance's telephony is off: §6.5 said it works, yet a person's number is verified through the instance and every screen reads the instance's switch | **The instance's switch is the master switch.** A project's block chooses the account. §6.5, D31 rule 1 |
| G8 — `provider_rejected` and `outcome_unknown` reach nobody, under a heading that says "never silent" | **Both go to the fallback.** §6.3, D31 rule 3 |
| G46 — several phone channels sharing one fallback each send a copy | **One message per event and fallback channel.** §6.3 |
| G9 — a fallback deleted earlier is cleared without a trace | **Deleting a channel that is a fallback is refused** with the channels it backs. §6.3 |
| G41 — the fallback's line tells a team channel whose quiet hours are in force | **For quiet hours the line names no channel.** §6.3 |
| G1 — who sets the limits | **The global admin**: the instance's pair and one pair for every project on the instance's provider; **a project on its own account** sets its own. §4.1, §6.1 |

The rest are answered as the mock proposed, with these exceptions and additions of the author:

| Gaps | Answer |
| --- | --- |
| G20, G52 — the two other contradictions | a project's read carries `inbound` and there is a project regenerate route (§6.5); P19 speaks of an incident event's webhook (§10) |
| G2–G6, G26, G30, G32, G37, G38, G45 — quotas | §6.1, §4.1. Added by the author: a delivery through the instance's provider must fit both scopes, the project's reserved first; a warning is sent whatever its readers' quiet hours |
| G7, G10–G13, G40, G42–G44, G47, G51, G53 — the fallback | §6.3, §4.5, §5.4. The lines are fixed per reason; the order of obstacles is one for a first delivery and a retry, which changes §5.4's; the read returns the fallback's **name**, the row stores its id |
| G14–G18, G28 — quiet hours | §6.4. `active` is the server's; a call that rang through names its rule |
| G19, G21–G23, G25, G27, G29, G31, G33–G36 — the project's block | §6.5, §6.2. The read is `{ own, effective }`, `effective` for an editor, `own` for an admin |

What the mock draws against revision 14 and revision 15 changes: the screens of the instance
switched off with a project's block on (2s, 10f), the fallback lines (6r–6u), the rows of a
refused and of an unconfirmed delivery (3o, 4u), the deletion of a fallback channel (3m) and the
one-message rule (6u). The mock is brought to this revision before any code of part (c).

**Backend of FR-041c (2026-11-24).** Built on the branch `phone-alerts-c` at `82e8cbd`, migration
`00122_phone_alerts_c.sql`; the mock was brought to revision 15 first (`3782fe8`). Five questions
the builder put to the owner in his session, and the owner's answers:

| Question | Answer |
| --- | --- |
| O1 — what a fallback says when the alert is not an outbox event's any more: a second call closed by quiet hours, the storm guard, the quota or telephony off | **The text of the original event**, under the reason line; when that event is gone, a text that links the incident under the alert texts' base. §5.4, §6.3 |
| O2 — a row the outbox will not come back to (its event delivered, dead-lettered or purged) and whose fallback was never sent | **A pass of the scheduler's leader hands it over**, once and finally, as a retry row's is. §6.3 |
| O3 — the code of a fixed number's verification, through the instance's provider | **Counts in both scopes**, the project's and the instance's, as an alert through that provider does. §6.1 |
| O4 — the second warning, when delivery stops below 100 % because the next message does not fit | **At 100 % or at the first refusal**, whichever comes first, once per month per scope and kind. §6.1 |
| O5 — who learns that the at-rest key is missing | **`encryption_key_configured` is in `effective`**, so an editor sees why no block can be saved. §6.5 |

The builder's own, accepted: a `PUT` that omits a limit keeps it, `null` removes it, `0` is 400;
with the instance's telephony off a project's test SMS and a channel's code are refused, as every
phone of the instance is; disabling a channel that is a fallback is **not** refused — only its
deletion is — and the phone channel's `fallback_live` and the SPA's warning say what it lost; a
code whose send failed gives its reservation back; the second warning is claimed before it is
mailed, so an SMTP failure loses that mail for the month, and when one pass crosses both
thresholds only the second is sent; the leader's pass looks six hours back; a status callback on
the route of another account than the one the message left through is answered and writes
nothing; changing the provider account inside a block keeps its route key and its open codes.

Two things this revision's text got wrong and the code follows to the letter, corrected above for
the next wave: `quiet_hours_broken` is for an SMS too (§6.4 said "a call"), and a fallback
message holds at most ten lines (§6.3) — thirty-five phone channels sharing a Telegram fallback
would otherwise fail on every attempt.

**Backend of FR-041c — code review, first pass (2026-11-24).** CHANGES REQUIRED at `7cf2ade`:
0 / 1 / 3 / 1, every finding confirmed against the code.

| Finding | Ruling |
| --- | --- |
| P1-1 — the Down passes with quota limits set, and leaves a project's route key behind when its block is deleted by hand, so a re-applied Up hands the old key to a new block | **Confirmed.** The Down refuses while a limit is set and deletes project route keys itself. §8 |
| P2-1 — a refusal recorded under an old limit mails "the limit is reached" after the limit is raised, and spends the month's warnings | **Confirmed**, and wider than reported: a warning sent under the old limit silenced the new one's too. A changed limit is judged anew. §6.1 |
| P2-2 — a limit near the top of a 64-bit number overflows the 80 % test and the reservation | **Confirmed.** A limit is at most 1,000,000,000. §4.1 |
| P2-3 — a second call's email fallback is never sent in its own pass: the pass has 30 s and the mail asks for 40 | **Confirmed.** The pass that closes a second call is given the time its slowest fallback needs. |
| P3-1 — no test holds "quiet hours, then storm, then quota" for a second call with all three at once | **Confirmed.** §11 |

The reviewer agreed with the builder's eight decisions. One he found narrow and it is **left as it
is**: the leader's pass looks six hours back, so a row whose fallback was never sent while no
scheduler ran for six hours, or whose dead-lettered event is replayed later than that, stays
without one. A "not phoned" message six hours after the alert tells nobody anything they can act
on; the row keeps its reason on the incident's Phone panel.

The fix wave (`1526ebc`) closed the five findings and both corrections of the text. Two things it
raised are settled above: a name in a fallback line is cut to 60 characters, and the quiet-hours
line is the first of the ten (§6.3); §4.5 now says "a call or an SMS" as §6.4 does. The builder's
own, accepted: a block's save or removal takes the instance's settings row for update, and every
reservation holds it shared until commit, so a limit cannot change under a reservation; a second
call is claimed only while its pass has ten seconds left; the pass that places second calls has
two minutes, so a second call may be up to two minutes late.

**Backend of FR-041c — code review, second pass (2026-11-24).** CHANGES REQUIRED at `53548bf`:
0 / 0 / 1 / 0; the five findings of the first pass and both corrections of the text are closed,
and the reviewer agreed with the builder's three decisions above. The one finding, **confirmed**:
sending a code to a fixed number's channel locks the channel's row and then, through the quota
lock the fix wave added, the project's block — without the project's row first, as every other
writer of a phone channel takes it. A project's deletion locks the same two in the other order
whenever the database created the block's foreign key trigger under a name that sorts before the
channel's, and the two deadlock. The rule, for every path: **whoever locks a project's block has
the project's row first** (key share is enough).

**Backend of FR-041c — code review, third pass (2026-11-24).** **APPROVED** at `1726cc0`,
0 / 0 / 0 / 0: the deadlock is closed and held by a test that forces the cascade's other order,
and every path that locks a project's block was found to hold the project's row first. Not
reviewed, because not written yet: the SPA, the E2E suite and the iteration's documents.

**SPA, E2E and documents of FR-041c (2026-11-24).** Built at `25fbb1a` (iter-0219, D-0285). Three
things the builder found the text silent on, settled: an empty storm limit of a project's block
is the instance's (§6.5; the mock said so and the backend put 5 and 20 there);
`project.telephony.routes.regenerate` is in §9's list of audit actions, as the code writes it; a
400 on quiet hours or on a limit carries no `reason`, so the SPA refuses the same input itself,
in the mock's words, before it is sent, and shows the server's sentence only for what it did not
foresee — no change of the API. Accepted from the builder: the person on call in the E2E of part
(c) is the SSO fixture user, whose session the setup already opened, because the admin's three
codes an hour are spent by parts (a) and (b); an answer that arrives after the project was
switched is dropped.

**SPA of FR-041c — review, first pass (2026-11-24).** CHANGES REQUIRED at `1d4d96c`, 0 / 1 / 2 / 2,
all fixed at `1328cb5`: an empty storm limit of a block is the instance's at delivery (P1-1); quiet
hours that start and end together are refused in the browser in the mock's words (P2-1); nothing
of the project left behind — a read, a form, a late answer, a late error, an open channel form —
survives a switch of project (P2-2); the telephony panels empty their secrets and addresses when
left (P3-1); the iteration report lists every reading of the mock (P3-2). Accepted from the
builder: an empty storm limit is written and read as `0`, and a negative one is 400; the
sentences the SPA says for a time or a zone it refuses are the builder's, in the mock's grammar.
Left as a separate task, outside part (c): the members panel has the same late-answer fault when
the organisation is switched.

**SPA of FR-041c — review, second pass (2026-11-24).** **APPROVED** at `265f02b`, 0 / 0 / 0 / 0.
Not run by the reviewer: the browser suite on a live stack (no file of it changed since his first
pass) and a real provider.

**Closed by the owner on 2026-11-24** and merged into `main` on his order. The check of parts (b)
and (c) on a live provider was **not made**: the owner put it after the merge.

**Corrected with FR-044 (2026-11-26, [iter-0221](../iterations/iter-0221.md),
[D-0287](../decisions.md)).** [`func-alert-text-bounds.md`](func-alert-text-bounds.md) §4.4 asked
for these corrections of this text, made with its code; nothing of FR-041's behaviour changes
otherwise. A channel's name and a monitor's now have a limit, 120 characters at every door, and an
old longer one is left alone; the residue accepted above and in D-0285 — a Telegram fallback that
exceeds 4,096 characters because the event's own text carries an unbounded name — is gone: every
name in a chat, mail or webhook text is cleaned and cut, and the finished message is bounded per
channel (§6.3). A call says the facts twice and offers its keys unless its XML would not fit (§4.4,
§5.1), and the person's name in a reply and in a spoken answer is at most 60 characters (§5.2); so
is a subject's name a reply renders itself and each name in the list reply, and a reply is at most
1,600 characters (§5.2, after the first code review of FR-044).
