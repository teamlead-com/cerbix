# func-alert-text-bounds — a name has a length, and an alert always fits its channel (FR-044 / NFR-037)

> **STATUS: revision 5 — APPROVED by the external review (fifth pass, 2026-11-25); DONE —
> built in iter-0221 (D-0287), closed by the owner on 2026-11-26; two clarifications after the
> build are in §11.** Revision 1 was approved by the owner on 2026-11-25 (§10). Revisions 2 to 5 keep
> every decision of the owner and change how they are carried out where the reviews showed the
> text could not be built as written. Written against `main` at `76c680c`.

## 1. Why

A monitor's name has no length limit, and it is written into every alert text at full length. A
name of about 4,000 characters makes the Telegram message longer than Telegram accepts, and the
send is refused on every attempt. Found while building FR-041c, where the same fault met a phone
channel's fallback message (`func-phone-alerts.md` §6.3, §14); the owner put it here.

It is not one field and not one channel:

- **Twelve typed fields have no maximum of their own**: the names of a monitor, a service, a
  project, an organisation, a notification channel, a status page (its title), a component, an
  escalation policy and an on-call schedule; an incident's title; an incident update's body; a
  user's display name. The columns are `text` without a check. Only the size of a request bounds
  them, and that differs by door: 1 MiB for most of the API, 64 KiB for creating a service and
  for the public routes, 16 MiB for the Alertmanager receiver. One exception exists: a service's
  name in a Monitoring-as-Code bundle is limited to 120 **bytes**
  (`internal/fileprovider/service.go`).
- **No chat or webhook text is cut.** `internal/notify/notify.go` builds the Telegram, Slack and
  webhook text from the raw name (`Message`, `transitionText`, `renderTransition`, `renderText`,
  `renderProjectText`, `renderAlertText`). Bounded today are only an SMS
  (`internal/telephony/message.go`), a mail's subject (200 characters,
  `internal/mailer/message.go`) and the lines of a phone fallback
  (`internal/telephony/fallback.go`).
- **A name is not cleaned either.** A line break typed into a monitor's name becomes a line break
  in the chat message. Only the phone paths clean a name (`normaliseName`,
  `internal/telephony/text.go`).
- **A spoken message has no limit.** `RenderVoice` builds the provider's XML with the name said
  twice, whatever its length; the provider accepts at most 4,000 characters of it (D5).
- **Names enter past the API.** Monitoring-as-Code checks a monitor's name for emptiness only;
  converting a composite monitor copies its name into the service's; the Alertmanager receiver
  takes an incident's title and its first update's body from annotations; a display name comes
  from the identity provider's token.

**What one message that does not fit costs.** The outbox retries an event as a whole
(`notify.Deliver`: "returns a joined error if any channel fails … so the outbox retries the whole
event"; `webhook.Dispatcher.Deliver` says the same). A Telegram channel that refuses a too-long
text fails the event ten times over about 85 minutes (waits of 10 s doubling, `ClaimDueOutbox`),
and **every other chat, mail and webhook channel of that monitor receives the same alert on each
attempt**. Phone channels do not: their deliveries are recorded and not repeated.

## 2. Requirements

- **FR-044.** Every typed name has a maximum length, checked at every door a person or a file
  can enter it by; and every outbound message is made to fit the limit of the channel that
  carries it, whatever the stored lengths are.
- **NFR-037.** A chat, mail or webhook text whose names are within the limits of D1, hold no
  character of the classes D4 names (control characters, line and paragraph separators, format
  characters other than the two joiners) and hold at least one character that is neither white
  space nor a joiner reads **byte for byte** as before. A phone text does too while each name in
  it is within the bound D4 gives that text: a call and a reply that names a person are new
  bounds of 60 and shorten a longer name that was spoken or sent whole before. No stored row is
  rewritten by the upgrade. An
  entity whose name is already too long keeps working and every other field of it can still be
  edited, by the API and by a Monitoring-as-Code bundle alike.

## 3. The decisions

**D1 — the limits (owner, approved).** Counted in characters — Unicode code points — of the
value **as the door stores it**: where a door removes the white space at the ends today, after
that; where it stores the value as sent, of the value as sent. So every value a door accepts is
within the limit as stored, `alerttext.Name` never cuts it, and `maxLength` in `openapi.yaml`
means the same thing.

| Field | Maximum |
| --- | --- |
| Monitor name, service name, project name, organisation name, notification channel name, status page title, component name, escalation policy name, on-call schedule name | **120** |
| Incident title | **200** |
| Incident update body (the first one, written when an incident is opened, included) | **10,000** |
| User display name | **120** |

120 is what Monitoring-as-Code already allows a service's name (there in bytes; it becomes
characters, which only admits more). 200 is the length a mail subject is already cut to, and an
incident's title is one. 10,000 is several screens of text.

