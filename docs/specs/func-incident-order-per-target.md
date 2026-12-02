# func-incident-order-per-target — an incident's events are kept in order for each target, not for all of them together (FR-048 / NFR-041)

> **STATUS: implemented in iter-0228 (D-0293). Revision 4 — APPROVED by external review pass 3 (§11),
> its three P3 notes taken in; ordered by the owner on 2026-11-27 (the per-target variant, §10), who
> confirmed §10's items 2–6 on 2026-12-01. The build and its three code-review rounds added what §12
> lists and the text above it does not have (D-0293).** Written against `main` at `dd7db50`; the branch was
> last rebased onto `main` at `1840985f` (iter-0227, iter-0229 and iter-0230 changed none of the
> fan-out, webhook or subscriber-delivery code this spec describes; iter-0230 made the two replay
> routes audited, which §12 builds on).

## 1. Why

D-0177 keeps the events of one incident in order by not handing out an event while an earlier
event of the same incident is undelivered — to anybody. FR-045 made delivery per target; the
order is still per event. So one target that does not answer holds every other target back:

- A project has two incident webhooks and a status page with subscribers. One webhook answers
  500. The event "incident opened" reaches the other webhook and the subscribers at its first
  attempt, and is retried for the broken one: ten attempts over about 85 minutes.
- For those 85 minutes no update and no resolution of that incident is sent to anyone — the
  working webhook and the subscribers included, who are owed nothing but the next event.
- Then the opening is dead, and the incident's later events wait until an operator replays it.
  The replay goes to the broken webhook, fails, and dies again. The subscribers are never told
  the incident is over.

The order exists so that no receiver is told an ending before its beginning. That is a
property of each receiver. This spec keeps it for each receiver and stops one receiver's
failure from silencing the others.

## 2. What exists (read from the code)

- An `incident_event` row is fenced (migration 00088): its waiting status is `pending_fenced`,
  never `pending` (`outbox_events_fence_check`). Below, **pending** means either waiting status
  and every statement must name both.
- `ClaimDueOutbox` (`internal/store/outbox.go`) does not claim an `incident_event` while another
  `incident_event` of the same incident, earlier in the order
  `(COALESCE(seq, 0), created_at, id)`, has a status other than `delivered` — pending, in
  flight or dead. The partial index of migration 00087 (`status <> 'delivered'`) serves the
  question. A batch is returned in the order the rows became due.
- A claim adds one to `attempts`, sets a new `claim_token` and leases the row through
  `next_attempt_at`: `10 s × 2^attempts` with `attempts` as it was before the claim, at most
  one hour. The worker (`internal/outbox/outbox.go`, `process`) settles a claim in one of three
  ways: `MarkOutboxDelivered`; `FailOutbox`, which leaves the row pending for the rest of that
  lease — its backoff — or parks it `dead` at ten attempts; and `ReleaseOutboxClaim`, for a row
  whose lease, less two seconds of headroom, ran out before its turn: the attempt is given
  back, the row is due at once and its `claim_token` is set to null. `FailOutbox` and
  `MarkOutboxDelivered` leave the token as it is, so a row that failed and waits for its
  backoff looks exactly like one being delivered now: token set, `next_attempt_at` ahead.
- An `incident_event` is delivered by `incidentfanout.Fanout.Deliver`
  (`internal/incidentfanout/incidentfanout.go`): `webhook.Dispatcher.Deliver` to the enabled
  webhooks of the project and the organisation-wide ones of its organisation, whose joined
  error fails the event; then `subscribe.Notifier.Deliver` to the confirmed subscribers, whose
  error — a failed mail, or a failed read of the subscriber list — is logged and does not fail
  the event. The subscriber fan-out sends nothing for an impact rise that does not reach
  critical (FR-042 §4.5). In production it always exists (`internal/cli/cli.go`): when mail is
  not configured each address fails with `mailer: not configured`. The mails are sent on the
  background context (FR-045 D3): a worker whose lease ran out goes on mailing.
