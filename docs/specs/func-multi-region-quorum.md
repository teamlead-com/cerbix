# Spec: Multi-region quorum via composite (variant B)

**Iteration:** iter-0041 · **Complexity:** S–M · **SPA:** yes — quorum mode in the composite form
+ a "Multi-region set" wizard → **create an artifact mockup before implementation** and get it approved.

## Decision context (discussed)
Full per-monitor quorum (variant A: `regions[]` on the monitor, region in heartbeats,
N state machines) **rejected**: a migration of a hot hypertable that breaks the unique key
`(monitor_id, ts)`, a rework of SLA semantics, XL scope. The pain point of false positives from a single
vantage point is already closed by threshold+confirm-phase (D-0099). The remaining value — multi-perspective
for **publicly reachable** targets — is covered by composing existing primitives:
N single-region monitors + a composite with a new quorum mode. Heartbeats stay untouched,
per-region SLA comes for free (a child's SLI = the view from its region).

## Mechanism
- **New composite mode** `mode: "quorum"` + `config.quorum = M` (an int as a string in the
  config map, like children/mode).
- **Semantics (per the original formulation):** the composite becomes **DOWN only when
  ≥ M children are not-up** ("2 out of 3 regions confirmed the failure"). up = downVotes < M.
  Not-up includes pending/deleted (consistent with the current "missing = not-up");
  record this in the doc.
- **domain:** `CompositeQuorum()` (parsing config.quorum); `Validate()` for
  mode=quorum: 1 ≤ M ≤ len(children); mode ∈ {all, any, quorum}.
- **prober/composite.go:** quorum branch; Msg of the form
  `"2/3 children down (quorum 2) — composite down"` / symmetric for up.
- **Alerting:** the composite alerts (channels are attached to it); children are created without
  channels — that is already the default (channels are linked separately). Suppression/escalations/burn —
  unchanged (the composite is an ordinary monitor).

## "Multi-region set" wizard (SPA, pure frontend sugar)
In the active-monitor creation form — a "Multi-region set" toggle: select ≥2
regions (from live ones, the picker already exists) + quorum M (default: majority, ⌈(N+1)/2⌉).
Submit makes N+1 API calls: N children `name @ region` (the same spec, region=selected,
no channels) + a composite `name` (children=the children, mode=quorum, quorum=M). An error
midway — roll back what was created (delete). No backend changes required.

## Tests
- domain: Validate of the quorum mode (M<1, M>len, non-number → 400; valid ones pass);
  CompositeQuorum default.
- prober: table-driven quorum test (N=3: 0/1 down → up; 2/3 down → down; M=1 ≙ all;
  M=N ≙ any-inversion), Msg.
- api/frontend: create composite with mode=quorum round-trip; vue-tsc+build.
- **E2E** (live binary): 3 children (2 live targets, 1 dead) + composite quorum=2 →
  up; take down the second child → composite down (one alert transition); the wizard via the UI path
  (or equivalent API calls) assembles a correct structure.

## Out of scope
Variant A (per-monitor multi-region); grouping children in the list (the naming convention
`name @ region` is sufficient for v1); auto-expanding the set when a region is added.

## Acceptance
Composite-quorum computes per the "down at ≥M down votes" semantics; the wizard creates
a consistent set and rolls back on error; `-race` green; UI per the mockup; the E2E above
reproduces; iter-0041 + D-0101 + traceability.

## Amendment (iter-0232, D-0297): the server creates a set in one request

**Supersedes** the wizard's "Submit makes N+1 API calls … An error midway — roll back what was created
(delete). No backend changes required." and the acceptance clause "rolls back on error". The mechanism,
the quorum semantics and the wizard's look are unchanged; no new mock is needed.

**Why.** N+1 creates cannot be undone honestly: deleting the members already created leaves
`monitor.create` + `monitor.delete` pairs in the audit trail, and not deleting them leaves a part of a
set the person never asked for. A set is created whole or not at all.

### Route

`POST /api/v1/projects/{projectID}/monitor-sets` — the rights of `POST …/monitors`, the same session
middleware, the same rule for ids and for text values, checked before anything is written.

Request body:

- `members`: an array of 2 to 32 monitor-create bodies, each exactly what `POST …/monitors` takes.
  A member of type `composite` is refused. Two members with one `region` are refused.
- `composite`: one monitor-create body of type `composite` **without** `config.children`,
  `config.mode` and `config.quorum` (each of them present is refused); it may carry
  `notification_channel_ids`, `depends_on` and `escalation_policy_id` as any create.
- `quorum`: an integer, 1 ≤ quorum ≤ len(members).

The server sets the composite's `config` to `children` = the ids of the members it creates, in the
request's order, `mode` = `quorum`, `quorum` = the request's value.

### Behaviour

1. Every monitor of the set passes every check the single create makes (validation, defaults, slug
   derivation, secret references, channels and parents of the project, limits), with the same
   sentences.
2. All N+1 monitors, their dependency edges, their channel links and one `monitor.create` audit
   record per monitor are written in **one transaction**. Any refusal or failure writes nothing: no
   monitor, edge, link or audit record.
3. The transaction takes the locks of a single create in the single create's order, and takes every
   lock before its first insert: the dependency graph's advisory lock once, first, when any monitor
   of the set names parents; then the tenant, the secret rows and every parent in one pass. The set
   adds no lock the single create does not take. A transaction chosen as a deadlock victim (40P01)
   is run again, at most three runs in all, for the set and for the single create alike; nothing
   outside the transaction is repeated.
4. Answers:
   - `201` — `{"composite": <the monitor as POST …/monitors answers it>, "members": [<monitor>, …]}`,
     members in the request's order.
   - `400` — `{"error": "<sentence>", "member": <index>}` when a member is refused (0-based index in
     `members`), `{"error": "<sentence>", "member": "composite"}` when the composite is, and
     `{"error": "<sentence>"}` with no `member` for the body's own faults (`members` out of 2…32,
     a repeated region, `quorum` out of range, a forbidden `config` key). The sentence of a member's
     or the composite's refusal is the single create's sentence, unchanged.
   - A refusal the single create answers with another status keeps that status and carries `member`
     the same way (for example `404` `feature_disabled` for a secret reference while secrets are
     off).
   - `403`, `404` — as `POST …/monitors`; a project or an organization deleted after the access
     check is `404` `{"error":"not found"}` with no `member`.
   - There is no `503`: the single create has no store deadline, and neither has the set.