The limit is a rule of the doors, **not a property of the column**: old rows, and system notes
written by SQL, may exceed it. No code may assume a stored value is within its limit.

**D2 — over the limit: refused where a person or a file supplied the value, cut where a machine
did (owner, approved).** A refusal is `400` with `<field> must be at most <N> characters`, where
`<field>` is exactly `name`, `title` or `body` and nothing precedes it. A cut
removes the white space at the ends first, then keeps the first `N − 1` characters and ends in
`…`. The machine doors, which cut:

- the Alertmanager receiver — the incident's title (200) and its first update's body (10,000),
  whichever annotation or label that body is composed from (`alertBody`): refusing would lose
  the alert and the rest of the same request;
- a display name from an identity provider's token, for a person and for a machine client:
  refusing would refuse the sign-in;
- a title or an update body the system composes (`<monitor> is down`,
  `<service> — service <state>`, `Automatically opened: <the check's message>`): a refusal there
  would leave an outage without its incident;
- converting a composite monitor to a service: the service's name is the monitor's, cut to 120
  when the monitor's is an old longer one; the description written at conversion names the
  monitor by that same cut name.

Monitoring-as-Code **refuses** the bundle, as it refuses an empty name: a file has an author.

**D3 — rows that are already too long are left alone (owner, approved).** No migration rewrites
a name and no `CHECK` is added. At a write to an existing entity:

1. a value within the limit, counted as D1 counts it, is accepted;
2. a value over the limit is accepted **only** when the stored value is itself over the limit
   and the two are equal once the white space at their ends is removed — and then the stored
   value is **kept as it is**, not overwritten with the one sent;
3. any other value over the limit is refused.

So an entity with an old long name can be edited in every other field, the first change of the
name itself must bring it within the limit, and no write makes a stored name longer than the
limit: a short name sent back padded with spaces is refused by rule 3.

This holds for a bundle too: a monitor a bundle already manages — one it updates, leaves as it
is, or takes back after having dropped it — keeps its over-long name for as long as the file
does not change it; a new monitor, or a changed name, over the limit refuses the bundle.

Where an entity has no door that edits its name (§4.1), an old long name simply stays; D4 is
what makes it harmless.

**D4 — a name in an outbound text is cleaned and cut where the text is built.** This is what
protects delivery, and it does not depend on D1–D3: old rows, and any door that is ever missed,
are covered by it.

*Chat, webhook and mail texts.* Every name written into one passes one function,
`alerttext.Name(s, max)`:

1. a run of control characters (category Cc, which holds line feed, carriage return and tab) and
   of the line and paragraph separators (U+2028, U+2029) becomes **one space**;
2. format characters (category Cf: zero-width space, the bidirectional overrides and the like)
   are dropped, **except** the zero-width joiner U+200D and non-joiner U+200C, which emoji
   sequences and several scripts need;
3. ordinary spaces are left as they are — nothing is trimmed and runs are not collapsed, which
   is what keeps NFR-037's promise for a name such as `API  Gateway`;
4. a name that is empty once white space (`unicode.IsSpace`) and the two joiners are taken out
   of it reads `?`;
5. a name longer than `max` characters keeps its first `max − 1` and ends in `…`; a joiner left
   at the cut is dropped with it. `max` is **120** for the nine names and the display name, and
   **200** for an incident's title.

An update's body in a subscriber's mail is not cleaned and not cut: it is the mail's body.