- FR-045: before the fan-out the worker reads the event's records (`withRecorder`,
  `OutboxDeliveredTargets`) and puts a `domain.DeliveryRecorder` in the context; each loop
  skips a target that has a record (`Skip`), and reports each send (`Accepted`, which writes
  the record, or `Failed`). Only an acceptance is recorded. A failed read of the records fails
  the attempt before anything is sent. Targets are listed anew at every attempt.
- A replay (`ReplayDeadOutbox`, `ReplayAllDeadOutbox`) sets a dead row pending with
  `attempts = 0`, due at once, and keeps its records and its token. The dead-letter list
  (`GET /api/v1/admin/outbox/dead`) carries `last_error`, `attempts` and `delivered_targets`;
  the admin page (`frontend/src/views/AdminOutboxView.vue`) shows the topic, the attempts, the
  error cut to its column with the whole text as a tooltip, and the payload when opened; it
  shows neither the event's id nor `delivered_targets`, and after one replay it removes that
  row without reading the list again.
- Only `incident_event` is ordered in the claim. `service_alert` (FR-021 §16.5) and
  `monitor_transition` have gates of their own at delivery.

## 3. Decisions

**D1. The rule.** An `incident_event` is sent to a target only when every earlier event of the
same incident that is still unfinished has a record for that target. *Earlier* is D-0177's
order, `(COALESCE(seq, 0), created_at, id)`. *Unfinished* is any status but `delivered`:
pending or dead. A target for which the rule does not hold is **held** at this attempt: it is
not sent to, no record is written, and it is tried again at the event's next attempt.

A delivered earlier event imposes nothing, as today: a target that did not exist when it was
delivered, and a subscriber whose mail for it failed, receive the later events.

**D2. Whom an earlier event addresses.** An earlier event holds a target back only if it is
itself addressed to targets of that kind: a webhook always; a subscriber unless the earlier
event is one the subscriber fan-out does not send. That test becomes one method of
`domain.IncidentEvent`, called by the subscriber fan-out and — on the earlier event's whole
payload, decoded — by the hold; no SQL repeats it.

A subscriber without a record of an earlier unfinished event is held whatever the reason — not
yet mailed, or mailed and failed: only an acceptance is recorded, and the earlier event's next
attempt will mail that address again (FR-045 D3), so mailing the later event now could put an
ending before its beginning. Such a subscriber stops being held when the earlier event is
delivered, like anyone.

Two consequences, stated because they are not obvious. While an earlier event waits for its
backoff, a target that has no record of it — a webhook or a subscriber added since, a
subscriber whose mail bounced — waits for that backoff, up to an hour: only a target that
accepted the earlier event receives the later one at once. And once an earlier event is dead,
every later event of the incident is parked dead as long as one such target exists, even after
the webhook that killed the earlier event has been deleted: the dead event is still owed a
replay, and the replay (D6) then delivers the chain. Replaying is the instance administrator's
action, as it is for every dead event.

**D3. The claim waits only for an attempt, not for a backoff.** An `incident_event` is not
claimed while an earlier event of its incident is pending and either **claimed and not
settled** or **due**. One that failed and waits for its backoff, one that is held and waits
(D5), and a dead one do not stop the claim: D1 decides at delivery, target by target.

The state needs no new column. `FailOutbox` and D5's settling set `claim_token` to null, as
`ReleaseOutboxClaim` already does; a claim sets it. The condition: no earlier `incident_event`
of the incident with status `pending` or `pending_fenced` and
`claim_token IS NOT NULL OR next_attempt_at <= now()`.

- *Claimed and not settled* covers an attempt in flight, a worker that stopped, and a row an
  earlier release failed without clearing the token — each blocks as it does today, until its
  next claim settles.
- *Due* covers a new row, a replayed row, a released row and a backoff that has run out: the
  earlier event goes first. So one claim never returns two events of one incident, and while
  an earlier event is due two concurrent claims never take it and a later one between them: a
  row another session is claiming is still due in this session's snapshot. A later event
  claimed while the earlier one was in its backoff or dead may still be in flight when the
  earlier one is claimed; D4 covers that.

