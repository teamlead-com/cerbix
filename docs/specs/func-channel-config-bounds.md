# func-channel-config-bounds — a notification channel's settings have a length, and an identity that cannot be stored is a refused sign-in (FR-047 / NFR-040)

> **STATUS: DONE — revision 3, built in iter-0226 (D-0291) and closed by the owner on 2026-11-27
> after the external code review (APPROVED at `8b974cc9`, confirming pass APPROVED at `d073cefa`).**
> The spec was approved by external review pass 2 (§11); the owner approved revision 1 and the
> three details of revision 2 on 2026-11-27 (§10). Written against `main` at `4803b9a`.

## 1. Why

FR-044 bounded names and FR-046 the remaining typed fields. Two things were left, both named by
the code review of FR-046 and by its implementer:

- **A text channel's `config`.** A webhook or Slack channel accepts a URL of 100,000 characters
  with `201`. The channel is stored, and every alert sent through it fails: the request cannot
  be built or the receiver answers 414, 400 or 431. The event is retried ten times and dies;
  since FR-045 the other channels receive it once, but this channel never delivers. The mail
  channel accepts any text as its port — the send then fails on `host:port` — and a recipient
  list of any length. Any other key may be written into `config` with a value of any length.
- **A sign-in under an identity too large for its index.** FR-046 D5 bounded the subject of a
  first sign-in. The issuer is bounded where it is typed in Settings, but not when it comes
  from the configuration file or from a settings row saved before FR-046, which FR-046 D3
  keeps: with an issuer of a few thousand bytes the first sign-in of any user overflows the
  index of `(oidc_issuer, oidc_sub)` and answers 500 — the sign-in paths are outside FR-046's
  safety net.

## 2. What exists

- `domain.NotificationChannel.Config` is `map[string]string`, stored in the unindexed jsonb
  column `notification_channels.config`: the keys in clear, each non-empty value encrypted when an
  encryption key is configured. The request body cap of 1 MiB is the only bound on most of it.
- `NotificationChannel.Validate` (`internal/domain/notification.go`) refuses an unknown type
  (`notification channel: unknown type "<type>"`), then requires per type: webhook and slack —
  `url`, not empty and beginning `http://` or `https://`, both judged on the trimmed value;
  telegram — `bot_token` and `chat_id`; email — `to`, `smtp_host`, `from`, with the address
  rule (`ValidMailAddress`: printable ASCII, at most 254 bytes) on the trimmed `from` and on
  every non-empty trimmed element of `to`. It refuses a `config` with any key on `sms` and `voice`; an empty one is accepted. Beyond
  those 254 bytes it checks no length: not the spaces around `from`, not the number of elements
  of `to`, no other key. It does not look at `smtp_port`, `smtp_username` or `smtp_password`,
  and accepts any other key. Every answer begins `notification channel: `.
- The doors: `POST /api/v1/projects/{projectID}/notification-channels` and
  `PATCH /api/v1/notification-channels/{channelID}` (`internal/api/handlers_notifications.go`).
  The create sends `sms` and `voice` to the phone door first; every other type — an unknown
  one too — has its name measured (FR-044) and then `Validate`. The patch, when it carries
  `config`, merges with `domain.MergeChannelConfig`: a secret key (`url`, `bot_token`,
  `smtp_password` — for a channel of any type) whose sent value is empty after
  `strings.TrimSpace` keeps the stored value; a key the patch does not name keeps its stored
  value; `Validate` runs on the merged result. A patch of `enabled` alone neither merges nor
  validates. Nothing else writes a text channel's `config`: channels are not part of a
  Monitoring-as-Code bundle, a phone channel is stored with `{}`, and the key rotation
  re-encrypts values without changing them.
- The sender (`internal/notify/notify.go`) uses `url`, `bot_token`, `chat_id`, `smtp_host`,
  `smtp_port` (empty means `587`) and `smtp_username` as stored, `smtp_password` as stored and
  only when `smtp_username` is not empty, and `from` and the elements of `to` trimmed. The
  mailer (`internal/mailer/mailer.go`) speaks implicit TLS only when the port is the string
  `465`.