*Phone texts* keep the rules they were built and tested with (`normaliseName`, which also
collapses spaces; the SMS shortening with ASCII `...`; the fallback line, sorted by the cleaned
name and then cut to 60). Four bounds are added there, and nothing else changes:

- in a call, the subject's name and the project's name are each cut to **60** characters,
  without `…` (it would be read aloud); so is the sentence at its own bound (D5);
- the name of the person in a spoken answer (`VoiceAlreadyAcknowledged`,
  `VoiceSnoozeAlreadyAcknowledged`) is cut to 60 the same way;
- the name of the person in an SMS reply (`ReplyAlreadyAcknowledged`,
  `ReplySnoozeAlreadyAcknowledged`) is cut to 60 **after** transliteration, ending in ASCII
  `...` — a reply stays GSM-7 (`func-phone-alerts.md` §5.2);
- the name of the monitor or service in an SMS reply: when the delivery recorded no name of its
  own and the reply renders the current name, it is cut to 60 after transliteration, ending in
  ASCII `...`; a name the alert SMS recorded is repeated as it was sent, except in the list
  reply (`ReplySeveralOpen`), where each of the up to three names is cut to 60 the same way.
  Every reply is then at most **1,600** characters, the provider's limit for one message
  (`func-phone-alerts.md` §5.2); a reply over it is cut there, ending in ASCII `...`.

*Machine-readable values are never changed.* A notification channel of type `webhook` carries
the cleaned name in its `text` key and the stored name in its `monitor` key, where it has one.
A project webhook of incident events (`internal/webhook`) sends the stored incident and update
as they are; it has no text and this spec does not touch it.

**D5 — a finished text is bounded once more, per channel.** After D4 no text built today comes
near a limit; this is the belt for what is added later.

| Channel | Bound | Whose limit |
| --- | --- | --- |
| Telegram | 4,096 UTF-16 code units | the provider's: "1-4096 characters after entities parsing"; UTF-16 units are how its API counts lengths, and are never fewer than characters |
| Slack | 4,000 characters | ours; the provider advises 4,000 and truncates at 40,000 |
| Webhook channel, the `text` key | 4,000 characters | ours |
| Email | subject 200, as today; the body is not cut | — |
| SMS | as today (`sms_max_segments`) | — |
| Voice | each spoken sentence at most 250 characters before XML escaping; the finished XML at most 4,000 characters | the provider's: "Max 4000 characters" for a call's inline instructions |

A chat or webhook text over its bound loses its tail and ends in `…`; a cut never splits a
character or a surrogate pair. A phone fallback message is bounded as one text: its reason lines
are at the top, so the cut takes the end of the event's text and never a reason.

*Voice.* The cut is made on the sentence, before it becomes XML — never on the XML — and
without `…`. When the finished XML is still over 4,000 characters (escaping makes `"` and `&`
five characters each), the facts are said once instead of twice. When it is over 4,000 even
then — which only an instance's public address of thousands of characters can cause — the
keypress offer is left out, as an SMS leaves out a link that does not fit: the call is placed
and says the alert. One sentence without the offer is at most about 1,300 characters, so a
call's XML **always** fits.

The limits are constants in one place, each named after its channel, each with its source.

**D6 — not changed here.** That one failing channel makes the outbox send the event again to
every channel (§1) is how the outbox works; a delivery record per channel is **a task of its
own, before the release** (the owner, 2026-11-25).

## 4. Behaviour

### 4.1 The doors

The check is two functions in `internal/domain` — one for a new value, one for a change, which
takes the stored value (D3) — returning an error the API answers with `400`. They are **not**
part of the types' `Validate()`: the store calls `Validate()` again inside every update and has
no stored value to compare with, so a limit there would refuse pausing a monitor whose old name
is long. Each door calls the check itself, and the test of I1 walks every door. A door stores a
value as it stores it today; no door starts or stops trimming, with one exception — sign-in
(below).