So a target that accepted the earlier event waits for that event's attempt — seconds — and
never for its backoff.

**D4. Order for a target is by its records.** A record exists only after the target accepted
the event. A later event reads the earlier events' records immediately before its fan-out and
sends to a target only if they are all there. Among workers that hold a live lease, a target
is never sent a later event before it accepted every earlier unfinished one; the worst a race
does is hold a target for one more attempt.

What this does not reach is what D-0177 and FR-045 D8 already name: a worker whose lease ran
out is still inside its sends — a webhook request that arrives late, which the receiver can
discard by `(incident.id, seq)` — and the subscriber mails are outside the delivery budget
altogether. If another worker then settles that earlier event as delivered, a later event may
be mailed to a subscriber before the first worker's mail of the earlier one arrives. The
guarantee is dispatch order per target within a lease; arrival is the receiver's (§7).

**D5. What an attempt with held targets becomes.** The recorder gives the worker, beside the
fan-out's error, the number of targets held at this attempt and the ids of the **holding
events**: the earlier unfinished events that held at least one target by D1 and D2 — every
such event, not only the first found for a target.

| The attempt | Settled as |
| --- | --- |
| the attempt has an error — a webhook send, the list of webhooks, D7, D8 — held targets or not | a failure, as today: `FailOutbox`, the attempt spent, backoff, dead at ten; no `outbox_event_held` line |
| nothing failed, nothing held | delivered, as today |
| nothing failed, some targets held | by the **current** state of the holding events, in the one statement that settles, guarded by the claim token |

That statement gives the attempt back, clears the token, keeps the status's class, and:

| Holding events now | The event |
| --- | --- |
| at least one is pending | **held**: stays pending; `next_attempt_at` is five seconds after the latest of `now()` and the earliest backoff end among the pending holding events — for one that is claimed and not settled, whose `next_attempt_at` is a lease and not a backoff, `now()` |
| none is pending and at least one is dead | **dead**: parked at once |
| every one is delivered, or gone | stays pending, due at once, `last_error` empty: what held it has ended since the read. No `outbox_event_held` line |

`last_error`, exactly: `held: targets waiting: <N>; earliest event holding them: <id> (seq <S>)`
for a held event and `held: targets waiting: <N>; dead event holding them: <id> (seq <S>) —
replay it` for one parked dead. The event named is chosen by the settling statement itself:
the earliest, by D1's order, of the holding events whose status at that moment is not
`delivered` — so never one that has been delivered since the read; for an event parked dead
that is the earliest dead one. `seq 0` when the payload carries none. The statement returns
the outcome, the stored `attempts`, the `last_error` it wrote and the id it named, which is
what the worker logs.

A held event spends no attempt: it has failed nowhere, and its `attempts` after the settling
are what they were before the claim. It is tried again after each attempt of an event holding
it, never sooner than five seconds, so it ends when that one does. Everyone who was not held
has it already and has a record. A subscriber held is a reason to keep the event, though a
subscriber whose mail failed is not: otherwise a subscriber held at an event's only attempt
would never be mailed it.

`cerbix_outbox_dead_total` counts an event parked while held: it is in the dead-letter list
like any other. Its `outbox_dead` log line carries the attempts as stored.

**D6. A replay replays the incident's chain.** A replay always sets the named dead row pending,
whatever its topic, as today. When that row is an `incident_event` whose payload names an
incident — a non-empty `incident.id` — the same statement also sets pending every other dead
`incident_event` of that incident; "Replay all" does so already. The earliest is claimed first — it is due, D3 — and the rest follow target by
target; each goes only to the targets without a record (FR-045 D7). An operator therefore
needs no id: any row of the incident releases all of them, and no event can be replayed ahead
of the one that holds it.

**D7. A subscriber list that cannot be read.** Today that error is logged and the event is
delivered. For an event that has an earlier unfinished event addressed to subscribers, it
fails the attempt instead: the subscribers that would have been held are unknown, and marking
the event delivered would lose it for them. With no such earlier event the error is handled as
today.

