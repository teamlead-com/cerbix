# func-field-bounds — the remaining typed fields have a length, and no value ends in a 500 (FR-046 / NFR-039)

> **STATUS: revision 3 — APPROVED by the external review (third pass, 2026-11-26, §11); the owner approved revision 1
> and confirmed the three changed limits on 2026-11-26 (§10). DONE — built in iter-0225 (D-0290), closed by the owner 2026-11-27.** Revisions 2 and
> 3 keep the owner's decisions and change how they are carried out where the reviews showed the
> text could not be built as written. Written against `main` at `cac7f5a`.

## 1. Why

FR-044 gave a length to the names that reach alert texts and left the rest to this spec
(`func-alert-text-bounds.md` §9, the owner's answer 6 of its §10). Two kinds of field remain.

**Fields held in an index.** PostgreSQL refuses an index entry larger than about 2,700 bytes
(SQLSTATE 54000). Nothing in the code expects that error:

- an organisation or a project created with a slug of a few thousand characters answers
  `500 internal error`; a status page answers `400 could not create status page`, as it does
  for every store error;
- an Alertmanager alert without a fingerprint and with a long `alertname` answers 500, the
  sender retries the whole batch and fails on the same alert every time;
- a first sign-in whose `sub` claim is very long answers 500;
- an agent heartbeat with a very long agent id answers 500.

A value of one repeated character does not show the fault: PostgreSQL compresses it under the
limit. Text that does not compress — any real text of that length — does.

**Fields shown to the public or copied onward.** A postmortem body, a maintenance reason, a
component's description and group, the instance's footer and announcement are served on the
public status page and the public branding read at whatever length they were stored. A token's
name is copied into audit rows and into the actor label of service changes and gate overrides.

## 2. What exists

No column is `varchar(n)`, so the only length error the database can raise is 54000, and no
handler maps it. Request bodies are capped per router (1 MiB for the API, 64 KiB public, 16 MiB
for agents and the Alertmanager route), which is the only bound most of these fields have.

FR-044 left its tools: `domain.CheckNewText`, `domain.CheckTextChange` and `TextTooLongError`
(`internal/domain/textbounds.go`), `textWithin` and `textChange` (`internal/api/textbounds.go`),
`alerttext.Cut` and the constants of `internal/alerttext/limits.go`, and
`frontend/src/lib/textBounds.ts`. They count code points, format one sentence and know three
field words. This spec **extends** them (§4.2) and adds no second mechanism beside them.

Of the fields below, only these have a door that changes a stored value: the postmortem (`PUT`),
a component's description and group (`PATCH`), the instance settings (`PUT` of a whole object),
and a service's description through a Monitoring-as-Code bundle. Slugs, maintenance reasons,
token names, a webhook's URL and an API-created service's description are written once.

## 3. Decisions

**D1. The limits.** In code points of the value as the door stores it, unless the row says
bytes.

| Field | Limit |
|---|---|
| Organisation slug, project slug, status page slug | **63** |
| Postmortem body | **100,000** |
| Maintenance window reason | **500** |
| Component description | **500** |
| Component group | **120** |
| Service description (API and Monitoring-as-Code) | **500** |
| API token name, agent token name | **120** |
| Branding: product name | **60** |
| Branding: footer text, announcement text | **500** |
| SSO button label | **60** |
| A URL a person types: branding support URL, the mail settings' public base URL, the instance telephony settings' public base URL, a webhook's URL | **2,000** |
| Branding logo URL | **2,000**; a value that begins with `data:` (compared without regard to case, not trimmed) **100,000** |
| Agent token region (a new token) | the existing `domain.ValidRegion`: 1 to 40 lower-case letters, digits or hyphens |
| Agent id | **300** |
| OIDC subject of a **new** user | **255 bytes** |
| OIDC issuer | **1,024 bytes** |
| Check message stored with a heartbeat | **2,000** |

The two byte limits are identifiers that share one index entry; a limit in characters could not
promise the entry fits (255 + 1,024 bytes is well under the limit). 255 is what OpenID Connect
allows a subject. An agent names itself `<host name>/<region>`; a DNS name may be 253
characters, so 300 holds every agent that runs today, and 40 + 300 four-byte characters still
fit the index. The slug limit is the one monitor and service slugs have. The service description
and the product name are counted in bytes today (500 and 60); counting characters only admits
more. A project's telephony block has no public base URL and is not in the table.

**D2. A person is refused, a machine is not.** As in FR-044 D2.

- A door a person or an API token writes through answers `400` with
  `<field> must be at most <N> characters` — `… bytes` for the issuer. `<field>` is the JSON key
  of the request, with its parent where the key is nested: `slug`, `body`, `reason`,
  `description`, `group`, `name`, `product_name`, `footer_text`, `announcement.text`,
  `button_label`, `logo_url`, `support_url`, `public_base_url`, `url`, `issuer`, `agent_id`.
- **Length first, then format.** Where a field also has a format check today (the URLs), a
  value over its length gets the length sentence and one within it gets today's format answer.
- A new agent token's region has one rule and one answer, since its length is part of its
  pattern: `400 region must be 1 to 40 lower-case letters, digits or hyphens`. The door has no
  format answer today; this is a new refusal (I8).
- A Monitoring-as-Code bundle whose service description is over the limit is refused at apply
  with `domain_invalid [<slug>]` and the sentence above (D3 says when it is not).
- The check message is cut with `alerttext.Cut` where it is stored (§4.1), so every way a
  result arrives is covered, **and** where an automatic incident's opening body is built from
  it, which reads the message the caller still holds and not the stored one.
- The Alertmanager key is replaced, not cut (D4). A first sign-in is refused (D5). An agent's
  heartbeat with an agent id over the limit answers `400 agent_id must be at most 300
  characters`.

**D3. An old value stays editable.** No stored row is rewritten and there is no migration.

- **Postmortem, component description and group** — the three rules of FR-044 D3 through
  `domain.CheckTextChange`: a value within the limit is accepted; a value over it is accepted
  only when the stored value is itself over the limit and equal to it after trimming both, and
  then the stored bytes are kept; anything else is refused. "The field omitted" exists only on
  the component's `PATCH`.
- **Instance settings** (branding, SSO, mail, telephony) are a `PUT` of the whole object. A
  field of D1 whose sent value is **byte for byte** the value that the same settings' `GET`
  would return at that moment is not measured and goes through today's path, whatever that
  path does with it — trimming and format checks included; any other value is measured. The
  comparison value is computed for the request, not taken from the settings cache. Two
  consequences are accepted and stated: a value the `GET` does not return cannot be repeated —
  SSO settings that exist only in the configuration file are returned empty until first saved,
  so their first save is measured like new values; and an old value that today's path would
  trim or refuse is trimmed or refused as today.
- **A service's description in a bundle** is measured when the bundle is applied, against the
  stored description, with the three rules; when rule 2 applies the stored bytes are what the
  service's hash and its row keep. A bundle that leaves the description out sets it to empty,
  as today.

**D4. A long Alertmanager key becomes its hash.** The key of an alert is its `fingerprint`,
else its `alertname`. A key longer than 200 characters, **or one that begins with `sha256:`**,
is stored as `sha256:` followed by the hexadecimal SHA-256 of the whole key. Two alerts that
differ anywhere stay two incidents, the same alert sent again finds its incident, and no short
key can be mistaken for the hash of a long one. Cutting would merge alerts that share a
beginning. An incident opened before the upgrade under a long raw key is still found: for a
key **longer than 200 characters** the lookup of an open incident matches the stored key
against the hashed key **or** the raw one, and it runs before any insert, so no second incident
is opened beside it. A key of 200 characters or fewer is looked up in one form only — as it is,
or, when it begins with `sha256:`, by its hash — so a short key that spells another key's hash
finds nothing of that key's. The hashed key is what
the incident's API answers, the incident page and the incident webhooks show from then on.

**D5. A sign-in that cannot be stored is refused as a sign-in — a first one only.** A user
already stored under an issuer and a subject signs in as today, whatever the subject's length:
the bound must not lock out someone who works now. A subject over 255 bytes with **no** stored
user is refused where the user would be created: the store's two upserts return a sentinel
error — for a subject over the limit the machine upsert, which is one `INSERT … ON CONFLICT`
today, first reads the row and never attempts the insert, since the insert itself would
overflow the index before the conflict is seen — the OIDC callback answers what it answers for a token it does not accept
(`401 invalid id token`), and the client-credentials bearer path answers `401` through its
refusal with the reason `subject_too_long`. Neither logs the subject: the bearer refusal is
given an empty subject for this reason. The issuer is bounded where it is typed
(`PUT /api/v1/settings/oidc`).

**D6. The safety net.** A PostgreSQL error 54000 raised for an index entry that does not fit
answers `400 {"error":"a value is too long"}` instead of `500`
when it reaches `serverError` or `writeServiceError`, and is logged as an error with the
operation's name and the constraint's name where PostgreSQL gives one (it gives none above
8,191 bytes). `writeServiceError` is given the operation's name for this and hands what it does
not recognise to `serverError`. The case is recognised by the error's code together with the
routine that raised it, never by its message, which follows the server's language; the
implementer establishes the routine names on PostgreSQL 16 for both sizes in the test of I7. Every other 54000 — a row too big, an array too large — stays a 500: those are
the server's faults. The sign-in paths are not part of the net; a database fault there stays a
500, and the long subject is D5's. The net is for the fields this spec does not list and for
those added later; the fields this spec does list never reach it, which the tests show.

**D7. The public page is served what is stored.** Nothing is cut on the way out. A postmortem
or a reason stored before this change at a greater length is shown whole, as today.

## 4. Changes

### 4.1 Doors

| Field | Door | Today |
|---|---|---|
| Organisation slug | `POST /api/v1/organizations` (`internal/api/handlers.go`) | non-blank; long → 500 |
| Project slug | `POST /api/v1/organizations/{orgID}/projects` | non-blank; long → 500 |
| Status page slug | `POST /api/v1/organizations/{orgID}/status-pages` (`handlers_statuspage.go`) | non-blank; long → 400 `could not create status page` |
| Postmortem body | `PUT /api/v1/incidents/{incidentID}/postmortem` (`handlers_incidents.go`) — create and update | none |
| Maintenance reason | `POST /api/v1/projects/{projectID}/maintenance` (`handlers_sla.go`) | none |
| Component description, group | `POST /api/v1/status-pages/{pageID}/components`, `PATCH /api/v1/components/{componentID}` | none |
| Service description | `POST /api/v1/projects/{projectID}/services` (`handlers_services.go`); a bundle, at apply (`internal/store/fileapply_services.go`) — the check leaves `internal/fileprovider/service.go`, which cannot see the stored value | API: body cap only; bundle: 500 bytes at parse |
| API token name | `POST /api/v1/organizations/{orgID}/tokens` (`handlers_apitokens.go`) | required |
| Agent token name, region | `POST /api/v1/agent-tokens` (`handlers_agent.go`) | non-blank; no format check |
| Agent id | `POST /api/v1/agent/heartbeat` (`handlers_agent.go`), a query parameter | non-blank; long → 500 |
| Branding texts and URLs | `PUT /api/v1/settings/branding` (`handlers_settings.go`, `internal/settings`). The byte check of the product name leaves `Branding.Validate()`, which the save path calls too | product name 60 bytes; support URL a pattern |
| SSO button label, issuer | `PUT /api/v1/settings/oidc` (`handlers_oidc.go`); the comparison value of D3 is what `GET /api/v1/settings/oidc` returns | trimmed |
| Public base URL (mail) | `PUT /api/v1/settings/mail` | trimmed, not checked |
| Public base URL (telephony) | `PUT /api/v1/settings/telephony` | a pattern, no length |
| Webhook URL | `POST /api/v1/organizations/{orgID}/webhooks` (`handlers_webhooks.go`) | `http(s)` prefix |
| Alertmanager key | `POST /api/v1/projects/{projectID}/alerts/alertmanager` (`handlers_alertmanager.go`), open and resolve; `FindOpenIncidentByExternalKey` takes the second form for a key over 200 characters only | non-blank; long → 500 |
| OIDC subject | the store's two upserts in `internal/store/users_oidc.go`, on the path that creates a user; mapped in `internal/auth/handlers.go` and `internal/auth/machine.go` | none; long → 500 |
| Check message | the store's writers of `heartbeats.msg`: `RecordScheduledResult`, `RecordPushResult`, `RecordHistoricalResults` and any other insert of a heartbeat; and `openAutoIncident` in `internal/ingest/reconciler.go`, which builds the opening body from the caller's copy | none |

Cutting the check message in the store covers the public push endpoint, the agent's results and
backfill, the AMQP results of a worker — of an older release too — and the core's own probes.
The implementer walks every door again before writing code and reports any door that writes
one of these fields and is not in the table.

`openapi.yaml` gains `maxLength` on the schemas used only for creation, as FR-044 §4.1 did, and
the limit in the description elsewhere; the TypeScript schema is generated again.

### 4.2 The shared checks

- `internal/domain/textbounds.go` gains the byte forms of its two checks and of its error
  (`… must be at most <N> bytes`); `TextTooLongError` carries the unit. The field word is any
  key of D2, no longer one of three.
- `frontend/src/lib/textBounds.ts` accepts any field word, counts bytes where asked
  (`TextEncoder`) and names the unit in both its sentences, gives FR-044's hint for an old
  over-long value for every field, the body included, and has a second way to compare with the
  loaded value: exactly, without trimming, for the settings forms (D3).
- `frontend/src/lib/gate.ts` counts a gate override reason in code points, as the server does;
  today it compares UTF-16 units.

### 4.3 SPA

Each form that edits a field of D1 counts with `textBounds.ts`, refuses a value over the limit
before sending it, with the server's sentence capitalised, and shows the hint for an old
over-long value that it may send back unchanged. The forms:

- `CreateDialog.vue` — organisation and project slug;
- `StatusPagesView.vue` — the page's slug; a component's description and group in the **create**
  form (the SPA has no form that edits a component);
- `IncidentDetailView.vue` — the postmortem: the length is that of the text the form sends,
  `serializePostmortem(pm)`. A stored postmortem over the limit can be saved only when what the
  form would send equals what was loaded after trimming, and then the hint is shown; otherwise
  the form refuses with the ordinary sentence, `Postmortem must be at most 100000 characters` (the card's title — §10 item 6; the API's own answer still says `body`);
- `SlaView.vue` — maintenance reason;
- `SettingsView.vue` — token name, webhook URL, branding (five fields; the logo by D1's two
  limits and the same test for `data:`), SSO button label and issuer, the mail public base URL.
  The settings forms compare exactly and take what the server returned as their loaded value
  after each save;
- `TelephonyPanel.vue` — public base URL;
- `AgentTokensPanel.vue` — name; region by the same pattern as the server, with its sentence;
- `ServiceGate.vue` — the HTML `maxlength="500"` on the override reason goes, and the count of
  §4.2 takes its place: a reason with emoji is stopped today at half the server's limit.

No screen is added and no layout changes; there is no mock, by the owner's decision (§10).

### 4.4 Documents

`docs/runbook.md` (the limits, the Alertmanager key rule and what a hashed key looks like, the
first-sign-in rule, the safety net's log line and what to do when it appears, and that the
net names PostgreSQL's routines as they are in version 16 — the test of I7 fails when a later
version renames them), the
Monitoring-as-Code spec where it states the description limit in bytes, `CHANGELOG.md`,
`docs/decisions.md`, the iteration report, `docs/traceability.md`, `docs/overview.md` where it
lists limits; `func-alert-text-bounds.md` §9 gains a line that this spec carries what it left.

## 5. Invariants

- **I1.** Each field of D1, at each door of §4.1: a value of exactly the limit is accepted and
  stored unchanged; one more is refused with `400` and D2's sentence, or cut, replaced or
  refused as D2, D4 and D5 say. Test values are built inside the field's own grammar — a region
  of ASCII, a URL that parses — and use four-byte characters wherever the grammar admits them
  (a slug of 63 four-byte characters is accepted). For a field with a pattern, the length
  sentence wins over the format answer.
- **I2.** A value of 100,000 characters of text that does not compress, sent to each door of
  §4.1, never answers 500.
- **I3.** An old over-long value: for the postmortem and a component's description and group,
  the writes of FR-044 I2 (omitted where the door allows, as stored, with other white space at
  the ends: the stored bytes stay; changed to another over-long value: refused). For each
  settings field of D1, with an old value that today's path accepts and does not change: a `PUT`
  that repeats it byte for byte and changes another field succeeds and leaves its bytes; one
  that changes it to another over-long value is refused; the same right after the row was
  changed behind the settings cache. For a service's description, a bundle
  that repeats the stored long description applies and keeps its bytes; one that changes it to
  another long one is refused.
- **I4.** Two Alertmanager alerts whose `alertname` share their first 5,000 characters and
  differ after open two incidents; each sent again opens nothing; each resolved closes its own.
  A key of 200 characters is stored as it is. A short key `sha256:<64 hex>` equal to the hash of
  a long key neither finds nor resolves the long key's incident, and opens its own. An open incident stored before the change
  under a raw key of 1,000 characters is found by the same alert, also by two sent at once, and
  resolved by it.
- **I5.** A first sign-in with a subject of 256 bytes is refused with 401 on both paths and
  writes no user row; one of 255 bytes signs in; a user stored under a subject of 1,000 bytes
  still signs in. No log line of this change holds a subject, a key or a message.
- **I6.** A check message of 100,000 characters — through the push endpoint, the agent's
  results and backfill, and the worker's queue — is stored as 1,999 characters and `…`; the
  result is recorded and the monitor's state changes exactly as with a short message; an
  automatic incident it opens has that cut message in its body. Through the push endpoint the
  message travels in the query string, so its test uses ASCII, within the header limit.
- **I7.** A statement that fails with an index entry too large, in a handler this spec does not
  list, answers `400 a value is too long` and is logged with its operation — for an entry of
  about 3,500 bytes, with the constraint's name, and for one over 8,191 bytes, without. Another
  54000 answers 500 as before.
- **I8.** Every value that is within its limit **and was accepted on `main` at `cac7f5a`** is
  stored, returned and shown byte for byte as there. The intended differences are four and no
  more: a product name and a bundle's service description that fit in characters and not in
  bytes are now accepted; a check message over 2,000 characters is stored cut, so the body of
  an automatic incident opened from it is shorter; an Alertmanager key that begins with
  `sha256:` is stored hashed; a new agent token whose region does not match the pattern is
  refused. No stored row is rewritten; there is no migration.
- **I9.** The public status page and the public branding read serve an old over-long value
  whole.
- **I10.** The SPA and the server agree on every limit of D1, on its unit, on the test for a
  `data:` logo and on the region's pattern (one test reads both).

## 6. Tests

| What | Invariant |
|---|---|
| A table test over every door of §4.1 on a real store: the limit, the limit plus one, the sentence, the field word and the unit; length before format for the URLs; the one sentence for a region | I1 |
| The same doors with 100,000 characters of random text: no 500 | I2 |
| Old over-long rows inserted by SQL: the postmortem and the component; each settings field through its `PUT`, with a stored row and after a direct change of the row; the first save of SSO settings that exist only in the file is measured; a bundle over a long stored description | I3 |
| Alertmanager: the cases of I4, open and resolve — the short `sha256:` key against a long key's open incident in both orders — and the two concurrent alerts on a real database | I4 |
| OIDC callback and bearer: subjects of 255 and 256 bytes for a new user, 1,000 bytes for a stored one, 100,000 random bytes for a new machine user (401, no 500); the captured logs searched for the values | I5 |
| A long message through each of the four ways of I6; the state transition and the automatic incident compared | I6 |
| A private table of the test database with an index, written by a test handler through `serverError` and through `writeServiceError`: about 3,500 random bytes, then over 8,191; a statement that raises another 54000; the same with the session's `lc_messages` set to another language where the image has one. Both storage modes | I7 |
| Goldens of the API answers for values within the limits and accepted before, captured before the change; the schema fingerprint and the last migration number | I8 |
| The public page and the public branding read with old long rows | I9 |
| vitest for each form of §4.3, the postmortem's serialised length and its old-value rule, the override reason with emoji; one test comparing the SPA's limits and units with the server's | I10 |
| `make race-both` in both storage modes, `make dev-test` | all |

## 7. Not in this spec

- A monitor's target, conditions, type-specific config and synthetic scenario. They are read by
  the probes, are not shown publicly, are not in a btree index and are bounded by the request
  body; their limits belong with each check type.
- Monitor tags: a tag over 40 bytes is dropped silently today. Making that a refusal changes
  what a working request does.
- The remaining settings strings an administrator types — SMTP host, user name and password,
  OIDC client id, secret, scopes, redirect and post-logout addresses and administrator lists,
  allowed mail domains, a channel's token and chat id, a webhook's secret, the telephony
  gateway's address, headers, template and voice language. None is in an index.
- Values that come from the configuration file or the command line and not through a door: the
  bootstrap administrator's address, the issuer and the regions of pull agents there. A region
  of an existing agent token or of the file is not measured at the heartbeat; an index entry it
  overflows is answered by D6.
- A NUL character in a string, which PostgreSQL refuses with another error (22P05) and a 500
  today. It is a fault of content, not of length.
- The result of a monitor test an agent posts (`pull_tests`), a temporary row.
- The handler of the component's `PATCH` returning a store error's text in its 400; found by
  the review, not a matter of length.
- Secrets and their names, subscriber addresses (already bounded).
- The request size limits per router and the header size limit.
- Rewriting or cutting any stored row.

## 8. Requirements

- **FR-046.** Every field of D1 has the stated maximum, enforced at every door that writes it:
  a person is refused with `400` and the field's name, a machine's value is cut, replaced by
  its hash or refused as D2, D4 and D5 state; an old over-long value stays editable, and a user
  who signs in today still does.
- **NFR-039.** No value of any length written through a door of §4.1, and no index entry that
  does not fit anywhere `serverError` or `writeServiceError` is reached, answers 500 because of its length; values
  within the limits that were accepted before are stored and shown exactly as before; no stored
  row and no schema changes.

## 9. Numbers

FR-046 and NFR-039 are free on `main` at `cac7f5a`. Iteration and decision numbers are given
when the build is ordered. No migration.

## 10. The owner's decisions

Answered by the owner on 2026-11-26; each as recommended.

1. **The limits of D1** are as written in revision 1, with three that the first review showed
   could not stand; the owner confirmed the three on 2026-11-26:
   - **agent id 128 → 300**: an agent's id contains its host name, which may be 253 characters;
     128 would have cut off working agents;
   - **the OIDC subject limit applies to a first sign-in only**: a stored user with a longer
     subject keeps signing in;
   - **a branding logo given as a `data:` URI may be 100,000 characters**: such logos are
     allowed today and are longer than 2,000.
   The heartbeat's region bound of revision 1 is dropped (§7): it would have refused an agent
   whose token or file names a longer region.
2. **A long Alertmanager key becomes its hash** (D4); it is neither refused nor cut.
3. **The scope** is as §7 states: monitor configuration and the administrator-only settings
   strings are left out and covered by the safety net (D6).
4. **No mock.** The SPA changes are length checks on existing forms and one corrected counter;
   no screen is added.
5. **The order.** FR-045 (the outbox spec, on its own branch) is built first; this spec after
   it or beside it — the two do not touch the same code.
6. **The SPA names a field by its label** (2026-11-27, after the build). Where §4.3 says the form
   shows "the server's sentence capitalised", the form shows that sentence with the JSON word of
   the field replaced by the label the form gives the field: `Product name must be at most 60
   characters`, not `Product_name must be at most 60 characters`; `Announcement text`, not
   `Announcement.text`. The number, the unit and the rest of the sentence are the server's. The
   API's answer does not change (D2).
   The postmortem's refusal names the card, `Postmortem`: the limit is that of the four sections
   together and no field on the screen is called a body (the owner, 2026-11-27).
7. **A notification channel's configuration** (`config.url`, the mail channel's recipients, port
   and SMTP fields, unknown keys) is not bounded by this spec; the code review of the build named
   it. It is a separate task, not part of iter-0225.
   → Carried by [`func-channel-config-bounds.md`](func-channel-config-bounds.md) (FR-047 / NFR-040, iter-0226, D-0291).