- The SPA form is in `frontend/src/views/SettingsView.vue` (`channelFields`): one text input per
  key of the type. A secret is never loaded. On send the form trims every value
  (`String.prototype.trim`); the create form leaves out a field that is then empty; the edit
  form leaves out only an empty secret and sends every other field, so an optional one can be
  cleared. The label of `to` is `To (comma-separated)`; Slack's `url` is `Slack webhook URL`.
- `store.UpsertHumanUserByOIDCIdentity` and `store.UpsertMachineUserByOIDCIdentity`
  (`internal/store/users_oidc.go`) return `ErrOIDCSubjectTooLong` for a new subject over 255
  bytes (FR-046 D5), answered 401 on both paths; the machine upsert also returns
  `ErrSubjectIsHuman`, answered 401 on the bearer path. Any other failure is a 500 on both
  paths. A new pair `(oidc_issuer, oidc_sub)` enters the index in two places: the claim of a
  legacy user (`claimLegacyOIDCUser`, an `UPDATE` of a row whose issuer is null) and the two
  inserts. `store.IndexEntryTooLarge` (`internal/store/valuetoolong.go`) recognises its
  overflow by SQLSTATE and routine.
- The only refusal counter of the sign-in paths is the bearer path's,
  `cerbix_oidc_bearer_refused_total{reason}`; the callback counts nothing.
- `Authenticator.SyncOIDC` (`internal/auth/auth.go`) activates OIDC from the effective settings
  — the settings row when there is one, else the file — at start and after every save of the
  OIDC settings, and logs `oidc_active`.

## 3. Decisions

**D1. The limits.** Counted in characters (code points), on the value as the door stores it —
as sent, not trimmed.

| Type | Key | Rule |
| --- | --- | --- |
| webhook, slack | `url` | at most **2,000** characters |
| telegram | `bot_token` | at most **200** characters |
| telegram | `chat_id` | at most **100** characters |
| email | `to` | at most **15,000** characters, and at most **50** addresses |
| email | `from` | at most **320** characters |
| email | `smtp_host` | at most **253** characters |
| email | `smtp_port` | empty, or a whole number from **1** to **65535**: one to five of the digits `0`–`9`, the first not `0` |
| email | `smtp_username` | at most **255** characters |
| email | `smtp_password` | at most **1,024** characters |

Why these: 2,000 is the limit of every typed URL (FR-046). A Telegram bot token is about 46
characters and a chat id at most 33. A mail address is at most 254 bytes by the rule that
already judges `from` and `to`; 320 leaves room for the spaces the sender trims. 50 addresses
of 254 bytes with separators fit in 15,000 characters; the count is of the non-empty trimmed
elements, the ones the sender mails. A DNS name is at most 253 characters. The port is the only
key with a format of its own: today `"abc"` is stored and every send fails. The port has no
leading zero because the value is used as text: `0465` would open port 465 without the
implicit TLS that the string `465` selects, and a number written with leading zeros has no
length.

**D2. The answers.** `400`, in FR-044's form, the field named with its parent:

- `config.<key> must be at most <N> characters`;
- `config.to must name at most 50 addresses`;
- `config.smtp_port must be a number from 1 to 65535`.

**Order.** The first rule broken decides the answer: an unknown key (D4) before any limit;
then the keys in the order of D1's table; for `to`, the length before the count. **Length
first, then format:** a `url`, a `from` or a `to` over its length gets the length sentence; one
within it gets today's answer for its format, unchanged. No answer and no log line of this
change contains a value of `config`.

**D3. An old value stays editable.** A stored channel is never rewritten and never refused for
what it already holds. On `PATCH`, D1 judges each key the patch names whose sent value is not
byte for byte the stored value; a key the patch does not name, and one it repeats, are not
judged. A secret sent blank is judged like any other sent value — its length — and then kept
out of the merge as today: a `url` of three spaces keeps the stored URL, one of 2,001 spaces
is refused. Today's checks of `Validate` (required keys, `http(s)`, the address rule) keep
running on the merged result exactly as they do. A stored channel whose URL is too long to be
delivered keeps failing as it does today, and is repaired by editing it; the sender does not
cut a URL, since a cut URL is another address.