**D8. Reading the earlier events fails closed.** The event's own records and, for every earlier
unfinished event of its incident, the id, the status, `created_at`, the payload and the records
are read in one statement, in D1's order, immediately before the fan-out. If the read fails, nothing is sent and the
attempt fails — FR-045 D9's rule, counted and logged as that read is today.

**D9. Mixed versions, and no migration.** Nothing in the schema changes. Beside this release:

- a worker of `main` before this change (with FR-045) claims by the old, stricter rule and
  leaves the token on a row it failed, which then blocks the later events until its next claim:
  a delay, as before this change;
- a worker of a release **without FR-045** (v0.3.x) writes no records and re-sends a retried
  event to every target. Whenever it retries an opening after a new worker has sent the
  resolution to the targets that had accepted the opening, those targets receive the opening
  again after the resolution — events out of order, for as long as the two kinds of worker run
  side by side, at every retry the old one takes. So the upgrade from a release without FR-045
  stops the roles that own the outbox (`all`, `api`, `scheduler`) before the new ones start —
  the procedure the runbook has for migration 00088. Probers and agents keep running. Skipping
  the stop loses no event and corrupts nothing.
- a **rollback** to a release without FR-045, even with every process stopped first: an
  incident event still pending or dead is re-sent by the old worker to every target, those
  that already received the incident's later events included. Before such a rollback the
  dead-letter list and the pending incident events are looked at; the runbook says how.

## 4. Changes

### 4.1 Store (`internal/store/outbox.go`)

- `ClaimDueOutbox`: D3's condition, written with both waiting statuses and with
  `status <> 'delivered'` kept so that the index of 00087 serves it.
- `FailOutbox`: also `claim_token = NULL`.
- `ReplayDeadOutbox`: D6 — the row itself in every case; the chain only for an
  `incident_event` with a non-empty incident id, so a dead row of another topic, or one whose
  payload names no incident, is replayed alone and never matches rows of other incidents.
  `ReplayAllDeadOutbox`, `ReleaseOutboxClaim`, `MarkOutboxDelivered`: unchanged by this text; the build
  put both replays and the settling behind one lock and bounded the replays (§12).
- The read of D8: one statement — the event's own records, and the earlier unfinished events
  by D1's order formula with their records `LEFT JOIN`ed, so that an event without earlier
  ones and an earlier one without records both come back.
- The settling of D5, given the claim token, the number held and the holding ids; it returns
  what D5 names, or that the token no longer matched.

The interface that grows is `outbox.Store` (`internal/outbox/outbox.go`); its fakes are
`fakeStore` (`internal/outbox/outbox_test.go`), `deliveryFake`
(`internal/outbox/delivery_fakes_test.go`) and `fr045Queue` (`internal/outbox/fr045_rig_test.go`).

### 4.2 Worker and fan-outs

- `domain.DeliveryRecorder` (`internal/domain/outbox_delivery.go`) gains two questions, and its
  four test implementations grow with them: *held*, by kind and key, which counts and logs as
  `Skip` does; and the bare *does an earlier unfinished event address this kind*, with no count
  and no line, as `HasRecord` is to `Skip`. For an `incident_event`
  `withRecorder` reads D8's set; the recorder answers *held* by D1 and D2, counts the targets
  it held and collects the holding ids. The other topics get the recorder they get today, for
  which nothing is ever held.
- `webhook.Dispatcher.Deliver` and `subscribe.Notifier.Deliver` ask *held* after `Skip` and
  before sending. A context without a recorder behaves as before FR-045.
- `subscribe.Notifier.Deliver` tells a failed read of the list apart from a failed mail. When
  the recorder's bare question says an earlier unfinished event addresses subscribers,
  `incidentfanout` returns the failed read joined with the webhooks' error, if any (D7);
  otherwise it logs it as today.
- `deliver` returns the recorder's summary to `process`, which settles by D5.

### 4.3 What an operator sees