| Field | A new value | A change |
| --- | --- | --- |
| Monitor name | `POST` monitor; a new monitor in a bundle | `PATCH` monitor; a managed monitor's name changed in a bundle |
| Service name | `POST` service; a bundle; conversion of a composite (cut) | a bundle (the only rename there is) |
| Project name, organisation name | `POST` | no door |
| Notification channel name | `POST`, for the text types and for `sms` / `voice` | `PATCH`, both paths — the phone path answers `400` too, not `500` |
| Status page title, component name | `POST` | `PATCH` |
| Escalation policy name, on-call schedule name | `POST` | `PUT` of the whole object |
| Incident title | `POST` incident (refused); Alertmanager, automatic incidents (cut) | no door |
| Incident update body | `POST` incident — its opening body — and `POST` update (refused); Alertmanager's opening body, and the bodies the system writes through `OpenAutoIncidentOfTransition` / `ResolveAutoIncidentOfTransition` (cut) | no door |
| User display name | sign-in by OIDC and by a machine client (cut) | each sign-in |

Details:

- **Bundles.** A service's name is checked where the bundle is decoded, as today, now in
  characters. A monitor's name is checked where the bundle is **applied**
  (`internal/store/fileapply.go`), because only there is the stored name known (D3): every
  monitor the bundle declares is checked, in the order of its uid, before anything is written —
  a created one as a new value, an updated, restored or unchanged one against its stored name
  (`readManagedSet` reads the name for this). The refusal is a bundle error of the existing
  shape, `domain_invalid [<uid>]: …`, and the bundle keeps its last applied state. The names by which a
  service refers to an escalation policy or a schedule (`owner.escalation_policy`,
  `owner.oncall_schedule`) are references, not names being set, and get no limit.
- **Sign-in.** Each candidate for the display name has the white space at its ends removed
  **before** the fall-back to the next candidate, so a name of spaces does not hide the
  username; then the cut.
- **System notes written by SQL** (suppression, context, delegation, correlation notes) are not
  bounded: they are fixed text around names, nothing reads them into a channel with a limit, and
  D1 says no code may rely on the limit.
- **What stays as it is.** An automatic incident's title cut to 200 no longer holds the whole of
  an old over-long name, so a search by the end of that name finds the monitor and not the
  incident; the incident's `impact_basis` keeps the service's full name.

`openapi.yaml` gains `maxLength` on these fields in the schemas that only create. A schema that
also serves an update or a response states the limit in its description instead: an old value
longer than the limit is valid there. So does the schema that creates a notification channel:
it serves the text types, stored as sent, and `sms` / `voice`, whose door trims first, and one
`maxLength` cannot say both.

### 4.2 The texts

`internal/alerttext` is a leaf package (standard library only), so `internal/domain`,
`internal/notify`, `internal/subscribe`, `internal/mailer` and `internal/telephony` can all call
it. It holds `Name` (D4), the cut used by the machine doors (D2), and the bound of a finished
text (D5).

`alerttext.Name` is called for every name in:

- `notify.Message` and `transitionText` (monitor);
- the `Message` methods of `internal/domain/outbox.go` and `servicealert.go`: `SLOBurnAlert`,
  `EscalationStepAlert`, `SLAReport`, `ServiceAlert` (`RegionWorkerAlert` names a region only,
  already at most 40 characters); the wrappers of `internal/domain/phone_fallback.go` rebuild a
  text through these same methods and so need nothing of their own;
- the subscriber mails of `internal/subscribe` — incident title at 200 — and the confirmation
  mail's status page title in `handlers_subscribe.go`;
