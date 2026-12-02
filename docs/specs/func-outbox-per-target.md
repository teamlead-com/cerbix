# func-outbox-per-target — a retried event goes only to those it has not reached (FR-045 / NFR-038)

> **STATUS: revision 3 — APPROVED by the external review (third pass, 2026-11-26, §11); the owner approved revision 1
> on 2026-11-26 (§10). DONE — built in iter-0224 (D-0289), closed by the owner 2026-11-26.** Revisions 2 and 3 keep every decision of the owner
> and change how they are carried out where the reviews showed the text could not be built as
> written. Written against `main` at `cac7f5a`.

## 1. Why

An outbox event is delivered to several targets at once: the notification channels of a monitor
or a project, the incident webhooks of a project and its organisation, the subscribers of a
status page. The event has one status for all of them. When one target fails, the whole event
fails, is retried with a backoff up to ten times, and every retry sends it again to every
target — also to those that accepted it the first time.

What a person sees:

- a project with Telegram, Slack and mail, where the Slack token has expired: one DOWN arrives in
  Telegram and by mail up to **ten times** over about three hours;
- a project with two incident webhooks, one of which answers 500: the working one receives every
  incident event up to ten times, and **every subscriber of the status page is mailed up to ten
  times** — the subscriber mail is sent on every attempt, whatever it did before;
- a phone channel whose provider is unreachable: the text channels of the same event receive it
  again on every retry (recorded as a known limitation in FR-041a).

The phone half already has the remedy this spec gives the others: one delivery record per event
and channel (`phone_deliveries_event_channel_key`), so a retried event never rings a phone twice.

## 2. What exists (read from the code)

- `outbox_events` (migration 00016 and later): `status` `pending | pending_fenced | delivered |
  dead`, `attempts`, `next_attempt_at`, `claim_token`, `last_error`. `ClaimDueOutbox` adds one to
  `attempts` and leases the row with `10 s × 2^attempts`, at most one hour; `FailOutbox` parks
  it as `dead` at ten attempts; `MarkOutboxDelivered` ends it (`internal/store/outbox.go`).
- The worker (`internal/outbox/outbox.go`, `deliver`) calls, by topic:

  | Topic | Text fan-out | Targets | Phone half beside it |
  |---|---|---|---|
  | `monitor_transition` | `notify.Dispatcher.Deliver` | the monitor's enabled text channels | yes |
  | `slo_burn_alert` | `DeliverText` | the monitor's enabled text channels | yes |
  | `service_alert` | `DeliverChannelsReporting` | the snapshot's channels | yes |
  | `escalation_step` | `DeliverChannels` | the step's channels | yes |
  | `sla_report`, `region_worker_alert` | `DeliverProjectText` | the project's enabled text channels | no |
  | `incident_event` | `incidentFanout` (`internal/cli/cli.go`): `webhook.Dispatcher.Deliver`, then `subscribe.Notifier.Deliver` | the enabled webhooks of the project and the organisation-wide ones of its organisation (`ListEnabledWebhooksForProject`); the confirmed subscriber addresses | no |
  | `subscriber_confirm` | the mailer | one address | no |
  | `incident_correlation` | a store transaction | none | no |

- The phone half (`alongside` in `internal/outbox/phone.go`, `DeliverPhone`, the fallback
  messages of `internal/notify/phone_fallback.go` and its sweep) runs beside the text half for
  the four topics marked, reads phone channels the text read left out, and keeps its own records
  in `phone_deliveries`, the fallback's included.
- Each text fan-out loops over its targets, collects the errors and returns them joined
  (`subscribe` returns the first); any error of a channel or a webhook fails the event. A mail
  channel is one target: its `to` list is sent in one SMTP transaction.
- The subscriber mail is called by `incidentFanout`, which logs its error and does not return
  it: a subscriber mail that failed is never retried, and one that succeeded is repeated
  whenever a webhook fails. It skips an impact rise that does not reach critical (FR-042 §4.5).
  It sends through `Sender.Send(to, subject, body)`, which runs on the background context — the
  one mail path D-0186 did not bring under the delivery budget.