- `cerbix_outbox_target_deliveries_total{kind,result}` gains the result `held`, named in its
  help text; `cerbix_outbox_dead_total`'s help text, the description of the dead-letter list in
  `openapi.yaml` and the admin page's subtitle no longer say that a dead event exhausted its
  retries — it is "parked as dead": an event parked while held shows no attempts.
- Log lines: `outbox_delivery_held` at debug for each held target, with `id`, `topic`, `kind`
  and `key` — the target named by kind and key only, a subscriber's key being the hash, as in
  FR-045; `outbox_event_held` at info, once per attempt
  settled as held, with `id`, `topic`, `held_targets` and `holding_event`; `outbox_dead` with
  D5's sentence for an event parked while held.
- The admin page: after one replay it reads the list again, since a replay now releases other
  rows too; and the subtitle's words above. No new element, hence no mock.
- `openapi.yaml`: the replay of one event says that for an `incident_event` it replays the
  incident's dead events; `last_error` of an outbox event describes the sentence a dead event
  parked while held carries. The TypeScript schema is regenerated; `make spa-snapshot`.

### 4.4 Documents

`docs/runbook.md` (what a held event is; reading the dead-letter list; one replay releases the
incident's chain; the metric and the log lines; why later events of an incident keep being parked
after a broken webhook is deleted, and that the replay ends it; the upgrade stop and the
rollback of D9, with the upgrade notes of the FR-045 section, which today describe no stop,
brought in line), a decision record that
amends D-0177's "a dead predecessor blocks" to "holds the targets that have not accepted it",
`CHANGELOG.md` with the upgrade stop under "Read before upgrading" and the upgrade and rollback
notes of migration 00123 in the same release, which today allow old and new workers side by
side, brought in line with D9, the iteration report,
`docs/traceability.md`, `docs/overview.md` where it describes the outbox's order, and FR-045's
spec §7 and §10 item 2, which named this as undecided.

## 5. Invariants

Receivers in these scenarios record what they were sent and in what order.

- **I1.** One webhook fails the opening; a second webhook — and, in a second case, an
  organisation-wide one — and a subscriber accept it. The resolution, enqueued while the
  opening waits for its backoff, is sent to them at its first attempt and not to the failing
  webhook; the event is held, its `attempts` as before the claim, its token null, D5's sentence
  in `last_error`.
- **I2.** When the failing webhook then accepts the opening, the resolution's next attempt
  sends to it alone and the event is delivered. It never received the resolution before the
  opening.
- **I3.** When the opening dies, the resolution is parked dead at its next attempt, sending to
  nobody, with D5's sentence naming the opening and its `seq`; `delivered_targets` counts those
  it reached; `cerbix_outbox_dead_total` rises by one.
- **I4.** Replaying either dead event of that incident sets both pending; once the webhook
  answers it receives the opening and then the resolution, and nobody else is sent either
  again. Dead events of other incidents are not touched; a dead event of another topic, and a
  dead `incident_event` whose payload has an empty incident id, are replayed alone.
- **I5.** Three events — opening, update, resolution — with one webhook failing the opening:
  the healthy targets receive all three in order without waiting for a backoff; the failing one
  receives none until the opening, then all three in order.
- **I6.** The claim: an earlier event that is due — new, replayed, released, or its backoff run
  out — or claimed and not settled stops the later one; one in its backoff, one held and
  waiting, and a dead one do not. A claim of every due row never returns two events of one
  incident, whatever their due times; with the earlier event due, two concurrent claims take
  the earlier one and nothing else of the incident. Rows
  without `seq` keep their order by `created_at` and id.
- **I7.** A subscriber whose mail for a delivered event failed, and a webhook created after an
  event was delivered, are not held. A webhook created while the opening is pending is held
  until the opening's retry reaches it, then receives both in order.
- **I8.** An impact rise below critical, pending for a webhook, holds no subscriber: the next
  event is mailed at its first attempt. A rise to critical in the same place holds them.
- **I9.** A held webhook deleted or disabled is no longer a target: an event held by it alone
  is delivered at its next attempt.