- the phone quota warning mail (`internal/scheduler/phonequota.go`, the project's name).

The bound of D5 is applied in the four `render*` functions of `internal/notify/notify.go`, which
every chat and webhook text passes, the fallback message included. The voice bounds are in
`RenderVoice` and the two spoken answers.

The RSS and Atom feeds of a status page are documents, not messages to a channel with a limit;
they are not changed.

### 4.3 What a reader sees

- A name within the limit and without the characters of D4: every text is the same bytes as
  today (NFR-037).
- A name with a line break: one line, the break a space.
- A name over 120 characters (an old row): its first 119 characters and `…` in every chat, mail
  and webhook text. The pages and the API show the stored name in full.
- Someone who parses a name out of a webhook channel's `text` sees the cleaned and cut name
  there; the `monitor` key is unchanged. Service, escalation and report events have no such key,
  today or after. This goes into `CHANGELOG.md`.

### 4.4 Documents corrected with the code

- `func-phone-alerts.md` §6.3 and §14: that a channel's name, and a monitor's, has no limit of
  its own; and that the event's text under a fallback's reason lines is the channel's ordinary
  text "byte for byte" — it is that text, bounded with the whole message by D5. §4.4 and §5.1
  there: a call says the facts twice and offers its keys **unless** the XML would not fit (D5).
  §5.2: the name of the person in a reply and in a spoken answer is at most 60 characters; so is
  a subject's name a reply renders itself and each name in the list reply; a reply is at most
  1,600 characters.
- `docs/runbook.md`: the note that a long name makes a Telegram fallback fail.
- `docs/decisions.md`: the new record supersedes that accepted residue of D-0285, and records
  that this feature has no mock by the owner's decision.
- `CHANGELOG.md`: §4.3's last point, and the new bounds of a call and a reply.

## 5. Schema

None. No migration, no constraint (D3).

## 6. Acceptance invariants

- **I1.** For every row of §4.1's table: a value of exactly the limit is accepted, one character
  more is refused or cut as D2 says, and the count is in characters, not bytes and not UTF-16
  units (a name of 120 four-byte characters is accepted).
- **I2.** An entity whose stored name is over the limit **even with the white space at its ends
  removed**: a write that omits the name, a write that sends it as stored, and a write that
  sends it with different white space at its ends all succeed and leave the stored name the same
  bytes; a write that changes it to another over-long value is refused with `400`. For a
  monitor, a status page, a component, a text channel, a phone channel, a policy and a schedule.
  A write that omits the name exists only where the door takes a partial object — the first
  five; a policy and a schedule are written by a `PUT` of the whole object (§4.1), which
  requires its name as before, so for them the cases are the name as stored, the name with
  other white space at its ends and the changed name.
  An entity whose stored name is within the limit, sent that name padded with spaces beyond the
  limit: refused on the five doors that store a value as sent (monitor, status page, component,
  policy, schedule); accepted and stored trimmed on the two that trim (text channel, phone
  channel). A stored name that is over the limit only by the white space at its ends is not an
  old long name: sent trimmed, it is a value within the limit and is stored (rule 1 of D3).
  In a bundle: a managed monitor with an old long name applies while the file leaves the name
  alone, whether the monitor is updated, unchanged or restored; a new or changed over-long name
  refuses the bundle with `domain_invalid`; a service may refer to a policy or a schedule whose
  old name is over the limit.
- **I3.** No outbound text holds a name longer than its bound, for a stored name of 100,000
  characters: in every outbox topic that delivers to a channel and every channel type, and in
  the texts built outside the outbox — the quota warning mail, the SMS and spoken replies, the
  second call of an unanswered alert, the fallback sweep.
- **I4.** A Telegram text is never over 4,096 UTF-16 code units, a Slack or webhook text never
  over 4,000 characters; a monitor named with 5,000 emoji is delivered to Telegram in one
  accepted request, and the other channels of the same monitor receive the alert **once**.
- **I5.** For a fixed set of names — plain, with two spaces in a row, with a no-break space,
  with an emoji joined by U+200D, of exactly 120 characters — every chat, mail and webhook
  builder's output is byte for byte what `main` at `76c680c` produces; so is every phone
  builder's for the names of that set that are within 60 characters (for an SMS reply, 60 after
  transliteration). The existing goldens are not edited.
- **I6.** A webhook channel's `monitor` key carries the stored name; a project webhook's
  incident event is the same bytes as before for any stored title and body.
- **I7.** A name with `\n`, `\r`, a tab, U+2028 and a zero-width space reads as one line in
  every chat, mail and webhook text; an emoji joined by U+200D is still one emoji.
- **I8.** A call's XML is well-formed and at most 4,000 characters for names of 100,000
  characters, for names made of `"` and `&`, and for a public address of 10,000 characters — the
  last without the keypress offer; no cut of a spoken text adds `…`; an SMS reply naming a person with a
  500-character Cyrillic name is GSM-7.