**D4. A key the type does not have is refused.** The keys of a type are those of D1's table.
A request — a create, or a patch — whose `config` names any other key, with any value, an
empty one too, is answered `400 config holds a key that <a webhook|a slack|a telegram|an email>
channel does not have`; the key is not echoed. A patch that names a key the stored channel
holds but the type does not have is refused as well; a patch that does not name it leaves it
(D3), and nothing reads it. `sms` and `voice` keep their own rule: no key in `config` — absent or `{}`. A create
with an unknown type gets today's answer.

**D5. An identity that cannot be stored is a refused sign-in.** When either OIDC upsert fails
because an index entry does not fit (`store.IndexEntryTooLarge`) — in the claim of a legacy
user or in the insert — it returns a new sentinel error, the transaction having written
nothing: no new row, and a legacy row still without an issuer. The overflow is recognised by
`IndexEntryTooLarge`'s yes or no alone, not by the constraint it names: above 8,191 bytes
PostgreSQL names none. The callback answers what it
answers for a token it does not accept, `401 invalid id token`, and logs
`user_provision_refused` with the reason `identity_too_long`; it counts nothing, as today. The
client-credentials bearer path answers `401` through its refusal with the reason
`identity_too_long`, given an empty subject as for `subject_too_long`, and its counter
`cerbix_oidc_bearer_refused_total` gains that reason value.

Each time `Authenticator.SyncOIDC` activates OIDC with an effective issuer over 1,024 bytes —
from the file or from an old settings row — it logs one warning, `oidc_issuer_too_long`, with
`issuer_bytes` and `max_bytes` and no other field; the issuer itself is in `oidc_active`, as
today. Nothing refuses the start or the save: an instance whose issuer is between 1,024 bytes
and the index's capacity signs users in today and keeps doing so, and a user already stored
under that issuer keeps signing in, since the entry of its pair already fits the index.

## 4. Changes

### 4.1 Doors

| Door | What it checks |
| --- | --- |
| `POST /api/v1/projects/{projectID}/notification-channels`, type webhook, slack, telegram or email | after the name's length: D4 on every key of `config`; D1 on every key; then `Validate` as today |
| `PATCH /api/v1/notification-channels/{channelID}` with `config`, on a channel of those types | D4 on every key the patch names; D1 on every key the patch names whose sent value differs from the stored one; then the merge and `Validate` on the merged result as today |
| OIDC callback, client-credentials bearer | D5 |

The rules live in `internal/domain` beside `Validate`, in one function that takes the type, the
`config` as sent and the stored `config` (nil for a create), so both doors and the tests use
the same code. It judges the sent keys before the merge: the merge drops a blank secret, so a
judgement of the merged result could see neither a foreign secret key sent blank nor the
difference between an old unknown key repeated and one not named. The limits are exported
constants beside those of FR-046 (`internal/domain/fieldbounds.go`). The phone doors
(`internal/api/handlers_phonechannels.go`), a create with an unknown type and a patch without
`config` do not change.

`openapi.yaml`: the `config` of the create and of the update request, and of the channel in an
answer, describes the keys of each type — the email keys are missing there today — and their
limits; `config` is a map, so the limits are stated in the description. The answer's
description says, as FR-044's does for names, that a channel stored before this change may
hold a value over a limit or a key its type does not have. The generated TypeScript schema
follows.

### 4.2 SPA

The channel form in `SettingsView.vue` judges each field before sending, with
`frontend/src/lib/textBounds.ts`.

**What it sends.** As today, a value is trimmed and judged as trimmed — the form judges what it
sends, so ` 587` typed into the form is sent as `587` and accepted. One case changes: in the
edit form a non-secret field whose text is still exactly the loaded value is sent as loaded,
not trimmed, and is not judged. Without this, an old value with a space at its end would be
sent changed and refused by the server though nobody touched it. A secret left blank is not
sent, as today. The addresses of `to` are counted as the server counts them: split at commas,
each element trimmed with `trimSpace` of `textBounds.ts` — the server's set of spaces, not
`String.prototype.trim`'s — and the empty ones left out.

**What it says.** The server's sentence, the field named as in the table (FR-046 §10 item 6);
under an untouched loaded value that breaks its rule, the hint.