- **I10.** A subscriber whose mail for the pending opening failed is held for the resolution
  until the opening is delivered, and then mailed it. With the opening dead and its failing
  webhook deleted, that subscriber alone parks the resolution dead; one replay delivers both
  events and leaves nothing dead.
- **I11.** The read of D8 fails: nothing is sent, the attempt fails and is counted as a failed
  record read, and the next attempt delivers correctly. The subscriber list cannot be read for
  an event with an earlier unfinished event addressed to subscribers: the attempt fails and the
  event is not marked delivered; without such an earlier event it is delivered as today.
- **I12.** A mixed attempt — some targets held and one webhook failing the later event itself —
  is a failure: the attempt is spent, there is no `outbox_event_held` line. A webhook failure
  and an unreadable subscriber list in one attempt: the error names both.
- **I13.** Order under two workers, through a wrapper over `outbox.Store` that stops a worker
  at a named point, the later event's delivery set against the earlier one's retry at each of:
  before the earlier one's send; between the receiver's acceptance and the record's write;
  between the record and `MarkOutboxDelivered`; with the record's write refused; and with the
  earlier one delivered, or dead, or replayed, between the later one's read and its settling.
  In each, no receiver sees the later event first; in the last three the later event ends
  pending and due with an empty `last_error`, dead, and held respectively — never dead behind
  a delivered event. With two holding events of which the earlier is delivered between the read
  and the settling, the sentence names the other.
- **I14.** A held event's wait: with the holding event claimed and not settled, and with its
  backoff already run out, the held event's `next_attempt_at` is five seconds ahead, never in
  the past and never the holding event's lease.
- **I15.** A held event that has failed `k` times before keeps `attempts = k`; one that later
  fails on its own account has the rest of its ten attempts.
- **I16.** An incident whose earlier events are all delivered: the requests each webhook
  receives, the set of subscribers mailed and the mails' texts, and the event's final status,
  attempts and `last_error` are what they were before this change. Every other topic is
  untouched, its claim included.
- **I17.** No migration and no schema change.

## 6. Tests

| Test | Proves |
| --- | --- |
| Store tests on PostgreSQL of the claim, in `internal/store` | I6 |
| Store tests of the read, of the settling's three outcomes with the claim token lost, and of the replay | D5, D6, D8, I14, I15 |
| Through the real worker, the real fan-out and HTTP receivers on a real database, in `internal/outbox` | I1–I5, I7–I10, I12 |
| A wrapper over the store that fails the read, and one that fails the subscriber list | I11 |
| Two workers with the stops of I13 | I13 |
| A golden of an incident's deliveries captured before the change, subscribers compared as a set | I16 |
| The metric's new value in the scrape, the three log lines, a subscriber named by hash only | §4.3 |
| vitest of the admin page: the list is read again after a replay; the subtitle's new words | §4.3 |
| The schema fingerprint test, unchanged | I17 |
| `make race-both` | all, both storage modes |

`TestADeadPredecessorHoldsTheIncidentStream` (`internal/store`) states the claim rule this spec
replaces; it is rewritten to state D3 — a dead earlier event no longer stops the claim — and
D1 is proved in `internal/outbox`. Every new test is run before the change and fails for the
expected reason, the golden aside.

## 7. Not in this spec

- A separate attempt budget, backoff or dead letter per target: an event still fails and dies
  as a whole; what changes is who waits for whom.
- Sending a later event to a target that never accepted an earlier, dead one. The target waits
  for the replay, as D-0177 decided; the others no longer wait with it.
- Order past a lease: a worker that lost its lease and is still sending, and the subscriber
  mails outside the delivery budget (D4). Bringing those mails under a budget and a retry of
  their own is FR-045's open item and stays one.
- Dropping or replacing a broken target automatically.
- The order of any other topic.
- Showing an event's id or `delivered_targets` on the admin page.

## 8. Requirements

- **FR-048.** An incident's event is sent to each target as soon as that target has accepted
  every earlier unfinished event of the incident; a target that has not is held, alone; one
  replay releases the incident's dead events in order.