- **I9.** No migration is added and the schema's fingerprint is unchanged.
- **I10.** Every form of §8 counts as the server does, refuses to submit a changed over-long
  value with the sentence of §8, submits when an old over-long value equals the loaded one, and
  the multi-region wizard checks the names it will create; the SPA's limits equal the server's.

## 7. Test matrix (written before the code)

| What | Invariants |
| --- | --- |
| Table test over every row of §4.1: at the limit, one over, 120 four-byte characters | I1 |
| An old over-long row inserted by SQL, for each entity of I2: name omitted (the five doors that take a partial object; not a policy or a schedule, whose `PUT` requires the name), name as stored, name with other white space at the ends (the stored bytes unchanged after each), name changed to another long value — the old name over the limit even when trimmed; a short stored name sent back padded past the limit: refused on the five doors that store as sent, stored trimmed on the two channel doors; a stored name long only by its outer spaces, sent trimmed, is stored; the phone channel's `PATCH` answers 400 for a changed over-long name | I2 |
| A bundle: a managed monitor with an old long name applies when another field changes, when nothing changes, and when it is restored after being dropped; a new monitor over the limit, a changed long name and a restored monitor with another long name refuse it; a service refers to a policy with an old long name | I2 |
| Every delivering outbox topic × every channel type with a 100,000-character name: the rendered request body | I3, I6 |
| The texts outside the outbox, each with a 100,000-character name | I3 |
| The belt alone: a text of 4,096 units passes, 4,097 is cut, a four-byte character across the boundary is not split; the same at 4,000 for Slack and the webhook `text` | I4 |
| Telegram and Slack stubs that refuse an over-long text, two channels on one monitor, one event: one delivery each, the event not retried | I4 |
| Goldens captured from `main` before the first change, compared after | I5 |
| Names with control and format characters, each builder; a joined emoji | I7 |
| `RenderVoice` with and without keys, and the spoken answers: XML parses, length, each name at most 60, a 250-character sentence, a 10,000-character public address; SMS replies stay GSM-7 | I8 |
| Alertmanager: a 50,000-character description, and a 50,000-character `alertname` without a description — the incident opens, its body is 10,000; conversion of a composite whose old name is long and starts with spaces | I1 |
| Sign-in: a name of spaces falls back to the username; a 500-character name is cut | I1 |
| The schema fingerprint | I9 |
| SPA (vitest): each form of §8 — counts code points, blocks a changed over-long value, does not block an untouched old one; the limits equal the server's | I10 |

## 8. SPA

No new screen and no new element; **no mock**, by the owner's decision (§10) — recorded in the
decision record as an exception to the mock rule.

- Length is counted as the server counts it — code points of the value the form sends, the way
  `frontend/src/lib/monitorBounds.ts` already does — **not** by the HTML `maxlength` attribute,
  which counts UTF-16 units and would stop an emoji name at half the limit. The limits are
  constants in one file, tested against the server's.
- A field whose typed value is over the limit shows D2's sentence with its first letter a
  capital — `Name must be at most 120 characters`, `Title must be at most …`,
  `Body must be at most …` — where the form shows its errors, and the form does not submit. A phone channel's form
  (`PhoneChannelForm.vue`) shows it and blocks its own submit: the channel name's shared input
  has no error line or button of its own for those types.
- A field whose **loaded** value is already over the limit, while its current value equals the
  loaded one after trimming both — typed over and typed back included — shows, under it, `This name is longer than <N> characters. Shorten it to change it.` (`This title …` for a
  status page) and does not block the form. In the status page's one-row edit form the line goes
  under the row.
- The multi-region wizard creates monitors named `<name> @ <region>`: the form checks the
  longest of those names, not the typed one.

Forms: monitor create and edit (`NewMonitorView.vue`); service create (`ServicesView.vue`);
project and organisation create (`CreateDialog.vue`); channel create and edit
(`SettingsView.vue`, which also feeds `PhoneChannelForm.vue`); status page create and edit, and
component create (`StatusPagesView.vue`); escalation policy and schedule (`EscalationView.vue`);
incident title and body (`NewIncidentView.vue`), update body (`IncidentDetailView.vue`).

## 9. Non-goals