- A subscriber's address is stored trimmed and **not** lower-cased, unique per page;
  `ConfirmedSubscriberEmailsForProject` selects `DISTINCT` addresses case-sensitively, so
  `A@x.org` and `a@x.org` are two rows and two mails today.
- A dead `incident_event` blocks every later event of the same incident until an operator
  replays it (`ClaimDueOutbox`, the causal fence of D-0177).
- Delivered rows are deleted after seven days (`PurgeDeliveredOutbox`); dead rows are kept.
- `ReplayDeadOutbox` and `ReplayAllDeadOutbox` set a dead row back to pending with `attempts = 0`.

## 3. Decisions

**D1. One record per event and target.** A new table records each target an event has been
delivered to. Before a fan-out sends an event to a target, it looks the target up; a target that
has a record is skipped. After a target accepted the event, its record is written. The event's
own status, attempts, backoff, lease and dead-lettering do not change.

**D2. What a target is.**

| Kind | Key | Fan-outs |
|---|---|---|
| `channel` | the notification channel's id | the four of `internal/notify` |
| `webhook` | the webhook's id (a project's or an organisation-wide one) | `internal/webhook` |
| `subscriber` | the SHA-256, in hexadecimal, of the address exactly as the fan-out iterates it (trimmed at subscription, case kept) | `internal/subscribe` |

The subscriber key is a hash so that the table holds no address. It is not lower-cased: the
fan-out's list is distinct case-sensitively, so one element of that list is one target and one
record, and a first attempt mails exactly whom it mails today. Two spellings of one mailbox stay
two targets, as they are two subscribers now.

**D3. The subscriber mail keeps its rule and loses its repeats.** A failed subscriber mail still
does not fail the event and is still not retried on its own account. A subscriber who has a
record is not mailed again when the event is retried for a webhook. A subscriber whose mail
failed has no record, so a retry made for another reason tries that address once more — the
only change in who is mailed, and in the direction of delivering. The mail keeps the context
it is sent on today, which the delivery budget does not bound: with the budget of a first
attempt — eight seconds for the webhooks and every subscriber together — a page with many
subscribers would have its last ones never mailed, because nothing retries them (§7, §11).

**D4. The phone half is not touched.** It keeps `phone_deliveries` and every rule of FR-041. The
text channels of an event that is retried for its phone half are skipped by D1 like any other.
The phone fallback message (FR-041c §6) is sent by the phone half under its own record, through
its own path (`postPhoneFallback`), and is not a target of this spec: a text channel that is
both an ordinary recipient of an event and a phone channel's fallback has two independent
records, and neither stops the other. The text loops still read their channel lists first and
skip after, so the phone half learns its channels at a retry exactly as today.

**D5. A target is the one that exists at the attempt.** Every attempt lists the targets again,
as today. A channel linked or enabled between two attempts receives the event at the next one;
a channel deleted or disabled is not sent to. A record is never removed because its target
changed: a channel whose address or recipient list was edited after it received the event is
not sent to again.

**D6. Counting for a service alert.** `DeliverChannelsReporting` counts as resolved **and**
delivered every requested channel id that has a record — whether the channel is still enabled,
has been disabled or has been deleted since: it received this announcement. A requested id with
no record is counted as today (resolved when the channel exists and is enabled, delivered when
the send succeeds). The values computed at an attempt — `Requested − Resolved`, "resolved
nobody", `Delivered > 0` — are therefore what one clean attempt would have computed, and the
coverage credit and the condemnation follow them. The cumulative counters that are incremented
at every attempt today (`cerbix_service_alert_recipient_missing_total` among them) still are:
this spec does not make them once-per-event.