- **NFR-041.** Among workers holding a live lease, no target is sent an incident's event before
  it accepted every earlier unfinished one; an event whose incident has no earlier unfinished
  event is delivered exactly as before; a held event spends no attempt and is retried no
  sooner than five seconds later; no schema changes.

## 9. Numbers

FR-048 and NFR-041 are free on `main` at `dd7db50`. No migration. Iteration and decision
numbers are given when the build is ordered (iter-0227 and D-0292 are taken by the defects
iteration ordered the same day).

## 10. The owner's decisions

1. **The per-target order, not a smaller remedy** — the owner's order of 2026-11-27, after
   rejecting "a dead event stops blocking" as a half-measure.

Proposed by the author and confirmed by the owner on 2026-12-01:

2. **A target that never accepted a dead event keeps waiting for its replay** (D5, §7); it is
   not sent the later events without it.
3. **One replay releases the incident's whole dead chain** (D6).
4. **The upgrade from a release without FR-045 stops the outbox owners** (D9). Revision 1
   proposed a new column; since revision 2 there is no migration.
5. **No mock**: the admin page gains no element; it reads its list again after a replay and
   its subtitle says "parked as dead".
6. **A subscriber without a record of a dead event is held like a webhook** (D2): the later
   events are parked until the replay, also when that subscriber is the only one waiting.

## 11. Review history

**External review pass 1 (2026-11-28, at `798ac2f3`): CHANGES REQUIRED — P0 5, P1 4, P2 5,
P3 4. All accepted; revision 2 answers them.**

| Finding | Answer |
| --- | --- |
| P0-1 mixed versions break the order: an old worker leaves `settled_at` on a row in flight; D8 was false; no Down | D3: no new column — the claim token, which every release sets at a claim, is the state; D9 states the one case that still needs the upgrade stop; no migration, so no Down |
| P0-2 the claim could return two events of one incident, in either order, and to two workers | D3: an earlier event that is due stops the claim; I6 |
| P0-3 `pending_fenced` was missing everywhere | §2, D3, D5, §4.1: both waiting statuses; the settling keeps the status's class |
| P0-4 a replay between the read and the settling parked the later event dead behind a delivered one | D5: the settling decides by the holding events' current state; I13 |
| P0-5 a failed read of the subscriber list marked the event delivered and lost the held subscribers | D7, I11 |
| P1-1 a worker past its lease, mailing outside the budget, lets a later mail overtake | D4, NFR-041 and §7 state the bound: within a lease |
| P1-2 one replay did not release the rest; the admin page shows no id | D6: any row replays the incident's chain; §4.3: the page reads its list again; the sentence carries `seq` |
| P1-3 mail not configured is not "no subscriber fan-out"; a failed mail cannot be told from an untried one | §2 corrected; D2 states that such a subscriber is held and why; I9 narrowed to webhooks, I10 added |
| P1-4 `next_attempt_at` of a held event: a loop without a pause, and an hour's sleep on a lease | D5: computed at the settling, never less than five seconds ahead, a lease is not a backoff; I14 |
| P2-1 a count is not enough for D5; which id; the sentences | D5: the holding events defined, the earliest named, both sentences exact |
| P2-2 the dead counter and the logged attempts | D5, §4.3 |
| P2-3 D2 in SQL and in Go could differ; the read's snapshot and joins; the release | D2: one method on the payload; §4.1: one statement with `LEFT JOIN`; the release is unchanged and, being due, goes first (D3) |
| P2-4 the wrong list of fakes; the recorder interface not named | §4.1, §4.2 |
| P2-5 gaps in I8, I10–I13 and the store test's place | I8, I11–I16, §6 |
| P3-1 the page does not show `delivered_targets` | §2, §7 |
| P3-2 the lease formula and the release's headroom | §2 |
| P3-3 `monitor_transition` has a gate too | §2 |
| P3-4 the schema test must not open the whole table | no migration: the test is unchanged (I17) |

**External review pass 2 (2026-11-28, at `490fc74a`): CHANGES REQUIRED — P0 0, P1 2, P2 4,
P3 1; 16 of the 18 findings of pass 1 closed, two half closed. All accepted; revision 3
answers them.**