## 11. Review history

**First external review of revision 1 (`107577e0`) — CHANGES REQUIRED, 3 / 5 / 4 / 2.** All
fourteen findings are answered in revision 2. The review cited some sentences that revision 1
did not contain; its findings were checked against the code and stand.

- **P0-1.** A project's telephony block has no public base URL. Removed from D1, §4.1, §4.3.
- **P0-2.** A service's description has no HTTP update door, and a bundle cannot be measured
  against the stored value at parse. The check moves to apply, with D3's rules and the stored
  bytes kept for the hash (D3, §4.1, I3).
- **P0-3.** The bound on a subject would have locked out stored users, the bearer refusal logs
  the subject, and the callback has no failure page. D5 bounds a first sign-in only, names both
  answers and the sentinel, and gives the refusal no subject (I5).
- **P1-1.** 128 for an agent id and any bound on the heartbeat's region would refuse working
  agents. 300 and no region bound at the heartbeat (D1, D2, §7).
- **P1-2.** Settings: the product name's byte check sits in `Validate()` on the save path; the
  normalisers rewrite or refuse an old value; the cache hides the row. D3 for settings is
  byte-for-byte equality with the value in force, read from the store; the check leaves
  `Validate()`; a `data:` logo has its own limit (D1, D3, §4.1, I3).