- Changing how the outbox retries an event across channels (D6).
- Rewriting or reporting existing long names.
- Doors to rename a project, an organisation or a service in the API.
- A limit on a check's error text as stored on a heartbeat; it is cut only where it becomes an
  incident update's body (D2).
- Other unbounded fields the review listed, outside the twelve of D1: a post-mortem's body; the
  slugs of an organisation, a project and a status page; an incident's external key; the public
  address settings; token names; descriptions, group names, maintenance reasons, branding texts.
  Two of them can answer `500` when they overflow an index (a slug, an external key of several
  thousand bytes). They are a task of their own, before the release (§10).
  → Carried by [`func-field-bounds.md`](func-field-bounds.md) (FR-046 / NFR-039, iter-0225, D-0290),
  together with the check message stored on a heartbeat and two of the byte counts of the next line:
  FR-046 counts a service's description in a bundle and the product name in characters; a tag and a
  sender id are counted as they were.
- Byte counts elsewhere that call themselves characters (a service's description in a bundle, a
  product name, a tag, a sender id).
- The RSS and Atom feeds.
- Markdown or HTML formatting of chat messages.

## 10. The owner's answers (2026-11-25)

1. **D1** — 120 / 200 / 10,000: approved.
2. **D2** — refuse where a person typed, cut where a machine supplied: approved.
3. **D3** — existing long names are left alone; only a changed over-long value is refused:
   approved.
4. **D6** — the outbox sending an event again to every channel when one channel fails is not
   changed here; it is a separate task, **before the release**.
5. **§8** — no mock.

6. **The other unbounded fields of §9** — a separate task, **before the release** (asked after
   revision 2, answered 2026-11-25).

## 11. Review history

**First external review of revision 1 (`fcad44e`) — CHANGES REQUIRED, 4 / 5 / 5 / 2.** Checked
against the code; all sixteen stand. What revision 2 does with each:

- **P0-1 (voice).** `RenderVoice` returns the provider's XML, so cutting its result would break
  it; the 600-character bound had no defined subject. Now: names 60 each, a sentence 250 before
  escaping, the finished XML 4,000 with the facts said once when needed (D4, D5, I8).
- **P0-2 (update body).** The opening body of an incident bypassed the check, and a refusal
  inside the store would have lost Alertmanager alerts and automatic incidents. Now a refusal at
  the two human doors and a cut at the machine ones (D2, §4.1).
- **P0-3 (replies).** `…` is not GSM-7 and `ReplyAcknowledged` takes no person's name. Phone
  texts keep their own rules; the reply's name is cut after transliteration with `...` (D4).
- **P0-4 (D3 could not be built).** A limit inside `Validate()` refuses every edit of an old
  row, the phone channel path would answer 500, and half the fields have no update door. Now the
  check is outside `Validate()`, compares with the stored value, and §4.1 lists the doors that
  exist. "Stored trimmed" is withdrawn.
- **P1-1 (NFR-037).** Collapsing spaces and dropping the joiners changed ordinary names and
  broke joined emoji. The chat rule no longer trims or collapses and keeps U+200C / U+200D; the
  promise is stated exactly; I5 gains the names that would have shown the fault.
- **P1-2.** An incident's title is cut to 200 in a subscriber's mail, not 120.
- **P1-3.** The SPA counts code points; the hint is worded per field; the multi-region names
  are checked.
- **P1-4.** A bundle follows D3: the monitor's name is checked at apply; references by name get
  no limit; the error keeps the existing shape.
- **P1-5.** The contradiction about conversion is removed: it cuts.
- **P2-1.** The two webhook mechanisms are told apart; what a parser of `text` sees is stated.
- **P2-2.** Search by title for an old over-long name, and trimming before the sign-in
  fall-back, are stated.
- **P2-3.** The fallback line keeps its code and order. At implementation the statements that a
  name has no limit are corrected in `func-phone-alerts.md` §6.3 and §14 and in
  `docs/runbook.md`, and the new decision record supersedes that accepted residue of D-0285.
- **P2-4.** Each number of D5 names whose limit it is and its unit.
- **P2-5.** I3 covers the texts outside the outbox; the belt, the four cases of D3, the SPA and
  the sign-in have rows in §7; the unverifiable half of the old I8 is gone.