| Finding | Answer |
| --- | --- |
| P0-5 (half): the fan-out had no way to ask without counting; the webhooks' error could be overwritten; D5's first row left D7 out | §4.2: a bare question on the recorder, the errors joined; D5's first row is any error of the attempt; I12 |
| P2-1 (half): the sentence could name an event delivered since the read; the third outcome's `last_error`; what the settling returns; `created_at` in the read | D5, D8, §4.1, I13 |
| NEW-1 a replay of another topic, or of a payload with an empty incident id | D6, §4.1, I4 |
| NEW-2 the risk of skipping the stop was understated; rollback; the runbook's FR-045 section | D9, §4.4 |
| NEW-3 a subscriber alone parks later events dead after the webhook is deleted; a new target waits for a backoff | D2 states both; D3's sentence narrowed; I10; §10 item 6 |
| NEW-4 I6 claimed more than the claim gives | D3, I6 |
| NEW-5 help text, the page's subtitle, the log line's attributes, a late webhook request | §4.3, D4 |

**External review pass 3 (2026-11-28, at `9749baf5`): APPROVED — P0 0, P1 0, P2 0, P3 3; all
seven findings of pass 2 closed.** Revision 4 takes in the three notes: the holding events are
those that held a target by D1 and D2, all of them (D5); the debug line's attributes, the
wording of the help text and the subtitle's test (§4.3, §6); the upgrade notes of migration
00123 in `CHANGELOG.md` (§4.4).

## 12. Added in the build (D-0293)

The approved text above is kept as reviewed. The build and the three rounds of its code review
(iter-0228) added the following; D-0293 holds the reasons and the tests.

1. **One advisory lock serialises a replay and a held settling.** `SettleHeldOutbox`,
   `ReplayDeadOutbox` and `ReplayAllDeadOutbox` each run in a transaction that first takes
   `pg_advisory_xact_lock` on the key `outboxReplayLockKey` (`0x6365726269780005`, slot 5 of the
   `cerbix` namespace): shared for the settling, exclusive for a replay. Without it a replay
   committed between the settling's read and its write could leave a later event parked dead
   behind an event that is pending again. The three transactions are opened READ COMMITTED
   explicitly, so that the statement after the lock sees what the lock waited for, whatever the
   database's default isolation is.
2. **A replay is bounded.** Inside its transaction, before the lock is asked for: `lock_timeout`
   5 s and `statement_timeout` 15 s, under a client-side limit of 25 s. A replay ended by any
   of the three changes no row and answers `ErrOutboxReplayTimeout`; both routes then answer
   503 `the replay timed out; nothing was replayed`, log `outbox_replay_timed_out` and write
   no audit row. `openapi.yaml` documents the 503 on both routes.
3. **A replay whose request has ended does not commit.** The request's context is checked
   before the commit; the caller gets its own error, never the timeout sentinel, and no row
   changes. The rollback of a replay and of a settling runs on a context of its own, bounded by
   one second, so it is sent even then.
4. **A chain replay is audited with its count.** `ReplayDeadOutbox` returns how many rows it
   set pending; the `outbox.replay` audit row reads `event <id>` for one row and
   `event <id> (+N of its incident)` for more. The answer stays 204.
5. **An act committed before the client left is still audited.** The API's shared audit helper
   writes its row on a context detached from the request's cancellation and bounded by 3 s, for
   every audited action, not the replays alone. The act and its audit row remain two
   transactions: a failed audit write leaves the act without its row, logged as
   `audit_record_failed`.
6. **Mixed versions.** During a rolling upgrade an `api` of the release before replays the
   named row alone and without the lock; `docs/runbook.md` says to replay from an upgraded
   instance, or to use "Replay all", until every `api` and `all` runs this release.
7. **The admin page** reads the list again after a replay (§4.3) and, beyond that, says a
   failed read, a failed replay and a failed "Replay all", keeps the rows on screen, applies
   only the newest read, and does not let an earlier read clear a later replay's error. No new
   element, hence still no mock.