- **P1-3.** FR-044's checks count code points only and know three field words. §4.2 extends
  them; D2 orders length before format; I1 builds its values inside each grammar.
- **P1-4.** 54000 is also raised for faults that are the server's, the constraint's name is
  absent above 8,191 bytes, and `writeServiceError` answers 500 by itself. D6 is narrowed to an
  index entry, covers both functions, and leaves the sign-in paths out (I7).
- **P1-5.** The SPA has no form that edits a component, and a postmortem is four fields joined
  by the form. §4.3 names the create form only and states the postmortem's length and its
  old-value rule.
- **P2-1.** A short key that looks like a hash, the lookup of both forms, where the hashed key
  is shown (D4, I4).
- **P2-2.** A worker's results arrive by the queue. The message is cut where it is stored
  (D2, §4.1, I6); the shorter automatic incident body is named in I8.
- **P2-3.** I8 claimed "as before" for values that were refused before. It now names the three
  intended differences.
- **P2-4.** `gate.ts` counts UTF-16 units (§4.2, §4.3).
- **P3-1.** The status page's present answer and the nested field word `announcement.text` are
  corrected (§1, §4.1, D2).
- **P3-2.** Values from the configuration file and a NUL character are out of scope, and said
  so (§7).

**Second pass on revision 2 (`139d1af9`) — CHANGES REQUIRED, 2 / 2 / 4 / 2.** Of the fourteen
first findings six were found closed, six closed in part and two not closed; ten findings in
all, answered in revision 3. The reviewer recommended confirming the three changed limits.