| Key | Named in the sentence | Hint under an old value |
| --- | --- | --- |
| `url` (webhook) | `URL` | none: a secret is not loaded |
| `url` (slack) | `Slack webhook URL` | none |
| `bot_token` | `Bot token` | none |
| `chat_id` | `Chat ID` | `This chat ID is longer than 100 characters. Shorten it to change it.` |
| `to` | `To` | `This recipient list is longer than 15000 characters. Shorten it to change it.`, or `This recipient list names more than 50 addresses. Shorten it to change it.` |
| `from` | `From` | `This sender address is longer than 320 characters. Shorten it to change it.` |
| `smtp_host` | `SMTP host` | `This SMTP host is longer than 253 characters. Shorten it to change it.` |
| `smtp_port` | `SMTP port` | `This SMTP port is not a number from 1 to 65535. Correct it to change it.` |
| `smtp_username` | `SMTP username` | `This SMTP username is longer than 255 characters. Shorten it to change it.` |
| `smtp_password` | `SMTP password` | none |

So: `Slack webhook URL must be at most 2000 characters`, `To must name at most 50 addresses`,
`SMTP port must be a number from 1 to 65535`. `to` is named without the label's bracket; of its two hints the one for the length comes
first, as in D2's order. The
form sends only the keys of the type, as today, so D4 has no sentence in the SPA.

**The limits.** `textBounds.ts` exports one constant per limit of D1 — the eight lengths, the
address count, the port's two ends — and the rule of a channel field as one function the form
calls. `TestFR046SPALimitsEqualTheServers` compares each constant with the server's. Its reader
of `checkBound(` calls in `SettingsView.vue` requires a string literal as the first argument;
it is not weakened: the form reaches the channel rules through the new function, and the test
is extended to require that call. After the change: `make spa-snapshot`.

### 4.3 Documents

`docs/runbook.md` (the limits; a stored channel with an over-long URL is repaired by editing
it; the two new log lines and the refusal reason), `CHANGELOG.md` under the compatibility notes
(a script that sends an unknown `config` key, a non-numeric port or a port with a leading zero
now gets 400), the decision record, the iteration report, `docs/traceability.md`,
`docs/overview.md` where it lists the field limits, and one line in `func-field-bounds.md` §10
item 7 saying this spec carries it.

## 5. Invariants

- **I1.** For every row of D1 with a length, at create and at patch: a value one over the limit
  is refused with D2's sentence and nothing is written; a value at the limit is accepted and
  stored byte for byte. Through the doors a test value is built inside the key's own grammar —
  a `url` begins `https://`, `from` and `to` hold valid addresses and reach their limit with
  spaces and separators — and uses four-byte characters wherever that grammar admits them
  (`url` after its scheme, `bot_token`, `chat_id`, `smtp_host`, `smtp_username`,
  `smtp_password`). That the count is of characters and not bytes is proved for every key,
  `from` and `to` too, by the unit test of the judging function, which runs before `Validate`.
  On a patch the over-long secret is not blank; the blank ones are I5's.
- **I2.** `smtp_port`: empty, `1`, `587`, `65535` are accepted; `0`, `65536`, `99999`, `abc`,
  ` 587`, `587 `, `+587`, `5.0`, `0465`, `0587`, `٥٨٧` (digits that are not ASCII), a value of
  100,000 digits and one of 99,999 zeros followed by `1` are refused with D2's sentence.
- **I3.** `to`: 50 addresses are accepted and 51 refused; empty elements are not counted; a
  value over 15,000 characters is refused with the length sentence whatever it holds.