5. The SPA's wizard sends this one request. On a refusal it says the server's sentence, naming the
   member's region when `member` is an index ("eu: <sentence>") and "Quorum composite: <sentence>"
   for the composite; a request that got no answer is "Could not reach the server."; any other
   failure is "Could not create the multi-region set.". The form stays as it was; nothing was
   created, so pressing Create again cannot make a duplicate.
6. `POST …/monitors` is unchanged. Nothing in the SPA removes a created monitor with a DELETE.

### Tests

- api (integration): a valid set → 201, N+1 monitors, the composite's children are the members' ids
  in order, one audit record per monitor; a refusal of the first, a middle and the last member and
  of the composite (validation, a foreign channel, a foreign parent, a malformed id, a NUL) → 400
  with the right `member`, and the database unchanged (the request-value sweep's fingerprint);
  each body fault → 400 with no `member`; an outsider and a reader → the single create's answers.
- store: the set's transaction against a concurrent deletion of a channel, a parent, the project
  and the organization — no deadlock, `-race -count=200` in both storage modes.
- The request-value sweep, the list guard and the body-id census cover the route.
- SPA (vitest): one request is sent; each refusal shape is said as above; no DELETE is ever sent;
  the form keeps its values.
- E2E: the wizard through the UI creates a correct set (the existing scenario, on the new route).

### Acceptance (replaces "rolls back on error")

A set is created whole or not at all, in one request and one transaction; the audit trail of a
refused set is empty; `openapi.yaml` describes the route; the gates of the iteration are green.