- **N-P0-1.** The lookup by "the hashed key or the raw one" let a short key that spells a hash
  find the long key's incident, against I4. The raw form is a second candidate only for a key
  over 200 characters (D4, §4.1, I4).
- **N-P0-2.** The automatic incident's body is built from the caller's copy of the message, not
  the stored one. It is cut there too (D2, §4.1, I6).
- **N-P1-1, N-P1-2.** Settings: the configuration file's SSO values are not returned by the
  `GET`, the SPA compared after trimming where the server compares exactly, and today's path
  trims or refuses some old values. D3 compares with what the `GET` returns, the forms compare
  exactly, and the two consequences are stated instead of promised away (D3, §4.2, §4.3, I3).
- **N-P2-1.** The agent token door has no format answer today, and the pattern is a new
  refusal. One sentence is fixed and I8 counts a fourth difference (D2, I8).
- **N-P2-2.** One test for a `data:` logo on both sides (D1, §4.3, I10).
- **N-P2-3.** The unit in both sentences of the SPA; the blocked postmortem shows the ordinary
  sentence (§4.2, §4.3).
- **N-P2-4.** The machine upsert must read before it inserts for a long subject;
  `writeServiceError` takes the operation's name; the net does not read a localised message
  (D5, D6, I5, I7).
- **N-P3-1.** NFR-039 names both functions.
- **N-P3-2.** The push endpoint's message is in the query string; its test uses ASCII (I6).

**Third pass on revision 3 (`2bfe511e`) — APPROVED, 0 / 0 / 0 / 2.** Every earlier finding was
found closed. Two notes, both taken: the test row of I1 still spoke of length before format for
a region (§6); and the routine names D6 relies on belong to a PostgreSQL version, which the
runbook now has to say (§4.4). The review established them for version 16:
`_bt_check_third_page` for an entry up to 8,191 bytes and `index_form_tuple_context` above. The
spec is ready to build.