- **P3-1, P3-2.** §1's facts are corrected (the bundle's 120 bytes, the request sizes, 85
  minutes, which channels get duplicates); §4.2 names the builders and makes `alerttext` a leaf
  package.
- **The list of other unbounded fields** is recorded in §9 as outside this spec and put to the
  owner (§10).

**Second external review of revision 2 (`d4734141`) — CHANGES REQUIRED, 0 / 2 / 4 / 1.** The
four blockers of the first pass were found closed. All seven new findings stand; revision 3:

- **P1-1.** A limit counted after trimming on a door that stores the value untrimmed let in a
  value that `alerttext.Name` would then cut. The limit is now counted on the value as stored
  (D1).
- **P1-2.** The new bounds of 60 in a call and in a reply contradicted "byte for byte" for a
  name of 61–120 characters. NFR-037 and I5 now say so: it is a new bound, stated in the
  changelog.
- **P2-1.** "Nothing visible" is now a formula (D4 step 4), and NFR-037 names the case.
- **P2-2.** A restored monitor in a bundle is checked like an updated one; Alertmanager's body
  is cut whatever it was composed from; a machine cut trims first, and conversion writes the cut
  name into the description too.
- **P2-3.** A spoken sentence is cut without `…`; a call's XML now always fits, by leaving out
  the keypress offer as a last step.
- **P2-4.** I10 for the SPA; I2 separates the API from a bundle; §8 compares with the loaded
  value and names the phone channel's form.
- **P3-1.** §4.4 lists the documents corrected with the code, the "byte for byte" sentence of
  the fallback included; §9's wording is corrected.

**Third external review of revision 3 (`fd26c8a9`) — CHANGES REQUIRED, 0 / 1 / 1 / 1.** All
earlier findings were found closed. The three new ones stand; revision 4:

- **P1-1.** D3 as written let any name be sent back padded with spaces past the limit, on the
  five update doors that store a value as sent. D3 is now three rules: the exception needs a
  stored value that is itself over the limit, and keeps the stored bytes.
- **P2-1.** The refusal's field word is fixed (`name`, `title`, `body`) and the SPA's sentence
  is the same with a capital; I8 says no spoken cut *adds* `…`; sign-in is named as the one
  door that starts trimming; the channel-creating schema states its limit in its description.
- **P3-1.** §4.4 names `func-phone-alerts.md` §4.4, §5.1 and §5.2 too.

**Fourth external review of revision 4 (`9920a818`) — CHANGES REQUIRED, 0 / 0 / 1 / 0.** The
three rules of D3 were found to protect the stored length on all seven update doors. One
finding, in the wording of I2 and of its row in §7: they asked the same of the two channel
doors, which trim, as of the five that store a value as sent, and promised unchanged bytes for
a name that is long only by its outer spaces. Revision 5 states I2 and the row per kind of
door; D1 and D3 are unchanged. When rule 2 of D3 applies on a door that trims, the stored value
is kept, not the trimmed one.

**Fifth pass on revision 5 (`68bcd2f3`) — APPROVED, 0 / 0 / 0 / 0.** The spec is ready to build.

**Clarification after the build (2026-11-26, iter-0221).** The implementer found that I2 and its
row in §7 asked for "a write that omits the name" on all seven entities, while §4.1 gives an
escalation policy and an on-call schedule a `PUT` of the whole object, where an empty name is
refused today and §4.1 forbids changing the door. I2 and the row now say that the omitted-name
case belongs to the five doors that take a partial object. No decision of the owner and no
behaviour changes.

**First code review of the build (`c836584a`, 2026-11-26) — CHANGES REQUIRED, 0 / 0 / 1 / 2.**
One finding reached the spec: D4 bounded the person's name in an SMS reply and not the
subject's. A reply to a delivery that recorded no name of its own rendered the current name
whole, so a stored name of 100,000 characters made a reply of hundreds of segments, against I3;
three recorded names of about 566 characters made the list reply longer than one message
allows. D4 now bounds the subject's name in a reply and the reply itself.