- **I4.** Order: a `url` of 2,001 characters with no space in it that does not begin with `http`
  gets the length sentence; one of 2,000 gets today's `notification channel: url must be
  http(s)`. A request that breaks two rules gets the sentence of the first by D2's order,
  the same on every run: `bot_token` before `chat_id`, `from` before `smtp_port`, an unknown
  key before both, the length of `to` before its count.
- **I5.** An old value: with a stored value that breaks its rule (written into the database by
  the test) — over its length, a non-numeric port, a `to` of 51 short addresses — a patch that
  does not name the key and a patch that repeats it succeed and leave the stored bytes; a
  patch that changes it to another value that breaks the rule is refused; one that changes it
  to a value within the rule is accepted. For a secret: a patch that sends it empty or as
  three spaces succeeds and leaves the stored bytes, also when they are over the limit; a
  patch that sends more spaces than the limit is refused. An optional key the stored channel
  does not hold stays absent through a patch that does not name it.
- **I6.** An unknown key is refused at create and at patch with D4's sentence, which contains
  neither the key nor its value and reads `an email channel` for email: with a value, with an
  empty value, a secret key of another type sent blank (`url` on a telegram channel), and a
  key the stored channel already holds, repeated. A stored unknown key survives a patch that
  does not name it.
- **I7.** No answer and no log line produced by this change contains a `config` value: asserted
  with a marker string in every refused value.
- **I8.** Requests that satisfy D1 and D4 answer exactly as before: the API answers of a fixed
  set of creates, patches and refusals of today, captured from the code before the first
  change, are byte for byte the same after it. Among them: `sms` and `voice` channels, a create
  with an unknown type and a `config`, a patch of `enabled` alone, a patch with a secret of
  three spaces. The intended differences are two and are not in the set: a key the type does
  not have, and an `smtp_port` that is not D1's number, were stored and are refused.
- **I9.** An identity that overflows the index answers 401 on the callback and on the bearer
  path, never 500, and writes nothing; the log line names the reason and not the subject; on
  the bearer path, and only there, `cerbix_oidc_bearer_refused_total{reason="identity_too_long"}`
  counts it. Proved in three settings: (a) a first sign-in under an issuer of 3,000
  incompressible bytes — no user row is written; (b) the same issuer and a legacy row with that
  subject and no issuer — the row is unchanged; (c) an incompressible issuer over 1,024 bytes
  chosen so that a short subject fits the index and an incompressible one of 250 bytes does
  not (PostgreSQL compresses an index entry, so a repeated character would fit) — a user stored with the short
  subject signs in again, a first sign-in with the long one is refused. With an issuer of
  ordinary length both paths behave exactly as before, and FR-046's tests of the subject bound
  pass unchanged.
- **I10.** The SPA's limits equal the server's. On the value it sends — trimmed — the form
  refuses each case of I1–I3 that survives the trim before sending and names the field as
  §4.2's table does. An untouched loaded value is sent byte for byte, with its space at the
  end, whatever rule it breaks — a length, the port's format, the address count — and shows
  §4.2's hint; once edited it is judged.
- **I11.** No migration and no schema change; no stored row is rewritten.
- **I12.** `oidc_issuer_too_long` is logged once per activation when the effective issuer is
  1,025 bytes and not when it is 1,024; the same for an issuer from the file and for one from
  the settings row; not when OIDC is off; its fields are `issuer_bytes` and `max_bytes`.

## 6. Tests

| Test | Proves |
| --- | --- |
| Domain unit tests of the judging function: every row of D1 in characters, the port, the address count, unknown keys, the order, the stored-value rule, blank secrets | I1–I6 |
| API integration tests on PostgreSQL through both doors, reading the stored row back | I1–I7 |
| Golden of today's answers, captured first | I8 |
| Store and auth integration tests with a long issuer, through the real callback and the bearer path: first sign-in, legacy claim, an issuer between the limit and the index's capacity | I9 |
| Auth tests of the activation warning, issuer from the file and from the settings row | I12 |
| vitest of the channel form; the Go test that compares the SPA's limits with the server's | I10 |
| The schema fingerprint test of FR-044, unchanged | I11 |

Every new test is run before the change and fails for the expected reason, the goldens aside.

## 7. Not in this spec

- The channel's name (FR-044) and the `sms` and `voice` channels (FR-041).
- A monitor's `config` and the instance's SMTP settings (FR-046 §7).
- Cutting or repairing a stored value, at rest or at send.
- Trimming at the API doors, and a URL's syntax beyond its `http(s)` beginning: a `url`,
  `bot_token`, `chat_id` or `smtp_host` sent through the API with a space or a line break at
  its end is stored as sent and fails at send, as today. Changing that would change answers
  I8 holds fixed. The SPA trims what a person types.
- Whether a URL is reachable, resolves, or points at a private address.
- The other refusals of the bearer path that log the subject in full; a push that answers 200
  when its write failed; the status page create that answers 400 for a store failure. They are
  recorded in iter-0225 as defects outside that task.

## 8. Requirements

- **FR-047.** Every key of a text notification channel's `config` has the rule of D1, enforced
  at create and at patch with the answers of D2; a key the type does not have is refused; a
  stored value stays editable as D3 states.
- **NFR-040.** A sign-in whose identity cannot be stored answers 401 and never 500; requests
  that satisfy D1 and D4 answer exactly as before; no stored row and no schema changes.

## 9. Numbers

FR-047 and NFR-040 are free on `main` at `4803b9a`. Iteration and decision numbers are given
when the build is ordered. No migration.

## 10. The owner's decisions

The owner agreed to all four on 2026-11-27.

1. **The limits** of D1.
2. **An unknown key is refused** (D4) rather than bounded and kept. It is a compatibility
   change for a script that sends one.
3. **A long issuer refuses the sign-in and warns at activation** (D5); it does not refuse the
   start. Revision 1 said the issuer could only come from the file; an old settings row can
   hold one too, and the decision covers both.
4. **No mock.** The change adds no screen: length checks and one number check on an existing
   form.

Revision 2 settled three details inside these decisions; the owner agreed to them on
2026-11-27: the port has no leading zero (D1); the words of the SPA's sentences and hints (§4.2);
an untouched loaded value is sent untrimmed (§4.2).

## 11. Review history

**External review pass 1 (2026-11-27, at `2beea730`): CHANGES REQUIRED — P0 4, P1 3, P2 5,
P3 6. All accepted; revision 2 answers them.**

| Finding | Answer |
| --- | --- |
| P0-1 the port admitted leading zeros: 100,000 digits, `0465` without implicit TLS, non-ASCII digits | D1: one to five ASCII digits, the first not `0`; I2 lists the cases |
| P0-2 I1 could not be met for `smtp_port`, `from`, `to`, `url` | I1 is for the rows with a length; values are built inside each key's grammar; the count in characters is proved by the unit test |
| P0-3 the form trims every value, which broke D3 and I10 for an old value with a space at its end | §2 states the trim; §4.2 and I10: the form judges what it sends, and sends an untouched loaded value as loaded |
| P0-4 the form's exception covered only an over-long value, not an old port or an old address count | §4.2 and I10: any rule; the hints are written out |
| P1-1 a judgement of the merged result loses D4 for a blank foreign secret and for a repeated old key; blank secrets over the limit | §4.1: the function takes the sent `config` and judges before the merge; D3, I5, I6 |
| P1-2 the labels did not match the examples; the hint's grammar; the limits test's reader | §4.2: the table of names and hints; the constants and the test |
| P1-3 "only the configuration file" was wrong; the warning had no place, fields, invariant or test | §1, D5, §10 item 3; the warning is in `SyncOIDC`; I12 and its test |
| P2-1 `Validate` does bound `from` and the elements of `to` at 254 bytes | §2 |
| P2-2 `ErrSubjectIsHuman` is a 401, not an error | §2 |
| P2-3 an unknown type at create; the order of keys; `a email` | D2's order, D4's four sentences, §4.1, I4, I6 |
| P2-4 "within the limits" did not name the two intended differences | I8, NFR-040 |
| P2-5 the counter is the bearer path's only; the legacy claim and an issuer between the limit and the capacity were untested | D5, I9 (a)–(c), §6 |
| P3-1 values are encrypted, keys are not, and only with a key configured | §2 |
| P3-2 `Validate` judges the trimmed `url`; the answer's prefix | §2, I4 |
| P3-3 a patch of `enabled` alone neither merges nor validates; "blank" is empty after the trim | §2, I8 |
| P3-4 the password is read only with a user name | §2 |
| P3-5 the answer's `config` description lacks the email keys | §4.1 |
| P3-6 trimming at the doors and URL syntax were not named as out of scope | §7 |

**External review pass 2 (2026-11-27, at `e4fe017d`): APPROVED — P0 0, P1 0, P2 0, P3 5; all
18 findings of pass 1 closed.** Revision 3 takes in the five notes: a new pair, not every
write, enters the index, and a stored user signs in because its entry fits (§2, D5); `sms` and
`voice` accept an empty `config` (§2, D4); an empty value is not encrypted (§2); the form counts
addresses with the server's trim, and the length hint comes first (§4.2); I9 (c) uses
incompressible values, and the overflow is recognised without the constraint's name (D5).