**D7. A replayed dead event goes to those it has not reached.** A replay keeps the event's
records. An operator who replays a dead event after fixing a channel sends it to that channel
and to nobody who already has it (the owner's decision, §10). A dead event from before the
upgrade has no records and goes to everyone once more.

**D8. What is promised, exactly.** Delivery stays at-least-once per target. A target is sent an
event twice only in these cases, and no text may claim less:

1. the process stops, or the database refuses the write, between the target's acceptance and
   its record — and the event is retried for some reason;
2. a worker that lost its lease is still sending while the new owner sends (D-0177, D-0186 —
   unchanged; the subscriber mail is not bounded by the lease at all, as today), or the new
   owner read the records before the old one committed a record for a send it had completed;
3. the receiver accepted and the sender did not learn it: a response lost on the way, or an
   SMTP session that failed at `QUIT` after the server had answered the `DATA`;
4. across an upgrade or a rollback, when an attempt of the event ran on a process without this
   change (§4.6).

Nothing here is exactly-once.

**D9. When the record cannot be read or written.**

- The read of an event's records fails: nothing is sent to a text target at that attempt and
  the event is retried; a phone half runs as it does beside a text half that failed. Sending without knowing who has it is the fault this spec removes. The read happens
  only when a fan-out is about to run (§4.3), so an event that a gate ends is not affected.
- The write of a record fails after the target accepted: it is logged and counted, and the
  delivery is **not** failed for it — nor slowed: a write has one second, and after the first
  write that failed or timed out the recorder writes nothing more at that attempt (§4.3). If
  the event is retried for another reason, the targets left without a record receive it again
  — case 1 of D8.

**D10. Records live as long as their event.** They are deleted with the event's row: when a
delivered event is purged after seven days, and never before for a dead one.

## 4. Changes

### 4.1 Schema — migration 00123

```sql
CREATE TABLE outbox_deliveries (
    outbox_event_id uuid        NOT NULL,
    target_kind     text        NOT NULL,
    target_key      text        NOT NULL,
    delivered_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (outbox_event_id, target_kind, target_key),
    CONSTRAINT outbox_deliveries_event_fkey FOREIGN KEY (outbox_event_id)
        REFERENCES outbox_events(id) ON DELETE CASCADE,
    CONSTRAINT outbox_deliveries_kind_check CHECK (target_kind IN ('channel','webhook','subscriber'))
);
```

No other index: every read and the cascade go through the primary key's first column. No tenant
column and no foreign key to a channel, a webhook or a subscriber — `outbox_events` has none
either, and a record must outlive a deleted target (D5, D6). The Down migration is
`DROP TABLE IF EXISTS outbox_deliveries`.
`TruncateAll` names the table explicitly, as it names `phone_deliveries`.

The record's write takes `outbox_events(id)` FOR KEY SHARE through the foreign key and nothing
else; the settling updates of the event take FOR NO KEY UPDATE, which does not conflict with it;
the purge deletes only delivered rows older than seven days. The lock order of
`internal/store/lock_order.go` is not involved: no tenant row is read or locked, and the write
is a single statement outside any transaction that holds one.

### 4.2 Store

- `OutboxDeliveredTargets(ctx, eventID)` returns the event's records by kind.
- `RecordOutboxDelivery(ctx, eventID, kind, key) error` — `INSERT … ON CONFLICT DO NOTHING`. An
  event row that no longer exists is not an error: a foreign-key violation (23503) on
  `outbox_deliveries_event_fkey` returns nil. `ON CONFLICT` does not cover it.
- Both are added to **`outbox.Store` only**. The dispatchers' own store interfaces do not grow;
  they reach the records through the attempt's recorder (§4.3). The fakes of `outbox.Store`
  grow with it, as the change-pattern note in `CLAUDE.md` says.
- `ListDeadOutbox` returns the number of records of each event.

### 4.3 Worker and dispatchers

- **The recorder.** For an event with a text fan-out the worker builds one recorder for the
  attempt and puts it in the context the fan-out runs on, as `domain.WithPhoneChannelsSeen` puts
  its value. It holds the event's id and topic, the set read by `OutboxDeliveredTargets`, the
  store, the settling context, the logger and the metrics — the dispatchers have none of these
  and reach them only through it. It has four operations, and the loops use no other:

  | Operation | What it does |
  |---|---|
  | `Skip(kind, key) bool` | for a loop about to send: true when the target has a record; then counts `result="skipped"` and writes the debug line |
  | `HasRecord(kind, key) bool` | the bare question, with no count and no line — for D6's counting of ids the loop did not read |
  | `Accepted(kind, key)` | counts `result="sent"`, adds the target to the set in memory and writes the record. A write that fails is logged and counted as a record error; the target stays `sent` |
  | `Failed(kind)` | counts `result="failed"` |

  A record is written on the settling context with a timeout of **one second**, so that it and
  the settling update fit the two seconds the lease keeps back (`leaseHeadroom`). After the
  first write of an attempt that fails or times out, the recorder makes no further write at
  that attempt: each later `Accepted` is logged and counted as unrecorded at once, without
  waiting. The exported signatures of the dispatchers do not change; a context without a
  recorder — a test, the phone fallback's own send — behaves exactly as today.
- **When the records are read.** Immediately before the text fan-out, after every gate that can
  end the event without sending (the notify policy, silence, a deleted monitor, the staleness
  and ordering gates, delegation, dependency and maintenance suppression, an empty recipient
  snapshot). For the four topics that run beside a phone half (`monitor_transition`,
  `slo_burn_alert`, `service_alert`, `escalation_step`) the read is made **inside** the text
  half that `alongside` runs, on its context, and its failure is that half's failure: the phone
  half then starts from its own read of the phone channels, and a service alert takes its
  counts as unknown, exactly as when the text half's channel read fails today. For
  `sla_report` and `region_worker_alert` the read is made immediately before
  `DeliverProjectText`. A failed read sends to no text target.
- **`incident_event`.** A failed read becomes the notification's error (`derr`), with no call
  of the deliverer; change correlation (`linkPrecedingChanges`) still runs, as FR-025 D7
  requires of every way the notification can fail.
- **The loops.** The four of `internal/notify/notify.go`, the one of `internal/webhook/webhook.go`
  and the one of `internal/subscribe/subscribe.go` each: read their targets as today; skip a
  target that has a record; send; on acceptance tell the recorder. A mail channel is asked and
  told once, as one target.
- **`DeliverChannelsReporting`** additionally counts, per D6, each distinct requested id that
  has a record and is not among the channels it read.
- **"Accepted"** is what each loop already treats as success: a status below 300 for an HTTP
  target, a completed SMTP send for a mail.
- **The subscriber mail** is sent as today (`Sender.Send`, on the context it has now); only
  the skip and the record are added to its loop. Its error still does not fail the event.
- **`incidentFanout`** moves out of `internal/cli` into a package the worker's tests can import
  (its behaviour unchanged), so I4 and I5 are tested on the real wiring.
- The texts, the request bodies, the headers and the order of the targets are not changed.
  `subscriber_confirm` and `incident_correlation` are not changed.

### 4.4 Metrics, logs, API

- `cerbix_outbox_target_deliveries_total{kind,result}` with `result` one of `sent`, `skipped`,
  `failed`; `cerbix_outbox_delivery_record_errors_total{op}` with `op` one of `read`, `write`.
- Log lines of this change name a target by kind and key only — for a subscriber the key is the
  hash, never the address: the debug line of a skipped target, and the warning
  `outbox_delivery_unrecorded` (event id, topic, kind, key).
- `GET /api/v1/admin/outbox/dead` gains `delivered_targets` on every event: the number of
  records in `outbox_deliveries`. It is always present, `0` included (no `omitempty`). It does
  not count phone deliveries, and it is `0` for an event that was only ever delivered by a
  process without this change. `openapi.yaml` states that, and its `OutboxEvent` schema is
  brought up to date where it is stale (`topic` lists two of the nine topics, `status` lacks
  `pending_fenced`); the generated TypeScript schema follows. The SPA does not change.

### 4.5 Documents

- `docs/runbook.md`: the paragraph "What is unchanged. One failing channel still makes the
  outbox send the event again to every channel" (§ FR-044) and § Delivery redirects and failure
  text are corrected; the dead-letter section says what a replay sends and what
  `delivered_targets` counts; the upgrade and rollback notes of §4.6.
- `CHANGELOG.md`: the fix, and the removal of the FR-041a known limitation about text channels
  repeated for an unreachable telephony provider.
- `docs/specs/func-phone-alerts.md`: where it states that limitation, a line that FR-045
  removes it. `docs/decisions.md`, the iteration report, `docs/traceability.md`,
  `docs/overview.md` (the outbox paragraph).

### 4.6 Upgrade and rollback

A process without this change writes no records and reads none. While both kinds deliver:

- an event the old process retries is repeated to everyone, as before;
- an event the old process delivered in part and the new one retries is sent again to everyone;
- an event the new process delivered in part and the **old** one retries is sent again to
  everyone, records or not.

Nothing is lost in any of them. The runbook says to upgrade the outbox-delivering roles (`all`,
`api`, `scheduler`) together. Events pending or dead at the upgrade have no records and are
sent to every target once more at their next attempt or replay.

Rolling back: bring the binaries of those roles back **first**, and only then apply the Down
migration. With the table dropped under a running process of this release, every read of
records fails and, by D9, every text fan-out stops until its events die.

## 5. Invariants

- **I1.** An event with three targets of which the second fails — for each of the five fan-outs
  that fail the event: the four of `internal/notify`, with an HTTP channel failing and with a
  mail channel failing, and the webhooks. Each of the other targets receives the event
  **exactly once** over all ten attempts and after a replay of the dead event.
- **I2.** The failing target is tried at every attempt, and when it starts accepting it
  receives the event once and the event becomes `delivered`.
- **I3.** An event whose every target accepts at the first attempt makes the same sends, in the
  same order, with the same bytes, as `main` at `cac7f5a`, and writes exactly one record per
  target sent to.
- **I4.** A webhook that fails makes no subscriber receive a second mail.
- **I5.** A subscriber whose mail failed does not fail the event; a retry made for a webhook
  tries that address again and no other; two subscribers whose addresses differ only by case
  are two targets and each is mailed once; no address is stored in `outbox_deliveries` or in a
  log line written by this change.
- **I6.** A phone half that fails makes no text channel receive the event twice; the phone
  half's own behaviour and records are byte for byte as before; a text channel that is also a
  phone channel's fallback receives the ordinary message once and the fallback message once.
- **I7.** A service alert retried after a partial delivery computes, at the attempt that ends
  it, the same `Requested`, `Resolved` and `Delivered`, the same coverage credit and the same
  "undeliverable" decision as one clean attempt — also when a channel that accepted at the
  first attempt was disabled or deleted before the second, and also when the credit could not
  be recorded at the first attempt.
- **I8.** The read of records failing sends nothing to a text target, fails the attempt, still
  runs change correlation for an opened service incident, still lets the phone half ring or
  send, and does not happen at all for an event a gate ends; the write of a record failing does not fail the delivery, is counted,
  and costs the attempt at most one second however many targets follow.
- **I9.** The records of a delivered event are gone when its row is purged; those of a dead
  event stay; a replay of one dead event and the replay of all send only to targets without a
  record; a record written after its event was purged is not an error.
- **I10.** A channel linked between two attempts receives the event at the second; a channel
  that has a record and is then edited does not receive it again.
- **I11.** Every suppression and gate decided at delivery time is evaluated at each attempt
  exactly as today.
- **I12.** A page with more subscribers than a first attempt's delivery budget could mail in
  turn has every one of them mailed at a clean first attempt, as on `main` at `cac7f5a`.

## 6. Tests

| What | Invariant |
|---|---|
| For each of the four notify fan-outs and the webhooks: three targets, the second fails at **every** attempt until the event is dead, then accepts and the event is replayed; the sends each target received are counted. For the four notify fan-outs twice: with an HTTP channel failing between a mail channel and an HTTP channel that accept at the first attempt, and with a mail channel failing between two that accept | I1 |
| The same with the second target accepting from attempt k | I2 |
| A golden of the sends of a clean first attempt for every topic, captured from the code before the change and compared as a set per event where the store lists targets in no stated order (`SELECT DISTINCT`, `= ANY`); the records counted | I3 |
| `incident_event` on the real `incidentFanout`: one failing webhook and three subscribers, mails counted over ten attempts | I4 |
| A subscriber's mail fails and a webhook fails once: that address is tried again, the others are not; two addresses differing by case; the table and the captured logs searched for an address | I5 |
| `monitor_transition` with a text channel and a phone channel whose provider fails: text sends counted; the phone goldens of FR-041 unchanged; a text channel that is also the fallback of the phone channel, both directions | I6 |
| `service_alert`: two of three recipients accept and the third fails then accepts; the two that accepted are disabled, then deleted, before the retry; the credit write fails at the first attempt — counts, credit and condemnation compared with one clean attempt | I7 |
| The record read fails for each topic: no text send; change correlation ran; the phone half of each of the four topics still called its provider; a suppressed and a superseded event end without a read. The record write fails: the event is delivered, the counter moves. The database stops answering after the channel read, twenty targets: the attempt spends at most one second on records and every target is sent to | I8 |
| Purge removes records with their event; a dead event's records survive; `ReplayDeadOutbox` and `ReplayAllDeadOutbox` send to the rest; `RecordOutboxDelivery` for a purged event returns nil | I9 |
| A channel linked after the first attempt; a channel edited after its record | I10 |
| The existing suppression and gate tests pass unchanged | I11 |
| Thirty subscribers and a mailer that takes half a second each, at a first attempt with its ten-second lease: all thirty are mailed | I12 |
| D8 case 1, written record refused: the write fails for target A **and** target B fails in the same attempt — at the retry A is sent to again, and no other recorded target is | D8 |
| D8 case 1, process stopped between an acceptance and its record: targets A, B, C; a wrapper over `outbox.Store` writes A's record, then at B's record writes nothing, cancels the worker and refuses its settling; after the lease a second worker skips A, sends to B again and sends to C | D8 |
| A settling lost after a clean attempt (the wrapper drops `MarkOutboxDelivered` and lets the lease run out): every target has a record and none is sent to again | D1 |
| `GET /api/v1/admin/outbox/dead`: `delivered_targets` present and correct, `0` for an event with phone deliveries only; the contract test against `openapi.yaml` | §4.4 |
| The two new metric families, every label value; a target counted `sent` whose record failed; an id counted by D6 that moves neither `skipped` nor a log line | §4.4 |
| Through the real worker on a real database, both storage modes: `make race-both` | all |

## 7. Not in this spec

- A separate attempt budget, backoff or dead-letter per target. The event still dies as a whole
  after ten attempts; what changes is who is sent to at each.
- The causal fence: a dead `incident_event` still holds back the later events of its incident
  for every target (§10). Decided by FR-048 / D-0293 (iter-0228): a dead event holds only the targets
  that have not accepted it.
- Retrying a failed subscriber mail on its own account, and bringing the subscriber mail under
  the delivery budget (§11, second pass).
- Treating two spellings of one mailbox as one subscriber.
- Exactly-once delivery, idempotency keys sent to receivers.
- The phone half, the phone fallback and its sweep, `subscriber_confirm`.
- The phone quota warning mails, which the scheduler sends without the outbox.
- Making the cumulative service-alert counters once-per-event.
- Any SPA change (§10).

## 8. Requirements

- **FR-045.** An outbox event retried after a partial delivery is sent only to the targets that
  have not accepted it: notification channels, incident webhooks (a project's and its
  organisation's) and status-page subscribers.
- **NFR-038.** An event delivered at the first attempt is sent exactly as before this change;
  delivery stays at-least-once per target with the cases D8 names; no address of a subscriber
  is stored or logged by this change.

## 9. Numbers

Requirement ids FR-045 and NFR-038 are free on `main` at `cac7f5a`. The iteration and decision
numbers are given to the implementer when the build is ordered; the migration is 00123 unless
another branch takes it first.

## 10. The owner's decisions

Answered by the owner on 2026-11-26; each as recommended.

1. **A replayed dead event** is sent only to targets without a record (D7). A replay does not
   clear the records.
2. **A dead incident event holding back its incident's later events for every target** stays as
   it is and is not part of this spec (§7). Whether it becomes a task of its own is decided
   after this spec is built. **Decided by FR-048 / D-0293 (iter-0228):** it became a task of its own,
   and a dead event holds only the targets that have not accepted it.
3. **The admin page** does not change. The dead-letter list's API gains `delivered_targets`
   (§4.4); no SPA change and therefore no mock.

## 11. Review history

**First external review of revision 1 (`6c7a15e4`) — CHANGES REQUIRED, 0 / 4 / 6 / 2.** All
twelve findings were confirmed and are answered in revision 2.

- **P1-1.** A snapshot channel that accepted and was then disabled or deleted fell out of the
  counts, so an announcement people heard could be condemned. D6 counts every requested id that
  has a record; I7 and its test name the case.
- **P1-2.** The subscriber key lower-cased an address that is stored and listed
  case-sensitively. The key is the hash of the address as the fan-out iterates it (D2, I5).
- **P1-3.** The subscriber mail ran on the background context. Revision 2 moved it to the
  delivery context; the second pass showed what that costs, and revision 3 took it back (see
  the second pass, P1-1).
- **P1-4.** `ON CONFLICT DO NOTHING` does not absorb a foreign-key violation. The constraint
  is named and 23503 on it returns nil (§4.1, §4.2, I9).
- **P2-1.** Only `outbox.Store` grows; the dispatchers reach the records through a recorder in
  the context, with a bounded write; `incidentFanout` moves where it can be tested (§4.2, §4.3).
- **P2-2.** The records are read after the gates, immediately before the fan-out; for an
  incident event a failed read does not skip change correlation (§4.3, D9, I8).
- **P2-3.** The cumulative counters still move at every attempt; D6 and I7 promise the values
  computed at an attempt (§7).
- **P2-4.** D8 names all four cases.
- **P2-5.** §4.6 covers a new process followed by an old one, the meaning of
  `delivered_targets` and the order of a rollback.
- **P2-6.** I1 and I2 no longer include the subscriber mail, cover a mail channel and run to
  the dead letter and its replay; the D8 test is two tests; rows are added for the API field,
  the replay of all, the shared fallback channel and the metrics.
- **P3-1.** §2 shows the phone half, the organisation-wide webhooks and the real caller of the
  subscriber mail.
- **P3-2.** The debug line carries the hash only; `delivered_targets` is always present;
  `TruncateAll` names the table; the stale `OutboxEvent` enums are corrected.

**Second pass on revision 2 (`322b3097`) — CHANGES REQUIRED, 0 / 2 / 3 / 1.** Ten of the twelve
first findings were found closed and two closed in part; six new findings, all answered in
revision 3.

- **P1-1.** Sending the subscriber mail on the delivery context, as revision 2 did for the
  first pass's P1-3, would have left the later subscribers of a large page unmailed at a clean
  first attempt and never retried — against D3, I3 and NFR-038. The review proposed to settle
  the event first and mail afterwards. Revision 3 takes the smaller step: the mail keeps
  today's context, I12 states that nobody is left out, D8 names the overlap that remains, and
  the budget for this mail is left to a later task (§7). Settling before mailing would change
  when an incident's next event is released and would lose the rest of the mails at a crash;
  neither belongs in a change whose promise is "as before at a first attempt".
- **P1-2.** A five-second record write inside the loop could spend the budget and the lease.
  One second, and none after the first failure of an attempt (D9, §4.3, I8).
- **P2-1.** The recorder has four named operations, so that `failed` can be counted and D6's
  question moves no counter (§4.3).
- **P2-2.** The D8 test stops the process between an acceptance and its record; the lost
  settling is its own row; I1 has a mail channel among those that accept first (§6).
- **P2-3.** D9 says "to a text target"; the read is made inside the text half for the four
  topics with a phone half (§4.3, I8).
- **P3-1.** D8 case 4, `DROP TABLE IF EXISTS`, the unordered lists in the golden (§6).

**Third pass on revision 3 (`b2d9e37b`) — APPROVED, 0 / 0 / 0 / 0.** Every earlier finding was
found closed and the choice made for the subscriber mail consistent. The review named two
narrow cases in which a subscriber fares worse than on `main` while the database is degraded,
both accepted: a failed read of the records delays the mail to the retry; and when the webhooks
take nearly the whole budget of a first attempt and a record write then stalls for its second,
the subscriber list — still read on the delivery context, as today — is not read, and that
event's mail is not sent. The spec is ready to build.
