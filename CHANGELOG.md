# Changelog

All notable changes to **cerbix** will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [v0.4.0] - 2026-12-09

### ⚠️ Read before upgrading

- **PostgreSQL monitors now use TLS as configured.**
  - **What changed.** Until this release the PostgreSQL probe connected in plaintext whatever `sslmode` said, and `verify-ca`/`verify-full` verified nothing. It now does what the setting says.
  - **What goes DOWN.**
    - **`require`, `verify-ca`, `verify-full` against a server without TLS.** This includes every postgres monitor saved since v0.1.5-beta.1 without an explicit choice, which was stored as `require`. The monitor's message reads `the server does not offer TLS, and sslmode is "require": set sslmode to "disable" if plaintext is intended`.
    - **`verify-ca` and `verify-full` against a certificate the system roots do not trust**, such as a private CA. Under `verify-full`, also a certificate not valid for the monitor's target name or IP. There is no custom-CA setting yet; use `require` (encrypted, not verified) meanwhile.
    - **Any other value**, which only a v0.1.0 beta or a direct database write could store: DOWN with `bad config: unsupported sslmode`.
  - **What does not change.** `prefer` or no value (monitors from the v0.1.0 betas) keeps working: TLS when the server offers it, plaintext otherwise.
  - **Before upgrading,** run the runbook's query 1 ("PostgreSQL monitor TLS"). It lists every postgres monitor with its target, region, `sslmode`, enabled flag and whether a monitoring-as-code file owns it.
    - Check TLS from each monitor's region.
    - Fix a file-managed monitor in its file.
    - Retired monitors are not listed. Disabled ones are, because they go DOWN when re-enabled.
  - **Rolling upgrades.** Upgrade the core roles (`api`, `scheduler`, `all`) first. Wait at least the pause the runbook's query 4 gives (at most one day; 0 when no monitor lacks the keys), then upgrade `worker` and `agent`.
    - **Why.** A new executor refuses a job that omits `sslmode` or `tls` on a body-bound carrier, and only a new core states those keys for old monitors.
    - **If you skip the pause,** those monitors show `probe_error` `unsupported_version` until their old jobs expire. Nothing else is affected.
- **Alert delivery and pull agents follow no redirect.**
  - **Channels and webhooks.** A webhook, Slack or Telegram channel, or an org webhook, whose URL answers a redirect now fails with `non-2xx status 30x`; it is retried and dead-lettered. Set the URL to the redirect's `Location`. To check a URL beforehand: `curl -sS -o /dev/null -w '%{http_code}' -X POST <url>`.
  - **A failing channel is retried alone.** While one channel of a monitor fails, the event is retried up to 10 times and then dead-lettered; since FR-045 the retries go only to that channel, not to the others that already received the alert. Fix the URL or disable the channel.
  - **Pull agents.** A pull agent whose `--server` URL redirects (for example `http://` behind a proxy that upgrades to `https://`) stops polling until the URL is the one core answers on. Its log says so with the status: `agent_heartbeat_failed`, `agent_test_claim_failed`.
- **Alert mail: one-line encoded subjects, and mail addresses are checked.**
  - **Subjects.** The subject of every mail is its first line, at most 200 characters, encoded; the full text is in the body.
  - **Startup.** An instance whose YAML has `mail.smtp_host` with an empty `mail.from`, or a `mail.from` such as `Cerbix <alerts@example.com>`, will not start after the upgrade. The error names `mail.from`.
    - Today the first case silently runs with mail off, and the second fails every send at the server.
    - **Fix:** set `mail.from` to a bare address (`alerts@example.com`), or remove the `mail` block if mail is configured in Settings → Mail.
    - This applies even where Settings → Mail is saved and the YAML block is no longer used.
  - **Addresses.** They must be single bare ASCII addresses of at most 254 characters, and an email channel must name at least one recipient. The subscribe form, the email channel form and Settings → Mail answer 400 to any other. Addresses already stored are not changed.
  - **Before upgrading,** run the runbook's query 2. It lists subscribers, email-channel `from`/`to` elements and the Settings → Mail `from` that will be refused. Fix them where they live:
    - **Subscriber:** delete it from the status page's subscriber list (`DELETE /api/v1/status-pages/{pageID}/subscribers/{subscriberID}`); the person subscribes again with a valid address.
    - **Email channel:** edit the channel.
    - **Instance sender:** Settings → Mail.
- **Delivery failures no longer quote channel URLs.**
  - **What remains from before the upgrade.** Log lines and outbox `last_error` text written before the upgrade may hold channel URLs and Telegram bot tokens. Run the runbook's query 3 once after the upgrade to blank the stored text.
  - **Rotate** any token whose logs left your control.
- **Incident impact is now derived, and some service incidents open lower than `major`.**
  - **Two behaviour changes (D6).** A service that pages on `degraded` now opens its new incidents as `minor`, not `major`. A service with `page_on_unknown` now opens an incident for `unknown` as `none` ("Impact not specified"), not `major`. To keep `major`, set the service's incident impact after the upgrade (Service → Alerting); the runbook's "Incident impact" section has the query that lists these services. Incidents already open at the upgrade keep their impact and never rise (D12).
  - **Extra subscriber mail while versions overlap (D16).** While old and new processes run side by side, or after a rollback with rise events still queued, a process that predates this version emails status-page subscribers on every impact rise, with today's subject, not only on a rise to `critical`. The roles that send it are `all`, `api` and `scheduler`.
  - **Rollback and Monitoring-as-Code.** An older binary refuses a Monitoring-as-Code bundle that declares `alerting.impact_by_state`. Remove the key from your bundles before rolling back.
- **Phone alerts: upgrade every role that delivers the outbox before turning them on.**
  - **Order.** Turn telephony on (Settings → Administration → Telephony) only after every `all`, `api` and `scheduler` process runs this release. A process from an earlier release does not know the `sms` and `voice` channel types: it fails every event that names a phone channel, sends that event's other channels again on every retry, and finally dead-letters it. Messages are duplicated, not lost.
  - **Rollback.** Disable every phone channel before rolling back; turning telephony off is not enough. Migration 00120 gives `incidents.ref` a database default, so an older binary keeps creating incidents on the new schema.
  - **Snoozes and mixed versions.** A process from an earlier release ignores a snooze made from a phone and fires the escalation steps it was holding. Upgrade every `all`, `api` and `scheduler` process before people start replying to alerts.
- **Upgrading from a release without FR-045 (v0.3.x): stop `all`, `api` and `scheduler` before the new ones start (FR-048, D-0293).**
  - **Why.** A worker of a release without FR-045 writes no delivery records and sends a retried incident event to every target again. While it runs beside a new worker, it can retry an opening after the new worker has sent the resolution to the targets that had accepted the opening: those targets then receive the opening after the resolution.
  - **What to do.** Stop every `all`, `api` and `scheduler` process, wait for them to exit, run `cerbix migrate` with the new binary, then start the new `scheduler` and `api` (or `all`) - the procedure of the runbook's "Stop the outbox owners before migrating across 00088". `worker` and `agent` processes do not deliver the outbox and keep running.
  - **If you skip the stop,** no event is lost and nothing is corrupted; an incident's events can reach a webhook or a subscriber out of order, at every retry the old worker takes, for as long as the two kinds run side by side.
  - **Rolling back** to a release without FR-045, even with every process stopped first, makes the old worker send an incident's pending and dead events to every target, those that already received its later events included. Before it, look at the dead-letter list and at the pending incident events (the runbook has the query).
- **Replaying during a rolling upgrade from a release with FR-045 (FR-048, D-0293).** An `api` (or `all`) process of the release before this one replays the named dead event alone, without the incident's other dead events. Until every `api` and `all` process runs this release, replay from an instance that already runs it, or use Replay all. A later event left dead behind an event delivered since is released by replaying it; nothing is lost. An upgrade to this release is not rolling for `api` and `all` at all — migration 00125 below has every `all`, `scheduler` and `api` process stopped first — so this arises only where that stop was skipped.
- **`cerbix reencrypt` has a new exit code, `3`.** `0` still means every secret was re-encrypted, `1` a failure and `2` a usage error. `3` means the run completed but skipped a phone number it could not settle while the number's row was in use (logged as `user_phone_rehash_skipped`). On `3`, keep the previous key in `security.previous_keys` and run the command again; the next run normally exits `0`. Automation that treats every non-zero exit as a failure, or that removes the old key on anything but `0`, must be updated.
- **A status page can no longer show another organization's project, and you should check for pages that already do (D-0292).**
  - **What was wrong.** An organization admin could create a status page in their own organization bound to another organization's `project_id`. Such a page showed that project's incidents, postmortems and maintenance in its render, history and RSS feed, and its confirmed subscribers were mailed the project's incident notifications.
  - **What changed.** The create door and the store refuse another organization's project with the answer a nonexistent project gets, `400 {"error":"could not create status page"}`. A page bound that way before the upgrade now shows and mails nothing of the foreign project.
  - **What the upgrade does not do.** It does not change or delete any stored row. Run this read-only query once after upgrading:

    ```sql
    SELECT sp.id AS page_id, sp.slug AS page_slug, sp.org_id AS page_org,
           sp.project_id AS foreign_project, p.org_id AS project_org
      FROM status_pages sp JOIN projects p ON p.id = sp.project_id
     WHERE p.org_id <> sp.org_id;
    ```

  - **If it returns rows.** Each row is a page that exposed another organization's project until the upgrade. `docs/runbook.md`, "Status pages bound to another organization's project", has:
    - the full query, which also checks components;
    - a query for the mails that were sent;
    - how to find who created and who read the page;
    - how to unbind or delete it.
  - **No migration.**
- **Migration 00124: the database now refuses a status page on another organization's project, and you validate the new key yourself (D-0294).**
  - **What changes.** The foreign key `status_pages_project_org_fkey`, `(project_id, org_id) → projects (id, org_id)`, is added. Any write that binds a page to another organization's project — a direct `INSERT` or `UPDATE` included — fails with SQLSTATE 23503, and so does moving to another organization a project that a page names. A page without a project is not affected, and deleting a project still deletes its pages.
  - **Why the upgrade does not fail.** The key is added `NOT VALID`: rows stored before the upgrade are not checked, stay as they are and stay editable. New writes are checked at once.
  - **What you do afterwards.** Run the query of the item above. Once it returns no row, run `ALTER TABLE status_pages VALIDATE CONSTRAINT status_pages_project_org_fkey;` (`docs/runbook.md`, "Status pages bound to another organization's project", last step). It reads every page, changes none, and keeps both tables readable and writable. A 23503 there means a page is still bound to another organization's project; nothing was changed, so unbind it and run the statement again.
  - **Rollback.** The migration's Down drops the key; an older binary runs on the new schema unchanged.
- **Migration 00125: the scheduler's leadership has a new fence, and versions must not be mixed across it, in either direction (D-0296).**
  - **What changes.** The scheduler's leader and each Monitoring-as-Code file provider's leader hold their advisory lock on a connection of their own and fence their work by an epoch, written at every election into the new table `leader_epochs`.
  - **Why no mixing.** An old and a new node still elect one leader at a time, but an old node writes no epoch, so a new leader it deposes is not fenced and could commit after it. File providers lead in the role `api`, so `api` counts too.
  - **Upgrade.** Stop every `all`, `scheduler` and `api` process before the first new one starts; then migrate and start the new ones. Workers and agents do not need to stop.
  - **Rollback.**
    1. Stop every new `all`, `scheduler` and `api` process.
    2. Replace the binary of every `worker` that has a database DSN: every role with a DSN migrates at start, and a new binary left there would create the table again.
    3. Migrate down to version 124: the Down of 00128 changes nothing, the Down of 00127 drops the two columns of owed incident work (an older binary never reads them), the Down of 00126 changes nothing and the Down of 00125 drops `leader_epochs`. 00128 is a migration built into the binary, which a goose tool cannot run, so first remove its version row: `DELETE FROM goose_db_version WHERE version_id = 128;` (that is its whole Down). `cerbix migrate` only applies Ups; run the other Downs with a goose tool of your own from a checkout of this release: `goose -dir internal/store/migrations postgres "<dsn>" down-to 124`. Without the DELETE first, the goose tool stops at once with `migration file not found for current version (128)` and changes nothing.
    4. Start the old nodes.
  - **A log alert on `scheduler_leadership_check_failed` stops firing.** That ERROR line is gone; a failed leadership check is now `scheduler_leadership_lost` at WARN, whose `reason` is `epoch`, `lock_connection_closed` or `check_failed`. Move the alert to it. A file provider's leader logs `file_provider_leadership_lost` with the same reasons.
  - **`cerbix_service_slices_total` has a new outcome, `budget`.** A service slice refused for its time budget on a slow database is counted there and logged as `service_slice_budget` at WARN; it used to be `error` and `service_slice_failed` at ERROR. A rule on `outcome="error"` no longer sees these.
  - **The database pool needs more connections with file providers.** The required size is `file_providers + 2 × min(file_providers, 4) + 7`, never below 12: unchanged without file providers, 16 instead of 13 for 3, 30 instead of 25 for 15. A `pool_max_conns` in the DSN below it stops the start with `db_connect_failed`; raise it, and the server's `max_connections` with it. `docs/runbook.md`, "Leadership: the lock connection and the epoch fence", has the formula, the `leader_epochs` queries and the keepalive behind a proxy.
- **Migration 00126: old `webhook.toggle` audit rows lose the webhook's URL (D-0297).**
  - **Why.** Before iter-0230 a `webhook.toggle` row's target was the webhook's whole URL, whose path or query is often the receiving service's credential.
  - **What the upgrade does.** It rewrites every such row into today's form, `webhook <id> · <host>[ · project <id>] → enabled=<bool>`. The id and project are left out when the webhook has been deleted since or several webhooks of the organization share the URL. A URL that cannot be read gets `url removed` in place of the host. Nothing of a URL's path, query or userinfo is kept.
  - **What it leaves alone.** A row already in today's form, including one whose host is an IPv6 address with a zone (`[fe80::1%en 0]:8443`, which can carry a space). A database that ran a pre-release build of this migration keeps that build's result.
  - **Rollback.** The down migration restores nothing. If the credential is still live, rotate it at the receiving service.
- **Migration 00127: a monitor's transition records the automatic-incident work it owes (D-0297).**
  - **Why.** A monitor's automatic incident is opened (or resolved) right after its DOWN (or UP) is stored. A process that stopped or crashed in between — a deploy, the scheduler's leader stepping down during a push monitor's dead-man DOWN, an HTTP client leaving during a push — or a database failure there, left the outage without its incident, or the recovered monitor with its incident open, for good.
  - **What changes.** Two nullable columns on `monitors`, `incident_due_seq` and `incident_due_at`, and a partial index. A transition writes them in its own transaction, and they are cleared once the incident is opened or resolved. The scheduler's leader, every 30 s, does the work still owed two minutes after its transition, and logs `incident_reconciles_repaired` (INFO) when it did any (`docs/runbook.md`, "A stop no longer loses an automatic incident").
  - **Mixing versions is allowed.** An older binary neither writes nor reads the two columns; only the transitions it records go without the repair. No process has to stop for this migration (00125 above still requires the stop).
  - **Rollback.** An older binary runs on the new schema unchanged, so the columns can stay. If the Down is run, it runs only after every new process with a database DSN has been replaced by an older one: a new process writes the columns in every transition's transaction, so after the Down each transition it records fails. The Down drops both columns and the index; any incident work still owed at that moment is then never done.
- **Migration 00128: stored composite monitors name each child once, in lower case (D-0297).**
  - **Why.** Until this release the API stored a composite's `config.children` as it was sent. A child stored in upper case never matched its monitor, so it counted as a down vote whatever the monitor's state; a child named twice counted twice in a quorum; convert-to-service refused such a composite; and the web app's edit form did not tick an upper-case child, so the next save dropped it.
  - **What the upgrade does.** It rewrites every composite's `config.children` to the form the API stores today: each child trimmed, in lower case, named once where it is first named, empty elements dropped. Only composites are read, and a row already in that form is not rewritten. A composite whose state was wrong for the reasons above evaluates correctly from its next check.
  - **A composite whose meaning changes is written as an edit of it would be.** Where the upgrade changes what a composite decides — its quorum, its `enabled`, or its votes (a quorum composite that named a child twice) — it gets a new execution revision with its entry in the revision timeline, its expected runs are brought to that revision (missed windows up to the upgrade are recorded within the instance's `ledger` bounds), and every service whose reliability inputs name it gets one new evaluation epoch, as a `PATCH` would give it. A result of the old revision still in flight is refused as stale. A change of spelling only — letter case, white space, or a child named twice in mode `all` or `any` — writes the new spelling and nothing else. The upgrade writes no audit record. A second run changes nothing.
  - **A quorum the children can no longer reach.** A composite in mode `quorum` whose quorum is a whole number above the number of different children left gets that number as its quorum, so it goes down when all of them are down, and an edit that sends no `config` (pausing it, for example) or a conversion to a service is no longer refused for it. A composite left with no child at all, in any mode and with any quorum — which was down for ever and kept paging — is paused instead (one already disabled only gets its spelling fixed). `docs/runbook.md` ("Migration 00128") has the query that lists the paused ones; give each its children with an edit that sends a `config` (and `"enabled": true`), or delete it.
  - **Rollback.** An older binary reads the rewritten form unchanged. The Down is a no-op: it restores nothing — neither an old quorum, a paused composite's `enabled`, the revision nor the epochs. 00128 is a migration built into the binary (`internal/store/migration00128.go`), not a file of `internal/store/migrations`: a rollback past it with a goose tool first runs `DELETE FROM goose_db_version WHERE version_id = 128;` (Migration 00125 above).
  - **No composite stops the upgrade, whatever the release.** Every service whose reliability inputs name a revised composite gets its epoch, also when more services name it than an edit allows (25); the upgrade does not refuse it. 00128 uses its own statements, written for the schema of version 128, so a database still at version 127 can be upgraded by this release or any later one (D-0297, round 8).

### 🔒 Security

- **A bearer JWT no longer signs in as a person.** An OIDC token that another application obtained for a user was accepted on the API's bearer path as that user, with their memberships. The JWT bearer path now accepts only client-credentials tokens of the clients you list under the new **Machine clients** OIDC setting (Settings → Authentication, or `oidc.machine_clients` in the YAML). Tokens carrying a user-session marker (`nonce`, `sid`, or an Okta `cid` other than `sub`) are refused, and a token never authenticates a person's account. Users now have a kind, `human` or `machine`, shown as a badge in the member lists. A machine cannot be a global admin. If a person signs in to an identity a machine token created, that identity becomes theirs and everything granted to the machine is removed and audited (D-0276).
- **A password reset ends every session of the account.** Before, sessions that were open before the reset stayed valid. Changing your password still keeps your current session and ends the others, and the change and the sign-out now happen together or not at all. API tokens are not affected by either.
- **Bounded authentication input.** Passwords longer than 1024 bytes are refused. Sign-in and reset requests are limited to 4 KiB and other API requests to 1 MiB. Sign-in and password reset are rate-limited per address (checked before the request is read), per address and email, and per email after repeated failures. The password-reset confirmation step was not rate-limited before.
- **Probe targets can no longer smuggle bytes onto the wire.** A WebSocket target containing a line break could inject headers into the handshake, and a RabbitMQ management `path` such as `@10.0.0.9:8080/x` could send the request, with its Basic-Auth credentials, to another host. Every probe target is now parsed with its protocol's rules when it is saved (API, test-connection, Monitoring-as-Code) and again before it is dialled (D-0277).
- **WebSocket monitors verify TLS.** The handshake over `wss://` or `https://` used to accept any certificate. It now verifies it unless the monitor opts out with `tls_skip_verify` ("Skip certificate verification" in the monitor form).
- **Redirects no longer carry credentials across origins.** When a probe followed a redirect to another host, port or scheme, headers it was given could reach that host. This included a two-hop redirect that leaked an async canary's binding-backed headers. Now every header the first request carried is dropped once the chain leaves its origin, `Referer` is never sent, and `https → http` downgrades, credentials in a `Location` and non-http schemes are refused. A 307/308 that would carry a request body to another origin is refused. For the async canary this applies only when the body holds a secret.
- **A token can no longer create or revoke API tokens.** Creating or revoking a service-account token now needs a person's session: a token, or an OIDC machine identity, gets 403. The tooltip on a machine's disabled "Grant admin" now says that global administration is for people and that automation gets organization or project rights.
- **Status pages follow the token's allow-list, and an unlisted page's secret link goes to organization admins only.** Reads of an organization's status pages now need the new `status_page:read` action. Every role holds it, project-only members included, so people see no change. An API token with an allow-list that does not name it now gets 403. Before, any token of the organization could read every page, including the secret link of an unlisted one. Only `org:manage` now receives `unlisted_token`. Other readers get `has_unlisted_token: true`, and the status-page list opens such a page through the members-only preview. The adjacent reads now honour the allow-list too: project, project list, organization, organization list, live events and `/me`. Before, these routes answered 500 to an API token on `/me`, `/organizations` and `/events` (D-0278).
- **Cross-origin requests can no longer change anything with your session.** A browser request from another origin — including a sibling host such as `wiki.company.com`, which `SameSite=Lax` let through — that tries to change state is refused with 403 before it reaches cerbix's handlers, on the API and on sign-in, sign-out and password reset. Requests with an `Authorization: Bearer` token are not affected, and a request that presents one is now authenticated by it alone, never by a cookie sent alongside. JSON bodies must be sent as `application/json`. `GET /auth/logout` no longer signs you out.
- **An unlisted status page's link no longer leaks through `Referer`.** Public status pages and their feeds are served with `Referrer-Policy: no-referrer`, the rest of cerbix with `strict-origin-when-cross-origin`, and the support link opens with `noreferrer`.
- **More token boundaries.** An API token now gets 403 on `POST /api/v1/me/password`, `/me/totp/enable` and `/me/totp/disable` (two of them answered 500 before) and on `GET /api/v1/search` when its allow-list omits `project:read`. The cross-origin check no longer exempts `/api/v1/agent/` on instances without pull agents, and it decides which requests are API requests by asking the router itself — the same matching, escaped characters and `%61pi`-style spellings included — rather than by comparing strings.
- **Subscribers of a page made internal no longer receive incident mail.** Making the page public or unlisted again resumes it; the subscriptions are kept.
- **Enabling two-factor authentication can no longer race a disable or a new enrollment.** If 2FA was disabled, or enrollment restarted, while a confirmation was in flight, the confirmation could switch 2FA on with an empty secret — whose codes anyone could compute — or with a secret the person's app never saw, and an enrollment could switch a just-enabled 2FA off. Now 2FA is enabled only with the exact secret the code was checked against, and an enrollment never replaces the secret of an enabled 2FA.
- **A two-factor code signs in only once.** A TOTP code was accepted again for as long as it stayed valid (up to 90 seconds), so a code someone saw could be reused. The sign-in now records the code's time step and refuses it, or any older code, afterwards — also when two sign-ins arrive at the same moment. The code that confirms 2FA enrollment can still sign in once, and enrollment itself can be confirmed only once (D-0279).
- **Security headers on every page.** cerbix now sends `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY` (`SAMEORIGIN` on public status pages, which only cerbix's own pages may frame) and a Content-Security-Policy. In this release the policy is **report-only**: browsers report violations in the console and block nothing. The next release enforces it. The theme script that ran inline before the page paints is now a file, `/theme-init.js`.
- **The post-logout URL and the branding support link must be real links.** The OIDC `post_logout_url` must be a local path or an `http(s)` URL with a host, and branding's `support_url` an `http(s)` URL with a host or a `mailto:` address — anything else, such as a `javascript:` URL, is refused with 400 when saved. A value saved before this release that breaks the rule is not served: the sign-out goes to `/` and the support link is hidden.
- **Probes no longer read without limit from the target.** The SSH, Redis and WebSocket probes read at most 4 KiB (16 KiB for the WebSocket handshake), the PromQL probe 1 MiB of the answer, and the PostgreSQL and MySQL probes 1 MiB per connection, and then report the target as down; an SSH banner counts only as a complete line, instead of buffering whatever a server sends until the timeout. The HTTP server now drops a client that takes longer than 5 seconds to send its headers and closes keep-alive connections after 60 seconds idle; live updates and pull agents are not affected.
- **`/metrics` and `/readyz` can leave the public port.** The new `server.ops_listen` setting serves them on a second address; the application port then answers them 404, and `/healthz` stays on both. The production example and compose file use it, on the host's loopback (`CERBIX_OPS_BIND`, port 9091). `/readyz` now answers with a reason code instead of internal error text, and counts the message broker: an `api`, `scheduler` or `worker` that has lost RabbitMQ answers 503 `broker_unreachable`, and `cerbix_ready` agrees with `/readyz` in every state.

- **PostgreSQL monitors encrypt and verify as `sslmode` says, and nothing outside the monitor reaches the connection.** The probe now asks for TLS under `require`, `verify-ca`, `verify-full` and `prefer`, verifies the certificate under `verify-*`, and builds its connection from the monitor alone: no `PG*` environment variable, `~/.pgpass`, service file or client certificate of the prober's user changes where, how or as whom it connects, and an `sslmode` outside the list is refused before any connection (D-0280).
- **A credentialed job can no longer be downgraded in transit.** Removing `sslmode` or `tls` from a sealed postgres, mysql, redis or RabbitMQ-management job kept its envelope valid and made the probe send the credential in plaintext. Such a job is now refused, as `unsupported_version`, without affecting the executor's readiness.
- **Delivery never follows a redirect**, so a receiving endpoint can no longer forward an incident with its signature to another host, collect the channel URL from `Referer`, or have a 301/302/303 counted as delivered. The pull agent's token no longer reaches a redirect to another port or scheme on the same host.
- **A failed delivery names a reason, never its URL.** Telegram bot tokens, Slack webhook paths and tokened webhook URLs no longer appear in the outbox's `last_error`, the log or the dead-letter list.
- **A name or title can no longer add headers to mail.** A monitor, service or project name, an incident title (including an Alertmanager `summary`) or a status-page title with a line break could add headers to, or replace the body of, mail sent from your instance's sender. Every mail now has a fixed header set and a one-line, encoded subject.
- **Incident-webhook audit rows name the host only (D-0295).** Pausing or resuming an incident webhook wrote the webhook's whole URL into the organization's audit log, and an incoming-webhook URL's path or query is often its credential. The row now reads `webhook <id> · <host>[ · project <id>] → enabled=<bool>`, the same form as the new create and delete rows. Rows written before the upgrade are rewritten into the same form by migration 00126 (see Read before upgrading).
- **Error answers no longer carry the server's internal text (D-0297).** A refusal's body is a fixed sentence: no `store: ` prefix and no text of a wrapped error. A failed "Test connection" no longer answers with the broker's or the database's error; a composite monitor whose stored children cannot be read no longer puts the database's text, with the stored value, into its check message; an SSO settings save no longer returns the database's error in `reload_error`.
- **Go standard library patched (GO-2026-6859, CVE-2026-97054).** An HTTP/1 server could crash from a race on a `MaxBytesReader`'s header in `net/http`, a path cerbix's code calls. Release binaries now build on Go 1.26.11 and the Docker image on Go 1.27.4, both of which fix it; binaries and images of earlier versions carry it. Building from source needs Go 1.26.11 or later (was 1.26.10); with the default `GOTOOLCHAIN=auto` an older Go downloads it by itself (D-0299).

### ✨ Added

- **Recovery threshold: a monitor stays down until it has really recovered.** A monitor's new **Recovery threshold** (1–10, default 1) is how many checks in a row must succeed before a down monitor is up again. Set it in the monitor form (under Confirmations), as `recovery_threshold` in the API, or in a Monitoring-as-Code bundle. Until the run completes the monitor stays down: no "recovered" notification, the auto-incident stays open, no "still down" reminder, and no escalation step fires. A failed check starts the count again. So a target that answers every other request no longer sends a false recovery and opens a fresh incident minutes later. The monitor list and the monitor page show `recovering N/M` beside the Down pill, and the monitor page now also shows `Confirming N/M…` on the way down. A recovery that took more than one success says so in the notification and in the incident's resolving update: `Recovered: 3/3 consecutive checks passed; first OK at 2026-11-16T14:04:05Z`. The email subject and the webhook JSON keys are unchanged. Checks are not sped up during a recovery, so with a threshold above 1 "recovered" arrives later, about interval × (threshold − 1) after the first good answer; the form warns when that reaches 10 minutes. The threshold changes no check result. With the confirm phase off it changes no SLA, burn rate, service reliability, gate decision or status-page bar; with the confirm phase on, a monitor still held down is not checked at the faster confirm rhythm. Push and composite monitors take only 1 (D-0281).
- **Incident impact is declared by the service, and only rises.** A service's new **Incident impact** setting (Service → Alerting, `impact_by_state` in the API and in a Monitoring-as-Code bundle's `alerting` block) says what each paging state means for the people who use the service: by default `degraded` is Minor, `down` Major and `unknown` Not specified. The service's incident opens at that impact, and if the service gets worse while the incident is open the impact rises — never falls — with a public "⬆ Impact raised" note on the timeline, an `incident.updated` webhook carrying `impact_raised`, and a mail to status-page subscribers when it reaches Critical. The incident keeps the mapping it opened with, so editing the mapping changes only later incidents, and the incident page states why the impact is what it is ("declared by service payments for state down", "project default for monitor incidents", …). Monitor incidents open at the project's new **Impact of monitor incidents** (Settings → Project → Incidents, `PATCH /api/v1/projects/{projectID}`; default Major, as before). Nobody can change an automatic incident's impact by hand. Impact `none` now reads "Not specified" / "Impact not specified" everywhere in the web app, and a service incident's opening note names the state it opened for. Impact changes no SLA, budget, burn rate, gate decision, delegation or escalation (D-0282).
- **Phone alerts: SMS and voice-call channels to verified numbers.** Two new channel types, **SMS** and **Voice call**, ring a person's phone for the alerts that ask someone to act: a monitor down or recovered, a service alert or recovery, an escalation step, a burn alert. Manual and Alertmanager incidents do not phone. (D-0283)
  - **Settings → Administration → Telephony** (global admins): Twilio, or a generic HTTP SMS gateway (SMS only), the link base, the voice language, SMS encoding and length, and the storm limits (by default 5 messages per number per incident per hour and 20 per number per hour). A save that would leave a paging service without a route lists the services and asks to confirm. **Send test SMS** checks the provider against your own number. Telephony is stored in the database only — there is no YAML key — and needs `security.encryption_key`.
  - **Settings → Account → Phone:** each person adds their number and confirms it with a six-digit code sent by SMS or, where the provider can place calls, spoken by a call ("Call me with the code"). A person may ask for 3 codes an hour across their own number and the channels they verify, and a number may receive 10 a day. Each person can choose the language of their calls, and can remove their number at any time, confirmed or not, with phone alerts on or off.
  - **Channels:** an SMS or Voice call channel names a person (editors only themselves, project admins anyone who can open the project) or a fixed number (project admins only; created disabled until its code is confirmed). The channel list shows who it reaches and whether it is a route now — "Not a route · you have no verified number", "Disabled · number not confirmed" — and warns when it is the only route of a paging service. A phone channel that cannot deliver does not count as a route for coverage or escalation.
  - **Where the messages went:** the incident page's **Phone** panel lists every phone delivery of the incident, and a channel's **Deliveries** its last 50: sent, rejected with the provider's code, provider unreachable, outcome unknown, not deliverable, refused by the storm limit. Neither reaches the status page. Numbers are shown masked everywhere, never in full.
  - **Incident links:** every incident has an eight-character reference; an SMS carries `/i/<ref>`, which opens the incident, switches to its organization and project, and comes back after an SSO sign-in.
  - **Metrics:** `cerbix_phone_deliveries_total{kind,provider,reason}` and `cerbix_phone_quota_events_total{scope,kind,event}`.
  - **Settled by the code review before release:** a Voice call channel is not a route while Twilio sends from a Messaging Service (it cannot place calls); the hourly code limit counts the person who asks, not the channel; a verified channel is sent no code; a code used up by its five attempts no longer holds the number; a draft gateway template no longer blocks saving Twilio; the test SMS names the class of a transport failure; the phone and text channels of an event are delivered side by side; a telephony save during `cerbix reencrypt` keeps the re-encryption; code sends and the test SMS use the settings stored now on every replica; a malformed channel or incident id answers 404, not 500; the incident's phone activity is oldest first, like its timeline.
- **Phone alerts: acknowledge or snooze from the phone, and a second call when nobody answers.** With Twilio, a person's alert SMS now ends with `ACK <code>`, and names `SNOOZE` too when the alert has an escalation policy; an alert call offers "Press 1 to acknowledge" and, with an escalation policy, "Press 2 to snooze for 30 minutes". (D-0284)
  - **Replying** `ACK 482193` — or just `ACK` when all the person's open codes are about one incident — acknowledges the incident, exactly as the button on the incident page would, with the same permission. `SNOOZE <code> <minutes>` (1–120; `SNOOZE` alone is 30 minutes) holds the escalation steps back by that long, keeping their spacing, at most 4 hours per incident; it does not acknowledge. The reply says what happened, naming the incident's reference and the monitor or service as the alert did.
  - **Only the person's current confirmed number counts.** A message from a number that is nobody's confirmed number gets no reply at all; a number that sends ten wrong codes in 10 minutes is ignored for 10 minutes. A fixed number (a shared duty phone) names nobody, so its messages carry no code and its calls no keys.
  - **A second call.** An alert call that is not answered, is busy or fails is placed once more two minutes later, unless the incident was acknowledged or resolved meanwhile.
  - **Settings → Administration → Telephony → Replies and keypresses** shows whether replies are on, and the three addresses: only the SMS address is pasted into the Twilio console; the other two are sent with every call and message. Replies need the page's own Public base URL (`https`, or `http` for a loopback host) — the mail settings' URL is used for links only. **Regenerate URLs** makes new addresses; the old ones stop working at once. The Generic HTTP gateway has no replies.
  - **On the incident page** the Phone panel now lists, in time order, the acknowledgements and snoozes made from phones beside the messages and calls, the provider's final report on each (Delivered, Answered 0:42, No answer, …), the second call under the first, and whether a message's reply code is still open — never the code. A running snooze shows in the incident header ("escalation snoozed until 14:35 · 24m left") and at the top of the panel; there is no snooze button in the web app. None of it reaches the incident timeline, the status page, feeds, webhooks or subscriber mail. The audit trails word "acknowledged an incident", "snoozed an incident's escalation" and "regenerated the inbound phone URLs".
  - **Metrics:** `cerbix_phone_inbound_total{kind,result}` and `cerbix_phone_voice_retries_total{result}`.
  - **Known limits.** The reply limits are counted per `api` process, so several replicas allow several times as much, and a restart resets them. A late report about an earlier attempt of a re-sent call can make an answered call read "Answered 0:00".
- **Phone alerts: monthly quotas, a fallback channel, quiet hours and a project's own provider account.** (D-0285)
  - **Monthly quotas.** SMS segments and call minutes are counted per project and for the whole instance each calendar month (UTC), whether or not a limit is set. In **Settings → Administration → Telephony** a global admin may set four limits: the instance's SMS segments and call minutes, and one pair that every project on the instance's provider gets. Empty means no limit, and a limit can be up to 1,000,000,000. A phone alert that does not fit is not sent and reads "Quota spent" on the incident's Phone panel; a call's minutes follow what was spoken, so usage may read above the limit. Verification codes and test SMS count too and are refused once the quota is spent ("Not sent: …"). A reply to `ACK` or `SNOOZE` is not sent then, but the acknowledgement or snooze is still made. The page shows this month's usage (amber from 80 %, red at the limit) and the projects that use their own account. Project admins (for a project's quota) and global admins (for the instance's) are emailed at 80 %, and at 100 % or the first refusal, once a month each.
  - **A fallback channel.** An SMS or Voice call channel can name one of the project's Slack, email, Telegram or webhook channels as its fallback. Every alert that channel did not phone — phone alerts off, a provider that cannot call, the storm limit, the quota, quiet hours — and every alert the provider refused or never confirmed goes there instead. Several phone channels sharing one fallback make one message per alert, with up to ten lines saying which channels were not phoned and why, then the alert's usual text; a webhook keeps its JSON keys, an email its subject. The quiet-hours line names nobody. With phone alerts off, a phone channel whose fallback is enabled still counts as a route ("Route via fallback"). The incident's Phone panel and a channel's Deliveries show where each alert went ("Fallback · delivered · team-slack"). A channel that is some phone channel's fallback cannot be deleted until they name another; the refusal lists them. Second calls and alerts whose delivery attempts were over are handed to the fallback by the scheduler, up to six hours after the alert.
  - **Quiet hours.** In **Settings → Account → Phone** each person can set quiet hours (a time zone and a window such as 23:00–07:00) once they have a number. During them their own phone rings only for an open critical incident, an escalation step, or an `unknown` state of a service that grades `down` as critical; everything else goes to the channel's fallback, and nothing is replayed in the morning. A phone that rang through says why on the Phone panel. Quiet hours are shown only to the person, are kept when the number changes and are removed with it. Fixed numbers have no quiet hours.
  - **A project's own provider account.** A new **Settings → Project → Telephony** tab shows where the project's phone alerts go: whether phone alerts are on for the instance and whether calls can be placed, and the project's usage this month. A project admin can choose **Use this project's own provider account** to send its alerts through its own Twilio account or SMS gateway, with its own language, storm limits and monthly limits (a storm limit left empty follows the instance's, so a change of the instance's limit applies to the project from its next alert); send a test SMS through it to their own number; copy and regenerate its own reply addresses; and **Remove this project's provider**. A save or removal that would leave services without a route lists them and asks again. Editors see only what is in effect for the project, and viewers only its usage. Turning phone alerts off for the instance still turns them off for every project. The organization's audit log shows "changed a project's telephony settings", "removed a project's own telephony settings" and "regenerated a project's inbound phone URLs" (`project.telephony.update`, `project.telephony.delete`, `project.telephony.routes.regenerate`).
  - **Metrics:** `cerbix_phone_quota_events_total{scope,kind,event}` now also counts refusals (`exceeded`) and 80 % warnings (`warn_80`) of the `instance` and `project` quotas; new `cerbix_phone_instance_quota_used{kind}`, exported by the scheduler leader.
  - **Known limits.** A second call may be up to two minutes late. A quota warning whose mail fails is not sent again that month. Saving the telephony settings briefly waits for phone alerts being sent.
- **Development stack: a stand-in SMS gateway and Twilio.** `make dev-up` starts `phonestub` (compose profile `phone`, port 8026), which records the messages a Generic HTTP gateway would send and sends nothing to a phone; it also stands for Twilio — the dev compose points cerbix's Twilio provider at it with `CERBIX_TELEPHONY_TWILIO_API_BASE`, which is for development only — and signs replies, keypresses and status reports back to cerbix. `make dev-test` resets the verification-code budget of the admin and of the Keycloak test user first, and the E2E suite drives all three parts of phone alerts through it — quotas, the fallback, quiet hours and a project's own gateway included, with the Keycloak test user as the person on call.
- **Status pages and their components are audited (D-0294).** Creating, editing and deleting a status page, and creating, editing and deleting one of its components, now writes a row to the organization's audit log: `statuspage.create`, `statuspage.update`, `statuspage.delete`, `statuspage.component.create`, `statuspage.component.update`, `statuspage.component.delete`. The target names the page by slug and id and lists the fields an edit changed (a visibility change with both ends); it never carries an unlisted page's token or a text's value. A refused request writes nothing. An anonymous visitor's subscribe, confirm and unsubscribe are not audited.
- **More actions are in the audit logs (D-0295).** The instance audit log now records issuing and revoking an agent token and replaying one or every dead outbox event; the organization's log records creating and deleting an incident webhook. Deleting an organization records its slug and name, not only its id, so the trail still says which organization it was. The instance audit panel's subtitle says it also holds people's own account changes (a person's phone number stays there: it belongs to the person, not to an organization).

### 🩹 Fixed

- **An action whose client left right after it was done is still in the audit log.** The audit row of an API action was written on the request's context, after the action had committed: a client that closed the connection at that moment left the action done and unaudited, with only an `audit_record_failed` warning in the log. Since D-0297 (iter-0232 round 7) every audited action of the API writes its row in its own transaction, so the action and its row are kept together or not at all, whatever the client does; `audit_record_failed` is no longer logged (FR-048 review, D-0293; D-0297).
- **Synthetic monitors can be paused and resumed again.** Pause/Resume, and any edit that did not resend the scenario, answered `synthetic: config.scenario is required`.
- **Pausing or renaming a monitor no longer rewrites its stored settings.** A partial edit used to re-validate and rewrite the stored config: a PostgreSQL monitor from the v0.1.0 betas was silently switched to `sslmode: require`, or the edit failed with an internal error when it held `prefer`. With the secret inventory switched off, a monitor that uses an inventory secret still cannot be edited at all, as before.
- **SLA report and other multi-line alert mail has a one-line subject.** The whole report used to be the subject.
- **The production example config starts again.** `docker/config.prod.yaml` mentioned `${VAR}` in a comment, and because the config loader expands variables everywhere in the file, comments included, startup failed with `undefined environment variable(s): VAR`. The comment is now escaped. `docker/config.example.yaml` had the same comment (`${ENV_VAR}`), so `cerbix serve --config docker/config.example.yaml` failed the same way; it is fixed too.
- **The new-monitor form no longer resets a timeout or interval you typed.** The instance's monitor defaults arrive a moment after the form opens; when they arrived after you had typed, they replaced your values. They now fill only the fields you have not changed.
- **An SSO sign-in returns to the page that asked for it.** Opening a link while signed out and signing in with SSO landed on the dashboard; it now returns to the link, as the password sign-in already did.
- **Deleting an organization, a project, a monitor, a service or a user fails far less often while the system works in it.** A deletion could meet a concurrent write in the same organization or project and end in a database deadlock. One of the two then answered with an internal error. Three changes cover this:
  - **Writes made by people wait.** Their order of database locks is now the deletion's, so one simply waits for the other:
    - incident updates and postmortems, and an incident resolved automatically;
    - monitor, secret, service and component settings;
    - gate policies and overrides;
    - maintenance windows and repair ranges;
    - new members, tokens, webhooks and status pages;
    - deleting a status page or a component;
    - other writes that record an audit entry.
  - **The deletions and the frequent background writes run again.** Such a write is the scheduler's bookkeeping, the daily rollup, an agent's backfill, or recording a check result or a push heartbeat. On a deadlock, it and the deletion are now run again, up to three times, instead of failing.
  - **Applying a Monitoring-as-Code bundle that declares services no longer collides with check results.** On any installation, such an apply could deadlock with a result of one of the service's monitors, and then either the apply failed or the result was lost. The apply, deleting a monitor that services use, and deleting a service now take their monitors first.
  - **What remains.** A check result is lost only if it is chosen as the deadlock victim three times in a row. A push heartbeat lost this way is still answered with success, so the monitor may later be marked down although the ping arrived.

  Phone channels already had this fix earlier in this release.
- **An alert with a very long name is delivered, once.** A monitor, service or project name of a few thousand characters made every Telegram send of its alerts fail, and because the alert is retried as a whole, every other chat, mail and webhook channel of that monitor received it again on each of up to 10 attempts. A phone channel's fallback to Telegram failed the same way. Now (D-0287):
  - **Names in alert texts are one line and at most 120 characters.** In every Telegram, Slack, webhook and mail text — monitor transitions, burn alerts, service alerts, escalation steps, SLA reports, subscriber mail (an incident's title at most 200), the subscription confirmation and the phone quota warning — a line break or tab in a name becomes a space, invisible format characters are dropped (an emoji sequence stays whole), a longer name ends in `…`, and a name of only white space reads `?`. A name within the limits without such characters reads exactly as before. The pages and the API still show the stored name in full.
  - **Each finished text fits its channel.** A Telegram text is at most 4,096 UTF-16 units, a Slack text and a webhook's `text` at most 4,000 characters, cut at the end with `…`, never inside a character; a mail subject stays at most 200 characters. A phone fallback message is bounded as one text: its reason lines stay whole and the cut takes the end of the alert's text.
  - **A call always fits.** The monitor's or service's name and the project's are each said with at most 60 characters, each sentence with at most 250, and when the call would pass the provider's 4,000 characters the facts are said once instead of twice; only if even that does not fit (a public address of thousands of characters) is "Press 1…" left out, and the call still says the alert. A person's name in an "already acknowledged" reply is at most 60 characters, by SMS (still GSM-7, ending in `...`) and spoken. A name between 61 and 120 characters was said or sent whole before. An SMS reply to `ACK` or `SNOOZE` names the monitor or service with at most 60 characters too when it names it by its current name, and so does each entry of the list of open codes; a reply is never longer than one message (1,600 characters) and is charged as what is sent. Before, a reply could carry a name of any length and cost hundreds of segments.
- **Switching organizations in Settings no longer shows the previous organization's data.**
  - **Late answers.** A slow answer for the organization you had just left could land on the new one: its members, audit notes, API tokens and webhooks, a refusal, or a "loading" state that ended too early.
  - **Open forms.** An open invite form, token form, gate-policy editor or deletion dialog stayed open with the previous organization's values. Save in the gate-policy editor would have sent the old project's policy to the new one.
  - **Now.** Everything held for the previous organization is cleared at the switch, and its late answers are ignored.
  - **No project.** The release gate policy and phone settings tabs no longer send requests or offer Configure when the organization has no project selected; they say so instead.
  - **Deletion dialogs** keep showing the organization or project they were opened for, and keep their error visible.
  - **One case to know.** If you create a token or webhook and switch away before the answer arrives, it is still created in the organization you left, and its one-time secret is not shown. A notice names that organization: revoke the token or webhook there and create it again.
- **Switching organizations or projects no longer shows the previous one's data on any page.** Settings had this fix already; now Services, Status pages, Monitors, Incidents, Escalation, the monitor, service, incident and change pages, the new-monitor and new-incident forms and the dashboard have it too.
  - **Late answers.** A slow answer for the organization or project you had just left is ignored. Before, it could replace the new one's list, show its error there, or end its "loading" state too early.
  - **The Services badge in the sidebar.** A late answer could record the previous project's number of services under the new project, and the "new" badge then stayed wrong until the page was reloaded.
  - **Open forms and dialogs** of the previous organization or project are closed at the switch, and its messages are cleared. The monitor list's tag and source filters are cleared too.
  - **Changes in flight.** A create, edit or delete started before the switch still completes where it was started, but no longer opens its result, shows its error or reloads a list on the new screen. A multi-region monitor set is finished in the project it was started in, instead of its remaining monitors being created in the new one.
  - **Creating an organization or project, then switching** before the answer: the new one is listed but no longer moves you away from where you went.
  - **No project.** In an organization with no project selected, no page offers to create a service, monitor, incident, escalation policy or schedule any more; before, an organization admin or editor was offered them and the request failed. The service and declaration pages say "No project is selected."; the escalation page shows its lists empty. A status page and a manual component can still be created; a monitor or service component cannot.
  - **Loading.** A failed load of the escalation page or of a monitor's page no longer leaves "Loading…" for ever, and both say the load failed. A monitor's page whose monitor, SLA or recent checks could not be read shows that error instead of empty charts and "No checks recorded yet.".
  - **Dialogs.** The create dialog for an organization or project, closed while it was saving and opened again, no longer shows the earlier attempt's answer.
- **A retried alert goes only to those it has not reached.** When one target of an alert failed, the outbox retried the whole event, up to 10 times over about three hours, and every retry was sent again to every target, also to those that had accepted it: one expired Slack token made the same DOWN arrive in Telegram and by mail up to ten times; one incident webhook answering 500 made the other webhooks receive every incident event, and every subscriber of the status page be mailed, up to ten times; an unreachable phone provider made the text channels of the alert receive it again on every retry. Now (FR-045, D-0289):
  - **A notification channel, an incident webhook or a status-page subscriber that accepted an event is not sent it again** when the event is retried for another target. The failing target is still tried at every attempt and receives the event once when it starts accepting. A mail channel is one target for its whole recipient list.
  - **A replayed dead event goes only to the targets it has not reached**, so fixing a channel and replaying sends the alert to that channel alone. A dead event from before the upgrade goes to everyone once more.
  - **The dead-letter list says how many targets each event reached:** `GET /api/v1/admin/outbox/dead` carries `delivered_targets` on every event. It does not count phone deliveries.
  - **A failed subscriber mail** still does not fail the event and is still not retried on its own account; it is tried once more when the event is retried for a webhook, and nobody else is mailed again. Two spellings of one address remain two subscribers, as before.
  - **What is unchanged.** An alert whose every target accepts at the first attempt is sent exactly as before. The event still succeeds or fails as a whole, with the same 10 attempts and backoff, and the phone half keeps its own records. Delivery stays at-least-once: a target can still receive an event twice if the process stops, or the database refuses the record, between the target's acceptance and its record, if a worker that lost its lease is still sending, if the receiver's answer was lost, or across an upgrade (runbook, "Outbox: one delivery per target").
  - **Metrics:** `cerbix_outbox_target_deliveries_total{kind,result}` and `cerbix_outbox_delivery_record_errors_total{op}`.
- **A webhook that does not answer no longer silences the other targets of an incident, and one replay releases the incident's dead events.** An incident's events were kept in order by not sending an event while an earlier event of the incident was unfinished, to anybody: one incident webhook answering 500 kept every other webhook and every status-page subscriber from the incident's next event for the ten attempts (about 85 minutes), and then, with the opening dead, until an operator replayed it, to the broken webhook, which failed again. Now (FR-048, D-0293), the order is kept for each receiver:
  - **An event goes to a webhook or subscriber as soon as it has accepted every earlier unfinished event of the incident;** a target that has not is held, alone, and receives the events in order once it accepts the opening. A target that accepted an earlier event waits for that event's attempt, not for its backoff.
  - **A held event spends no attempt.** It stays pending and is tried again after each attempt of the event that holds it, never sooner than five seconds; if the event that holds it is dead and nothing else holds it, it is parked as dead at once, with `last_error` `held: targets waiting: <N>; dead event holding them: <id> (seq <S>) - replay it`.
  - **One replay releases the incident's chain.** Replaying a dead incident event (or Replay all) sets pending every dead event of that incident, in order; each goes only to the targets that have not accepted it. The admin page reads its list again after a replay and says the events were "parked as dead" instead of that they exhausted their retries. The audit row of a replay says how many events it released: `event <id>`, or `event <id> (+N of its incident)`.
  - **The dead-letter page says what failed.** It said "You need global-admin rights" for any failed read and emptied the list; now only a 401 or 403 says that, any other failed read says "Could not load the dead-letter queue." and keeps the rows on screen, and a failed replay or Replay all says so instead of nothing, also when a re-read started before it answers after it. Two quick replays no longer let the older read replace the newer one.
  - **A replay is bounded in time.** A replay or Replay all that cannot take its lock (or a row's) within 5 seconds, or whose statement runs past 15 seconds, answers 503 `the replay timed out; nothing was replayed`, changes no event and writes no audit row; the page says the replay failed. A replay whose request is gone changes nothing either.
  - **A later event stays parked after the broken webhook is deleted** as long as some target never accepted the dead event (a webhook added since, a subscriber whose mail for it failed); the replay ends it. An event that is not held by anyone, and every other topic, is delivered exactly as before.
  - **A subscriber list that cannot be read** now fails the attempt for an event with an earlier unfinished event addressed to subscribers, instead of marking it delivered and losing it for them.
  - **Metrics and logs:** `cerbix_outbox_target_deliveries_total{result="held"}`; `outbox_delivery_held` (debug), `outbox_event_held` (info), and `outbox_dead` with the sentence above. No migration.
- **The remaining typed fields have a length, and no value ends in a 500.** A slug, an Alertmanager alert name, a first sign-in's subject or an agent's id of a few thousand characters made the server answer 500 — an Alertmanager batch then failed on every retry — and a postmortem, a maintenance reason, a component's description or the branding texts were served on the public page at any length. Now (FR-046, D-0290):
  - **Limits, refused with 400 `<field> must be at most <N> characters` (or `<N> bytes` for the SSO issuer):** organization, project and status page slugs 63; a postmortem 100000; a maintenance reason, a component's description and a service's description 500; a component's group, an API or agent token's name 120; branding product name 60, footer and announcement 500, support and logo URL 2000 (a `data:` logo 100000); the SSO button label 60 and issuer 1024 bytes; the mail and telephony public base URLs and an organization webhook's URL 2000; an agent's id 300 (sent by the agent with each heartbeat).
  - **The web forms say so before sending**, naming the field by the label they show it under — `Product name must be at most 60 characters`, `Announcement text must be at most 500 characters` — with the server's number and unit. A setting the server trims (the support URL, the public base URLs, the SSO button label and issuer) is counted without its surrounding spaces, as the server counts it.
  - **A new agent token's region** must be 1 to 40 lower-case letters, digits or hyphens; existing tokens are not affected.
  - **Values already stored are kept** and stay editable: a form or request that sends an old long value back unchanged is accepted; only changing it must bring it within the limit.
  - **A check message** over 2,000 characters is stored cut, and an automatic incident opened from it carries the cut text.
  - **An Alertmanager key** (`fingerprint`, else `alertname`) over 200 characters, or beginning with `sha256:`, is stored as `sha256:` and its SHA-256; two alerts that differ anywhere remain two incidents, and an incident opened before the upgrade under a long key is still found and resolved.
  - **A first sign-in whose OIDC subject is over 255 bytes** is refused with 401 instead of failing with 500; a user who signs in today still does, whatever the subject's length.
  - **Any other value too long for its database index** answers `400 a value is too long` instead of 500, and is logged as `api_value_too_long`.
  - **More is accepted in two places:** the product name and a bundle's service description are counted in characters, not bytes.
  - **The gate override reason** is counted in characters as the server counts it; one with emoji is no longer stopped at half its length.

- **A notification channel's settings have a length, and a sign-in under a very long issuer no longer ends in a 500.** A webhook or Slack channel accepted a URL of 100,000 characters and then failed every alert sent through it; the mail channel accepted any text as its port, a recipient list of any length and any other key. With an OIDC issuer of a few thousand bytes from the YAML or an old settings row, the first sign-in of any user answered 500. Now (FR-047, D-0291):
  - **Limits, refused with 400 `config.<key> must be at most <N> characters`:** a webhook's and a Slack channel's URL 2000; a Telegram bot token 200 and chat id 100; an email channel's recipients 15000 (and at most 50 addresses — `config.to must name at most 50 addresses`), sender 320, SMTP host 253, SMTP user name 255, SMTP password 1024. The SMTP port is empty or a whole number from 1 to 65535 without a leading zero (`config.smtp_port must be a number from 1 to 65535`). A key the channel's type does not have is refused (`config holds a key that a webhook channel does not have`). No answer or log line repeats a value of `config`.
  - **Stored channels are kept** and stay editable: an edit that does not change a field, or sends a secret blank, keeps what is stored; only a changed value must meet the rule. A stored URL too long to deliver still fails until the channel is edited.
  - **The channel form says so before sending**, naming the field by its label (`Slack webhook URL must be at most 2000 characters`, `SMTP port must be a number from 1 to 65535`), and sends a field nobody touched exactly as it was loaded, with a hint under it when the stored value breaks its rule.
  - **A sign-in whose identity does not fit its database index** — the issuer and subject together — answers `401 invalid id token` (browser) or 401 (client-credentials token, counted as `cerbix_oidc_bearer_refused_total{reason="identity_too_long"}`) and writes nothing, logged with `reason=identity_too_long` and no subject. Activating SSO with an issuer over 1024 bytes logs the warning `oidc_issuer_too_long`; nothing refuses the start.

- **A push whose result could not be stored no longer answers 200.** When the database failed the write, or the write lost a deadlock on every one of its three runs, the push endpoint still answered `200 {"ok":true}`; the ping was lost, and the dead-man's switch could later mark the monitor DOWN. It now answers `503 {"error":"could not record the result"}`, so the sender knows to push again (D-0292).
- **Creating a status page during a database failure answers 500, not 400.** Every store error used to answer `400 could not create status page`, which told the caller to fix a request that was fine. A slug already taken, an unknown or malformed project id, and an over-long value still answer that same 400 (D-0292).
- **A refused bearer token no longer writes a subject or client of any size to the log.** `oidc_bearer_refused` logs both cut to 255 bytes, never inside a character, with `sub_bytes` or `client_bytes` giving the full length when it cut (D-0292).
- **A password reset, or new two-factor recovery codes, while an administrator deletes that same user** no longer fails with an internal error; it now waits for the deletion and answers as for a deleted user (D-0292).
- **Incidents: a status change that cannot reach the server says so.** Set status or Resolve on the Incidents page showed nothing when the request itself failed (a network error); it now shows "Could not change the status." under the status row, or, when the change was made but the list could not be re-read, says that (D-0292).
- **Settings: the notification channel form cannot be re-opened while it saves.** Cancel and each channel's Edit could be clicked during a save, and the first save's answer then closed or overwrote the form just opened; they are disabled until the save answers (D-0292).
- **Settings: "Add channel" and a phone channel's "Verify" are disabled while a channel saves**, like Cancel and Edit, so a save's answer can no longer close or overwrite a form opened meanwhile (D-0292).
- **The incident pages say when an action or a read fails.**
  - On an incident's page, Acknowledge, Post update, Resolve and Publish postmortem now show "Could not …" next to the control when the request itself fails, instead of doing nothing. Acknowledge also shows the server's refusal.
  - On the Incidents page, a timeline that cannot be loaded after a click on an incident says so in the Timeline. A status change the server refuses shows the server's reason.
  - A message for an organization or project you have switched away from is dropped (D-0292).
- **The incident pages show a read the server refused as an error, not as empty data (D-0294).** A refused incident list, timeline, postmortem or affected monitor used to read as "no incidents", "No updates yet.", "No postmortem yet" or no monitor; a refused postmortem read even offered the editor of a new postmortem, whose Publish would replace the one that could not be read. The page's existing error line now says what could not be loaded. A failed postmortem save says "Could not save the postmortem." under "Save postmortem" and "Could not publish the postmortem." under "Publish postmortem".
- **An incident's page no longer blanks out after a posted update (D-0294).** Posting an update re-read the whole page from empty: the header and timeline disappeared for a moment, an open postmortem editor closed and lost its draft, and a failed re-read left only an error. The page is now refreshed in place; a failed refresh keeps it and says "The update was posted, but the incident could not be reloaded."
- **Settings: the channel form is locked while any channel saves (D-0294).** While a channel is being created or saved, its Type, Name and fields are disabled, so the type can no longer be switched under a save. While a phone (SMS or Voice call) channel saves, Add channel, every Edit and Verify and the form's Cancel are disabled too. A refusal is no longer shown above the fields of a type picked afterwards.

- **Status pages: a server failure answers 500, and a page deleted meanwhile answers 404 (D-0294).** Editing a status page component answered `400` with the database's own error text when the database failed; it now answers `500 {"error":"internal error"}`, and a value the request got wrong still answers the same 400 as before. Editing, deleting or converting a component, and editing or deleting a page, answered 500 when the page or component was deleted at the same moment; they now answer `404 {"error":"not found"}`. Subscribing to a status page answered `400 could not subscribe` for every database error; it now answers 500, or 404 when the page was deleted meanwhile.
- **Settings: a channel action that cannot reach the server says so, and the channel rows wait for a save (D-0294).** Creating or saving a text channel when the request itself failed showed nothing; the form now says "Could not create the channel." or "Could not save the channel.". A channel's Delete and its on/off switch say under their row when they fail, a switch the server refuses now shows the server's reason instead of nothing, and both are disabled while a channel is being saved or while that row's own action is in flight.
- **Incident pages: a read that fails on the way no longer hides the incident (D-0294).** When the timeline or the postmortem could not be fetched (a network error), the incident's page showed only "Could not load the incident."; the incident now stays and the failed part says so, as it already did for a server refusal. On the Incidents page a failed postmortem read is named as such, and the affected monitor is still read. A reader who cannot write no longer sees "A postmortem can be published once the incident is resolved." on a resolved incident ("No postmortem yet."), and the Incidents page no longer says "No postmortem yet" or offers "Write postmortem" before, or without, having read the postmortem.
- **The audit log names every action (D-0294).** The organization's and the instance's audit logs showed most entries by their internal name (`project.delete`, `webhook.toggle`, `monitor.update`, …); every action the server records now has a readable label, and every deletion or revocation is marked as destructive. The organization log's subtitle now says it lists every recorded change.
- **A request with a malformed id or a NUL character answers 400, not 500 (D-0295).** An id in the path or the body that is not a UUID (`/status-pages/not-a-uuid`), a text value with a NUL character or bytes that are not UTF-8, a status-page component position outside the 32-bit range, a conversion's `service_id` or `monitor_id` that is not a UUID, or an on-call participant that is not a channel id answered `500 internal error` on almost every route. They now answer `400` with a sentence naming the cause, and no answer carries a database error's text: editing a component no longer answers with the statement's internals.
- **A status page or component deleted during a component conversion answers 404 (D-0295),** not 500; a component deleted from a page that stays answers 404 too, where a confirm said "stale" (409) and a preview showed a plan for it. A monitor or service deleted while a conversion is confirmed answers the existing 400 for a target that is gone.
- **Converting a composite monitor whose stored children are damaged answers 500 (D-0295),** not "400 an id in the request is not a UUID": the request was fine. The log names the monitor and never the stored value.
- **Settings: a list or a settings group that cannot be read says so (D-0295).** When the notification channels, API tokens, webhooks, SSO, login policy, branding, alerting, monitor defaults, email, users, agent tokens, members, project members, secrets or either audit log could not be read, the tab showed "No … yet." or a form of defaults that a save would have written over the stored settings, or said you lacked rights. It now says "Could not load …" in the tab's error line, also when the server answers success without a body; only a real 403 still talks about rights. Revoking an API token, deleting or pausing a webhook, and starting, confirming or turning off two-factor now say when they fail, in the tab's existing error line; a revoke or delete the server refused no longer removes the row, a refused turn-off no longer shows two-factor as off, and a refused pause stays said after the list is read again. The members panel's audit log no longer lets an older "Show more" read overwrite a newer one.
- **Phone channel: the code field is locked while a code is sent or checked (D-0295).**
- **Incidents: the affected monitor is read together with the timeline and the postmortem (D-0295),** so the panel of a monitor incident loads in one round trip instead of two.
- **A slow database no longer takes the scheduler's leadership away (D-0296).** When the database was slow enough that a service slice ran out of its time budget, the leader lost the connection that held its lock: for about 10 s no node scheduled checks, advanced escalations or sent reminders, the deposed node kept dispatching for up to 5 s, and each refusal was logged as an error. The lock and the work now use separate connections, so a slice out of budget costs only that slice, logged at WARN and counted as `budget`; a leader that has been replaced stops in the same tick it learns it; a leader whose host vanished loses its lock within about 11 s on a Linux database server reached without a proxy, where the operating system's default could keep it for hours. Monitoring-as-Code file providers get the same fence.
- **A conversion preview no longer shows a component deleted meanwhile (D-0297).** A preview answers 404 when the component, or its page, was deleted after its plan was made, and 409 `page_configuration_stale` when a monitor the component keeps for a revert was deleted while it was previewed: preview again. A confirm that loses a deadlock to a monitor deletion now runs again instead of answering 500.
- **Many monitors of one name always get a slug (D-0297).** A project's 52nd monitor of one name ended in a 500 (`could not derive a free slug`); past the counter's 50 the slug now ends in the new monitor's id.
- **A malformed child of a composite no longer fails its check with database text (D-0297).** A stored child that is not a well-formed id counts as a missing child; when the children's statuses cannot be read the check is down with `composite evaluation failed: the child monitors' statuses could not be read`, and `composite_child_statuses_unreadable` is logged at WARN.
- **An on-call schedule whose participant is not a channel id is refused with 400** by the store too, not only by the API's own check (D-0297).
- **Revoking an agent token twice writes one audit row (D-0297).** A repeated revoke still answers 204 and changes nothing.
- **A stopping scheduler no longer logs failures (D-0297).** When the leader stopped — a shutdown or a deploy — every step its stop interrupted logged a `*_failed` line, counted an error, could report a canary shortage, and the leadership check logged a false `scheduler_leadership_lost` with `reason=check_failed`. A stop now logs and counts none of them; a step that runs out of its own time limit is still a failure, and `deadman_result_failed` is now logged when its 30 s limit expires, where it used to be silent.
- **`outbox_delivered` names the attempt that delivered the event (D-0297).** It said one more: an event delivered at its first try was logged as attempt 2.
- **Settings: a save that fails says so (D-0297).** Saving SSO, branding, alerting, monitor defaults, the login policy or mail, and adding a token or a webhook, report a failed request, a refusal and an answer without the data it needs in the existing line, instead of doing nothing or treating it as saved; a failed SSO save keeps the form open. Changing a member's role or removing a member, in the organization's and the project's lists, says when it failed, and a refusal no longer removes the row.
- **Release gate policy: a policy that could not be read is not shown as "no project policy" (D-0297),** and Configure stays disabled until it is read.
- **A server that does not answer no longer signs you out (D-0297).** Only a 401 ends the session in the web app. Another failed read of your session keeps you where you are and is retried; on a first load during an outage a page waits for the server instead of sending you to the sign-in page.
- **Sign-in and service pages name the real problem (D-0297).** The sign-in page says "Invalid email or password." only for wrong credentials; a lock-out or another refusal shows the server's reason or "Could not sign in." A service's pages say "This service does not exist, or you cannot see it." only for a 404 or 403, and "Could not load the service." otherwise.
- **The audit logs no longer list two actions nothing performs (D-0297):** the labels for `provider.reload` and `provider.disable` are gone.
- **A page whose session cannot be read says the server is unavailable (D-0297).** When the server does not answer the first read of your session, a protected page shows a card — "The server is unavailable", "Your session could not be read. This page keeps trying and opens as soon as the server answers." — with a **Retry now** button, instead of a blank page. The page still keeps trying by itself and opens when the server answers; only a 401 sends you to the sign-in page.
- **The Dashboard and the service pages no longer show a failed read as empty (D-0297).** A refused or failed read of the monitors, the SLA or the availability shows "Dashboard data unavailable" with the reason, not "No monitors in this project yet."; a service's page and its declaration say "Could not load the project's monitors." instead of calling every member gone or the project empty. A monitor's or a project's availability with no days answers `[]`, as documented, where it answered `null`.
- **Password reset pages name the real problem (D-0297).** Asking for a reset link too often shows the server's "too many requests, try again later"; a server failure is "Could not send the reset link. Try again." or "Could not set the new password. Try again."; "This reset link is invalid or has expired." appears only when it is.
- **A status-page conversion preview of a page changed meanwhile says so (D-0297)** — "This page changed while you were looking at the preview. Preview again to see the current state." — as the confirmation already did, instead of the raw `page_configuration_stale` text.
- **Deleting a monitor that a file-managed service declares answers 409, not 500 (D-0297).** Retiring, reactivating or converting a file-managed monitor answers `managed_by_file` with the monitor's provenance, as its other routes do.
- **Two monitors of one name created at the same moment both succeed (D-0297),** each with its own slug; one of them used to fail with 500.
- **A maintenance preview that runs out of time answers 503 (D-0297),** `the preview timed out; try again`, not 500; nothing was changed and it can be sent again.
- **A service slice cut off by its own time limit on a slow database is counted as `budget` (D-0297),** at WARN `service_slice_budget`, also when the limit fell during a write; it was an ERROR `service_slice_failed` and could fail a repair range.
- **A stop of the scheduler no longer loses a phone-quota warning (D-0297).** A warning nobody had received is given back and sent by the next leader; one that had reached some of its recipients is finished by the stopping leader, so nobody receives it twice; the remaining recipients are mailed at once, so the stop waits at most 15 s for them.
- **A stop no longer loses an automatic incident (D-0297, migration 00127).** A monitor that went down, or came back up, just before a process stopped gets its automatic incident opened, or resolved, by the scheduler's leader within about two and a half minutes.
- **The quota warning log lines no longer carry two `level` keys (D-0297);** the threshold is `threshold_percent`.
- **A stored on-call schedule whose current value is not a channel id** is logged with the schedule's id only, no longer with the stored value (D-0297).
- **An automatic incident is never opened or resolved against what happened since (D-0297).** A late or repaired incident action — after a stop, a slow database or a failed attempt — used to act on what it had read earlier: it could open an incident for a monitor that was already up again, resolve the incident of a new outage, or open a second incident after a person had resolved the first. Each action is now judged against the monitor's current state in the same transaction that writes it, and does nothing when the monitor has moved on.
- **A canary shortage opens its incident at once (D-0297).** A monitor that a canary shortage turns down gets its automatic incident right away, reading `Automatically opened: dispatch: <reason>`, instead of the standard text two minutes later.
- **A person resolving an automatic incident while the monitor recovers no longer causes an ERROR (D-0297)** (`auto_incident_resolve_failed`); and incidents that cannot be opened no longer hold up the ones behind them: each is tried once per pass and again two minutes later.
- **A refused edit of a file-managed monitor changes nothing (D-0297).** An edit that sent `depends_on` replaced the monitor's dependencies before it was refused with 409; now nothing changes.
- **Deleting a monitor that a file-managed service declares names that service's file (D-0297),** so you know which bundle to edit: "A service from the file provider “P” (path) declares this monitor. Remove it from that service's file first."
- **A mail the server accepted is never sent twice (D-0297).** When the mail server accepted a message and then did not answer the closing QUIT, cerbix took the send as failed: an email channel's alert or a status-page mail was sent again, and a stopping scheduler gave a phone-quota warning back to be sent again. Such a mail now counts as sent. A send whose answer never came after the whole message was written may have been delivered and is not repeated either. A cancelled send (a shutdown) ends at once instead of waiting for its time limit.
- **Phone-quota warnings reach every recipient and no longer hold up the scheduler (D-0297).** The warnings mail in a loop of their own: a slow or hanging mail server delays only the next warning, not monitor dispatch, escalations or the other steps of the scheduler; and the third recipient of a warning on a slow server is no longer cut off by the pass's time limit.
- **A maintenance preview or a release-gate decision whose start ran out of time answers 503, not 500 (D-0297).**
- **Creating a monitor never ends in 500 because of its slug (D-0297).** A create that kept losing the race for a derived slug to monitors created and deleted at the same moment failed with `every derived slug tried was taken meanwhile`; its last attempt now takes the slug with its own id.
- **A Monitoring-as-Code bundle whose slug a monitor of the project already holds is refused by name (D-0297).** The bundle is `rejected` and its `last_error` reads `slug_taken [<uid>]: the slug "<s>" is held by another monitor of the project`; it used to be `apply_error`. The other projects apply as before. Like every other refusal of a scan, it holds the provider's last-success time back until the conflict is resolved: change the bundle monitor's `slug`, or delete the monitor that holds it and recreate it after the next scan (`docs/runbook.md`).
- **An agent's malformed acknowledgement no longer publishes its results twice (D-0297).** A result batch whose `ack` was not an id was refused after its results were published, and the agent's retry published them again; ids are now checked before anything is published.
- **The web app tells a refusal from a success (D-0297).** A refusal without a body — an empty 502 or 503 from a proxy — read as success in many places: "Password changed.", a channel, service, page, component, subscriber, window or project removed from the screen, a form closed as saved. Every action now says when it failed. A refused or failed read is said too, never shown as an empty list ("No policies yet.", "No status pages yet.", "No monitors yet."), as "not found" or as the browser's "Failed to fetch": the escalation, status-page, SLA, monitor, service, incident and dashboard pages, the new-monitor and new-incident forms and the public status page each say what could not be loaded.
- **The "server unavailable" card no longer sticks (D-0297).** Going from a protected page whose session could not be read to a public status page now shows the public page; a card no longer stays up after the session was read or when a page failed to load, and "Retry now" always retries. A session answer without a person is a failed read, not a sign-out.
- **Editing a monitor's dependencies while a parent is deleted answers 400, not 500 (D-0297).** A `PATCH` with `depends_on` that raced the deletion of one of its parents could end in a deadlock or a foreign-key error answered 500; it now answers `dependencies must be other monitors of the same project`, and nothing changes. A `PATCH` with `depends_on` no longer ends in 500 when it meets a rotation or rename of a secret its monitors use, or the conversion of a composite to a service; nor does deleting a monitor that meets such a rotation or rename, or a file provider's apply that meets a rotation: every change that touches several monitors takes them in one order.
- **Creating a monitor with notification channels is one step (D-0297).** The web app sends the chosen channels in the create request; the monitor, its dependencies and its channel links are saved together, and a create that is refused saves nothing — no monitor, no link and no audit record (before, a refused create could leave a `monitor.create` and a `monitor.delete` row). A multi-region set is created by the server in one request and one transaction, whole or not at all: when any of its monitors is refused nothing is saved, the form says which one (`eu: …` for a member, `Quorum composite: …`) and keeps its values, and Create can simply be pressed again. A create answered without the new monitor's id now says `Could not create the monitor.` instead of opening an empty page.
- **A check result whose message holds a NUL character is kept (D-0297),** whichever way it arrives — from an agent, a worker or the server's own prober. It was lost (an agent's after a 200); the character, and any bytes that are not UTF-8, are now replaced by U+FFFD. A result whose canary run key holds one is dropped alone, logged as `agent_result_dropped` (an agent's) or `result_dropped` (any other), and the rest is taken. An agent's backfill takes each result the same way: one bad message no longer refuses the whole batch, and an agent no longer re-sends a batch the server refused (400) for ever — it drops it with one ERROR `agent_backfill_refused`.
- **A probe error with a reason cerbix does not know is recorded as `unknown` (D-0297).** It was lost with an ERROR `record_probe_error_failed`; the monitor page now shows `unknown`, and the reason that was sent is logged once (WARN `probe_error_reason_unknown`).
- **Signing in or asking for a reset link with a NUL character in the email answers 400 (D-0297),** before the account is looked up; it was a 500, or a 200 that sent nothing, each with an ERROR line in the log.
- **An Alertmanager batch with a NUL character anywhere is refused whole (D-0297).** It used to open the incidents of the alerts before the bad one, or of all of them.
- **An id in upper case names the same entity (D-0297).** An on-call participant or an escalation target spelled in upper case was refused as no channel of the project; one service member spelled in two cases answered 500; an organization admin naming the organization in upper case got 404. Ids are now taken in either case and answered and stored in lower case. An empty id where one is needed answers 400 before anything is written (an agent's result without its monitor was published and lost).
- **A composite monitor's children are checked as ids (D-0297).** A malformed or empty child answers `an id in the request is not a UUID` before anything else; the list is stored as ids in lower case.
- **A composite monitor counts each child once (D-0297).** A child named twice, or in two cases, was two votes of a quorum and made convert-to-service refuse the composite; it is now one child, kept where it is first named, and a quorum above the number of different children is refused. Composites stored before the upgrade are rewritten by migration 00128 (see Read before upgrading).
- **Creating a monitor whose project or organization is deleted at the same moment answers 404, not 500 (D-0297),** in a single create and in a multi-region set.
- **A check result is judged against the maintenance window as it stands once the monitor is free (D-0297).** A result that waited for another write to the same monitor was judged against the window as it was when the result began: a window ended meanwhile still silenced the flip, and one begun meanwhile did not yet.
- **An escalation page goes to whoever is on call when the incident started (D-0297).** For an incident that opened while an escalation pass was starting, or whose start is ahead of the pass's clock, the first step paged the regular rotation instead of an override that had already begun, and a snooze over by then could hold a due repeat back one pass.
- **Signing in with a malformed return address or sign-in state no longer answers 500 (D-0297).** `/auth/login` with a `redirect` that is not valid text goes to `/`, as one with a control character; `/auth/callback` answers 400 for a `state`, `code` or `error` holding a NUL or bytes that are not UTF-8, before the pending sign-in is used, and logs no ERROR.
- **An empty optional id is the field left out (D-0297).** `decision_id: ""` on a change record, `fallback_channel_id: ""` or `recipient_user_id: ""` on a notification channel, and `?service_id=` on the gate decisions were refused; they now mean the field was not sent.
- **The search and the admin users list refuse a query with a NUL character (D-0297),** with 400, instead of passing it to the database.
- **Time labels render faster in the web app (D-0297).** A label built its date formatter anew each time; the incident page's snooze strip, which ticks every second, and long delivery lists spent most of their time doing so.
- **Five more empty lists are `[]`, not `null` (D-0297):** `GET /api/v1/organizations`, `GET /api/v1/admin/users`, an incident's `/updates`, a status page's incident `updates`, and a conversion preview's `notes`.
- **A cancelled mail send over implicit TLS (port 465) ends at once (D-0297)**; it could wait 5 s for the TLS close. A message whose write failed is cut without its end.
- **The first escalation step of an outage is no longer 15 s late (D-0297).** A step due at once fires in the first escalation pass that sees its incident, also an incident opened while the pass was starting or one whose start is ahead of the pass's clock; it used to wait for the next pass. For a monitor with an escalation policy that step is the first page.
- **The incident repair no longer reports work it did not do (D-0297).** It published a status event and counted a repair when the incident was already open or already resolved; and a monitor deleted before its incident work no longer logs `transition_get_monitor_failed` at ERROR.
- **The web app never shows the browser's error text (D-0297).** A request that got no answer reads "Could not reach the server." on the release-gate and change pages, as everywhere; a failed read of your organizations or projects says so in the app's words on every page, never as an empty page, and Retry in the workspace switcher reads them again. An answer without a body is a failed read on the incidents list, the search, the release-gate card, the change lists and an incident's timeline; creating a status page, adding a component or saving a page says when the request failed.
- **Your session is never replaced by an older or invalid answer (D-0297).** A session answer whose person has no id is a failed read, and only the newest read of the session is applied.
- **`managed_by_file` omits an empty `path` (D-0297),** as a monitor's own provenance does.
- **The SSO settings show "Loading…" while they are read again** instead of a form of defaults; a failed status-page conversion preview or confirmation says so (D-0297).
- **An agent whose monitor moved to another region flushes its backfill (D-0297).** A backfill that held a result of a monitor moved to another region was refused whole with 403, and the agent sent it again at every flush until its buffer overflowed, so none of its other results reached the server. That result is now skipped alone, and the rest is stored. The agent also drops a backfill the server refused for its content (404, 409, 413, 422 and other 4xx but 401, 403, 408 and 429) instead of sending it for ever.
- **The scheduler's passes no longer deadlock with the changes they meet (D-0297).** The renotify reminders, the escalation pass, the live evaluation of services, an incident's correlation and the burn-rate evaluation take their rows in one order, so a secret's rotation or rename, a composite's conversion, an escalation or an evaluation running at the same moment no longer ends one of them in a deadlock; nor does deleting a monitor, a project or an organization while one of these passes runs.
- **A row deleted at the same moment no longer causes a 500 (D-0297).** Creating a status-page component whose monitor or service is being deleted answers 400 `binding not found`; naming a service as a monitor's successor while it is deleted answers 400; an SLA target, a change record or an incident of a monitor or service deleted meanwhile answers 404 or 400; a monitor create or edit on an escalation policy deleted meanwhile answers 400 naming the policy; a service declaration naming a monitor that is not the project's answers 400 `monitor_not_in_project`. A request whose own user is deleted while it runs answers 401, and that person's phone reply or keypress gets the "no longer allowed" answer.
- **Testing a monitor with a NUL character in its settings answers 400 (D-0297),** before the test is sent to a prober; it used to run the test (and could fail in a pull region's queue).
- **Deleting a service, or a paging-policy change that ends its paging, records who resolved its automatic incident (D-0297).** The incident's resolution is in the audit log as `incident.status` by that person, and the `service.deleted`, `service.declaration_put`, `maintenance.window_archived`, `service.maintenance_mutated` and `service.member_retired` rows name who acted; they named nobody.
- **A status page no longer hides an incident that was just resolved (D-0297).** When the server's clock was behind the database's, an incident resolved in that gap was on neither the page's lists nor its history until the clocks agreed; the page now reads the time from the database.
- **A release-gate decision always carries `evaluated_windows` (D-0297),** `[]` when no window was evaluated; it was left out of a one-window or `NOT_CONFIGURED` decision.

- **A request that loses a deadlock, or refers to a record deleted meanwhile, no longer answers 500 (D-0297).** On every route, the sign-in doors included, a request whose transaction PostgreSQL ended to break a deadlock answers `503 {"error":"the request conflicted with another one; try again"}` with `Retry-After: 1`, and a write whose record was deleted by another request meanwhile answers `409 {"error":"a record the request refers to was deleted meanwhile; try again"}`. Nothing of the request was kept, and it can be sent again.
- **A row deleted while a request acts on it answers 404, not 500 (D-0297).** Deleting an API token, an escalation policy, an on-call schedule or override, a webhook or a monitor, changing an escalation policy, an on-call schedule, a webhook or a channel's `enabled`, writing a postmortem, reading or setting a project's SLA report or SLA target, a project's test SMS and an Alertmanager batch answer `404 not found` when their row was deleted after the request was let in. `GET /api/v1/me`, `POST /api/v1/me/totp/enroll`, a session, an OIDC machine token and a local sign-in whose person was deleted meanwhile answer 401, and the session's cookie is cleared.
- **A maintenance window can no longer be created over a monitor deleted at the same moment (D-0297).** It was created, naming a monitor that no longer existed; it is now refused with `400 monitor does not belong to this project`, and a window, an API token or a webhook whose project is deleted meanwhile is refused (404, or 400 `project is not in this organization`) instead of a 500.
- **An audited action and its audit record are kept together or not at all (D-0297).** Every audited action of the API writes its record in its own transaction. A person deleted while their action runs gets `401 unauthorized` and the action does not happen; before, the action stood and its record was dropped.
- **Adding an organization member answers 500 for a server failure (D-0297),** where it answered `400 could not create membership` for any error; the 400 is kept for the request's own refusals (an unknown user, a grant already held, a role the scope does not allow).
- **A password reset for an account deleted meanwhile no longer logs an ERROR (D-0297);** the answer stays the designed 200.
- **Changes to services no longer deadlock with each other (D-0297).** Every change that locks several services — a dependency edit, a service's create, a file provider's apply, the alert evaluation, a secret's rotation, a monitor's edit or deletion, a check result, a suppression, and the deletion of an escalation policy, an on-call schedule, a project or an organization — takes them in one order. Creating a service in a project deleted at the same moment answers 404, and an agent's backfill skips the results of a monitor deleted meanwhile instead of failing the batch.
- **Two administrators deleting each other no longer deadlock (D-0297).** One deletion waits for the other; the second then finds its own account gone and answers `401 unauthorized`, changing nothing. Before, they first met in a database deadlock that PostgreSQL broke after about a second, and the retry ended the same way.
- **Deleting an escalation policy or an on-call schedule no longer deadlocks with a push result, a file provider's apply or a monitor's edit (D-0297).** A deletion takes the monitors and services that name the policy or schedule before the policy or schedule itself, and a monitor's edit takes its services before it sets a policy.
- **A sign-out that lost a deadlock no longer says you signed out (D-0297).** `POST /auth/logout` whose session could not be deleted because PostgreSQL ended the delete to break a deadlock answers `503` with `Retry-After: 1` and keeps the cookie, since the session is still valid; send it again. Any other failure still answers 200 and clears the cookie.
- **Convert-to-service names a quorum out of range in its own words (D-0297):** `a quorum composite's quorum must be between 1 and the number of children chosen as reliability inputs: quorum M is outside 1..n`; it spoke of regions the composite did not span.

### Known limitations

Found while this release was reviewed and not fixed in it; each is rare, none loses data, and a repeated request succeeds. They are planned for 0.4.1 (the "Closure" section of `docs/iterations/iter-0232.md` has the list).

- **Deleting an escalation policy, an on-call schedule or a person can answer `500 internal error`** when a row that refers to it stays locked by another request through five attempts (about 200 ms). Repeat the request.
- **While the database is unreachable,** a second-factor code is counted as a wrong code, and an agent's token is answered `401` instead of a server error.
- **A request racing the deletion of what it refers to can answer a neighbouring refusal code** — `404` where the general rule says `409` (a project secret, a project membership), or `400` where `404` is meant (a status page of an organization deleted meanwhile). The request is refused either way.
- **A service's epoch can be recorded a fraction of a second after the minute it takes effect at,** when a monitor's edit commits across a minute boundary.

### Upgrade notes

- **Request values answer 400 instead of 500 (D-0295).** About a thousand request shapes that answered `500 {"error":"internal error"}` now answer `400`: an id that is not a UUID gets `{"error":"an id in the request is not a UUID"}` and a NUL or non-UTF-8 text value `{"error":"a text value contains a NUL character or is not valid UTF-8"}`. Since D-0297 every malformed id is 400 with one sentence (below). Also: `POST /api/v1/public/push/{token}` with a NUL in `msg` answers 400 (was 503); a component conversion preview or confirm with a malformed `service_id` or `monitor_id` answers 400 even when the store used to ignore that field (was 200); `PATCH /api/v1/components/{componentID}`'s 400 bodies are neutral sentences instead of the database's text; an on-call schedule whose participant is not a channel id answers 400 (was 500). A client that retries on 5xx stops retrying these, which is the point. The changed answers are in `openapi.yaml`.
- **New audit rows, and a new form for `webhook.toggle` (D-0295).** `agenttoken.create`, `agenttoken.revoke`, `outbox.replay` and `outbox.replay_all` appear in the instance log, `webhook.create` and `webhook.delete` in the organization's. A tool that parses `webhook.toggle` targets as URLs must read `webhook <id> · <host>[ · project <id>] → enabled=<bool>`; migration 00126 rewrites the rows from before the upgrade into that form.
- **A configuration text with a NUL character or bytes that are not UTF-8 stops startup (D-0295).** Every text value of the configuration file is checked when it is loaded, and the error names the key (`mail.smtp_password must not contain a NUL character`), never the value. Such a value could only come from a YAML escape (`"\0"`) or a broken encoding; the four that reach the database (the SMTP password, the bootstrap admin email, the OIDC issuer and a machine client id) failed there instead of at startup.
- **Dev and geo stacks: RabbitMQ runs as uid 999 (D-0295).** `docker/docker-compose.yml` and `docker/docker-compose.geo.yml` start the broker as `999:999` with no added capabilities; an existing broker volume is already owned by 999 and needs nothing. `docker/docker-compose.prod.yml` is unchanged; `docs/runbook.md` says how to check a volume before making the same change there.
- **One rule for a malformed id on every route (D-0297).** An id that is not a UUID — in the path, a UUID query parameter or a UUID field of the body — answers `400 {"error":"an id in the request is not a UUID"}`, and one with a NUL character or bytes that are not UTF-8 the NUL sentence, on every route and whoever asks; a well-formed id that does not exist is the route's 404. What changes for a client:
  - `404` → `400`: `GET /api/v1/incidents/not-a-uuid` and the other `{incidentID}` routes; the notification-channel routes (`DELETE`/`PATCH /notification-channels/{channelID}`, its phone deliveries and verification); the project and organization membership routes; an organization admin's routes under a malformed `{orgID}`. `/api/v1/incidents/by-ref/{ref}` is unchanged.
  - `403` → `400`: a malformed id on an admin-only route (`/admin/users/{userID}`, `/agent-tokens/{tokenID}`, `DELETE /organizations/{orgID}`, the dead-outbox replay) asked by someone who is not a global admin — the id is checked before rights.
  - a route's own sentence → the one sentence: `serviceID must be a UUID` and the other service, gate and change routes, `depends_on entries must be UUIDs`, the gate decision list's `service_id`.
  - body ids that were accepted are refused: `POST /api/v1/projects/{projectID}/maintenance` with a malformed `preview_id` (was 201), `POST /api/v1/maintenance/{maintenanceID}/annul` (was 204 or 404), `POST /api/v1/monitors/{monitorID}/convert-to-service` with a malformed `sli[]` entry (was 200); vague 400s (`could not create membership`, `unknown user`, …) for a malformed body id now give the sentence.
  - a global admin's `POST /api/v1/organizations/{orgID}/projects`, `/tokens` or `/webhooks` under an organization that does not exist answers 404 (was 500).
  The provider callbacks under `/api/v1/telephony/` are not held to the rule. `openapi.yaml` states it once in its description.
- **Refusal bodies changed text (D-0297).** No 400, 409 or 422 body starts with `store: ` any more (`incident status cannot move backward: …`, `invalid conversion target for this component: …`); `page_configuration_stale: ` is kept. A client that matched the old text must match the sentence.
- **"Test connection" 502 bodies say why (D-0297).** `the test was not answered: …` (no worker or agent of the region took it), `credential test rejected: <reason>`, `probe_error: <reason>`, or `the test could not be dispatched to region "<region>"; the result is unknown` for a failure of the server, which is logged as `test_connection_failed` at WARN with the error.
- **The conversion preview documents 409 (D-0297).** `POST /api/v1/components/{componentID}/conversion/preview` can answer `409 page_configuration_stale`, as the confirmation already did.
- **One `agenttoken.revoke` row per token (D-0297).** A revoke of a token already revoked writes no audit row.
- **Log lines on a scheduler stop (D-0297).** A log alert on `*_failed` lines or on `scheduler_leadership_lost reason=check_failed` no longer fires at each deploy; `deadman_result_failed` can now appear when its own 30 s limit expires.
- **Dev and geo stacks: `make` refuses another worktree's stack (D-0297).** `make dev-build`, `dev-up`, `dev-ready`, `dev-test`, `dev-down`, `geo-build`, `geo-up-all`, `geo-test`, `geo-down` and the targets behind them stop with exit 2 when the Compose project has containers, running or stopped, from another working directory, and name it. Run the `down` target in that worktree first, or remove the containers if its directory is gone. `make fmt-check` runs `gofmt` over the tracked `.go` files only.
- **`managed_by_file` everywhere (D-0297).** `POST /api/v1/monitors/{monitorID}/retire`, `/reactivate` and `/convert-to-service` of a file-managed monitor answer `409 {"error":"managed_by_file","management":{…}}` instead of `409 {"error":"monitor is managed by a file provider"}`; `DELETE /api/v1/monitors/{monitorID}` of a monitor that a file-managed service declares answers `409 {"error":"managed_by_file","management":{…,"via":"service"}}` instead of 500, where `management` is the provenance of that service — its provider, uid and bundle path — and `via: service` says so; the monitor's own provenance carries no `via`. A `PATCH` refused with `managed_by_file` changes nothing, `depends_on` included.
- **The maintenance preview can answer 503 (D-0297).** `POST /api/v1/projects/{projectID}/maintenance/preview` answers `503 {"error":"the preview timed out; try again"}` when its time ran out before it could answer (the project's membership lock held, slow reads); it is logged as `maintenance_preview_timed_out` at WARN. A service whose own projection ran out of time is still reported with `reason: wall_budget` in a 200.
- **Log lines (D-0297).** `phone_quota_warning_sent` and `phone_quota_warning_not_sent` carry the threshold as `threshold_percent`; a query that read it from `level` must change. New: `phone_quota_warning_released` (INFO, a warning given back on a stop), `incident_reconciles_repaired` (INFO, `count`), `incident_reconcile_repair_failed` and `incident_due_settle_failed` (ERROR). `phone_quota_warning_not_sent` now means a send that failed while the leader lived, or a give-back that failed. A reconcile that a stop interrupts logs nothing.
- **One form of a UUID (D-0297).** An id is the hyphenated 8-4-4-4-12 form, in either case, on every route. An id sent without hyphens, in braces or grouped otherwise — which most routes used to accept, and some answered with 404 or 403 depending on who asked — now answers `400 {"error":"an id in the request is not a UUID"}`, the same whoever asks. Every id cerbix hands out is in that form already.
- **Body ids are checked before anything changes (D-0297).** A malformed id in a request body is refused before the request changes anything. New `format: uuid` fields: `escalation_policy_id` (monitor create and update, a service's escalation policy), an on-call override's `channel_id`, an escalation target's `id`, an on-call schedule's `participants`; a malformed participant now answers `an id in the request is not a UUID` instead of `on-call schedule: participant 1 is not a channel id`. A monitor create refused for its `depends_on` no longer writes a `monitor.create` and a `monitor.delete` audit row. An agent's `results[].job_id` or `probe_error.job_id` that is not an id answers 400 (was 200).
- **Lists are `[]`, never `null` (D-0297).** `GET /api/v1/admin/audit`, `/admin/outbox/dead`, `/agent-tokens`, a monitor's `/heartbeats`, a schedule's `/overrides`, an organization's `/audit`, `/members`, `/status-pages`, `/tokens`, `/webhooks`, a project's `/escalation-policies`, `/incidents`, `/maintenance`, `/oncall-schedules`, a page's `/components` and `/subscribers`, `/me`'s `memberships` and the auth policy's `allowed_email_domains` answered `null` when empty. A service graph's `depends_on` and `depended_on_by` are no longer documented as nullable.
- **An organization that does not exist is 404 (D-0297),** for a global admin too, on every `/api/v1/organizations/{orgID}/…` route; it was `200 null`, `200 []` or a vague 400.
- **Unlinking a channel that is not linked to the monitor is 404 (D-0297).** `DELETE /api/v1/monitors/{monitorID}/notifications/{channelID}` answered 204 for a channel that does not exist, belongs to another project, was never linked or was already unlinked; it answers `404 not found` now, as every other delete of something that is not there.
- **A push token with a NUL character or bytes that are not UTF-8 is 400 (D-0297)** on `POST /api/v1/public/push/{token}` (was 404).
- **Log lines (D-0297, round 3).** `file_provider_apply_failed` carries `reason=slug_taken` and `slug` for a bundle slug another monitor holds (was `reason=apply_error`). `phone_quota_warning_not_sent` is also written for a send whose answer never came after the whole message was written (it may have been delivered and is not sent again). `auto_incident_resolve_failed` is no longer written when a person resolved the incident first. The quota warnings are mailed from a loop of their own, every minute; a stopping leader mails the remaining recipients of a warning in hand at once and waits at most 15 s for them.
- **Round 4 API changes (D-0297).**
  - `POST /api/v1/projects/{projectID}/monitors` takes `notification_channel_ids`, a list of channel ids of the same project, and links them in the create's transaction; a channel of another project or one that does not exist answers `400 routing reference is not in this project`, and nothing is created. `POST /api/v1/monitors/{monitorID}/notifications` stays for links after the create.
  - An id a route needs, and every element of a list of ids, answers `400 {"error":"an id in the request is not a UUID"}` when it is `""`. Three sentences are no longer answered for an empty id: `escalation policy: step N has an empty target id`, `on-call schedule: participant N is empty`, `on-call override: channel_id is required`. An optional id's `""` is still the field left out, and a service's `escalation_policy_id` `""` still clears it.
  - Every id is turned to lower case where it enters: an id in upper case names the same entity, and ids are answered and stored in lower case. A client that compared an id it sent in upper case with the answer must compare without case.
  - A composite's `config.children` is a comma-separated list of ids under the same rule and is stored as `id,id` in lower case; an empty element (`a,,b`, a trailing comma) is 400.
  - `POST /auth/local/login` and `POST /auth/local/reset/request` answer `400 {"error":"a text value contains a NUL character or is not valid UTF-8"}` for such an email, before any lookup or rate count.
  - The Alertmanager receiver answers that 400 for a whole batch with such a text in a status, fingerprint, label or annotation, and acts on no alert of it.
  - `openapi.yaml` now describes `POST /api/v1/agent/results`: `accepted` counts the results taken, a dropped one not.
- **Round 5 API changes (D-0297).**
  - New: `POST /api/v1/projects/{projectID}/monitor-sets` creates a multi-region set — `members` (2 to 32 monitor-create bodies, no composite, no two in one region), `composite` (a composite create body without `config.children`, `config.mode` and `config.quorum`, which the server sets) and `quorum` (1 to the number of members) — in one transaction, with one `monitor.create` audit record per monitor. `201` answers `{"composite": …, "members": […]}`. A refused monitor answers `400 {"error": <the single create's sentence>, "member": <index> | "composite"}`; a fault of the body itself answers `400` with no `member`. Nothing is written on any refusal. A monitor create (single or in a set) chosen as a deadlock victim is now run again, up to three times.
  - A monitor create (single or in a set) whose project or organization is deleted while it runs answers `404 {"error":"not found"}`; it was `500`.
  - `POST /api/v1/monitors/{monitorID}/convert-to-service` answers `409 {"error":"the composite's children changed while it was being converted; try again"}` when edits of the composite's children kept landing while it was converted (it runs again up to three times first); nothing is written. It could answer 500 before.
  - Every text of a monitor's create, set or `PATCH` — name, description, type, target, method, region, conditions, tags, `config` keys and values — with a NUL character or bytes that are not UTF-8 answers `400 {"error":"a text value contains a NUL character or is not valid UTF-8"}` before anything else. Such a `type`, `method`, `region` or `target` used to get a validation sentence (`monitor: unknown type …`, `monitor: unsupported HTTP method …`, `monitor: region must match …`, `monitor: target must not contain control characters`), and a `method` or `region` the monitor's type ignores was dropped with 201 or 200.
  - `""` in an optional id is the field left out on every route: `decision_id`, a notification channel's `fallback_channel_id` and `recipient_user_id` (on any channel type), and the `?service_id` of the gate decisions. A `PATCH` of a phone channel with only such a field is the empty edit's 400; white space is still refused as before. Where `""` has a meaning of its own — a service's or a monitor's `escalation_policy_id`, which it clears — `openapi.yaml` says so.
  - `GET /auth/callback` answers `400` in plain text, `a text value contains a NUL character or is not valid UTF-8`, for a `state`, `code` or `error` with such a value (it was 500, or the flow was spent); `GET /auth/login` sends a `redirect` that is not valid UTF-8 to `/`.
  - Every documented text query parameter with a NUL character or bytes that are not UTF-8 is refused with 400 before the database, unless the route only compares it (`openapi.yaml`); `GET /api/v1/search?q` (such bytes answered 200) and `GET /api/v1/admin/users?q` now document 400.
  - `openapi.yaml`: the root tags declare `agent`, `escalation` and `public`; `POST /api/v1/agent/results` documents no `agent_id`; `PUT …/sla-target` documents no `window` query parameter (it reads `window` from its body); a composite's `mode` is `all`, `any` or `quorum`; `Monitor.last_probe_error_reason` can be `unknown`.
- **Round 6 API changes (D-0297).**
  - `decision_id` of a change record, and a phone channel's `fallback_channel_id` and `recipient_user_id`, with white space alone or at an end of the id answer `400 {"error":"an id in the request is not a UUID"}`. A `decision_id` of white space was taken as left out and one with padding as the id; the phone fields answered `fallback_not_found` or `recipient_not_eligible`. `""` is still the field left out.
  - `POST /api/v1/agent/backfill` skips a result whose monitor is in another region and counts it in `skipped`, answering 200 even when every result is skipped; it used to answer 403 for the whole batch. The route is now in `openapi.yaml`. `POST /api/v1/agent/results` keeps its 403, which now names the batch's first such result.
  - `POST /api/v1/projects/{projectID}/monitors/test` answers `400 {"error":"a text value contains a NUL character or is not valid UTF-8"}` for such a value in any text of the spec — its `type`, `target`, `method`, `region`, a condition, a `config` key or value — before anything else; a `type`, `target`, `method` or `region` used to get a validation sentence, the others ran the test.
  - Answers for a row deleted while the request ran (they were 500): `PUT /api/v1/monitors/{monitorID}/sla-target` and `PATCH /api/v1/monitors/{monitorID}` 404 for a monitor deleted meanwhile; `POST …/incidents` 400 `monitor is not in this project` for its monitor, 404 for its project; a monitor create or `PATCH` naming an escalation policy deleted meanwhile 400 `escalation policy <id> is not in this project`; `PUT …/services/{serviceID}/declaration` naming a monitor that is not the project's 400 `monitor_not_in_project`; a component create 400 `binding not found`; a successor 400 `successor must be a service in the same project`; `POST /api/v1/me/totp/enable` 400 `start enrollment first`; a request whose own user is deleted meanwhile 401 `unauthorized`, and so are the local sign-in and the OIDC callback for such a user.
  - A release-gate decision (`POST …/services/{serviceID}/gate`, `GET …/gate/decisions/{decisionID}`) always has `evaluated_windows`, `[]` when no window was evaluated; `openapi.yaml` marks it required. A new decision's stored `evidence` no longer repeats the windows (they are in their own column, which every read uses).
  - A status page's render and history are bounded by the database's clock, read once per request; a failed read of it answers 500.
  - `openapi.yaml`: `POST /api/v1/projects/{projectID}/monitor-sets` describes its members as `CreateMonitorSetMember` (no composite) and its composite as `CreateMonitorSetComposite` (type `composite`, no `config.children`, `config.mode` or `config.quorum`).
  - Audit rows: `service.deleted`, `service.declaration_put`, `maintenance.window_archived`, `service.maintenance_mutated` and `service.member_retired` now carry the acting user (or `via_token`), and a service's deletion or a paging-policy change that ends its paging adds an `incident.status` row for the automatic incident it resolves. Their target texts are unchanged.
- **Round 7 API changes (D-0297).**
  - Every route: a request whose transaction lost a deadlock (`40P01`) answers `503 {"error":"the request conflicted with another one; try again"}` with `Retry-After: 1`, and a write whose referenced record was deleted meanwhile (`23503`) `409 {"error":"a record the request refers to was deleted meanwhile; try again"}`; both were 500. A route that answers such a case itself keeps its answer (a deleted acting person 401, a parent deleted meanwhile the route's 404 or 400). `openapi.yaml` states the rule once in its description, with the shared responses `RequestConflicted` and `ReferenceDeletedMeanwhile`. The telephony provider callbacks answer an empty `<Response/>` with 503 and `Retry-After`, or 409. `GET /auth/login` and `/auth/callback` keep their plain-text 500 `internal error`, and answer their 503 and 409 in plain text too (round 8, below). The sign-in and session doors' JSON 500s now carry `Content-Type: application/json`. A multi-region set's 409 from this rule has no `member`.
  - A person deleted while their request runs: `GET /api/v1/me`, `POST /api/v1/me/totp/enroll` (now documents 401), a session (its cookie is cleared), an OIDC machine bearer and a local sign-in between its credential read and its two-factor policy read answer `401 unauthorized` (all were 500). Each of the 32 audited actions answers 401 and does not happen.
  - `404 not found` for a row deleted after the request was let in (was 500): `DELETE /api/v1/tokens/{tokenID}`, `PUT` and `DELETE /api/v1/escalation-policies/{policyID}`, `PUT` and `DELETE /api/v1/oncall-schedules/{scheduleID}`, `DELETE /api/v1/oncall-overrides/{overrideID}`, `PATCH` and `DELETE /api/v1/webhooks/{webhookID}`, `DELETE /api/v1/monitors/{monitorID}`, `PATCH /api/v1/notification-channels/{channelID}` (`enabled`), `PUT /api/v1/incidents/{incidentID}/postmortem`, `GET /api/v1/projects/{projectID}/sla`, `PUT …/sla-report`, `PUT …/sla-target`, `POST …/telephony/test-sms` and `POST …/alerts/alertmanager` (the whole batch; alerts acted on before it stay).
  - `POST /api/v1/projects/{projectID}/maintenance`: a monitor deleted meanwhile `400 monitor does not belong to this project` (was 201), a project deleted meanwhile 404 (was 500). `POST /api/v1/organizations/{orgID}/tokens` and `/webhooks` with a project deleted meanwhile `400 project is not in this organization` (was 500).
  - `POST /api/v1/organizations/{orgID}/members` answers 400 `could not create membership` only for a refusal of the membership itself; a server failure is 500, and the rules above apply.
  - `POST /api/v1/monitors/{monitorID}/convert-to-service`: a quorum outside 1 and the number of chosen inputs answers `400 a quorum composite's quorum must be between 1 and the number of children chosen as reliability inputs: quorum M is outside 1..n`; the region sentence is kept for children in more than one region.
  - Audit rows: `org.delete` is an instance row (no organization) that survives the organization's deletion and names its slug and name; `agenttoken.revoke` always reads `<name> · region <r> · token <id>`; `statuspage.update` and `statuspage.component.update` say what changed against the row as the action found it.
- **Round 8 API changes (D-0297).**
  - `POST /auth/logout`: a deadlock on the session's delete answers `503 {"error":"the request conflicted with another one; try again"}` with `Retry-After: 1` and no `Set-Cookie` (it was 200 with the cookie cleared, the session still valid). A record deleted meanwhile and any other failure keep the 200 and clear the cookie.
  - `GET /auth/login` and `GET /auth/callback` answer a deadlock (`503`, `Retry-After: 1`) and a record deleted meanwhile (`409`) as `text/plain; charset=utf-8`, the sentence alone, like every other refusal of these doors (it was the JSON body). `openapi.yaml` says so in its general rule and lists both on the two routes.
  - `POST /auth/local/reset/request` answers 200 `{"ok":true}` for a deadlock or a record deleted meanwhile too, and `POST /api/v1/public/push/{token}` keeps its own `503 {"error":"could not record the result"}`, without `Retry-After`; both are now documented.
- **Log lines (D-0297, round 8).** The sign-out, the reset request, the first-administrator grant of an SSO sign-in and the push log a deadlock as WARN `api_deadlock` and a record deleted meanwhile as WARN `api_reference_gone` (with `constraint`), with none of the database's text, where they logged an ERROR with it: `op` is `session_delete`, `reset_lookup`, `reset_token_store`, `bootstrap_admin` or `record_push_result`. `session_delete_failed`, `reset_lookup_failed`, `reset_token_store_failed`, `bootstrap_admin_failed` and `record_push_result_failed` (same keys) now mean a real failure; an alert on them stops firing for these conflicts.
- **Log lines and metrics (D-0297, round 7).** New: `api_deadlock` (WARN; `op`) and `api_reference_gone` (WARN; `op`, `constraint`), one per request answered 503 or 409 by the rule above — on the sign-in doors `op` is the old ERROR line's name without `_failed` (`session_create`, `local_credential_lookup`, …), and on the telephony callbacks they replace `telephony_inbound_failed`; `reset_user_deleted_meanwhile` (INFO; `user_id`) for a reset requested by an account deleted meanwhile, which was ERROR `reset_token_store_failed`. Gone: `audit_record_failed`. A suppression whose owner service was deleted meanwhile names only the owners left; with none left, or its monitor gone, the alert is delivered and `suppression_record_failed` logged.
- **Log lines and metrics (D-0297, round 6).** New: `agent_result_dropped` with `reason=foreign_region` and the new key `monitor_region` (WARN, one per backfill result skipped because its monitor is now in another region), counted under `cerbix_result_rejected_total{reason="foreign_region"}`; `api_actor_deleted_meanwhile` (INFO, `op`) for a request whose user was deleted while it ran, which was ERROR `api_error`. Changed: the agent's `agent_backfill_refused` (ERROR) carries `status` and is written for every 4xx but 401, 403, 408 and 429; a backfill refused with one of those four or a 5xx is still `agent_backfill_failed` (WARN) and retried. A status page whose read of the database's clock fails logs `api_error` with `op=database_now`.
- **Log lines and metrics (D-0297, round 5).** New: `probe_error_reason_unknown` (WARN; `monitor_id`, `sent_reason`, cut to 64 bytes) before a probe error recorded as `unknown`, which `cerbix_executor_probe_error_total` counts under `reason="unknown"`; `result_dropped` (WARN; `reason=unstorable_canary_run_key`, `monitor_id`) for a worker's or the server's own result whose canary run key cannot be stored, counted under `cerbix_result_rejected_total{reason="unstorable_canary_run_key"}`; on the agent, `agent_backfill_refused` (ERROR; `count`, `error`) when the server refused a backfill with 400 and the batch is dropped — every other failure is still `agent_backfill_failed` (WARN) and retried. No longer written for such values: `record_result_failed` for a message or run key PostgreSQL cannot store, `record_probe_error_failed` for an unknown reason, `auth_flow_create_failed` and `auth_flow_take_failed` for a sign-in value that is not valid text. A backfill's dropped result is counted in its answer's `skipped`.
- **Log lines and metrics (D-0297, round 4).** New: `agent_result_dropped` (WARN; `reason=unstorable_canary_run_key`, `monitor_id`, `region`) and the reason `unstorable_canary_run_key` of `cerbix_result_rejected_total`. `transition_get_monitor_failed` is no longer written for a monitor deleted before its reconcile. A sign-in or reset with a NUL email no longer writes `local_credential_lookup_failed` or `reset_lookup_failed`. A remaining recipient of a quota warning whose mail fails during a stop is `phone_quota_warning_not_sent`.
- **A `slug_taken` bundle holds the provider's last-success time back (D-0297, round 4).** `cerbix_file_provider_last_success_timestamp_seconds` stops advancing while a bundle's slug is held by another monitor of the project, as for any other refusal, so a stale-success alert fires on it; resolve the conflict as `docs/runbook.md` says.
- **A project's monitor deletions and dependency edits run one after the other (D-0297).** Deleting a monitor takes the project's dependency lock, so a deletion waits for a dependency edit of the same project, and the other way round.
- **Two answers change (D-0292).** `POST /api/v1/public/push/{token}` answers `503 {"error":"could not record the result"}` when the result could not be stored; it used to answer 200. A pusher that treats any non-2xx as a failure and retries needs no change; one that alerts on a non-2xx will now see a database outage it used to miss. `POST /api/v1/organizations/{orgID}/status-pages` answers `500 {"error":"internal error"}` on a database failure; it used to answer `400 could not create status page`, which it still answers for a slug already taken, an unknown or malformed project id and an over-long value.

- **New refusals from FR-047.** A script that creates or edits a notification channel and sends a `config` key its type does not have (for example `url` on a Telegram channel, or a key of its own), an SMTP port that is not a number (`"abc"`, `" 587"`, `"+587"`), or a port with a leading zero (`"0465"`, `"0587"`) now gets 400 where it got 201 or 200. A channel stored with such a value is not changed, and an edit that does not name the key, or repeats it unchanged, keeps it. Values over the limits of "A notification channel's settings have a length" are refused too. No migration; no stored row is changed (runbook, "Notification channel settings").
- **New refusals from FR-046.** Requests that send a value over the limits of "The remaining typed fields have a length" now answer 400 where most were accepted; a script that creates agent tokens with an upper-case or dotted region now gets `400 region must be 1 to 40 lower-case letters, digits or hyphens`. An Alertmanager key beginning with `sha256:` is now stored hashed, so an incident opened before the upgrade under such a key is not found by it again. No migration; no stored row is changed (runbook, "Field bounds").
- **Client-credentials callers get 401 until you list their clients.** With **Machine clients** empty (the default), the JWT bearer path is off. Every refused token is logged as `oidc_bearer_refused` with the client it names and a reason, and counted in `cerbix_oidc_bearer_refused_total{reason}`. Add those client ids to the setting. Each listed client must be service-account-only at your identity provider. On Keycloak, keep "Use refresh tokens for client credentials grant" off, or its tokens carry `sid` and are refused. cerbix API tokens are unaffected.
- **A service account whose token carries a real email address** (for example a Google Cloud service account) was filed as a person by the upgrade and is refused with `reason=subject_is_human`. Delete that user in Settings → Users and let its next token re-create it as a machine, then grant its memberships again.
- **Password resets now sign the account out everywhere**, including the browser that started the reset.
- **Migration 00112** runs on startup. It adds `users.kind` and fills it in: an identity a client-credentials token created (a never-signed-in `<sub>@clients` account with no password that is not a global admin) becomes `machine`, and every other user stays `human`. It also adds `oidc_settings.machine_clients`, which starts empty.
- **Request bodies on the authenticated API are capped at 1 MiB**, except the Alertmanager receiver (`POST /api/v1/projects/{id}/alerts/alertmanager`), which accepts up to 16 MiB for grouped webhooks.
- **`POST /api/v1/me/password` answers 500 when it cannot sign out your other sessions**, and the password is then left unchanged. It used to answer 204 with the old sessions still open.
- **API responses carry new fields.** Users and members now include `kind` (`human` or `machine`), and the OIDC settings include `machine_clients`. `PATCH /api/v1/admin/users/{id}` answers 400 to a request that makes a machine identity a global admin.
- **Startup refuses invalid local-login settings:** a negative `local.login_rate_limit_per_minute`, a `local.min_password_length` above 256, or a `security.admin_password` longer than 1024 bytes.
- **Migration 00113** keeps existing WebSocket monitors working. One with a `wss://` or `https://` target gets `tls_skip_verify: "true"`, because it never verified before. One without a scheme gets the `ws://` it was dialled with. A tab or line break before the scheme no longer makes it look scheme-less.
- **Monitoring-as-Code bundles must declare `tls_skip_verify`.** A WebSocket monitor with a self-signed endpoint needs `settings: { tls_skip_verify: "true" }` in its bundle. Otherwise the next apply resets the value the migration set, and the monitor goes DOWN with a `tls:` message.
- **Probe targets are validated strictly.** A monitor that breaks these rules is refused when it is saved (API, test-connection, Monitoring-as-Code), with a message that names the rule, and fails at the probe with `bad target`. The rules:
  - **Every type:** no control character (a line break, tab, NUL or DEL) anywhere in the target.
  - **WebSocket:** new targets need a `ws://`, `wss://`, `http://` or `https://` scheme.
  - **SSH, Redis and RabbitMQ AMQP:** `host` or `host:port`, with an optional port.
  - **HTTP:** an `http://` or `https://` URL with a host, and a port between 1 and 65535 if one is written. A target that does not parse is refused; before, it was stored, and one carrying `user:password@` slipped past the credential check. The HTTP probe now checks its target too, so a refused one fails with `bad target` before any request. A failed request never puts the URL in the message.
  - **PromQL:** the Prometheus base URL, with no `?query` or `#fragment`. A path prefix such as `https://gw/prometheus` is kept, including one that ends in an escaped slash such as `/vhosts/%2F`. The RabbitMQ management base URL keeps it the same way.
  - **RabbitMQ management target:** `host[:port]`, or an `http://` or `https://` URL (any letter case) with a host, a port between 1 and 65535 if one is written, and no credentials, query or fragment. With `tls: "true"` it must be `https://`; that used to fail only at the probe.
  - **RabbitMQ management `path`:** must start with a single `/`. A relative path such as `api/overview` is refused instead of being given a `/` silently. It must use valid percent-encoding and reaches the server exactly as written, so `/api/aliveness-test/%2F` (the default vhost) works as before.
- **Migration 00114** writes the `/` into every existing RabbitMQ monitor whose `path` is relative, so the request it sends is unchanged.
- **Migration 00115** removes spaces, tabs and line breaks from the start and end of WebSocket, SSH, Redis, RabbitMQ, PostgreSQL and MySQL targets. Those probes used to trim them, so the monitors keep working and can still be edited. A control character inside a target is left alone; no probe ever accepted one. The one exception is an HTTP target with a line break, tab or DEL after its `#`. That target worked, because the fragment is never sent, so 00115 removes those characters from the fragment.
- **Monitoring-as-Code bundles are not migrated.** A bundle with a relative RabbitMQ `path`, a WebSocket target without a scheme, or a target with a line break is refused at the next apply (`domain_invalid`, naming the rule) until you edit it.
- **Redirect-dependent probes may change state.** A monitor that relied on a credential following a redirect to another origin now meets that origin without the credential. A synthetic step that POSTed through a 307 to another origin is now refused with `redirect refused: request body to another origin`. Point the step's `url` at the final origin.
- **Automation that issued or revoked API tokens with a token now gets 403.** Do it from a person's session.
- **Tokens with an allow-list need `status_page:read` to read status pages.** A token issued with an `actions` list before this release cannot list the new action and gets 403 on the organization's status pages; issue a new token whose list names it. Tokens without a list are unaffected. A token whose list names neither `org:read` nor `project:read` now gets 403 on `GET /api/v1/organizations/{id}` and an empty `GET /api/v1/organizations`, and one without `project:read` gets 403 on projects and on `GET /api/v1/events`. `GET /api/v1/me` answers 403 to every token: it describes a person.
- **403 and 415 where there used to be 200.** A state-changing request a browser marks as cross-origin is 403 on `/api/*` and `/auth/*`, unless it carries a Bearer token. A request body that is not `Content-Type: application/json` is 415 on every API route that reads one and on `/auth/local/login`, `/auth/local/reset/request` and `/auth/local/reset/confirm`. **Scripts that call `/auth/local/login` without the header must add `-H 'Content-Type: application/json'`.** The refused request does not count against the sign-in rate limit. A request with a cookie and a Bearer header is now judged by the Bearer alone: a stale or wrong Bearer beside a valid session is 401.
- **Tokens get 403 on the account routes and, without `project:read`, on search.** `POST /api/v1/me/password` and `/api/v1/me/totp/*` describe a person; `GET /api/v1/search` needs `project:read` in a token's list. A gate request whose body is only whitespace must still be sent as `application/json` (415 otherwise); a request with no body needs no type, including one sent chunked or over HTTP/2 without a length.
- **`GET /auth/logout` is gone** (405). Sign out with `POST /auth/logout`, as the web app does. A link or bookmark to the GET route no longer signs anyone out.
- **Behind a reverse proxy that replaces `Host`, plain-HTTP sign-in fails with 403.** Symptom: the login form, and every other change, answers 403 `cross-origin request refused`. Browsers send `Sec-Fetch-Site` only over HTTPS (and to `localhost`); without it cerbix compares the browser's `Origin` with the `Host` it receives, and a proxy that rewrites `Host` to its upstream name (for example nginx `proxy_pass http://cerbix:8080;` without `proxy_set_header Host`) makes them differ. Fix: pass the browser's Host through (nginx: `proxy_set_header Host $http_host;`; Traefik and Caddy do this by default), or serve cerbix to browsers over HTTPS. See the runbook, "Request forgery, the Bearer rule and `Referer`".
- **A proxy that forwards its own `Authorization: Bearer` token to cerbix breaks the web app with 401.** A request that carries a Bearer header is now authenticated by it alone and the session cookie is not read, so an authenticating proxy that passes its token upstream (oauth2-proxy `--pass-authorization-header`, or `--set-authorization-header` with nginx copying the header) logs every page out. Fix: do not forward the header to cerbix — turn those options off, or `proxy_set_header Authorization "";`. A proxy's `Basic` or `Negotiate` header is not affected.
- **`POST /auth/logout` answers 200 with JSON instead of a 302 redirect.** The body is `{"redirect_to": "…"}` — the configured post-logout URL, or `/`. The web app navigates there itself. A script or third-party client that followed the redirect must read `redirect_to` instead; the session is ended either way.
- **The Content-Security-Policy is report-only in this release and will be enforced in the next one.** Before upgrading to that release, open the web app and a public status page with the browser's developer console open: any `[Report Only]` Content-Security-Policy message is something enforcement will block. The usual causes are a branding logo served over `http://` (serve it over `https://`), or a proxy or extension that injects a script. Embedding a public status page in another site's `<iframe>` is refused now (`X-Frame-Options: SAMEORIGIN`).
- **`server.ops_listen` moves `/metrics` and `/readyz`.** It is off by default, so nothing changes until you set it. `docker/config.prod.yaml` now sets `ops_listen: ":9091"` and `docker-compose.prod.yml` publishes it as `127.0.0.1:9091` (`CERBIX_OPS_BIND` in `.env`). If you deploy from those files, point Prometheus and readiness checks at port 9091, because port 8080 now answers 404 on both paths. It must differ from `server.listen`, or startup fails.
- **`/readyz` reports a code, and the broker.** A 503 body is now `{"status":"not_ready","error":"<code>"}` with `starting`, `shutting_down`, `database_unreachable`, `broker_unreachable`, `credential_unavailable`, `service_wedged` or `alert_evaluation_stalled`; the details are in the log line `not_ready`. A check that matched the old text (`database unreachable`) must match the code. Distributed `api`, `scheduler` and `worker` processes now fail readiness while RabbitMQ is unreachable, and recover when it reconnects.
- **`POST /api/v1/me/totp/enroll` answers 400 while 2FA is enabled, and `/me/totp/enable` answers 400 when the pending enrollment changed meanwhile** ("start enrollment again"). Disable 2FA before enrolling again, as the web app already requires.
- **Startup refuses two more config mistakes.** An `oidc.post_logout_redirect_url` that is not a local path or an `http(s)` URL with a host (it used to be ignored at sign-out), and a `server.ops_listen` on `server.listen`'s port written another way (`0.0.0.0:8080`, `[::]:8080`, `127.0.0.1:8080` or `:08080` against `:8080`; `[::ffff:127.0.0.1]:8080` against `127.0.0.1:8080`; `Localhost` against `localhost`), with surrounding spaces, or without a port. `server.listen` must be `host:port` too, as the server always needed. In both, the port must be a number from 1 to 65535 — `:0`, `:99999` and a service name such as `:http` now stop startup — and a host in brackets must be an IP address.
- **Outside Docker, write `ops_listen: "127.0.0.1:9091"`.** The production example's `":9091"` listens on every interface inside the container; only the compose file's `CERBIX_OPS_BIND` keeps it on the host's loopback. With `network_mode: host` or a plain binary, nothing does.
- **PostgreSQL and MySQL monitors whose probe query returns more than 1 MiB now fail.** The probe reads at most 1 MiB per connection; use a query with a small answer (the default is `SELECT 1`).
- **Migration 00116** adds `users.totp_last_step`. It is empty for everyone, so every current code still works once.
- **Saving branding or the OIDC settings with an invalid `support_url` or `post_logout_url` now answers 400.** Fix the value in Settings → Branding or Settings → Authentication.
- **Migration 00117** adds `recovery_threshold` (1 for every existing monitor), `consecutive_successes` and `recovery_started_at` to `monitors`, with CHECKs. Nothing behaves differently until you raise a threshold. Monitor responses carry the three new fields. A bundle that omits the key or sets it to 1 is not re-applied by the upgrade.
- **Migration 00118** adds a trigger on `monitors`: when an older binary (a role not yet upgraded, or after a rollback) moves a monitor out of down, a recovery run in progress is ended instead of the write being refused. Under an older binary the recovery threshold does not apply — a monitor goes up on its first success — and no check result is lost; back on this release the threshold applies again. A failed check recorded by an older binary keeps the monitor down and leaves a run in progress as it was, so back on this release the next success continues it. Nothing needs to be set back before rolling back.
- **Migration 00119** adds `services.impact_by_state` (empty means the default mapping), `projects.default_incident_impact` (`major` for every existing project) and `incidents.impact_basis` (empty for every existing incident), with CHECKs. Project responses carry `default_incident_impact`, the service alerting responses `impact_by_state`, and the incident detail `impact_basis`. A service alerting PATCH that sends `impact_by_state` must send all three keys (`degraded`, `down`, `unknown`), or it answers 400.
- **Migration 00120** adds the telephony columns of `instance_settings` (one generated: `telephony_can_place_calls`), the tables `user_phones`, `phone_verifications` and `phone_deliveries`, the phone columns of `notification_channels` with CHECKs, and `incidents.ref`, filled in for every existing incident. Nothing behaves differently until a global admin turns telephony on.
- **API responses carry new fields.** Authenticated incident responses include `ref`; channel responses include the phone fields (`recipient`, `recipient_display_name`, `number_masked`, `deliverable`, `disabled_reason`, `only_route_for`); `GET /api/v1/me` includes `phone`, `telephony_enabled`, `telephony_voice_language` and `telephony_can_call`. The public status page and its feeds do not carry `ref`.
- **Migration 00121** adds the reply-code, provider-report and second-call columns of `phone_deliveries`, four snooze columns and `monitor_seq` to `incidents`, and the tables `phone_actions` and `telephony_routes` (an instance whose telephony is already saved gets its route key here). With no snooze, escalation runs as before. Its down migration refuses while acknowledgements or snoozes made from phones exist, and says what to delete.
- **Phone API responses carry new fields.** The telephony settings include `inbound` (`state` and the three URLs); an incident's phone activity includes `actions` and `snooze`; each phone delivery includes `callback_status`, `duration_s`, `retry_at`, `retry_of`, `ack` (`none`, `open` or `closed` — the code itself is never returned) and `recipient_kind` (`user` or `number`), and its `reason` may be `incident_settled`. New: `POST /api/v1/settings/telephony/regenerate-routes`, and the provider-facing `POST /api/v1/telephony/{routeKey}/sms`, `/voice/gather` and `/status`, which answer TwiML. The audit target of an acknowledgement from a phone ends with `· via=sms` or `· via=voice`.
- **Migration 00122** adds a phone channel's fallback, the fallback outcome and sending account of each phone delivery, the reasons `quota_exceeded` and `quiet_hours_deferred`, and the tables `project_telephony` and `phone_quota_usage`. Nothing behaves differently until a fallback, a limit, quiet hours or a project account is set, except that usage is counted from the upgrade. Its down migration refuses while anything of these exists — including any of the four quota limits in the telephony settings — and says what to delete or clear (runbook, "Rolling back 00122"); once it passes, it deletes every project's reply route key.
- **More phone API fields and routes.** The telephony settings take `quota_sms_segments`, `quota_call_minutes`, `project_quota_sms_segments` and `project_quota_call_minutes` (a save that leaves one out keeps it; `0` is a 400). Phone channels carry `fallback_channel_id`, `fallback_live` and `deliverable.via`; deleting a channel that is a fallback answers 409 `fallback_in_use` with `phone_channels`. Phone deliveries carry `fallback_status` and `fallback_channel_name`. `GET /api/v1/me` and `PATCH /api/v1/me/phone/preferences` carry `quiet_hours`. A verification code or test SMS refused by a quota answers 409 `quota_exceeded`. New: `GET /api/v1/settings/telephony/usage`, and `GET`/`PUT`/`DELETE /api/v1/projects/{projectID}/telephony` with `…/usage`, `…/test-sms` and `…/regenerate-routes`.
- **Names, titles and bodies have a maximum length** (D-0287). Counted in characters (Unicode code points): 120 for the name of a monitor, a service, a project, an organization, a notification channel, a component, an escalation policy and an on-call schedule, and for a status page's title; 200 for an incident's title; 10000 for an incident update's body, the opening one included.
  - **Typed values over the limit are refused** with 400 `name must be at most 120 characters` (`title …`, `body …`) by the API and by the web app's forms, which count characters as the server does and say so before sending. A Monitoring-as-Code bundle with a longer monitor or service name is refused with `domain_invalid [<uid>]: name must be at most 120 characters` and keeps its last applied state; a bundle's service name is counted in characters now (it was 120 bytes), and its refusal replaces the message ``service `name` exceeds 120 characters``.
  - **Values from a machine are cut, never refused:** an Alertmanager incident's title and opening body, the titles and bodies of automatic incidents, a display name from an identity provider (a name of only spaces now falls back to the username), and the service a composite monitor is converted to. A cut keeps the first N − 1 characters and ends in `…`.
  - **Names already longer are left alone.** The upgrade rewrites nothing. Such an entity keeps working and can be edited in every other field, by the API and by a bundle alike; sending its name back unchanged keeps it, and only a change of the name itself must bring it within the limit. The forms show `This name is longer than 120 characters. Shorten it to change it.` under the field.
  - **Webhook channels:** a webhook channel's `text` key now carries the cleaned and cut name (one line, at most 120 characters); its `monitor` key keeps the stored name unchanged. A receiver that parses the name out of `text` should read `monitor` instead. Service, escalation and report events have no `monitor` key. Project (incident) webhooks are unchanged.
  - **OpenAPI:** `maxLength` on the creating schemas; the update schemas state the limit and the old-name rule in their descriptions, since an older longer value stays valid there.
- **Migration 00123** adds `outbox_deliveries`: one row per outbox event and notification channel, incident webhook or status-page subscriber that accepted it (a subscriber by the SHA-256 of the address, never the address), deleted with its event (D-0289).
  - **Stop `all`, `api` and `scheduler`, then upgrade them together.** A process from an earlier release neither reads nor writes these rows. An alert event retried by either kind may be sent to every target again, as before; and, for an incident's events, an old worker beside a new one can send an opening after its resolution, so the upgrade from a release without FR-045 is a stop of those roles (see "Read before upgrading", D-0293). Nothing is lost. Events pending or dead at the upgrade have no rows yet and go to every target once more at their next attempt or replay.
  - **Rolling back:** bring the binaries of those roles back first, and only then apply the down migration. With the table dropped under a running process of this release, every channel, webhook and subscriber delivery stops until its events are dead-lettered. A rollback to a release without FR-045 also re-sends an incident's pending and dead events to every target: check the dead-letter list and the pending incident events first.
  - **API:** each event of `GET /api/v1/admin/outbox/dead` carries `delivered_targets` (an integer, `0` included). The `OutboxEvent` schema in `openapi.yaml` now lists all nine topics and the status `pending_fenced`.
- **Status page answers that change (D-0294).** `PATCH /api/v1/components/{componentID}` answers `500 {"error":"internal error"}` for a database failure, where it answered 400 with the error's text; the 400 for a value the request got wrong is unchanged. The component, page and conversion doors answer `404 {"error":"not found"}` when the page or component is deleted while the request runs, where they answered 500. `POST /api/v1/public/status-pages/{slug}/subscribers` no longer answers `400 {"error":"could not subscribe"}`: a database failure is 500, a page deleted meanwhile is 404. A client that retries on 5xx needs no change.

## [v0.3.9] - 2026-11-03

### 🔒 Security

- **Go toolchain and `golang.org/x/net` patched.** `govulncheck` found 13 vulnerabilities reachable from cerbix's code in the Go standard library (`net/http`, HTTP/2, `crypto/tls`, `crypto/x509`, `html/template`, `net/textproto`) and in `golang.org/x/net`. Release binaries now build on Go 1.26.10 and the Docker image on Go 1.27.3, both of which fix all of them; `golang.org/x/net` is 0.62.0 and `golang.org/x/crypto` 0.58.0. Binaries and images of earlier versions, including the Go 1.27.0 image, carry these vulnerabilities — upgrading replaces them (D-0275).
- **`vite` 8.3.5.** Clears a high-severity advisory set in `vite` 8.2.0–8.2.2 and `launch-editor` flagged by `npm audit` on the production dependency tree. The embedded SPA is rebuilt with it.

### ✨ Added

- **A Project Admin manages the members of their own project.** Settings → Project → **Members** (visible to Org Admins, global admins and the Project Admin of the current project) lists the project's members — change a role, remove someone, invite by email with a project role (Project Admin, Editor or Viewer) — and shows, read-only, who reaches the project through the organization. New endpoints `GET/POST /api/v1/projects/{id}/members` and `PATCH/DELETE /api/v1/projects/{id}/members/{membershipId}`. A Project Admin cannot touch organization-wide memberships, grant an organization role or reach another project. API tokens and client-credentials service accounts are refused on these endpoints (403); the `project:manage` action still grants a token nothing (D-0273).

### ⚡ Performance

- **Dashboard and status pages load faster.** Every availability figure that leaves out maintenance windows — monitor and project SLA, burn alerts, the status page's 90-day uptime and strips, the daily rollup — used to check each heartbeat against the maintenance table separately; on a live install that check was nearly all of the database work behind a status page. The windows that apply are now collected once per SQL statement, so that work no longer grows with the number of heartbeats. The figures are unchanged (D-0271). How much faster a page gets depends on the install; on the pilot, prototypes of the new statements measured about 3× faster for the status page's uptime query (not an end-to-end page benchmark).
- **The dashboard asks only for what it shows.** `GET /monitors/{id}/sla` and `GET /projects/{id}/sla` accept `?window=` (for example `?window=30d`) and then compute only those windows; without it they return all four, as before. The dashboard requests `30d`.

### 🩹 Fixed

- **"Today" no longer depends on the database session's time zone.** The live "today" figure in the daily availability strips (status page, project and monitor) started at midnight in the PostgreSQL session's `TimeZone` instead of UTC midnight. On a database whose time zone is east of UTC, today also counted the last hours of yesterday — already counted in yesterday's bar; west of UTC, today lost its first hours. It now starts at UTC midnight, like the daily bars. Installs whose PostgreSQL time zone is UTC are unaffected.
- **"Last active" no longer forgets users.** The instance user list and the organization member list showed "never" for almost everyone: the column was derived from the user's current sessions, which a sign-out, the 24-hour session expiry or the expired-session cleanup removes. Users now carry their own last-seen time, set when they sign in and refreshed while they use the UI (at most every 5 minutes). Service-account tokens and client-credentials JWTs do not count as activity (D-0272).
- **Changing or removing a member that was removed a moment earlier answers 404, not 500.** The organization member endpoints returned an internal error when the membership disappeared between the check and the write (for example deleted together with its project). Adding a project member now tells a duplicate (409) from an unknown user (400) instead of one generic 400. Audit entries of project-scoped memberships name the project.

### Upgrade notes

- **One schema migration, `00111`**: adds a nullable `users.last_seen_at` column (no table rewrite; applied automatically when any role starts, under a brief exclusive lock on `users`) and fills it from each user's newest remaining session. Users whose sessions were all removed before the upgrade show "never" until they next sign in — that history no longer exists.
- No configuration change.
- **Building from source needs Go 1.26.10 or later** (was 1.25.13). With the default `GOTOOLCHAIN=auto` an older Go downloads 1.26.10 by itself.

---

## [v0.3.8] - 2026-10-08

### ✨ Added

- **Incident history on status pages.** A status page now lists its ten most recent past incidents, and a **View incident history** link opens a history page that walks the last 90 days month by month (calendar months in UTC), up to 50 incidents at a time with **Show more**. Unlisted pages keep their token through the link. The page no longer grows with every resolved incident: what a page or history response carries is bounded, its incident lists stop early on the new index, and uncached public history requests are limited (HTTP 429 with `Retry-After` beyond the limit). The per-month counts still read the 90-day window (D-0270).

### Changed

- **API: `recent_incidents` on a status page render holds at most the 10 newest past incidents**, with a new `recent_incidents_more` flag; the rest are served by `GET /api/v1/public/status-pages/{slug}/history` and `GET /api/v1/status-pages/{pageID}/history`. A client that read `recent_incidents` as "every incident resolved in the last 90 days" should page through the history instead. Feeds, webhooks and subscriptions are unchanged.

### 🩹 Fixed

- **Reliability readouts are no longer cut off by their card.** Hovering a bucket near either edge of a service's reliability strip or segment lane showed only part of its readout, because the card clips its contents. The readout is no longer clipped by the card and stays inside the window whenever it fits there, moving in from the edge, or above or over the strip when it has to.
- **Response-time readouts are steady.** A recorded check on the monitor page can be hovered from a few pixels away instead of only exactly on its dot (the nearest check wins), and the card no longer grows and shrinks as the readout appears and disappears, however long the readout is.
- **The escalation-policy row on a service's paging card lines up with the rest of the card** instead of running to its edge in larger type.

### Upgrade notes

- One schema migration (00110): an index on resolved incidents, applied automatically on startup (or by `cerbix migrate`). It is built without `CONCURRENTLY`, so writes to `incidents` wait while it builds — a fraction of a second at typical sizes; reads are unaffected and no role needs stopping. The index changes no data, so rolling back to v0.3.7's binary is safe. No configuration change.

---

## [v0.3.7] - 2026-10-07

### 🩹 Fixed

- **Service reliability no longer stalls on services with a long history.** The sealed-through watermark was recomputed over every bucket since the service's era began, on every scheduler slice; once that took longer than the slice's commit reserve (about 50 000 buckets — roughly five weeks of a service's history), every slice rolled back and materialization stopped for good, for every service, since the stuck one was always picked first. The recompute now starts at the current watermark and looks at most one day ahead. A stalled installation resumes on its own after upgrading (D-0269).

### Upgrade notes

- No schema migration, no configuration change.

---

## [v0.3.6] - 2026-10-06

### 🔒 Security

- **Frontend dependencies patched.** `vue` 3.5.43 fixes GHSA-g2v6-rqmx-r4w6 in `@vue/server-renderer` (XSS through an attribute name containing a carriage return) and `source-map-js` 1.2.2 fixes GHSA-68fv-2mgg-jv7q (event-loop denial of service); both were flagged as high by `npm audit` on v0.3.5's dependencies. The embedded SPA is rebuilt with them.
- **`google.golang.org/grpc` 1.83.2.** Clears GO-2026-6443 (in an imported package; govulncheck finds no call path from cerbix).

### 🩹 Fixed

- **The Security workflow scans again.** `govulncheck` is pinned to v1.7.0, the newest release that runs on the repository's Go 1.25 toolchain; `@latest` (v1.8.0) needs Go 1.26 and had stopped installing, so nothing was being scanned. Three `golang.org/x/crypto` advisories (GO-2026-6355, GO-2026-6354, GO-2026-5932) remain until the Go 1.26 upgrade; govulncheck reports none of them as called.

### Upgrade notes

- No schema migration, no configuration change.

---

## [v0.3.5] - 2026-10-06

### ✨ Added

- **Structured Cobra CLI.** The command tree now provides grouped top-level help and detailed command-specific help. Documented commands, canonical flags, defaults, environment variables and gate/change result exit codes remain unchanged. Leaf commands reject previously ignored positional arguments and unsupported shorthand clusters with usage exit code 2 before side effects; cluster-looking string-flag values remain literal. A version JSON writer failure now reports `version:` and exits 1 instead of the native parser's silent exit 0; successful JSON still exits 0. Viper is not used.

- **Cross-brand identity and shell UX.** cerbix now uses the Sealed C default mark with custom-logo priority and contrast-safe instance accents. The SPA adds responsive navigation access, accessible overlay
  and focus behavior, atomic organization/project transitions, a stale-response-safe SearchBox, truthful Dashboard loading/no-data/error states, and explicit breadcrumb, theme and announcement semantics. Desktop
  layout, status colors, reliability formulas and backend/API contracts remain unchanged.

### Changed

- **Service burn rules need a short window of at least 300 s.** A service burn window ends at the sealed watermark, which trails now by the 120 s late-arrival grace plus up to a bucket, so a shorter short window could never — or only intermittently — contain sealed time. The API now refuses it with 400; monitor burn rules keep their 60 s floor. Rules stored earlier are not migrated and keep their behaviour until they are next saved (D-0267).

### 🔒 Security

- **Remote CLI URL errors redact credentials.** `gate check` and `change record` no longer echo a rejected `CERBIX_URL` value or parser detail that could contain embedded userinfo or query credentials.

### 🩹 Fixed

- **Cobra parser boundaries fail closed.** Commands must occupy their canonical raw positions; undocumented shorthand clusters (including `-hh=false` and `-hhh=false`) now fail with usage exit 2 before an executor or config/network access, while registered string-flag values remain literal. Version positionals, including `""`, take priority over unsupported clusters and malformed help before JSON encoding. Help assignments accept only exact lowercase `true`/`false`, not pflag aliases such as `1` or `t`; string-flag values remain literal. Ordinary positional and compound-help path errors precede any help policy; only then does any canonical false-help assignment win for ordinary commands regardless of repeated flag order; `version` keeps false-help as a compatibility no-op while any parseable true-help wins; compound help is idempotent; hidden completion protocols are unreachable; and the Windows mousetrap is disabled.

- **Architecture and operator documentation now follows the current runtime.** HTTP-pull diagrams use the real `/api/v1/agent/*` routes; heartbeat storage is described as adaptive and the PostgreSQL 15+ floor is separated from the repository's PostgreSQL 16 images; README build and deploy/change boundaries match the supported workflow; and the top-level configuration table includes the current service, audit, and expected-run ledger sections.

- **Wave 2 documentation closes the remaining domain and operator gaps.** Architecture/overview/README now cover the current-domain partial ERDs, operator recovery CLI, build/toolchain contexts, and shipped shell/brand behavior; docs-check adds guards against stale routes, queues, storage and heartbeat-ERD claims.

- **Instance branding and detail reads are fenced.** Custom accents choose readable `--accent-ink` values and clear all inline accent properties when removed. Incident Detail rejects stale-generation and
  foreign-project responses before publishing incident data or actions.

- **Service reliability materialization no longer globally sorts retained heartbeat history for
  carry-in.** The historical sample-and-hold lookup now performs one bounded, index-backed latest
  prior observation lookup per declared monitor, preserving the exact carry-in semantics while
  preventing a large retained history from consuming the Service materialization slice. This is a
  data-compatible change and requires no database migration.

- **SLA windows longer than raw heartbeat retention cover the whole window.** With the default 30-day `heartbeats.retention_days`, the 90-day SLA (and any window longer than a lowered retention) silently covered only the retained days. Availability now adds the daily rollup for days whose raw heartbeats were purged — on monitor and project SLA, the weekly SLA report, the 90-day uptime of a monitor-backed status-page component, and monitor burn windows. A window with no data older than its start still shows its number and says where the data starts: the UI marks it "since DD.MM.YYYY UTC", and the API adds `data_from`, `latency_from` (latency stays raw) and the public status-page field `uptime_since` (D-0268).

- **SLA "budget left" reads the budget, not all time.** An untouched 99.9 % budget showed 0 % and At risk because the view rendered `remaining_ratio` (a fraction of all time); it now shows 100 % and Meeting (D-0267).

- **Late heartbeats correct every sealed bucket they reach.** A heartbeat arriving behind the service watermark now repairs every sealed bucket up to the monitor's next observation, not only its own minute, and the repair runner makes progress on long ranges instead of retrying one oversized batch; a statement timeout at the tail of a slice no longer counts as a failure (D-0267).

- **A re-enabled push monitor is not instantly BAD in service reliability.** A ping from before the re-enable is no longer evidence, matching the monitor's own dead-man timer (D-0267).

### 🧪 Tests

- **Gate fixtures now match schema 109.** Test rows and assertions were aligned with the persisted
  policy source/owner fields, all-window fields, and the schema-109 payload limits. PostgreSQL 16
  declarative-partition and TimescaleDB normal/race `internal/store` suites pass.

### Upgrade notes

- This release contains no schema migration and does not require an offline database upgrade.
  Existing installations retain their current data and watermarks.
- Saving a service burn rule whose short window is below 300 s now returns 400; widen it to 300 s or
  more when you next edit that target.
- On plain PostgreSQL (no TimescaleDB), long SLA windows of large projects read noticeably slower
  than before (measured locally: a 500-monitor project's four windows about 2.1–2.5 s instead of
  about 1.1 s); TimescaleDB is unaffected in the same measurement (D-0268).

---

## [v0.3.0] - 2026-09-22

This minor release combines the status-page service-component repair from `iter-0181` with the
alert-routing tenant-boundary hardening from `iter-0182`, bounded audit retention from `iter-0184`,
project-level inherited release-gate policy from `iter-0185`, and worst-of-all-windows gate evaluation
from `iter-0186`, the evidence-driven onboarding journey from `iter-0187`, and the service-first public
status-page incident experience from `iter-0189`, hardened in `iter-0190`, plus the incident-aware
overall-status composition from `iter-0191`, hardened in `iter-0192`.

### ✨ Added

- **Bounded audit-log retention (iter-0184, FR-033 / NFR-027).** Strict instance-wide retention
  removes only database-clock-expired organization and global audit rows in fenced, bounded batches.
  The scheduler, metrics, alerts, recovery guidance, and migration index ship together; audit APIs
  and retained-history semantics do not change.

- **Project-level inherited release-gate policy (iter-0185, FR-034 / NFR-028).** Projects can
  define one versioned gate policy. A service resolves its effective document in explicit service →
  project → not-configured order, records the immutable source tuple in decisions and overrides, and
  exposes the result through API, CLI-compatible schema, metrics, and the Settings / service SPA.
  Editing a project policy revokes only overrides that inherited that project revision.

- **Worst-of-all-windows release-gate evaluation (iter-0186, FR-035 / NFR-029).** A schema-v2
  project or service policy can evaluate every configured standard SLO target in one snapshot. The
  decision keeps healthy and unhealthy windows together, applies BLOCK → unavailable → WARN
  precedence without averaging or early exit, persists complete per-window evidence, and renders
  mode switching, inventory, inherited policy, UNKNOWN and override states in the SPA.

- **Evidence-driven onboarding (iter-0187, FR-036 / NFR-030).** The Dashboard now offers a
  non-blocking organization → project → monitor → first persisted heartbeat guide. Progress is
  recomputed from tenant-scoped server facts, monitor creation stays in the existing typed form,
  push credentials remain on monitor detail, and UP or DOWN is accepted as the first useful result
  without mislabeling a failed target as healthy. Existing installations keep their normal KPI,
  availability and monitor-card Dashboard; manual re-entry opens only a compact setup summary.
  Automatic-dismissal preference is browser-local and scoped by user and selected tenant context.

- **Service-first public status pages (iter-0189, FR-037 / NFR-031).** Current service/component
  state now precedes incident detail. Active incidents render as compact, keyboard-operable
  full-row accordions with deterministic impact grouping only above eight rows, one lifecycle badge,
  one impact badge, truthful opened/updated metadata, a two-line latest-update preview, and the real
  timeline on expansion. Page-local affected-component relations support direct incident focus
  without exposing internal monitor, service, project, actor, update, or postmortem identifiers.

### 🩹 Fixed

- **Active status-page incidents can no longer coexist with a false green all-clear (iter-0191,
  hardened in iter-0192; FR-038 / NFR-032).** Public and authenticated-preview heroes compose
  measured component health with the existing public active-incident list in one pure frontend
  helper. Explicit `summary_state` owns the component truth and all-clear eligibility; the legacy
  summary fallback runs only when state is absent. Measured impairment or maintenance keeps its
  headline, while otherwise active incidents lead with count and order-independent worst impact.
  Major and Minor render warning attention, Critical renders danger attention, and impact `none`
  remains neutral rather than green. Complete supporting copy retains no-data, empty-page and
  unmeasured-component disclosure. Component rows, incident lifecycle, API/OpenAPI, persistence,
  cache, metrics, alerts, SLA/SLO and timestamp semantics remain unchanged.

- **Status-page post-close hardening is isolated in iter-0190.** The scheduled-maintenance title is
  restored to the logical heading hierarchy without changing its visual style. Backend incident
  projection now reuses one ordered page-local monitor/service index, and the SPA reuses one computed
  component-to-incident map for counts and navigation instead of repeatedly scanning both lists.
  The closed iter-0189 report remains an immutable delivery snapshot.

- **The scheduler readiness race gate is deterministic again.** Its live-leader test no longer
  cancels the scheduler before assertions or mistakes the startup fail-closed `ready=0` state for the
  intended evaluator-lag verdict. Cancellation and goroutine joining now happen in test cleanup, and
  the wait requires the specific `lagging` reason. Production scheduler behaviour is unchanged.

- **Status-page components can be bound to services again.** The API contract and SPA already sent
  `service_id`, and the store already persisted it, but the HTTP request decoder did not accept the
  field. Because unknown JSON fields are rejected, every valid service-backed component request
  failed as `400 invalid JSON body`. The handler now accepts `service_id`, validates both binding ID
  formats at the transport boundary, and returns the created component with its derived `service`
  source.

- **Binding failures now keep their correct HTTP meaning.** A missing or unauthorized monitor or
  service returns the same non-oracular `400 binding not found`; a status page deleted during the
  create transaction remains a real `404`; and database or infrastructure failures are logged and
  returned as `500` rather than being mislabeled as caller errors.

- **The live status-page regression cleans up after partial failures.** Its service fixture is now
  registered for cleanup immediately, so a page-create or response-decoding failure does not leave
  test data behind.

### 🔒 Security

- **Status-page binding ownership is now enforced transactionally by the store.** Monitor and
  service bindings must belong to the page's organization and, for project-scoped pages, to the
  page's project. A retained monitor/service pair must resolve to one compatible source project.
  HTTP and non-HTTP callers therefore use the same validation owner, without a separate
  monitor-only preflight that could drift or expose cross-tenant existence.

- **Alert-routing references are now same-project persistence invariants.** Monitor/channel links,
  escalation-policy targets, on-call schedule participants and updates, override channels, and
  frozen service-escalation snapshots are validated at store and schema boundaries. Updates match
  both object ID and project ID, and runtime escalation resolution carries the incident project
  through policy, schedule, and channel reads so a pre-existing malformed reference cannot deliver
  across projects.

- **Missing and foreign routing IDs share one generic client refusal.** The API maps the store-owned
  refusal to `400` without revealing whether an identifier exists in another tenant. No target ID is
  added to metrics or logs as a label.

### ⚙️ Upgrade notes

- Migration `00106_alert_routing_tenancy.sql` backfills project identity for relational routing
  edges, adds composite tenant foreign keys, and installs JSONB tenant guards for policies,
  schedules, and frozen snapshots. It deletes no heartbeat, incident, audit, or historical routing
  data and performs no silent repair.

- **The migration intentionally fails fast if deployed data already contains a cross-project
  routing reference.** Diagnose the offending row read-only, repair it explicitly, and rerun the
  migration; the runbook contains the operator procedure. Valid existing routing data requires no
  manual action.

- No configuration key or public API schema is removed. The status-page change makes the server
  honor the already-published `service_id` contract; valid same-project alert-routing behavior is
  unchanged.

<sub>`iter-0181` / D-0249 and `iter-0182` / D-0250 · full Go tests, targeted race, vet, build,
documentation checks and configured lint green · live status-page Playwright regression included in
71 passed / 1 skipped / 0 failed · PostgreSQL 16 migration and direct-SQL tenant regressions green,
including the full DB-backed `internal/store` package. `iter-0184` completed its delivery gates;
`iter-0185` and `iter-0186` pass their PostgreSQL migration/snapshot regressions, full Go and SPA
suites, generated-schema parity, Dockerized lint, build, docs checks, and the scoped live gate UI
Playwright suite. `iter-0191` / `iter-0192` pass 56 focused helper/component tests, 764 frontend tests,
full Go/race/build/vet/lint, generated API and embedded-SPA parity, and rebuilt-stack public/preview
Playwright at desktop and 430 px with exact copy, accessible heading and no horizontal overflow.</sub>

---

## [v0.2.0] - 2026-09-08

One defect, found by an independent reviewer about an hour after `v0.1.9` was published, and
repaired under its own iteration rather than left for the next one.

**Why a minor bump for one fix, and why this section was numbered twice.** It was released as
`v0.1.9.1` first, and that tag and release were withdrawn by the owner: a four-component version is
not semantic versioning, so tooling that orders by semver — GitHub's own "latest" among it — would
never have ranked it. The content is unchanged; only the number is. `v0.2.0` rather than `v0.1.10`
is the owner's choice, and the fix it carries is a behaviour restoration rather than an addition.

### 🩹 Fixed

- **An `async_canary` that declared a credential binding could not run at all.** Every dispatch was
  refused at the executor gate and the monitor reported nothing else.

  The scheduler nominated monitors for credential materialization by asking whether the monitor's
  TYPE carries a static credential schema. An `async_canary` has none — its bindings are declared
  inside the workflow document — so a canary with a declared binding took the plain branch and was
  stamped with a generation that carries no envelope, while the expected-field set named the
  binding's field anyway. The executor then refused the job, correctly, for a field the producer had
  never been asked to supply. **If you declared a binding on a canary in `v0.1.9`, it never ran**;
  after this release it runs, with no change to the monitor.

  The predicate the nomination asks is now a monitor-level one rather than a type-level one. The
  schema half of it is unchanged on purpose: the tempting definition — "expects at least one envelope
  field" — reads false for `promql`, which has a schema and no required field, and would have
  repaired one type by breaking another.

- **And Test Connection on such a canary now says what to do instead of failing far away.** The same
  substitution was made on the test path: it builds a generation-1 job with no envelope for any type
  whose credential requirement is decided by its schema, and a canary's is not. The pre-save refusal
  that a SYNTHETIC scenario binding has had since FR-028 — "save the monitor before testing it" —
  had no canary twin, so pressing Test on a canary with a binding produced a message about a missing
  envelope field from the far side of the dispatch. It now names the binding and the way forward,
  before any probe is attempted.

- **And the envelope could not be BUILT for such a canary either**, one level below the nomination.
  The digest that binds a credential to the exact execution asks for the canonical value of every
  binding key; for a canary those keys are the workflow document, the run key and each reference,
  and the value lookup had arms for a synthetic scenario and none for a canary — so it fell through
  to the credential-schema resolver, which refuses a type that has no schema. Sealing failed and the
  monitor was refused with a reason naming decryption, which points an operator at a key problem
  that does not exist. **This was found by writing the store/materializer/gate regression an independent
  reviewer refused to release without**; the nomination repair alone would have shipped the feature still
  broken.

- **No migration, no configuration change, no API change.** A canary that declares no binding, and
  every other monitor type, dispatches exactly as it did. The new refusal is a 400 on a path that
  previously reached a prober and failed there.

### Why no test caught it

Every test passed on the defective tree, including the full `-race` suite, the browser suite and the
geo topology suite. None of them dispatches a canary that declares a binding: the canary suites use
bindingless workflows and the credential suites use schema types. It is stated here rather than
quietly fixed because the gap is the useful part — a green gate is only evidence about what it
actually covers.

<sub>iter-0180, `D-0248` · full `-race` 33 packages exit 0 (`internal/store` 763.4 s) · `make dev-test`
70 passed / 1 skipped on an image rebuilt from this candidate tree · `make docs-check` OK · THREE defects,
one substitution: a type-level predicate answering a monitor-level question, in the nomination, in the pre-save test refusal and in the canonical value lookup the digest depends on · the third was found only by `TestACanaryBindingIsSealedIntoAGenerationThreeEnvelope`, which runs against the real materializer and the real executor gate and proves generation 3 + `EnvelopeV2` + the credential actually used — a store/materializer/gate seam, not an end-to-end one: it neither publishes nor probes · four regressions, each with its killing mutation — the nomination loop, and
the pre-save refusal whose canary arm was missing · the sibling was found by reading every product
call site of the type-level predicate against what it decides: eighteen sites, fifteen correct, two
already unions, one carrying the same defect · the nomination regression with its killing
mutation — restoring the old predicate fails the declared-binding case by name and leaves both
negative cases passing · what is NOT covered is recorded in `iter-0180` §4c and not softened: no single process holds the
scheduler, the store and the prober at once, and the live cases that exist today do not demonstrate a successful canary run</sub>

---

## [v0.1.9] - 2026-09-07

Everything since `v0.1.8`, in four parts and one set of fixes: the **typed external canary** and
the audit trail that were prepared under this number once before, the **truthful-rendering**
package, the **expected-run ledger**, and the **fifty-two repairs** an independent two-axis review
of this whole range then found in it.

**This heading was `[v0.1.9] - 2026-09-03` before, and it was withdrawn.** The tag had been created
and then deleted by hand before the review that gates it closed (`8ee023c docs(v0.1.9): the tag is
dropped, not moved, until the review closes`), while the dated heading outlived it and announced a
release that did not exist. It is back by the owner's decision, with the later work folded in and
the date moved to when that decision was taken.

**Why that history is kept here:** a version heading can make a claim falsely, and this one did.
The withdrawn heading announced a release whose tag had been deleted by hand, and the file went on
saying so for days. The record of that stays; the sentence that reported the repository's tag state
does not, because THIS SECTION IS THE RELEASE BODY — `.github/workflows/build.yml` publishes it
verbatim for the matching tag — and a release announcing that its own tag does not exist would be
the same defect wearing the opposite sign.

### Part 1 — the canary work, prepared under this number once before

Four things in one release, in the order the owner set: a **typed external canary** for async API
journeys, an **audit trail for writes that change something** — incidents and now monitors — the
**dependency sweep** that had been waiting behind both, and one small improvement that came last, an
**optional description on a monitor**. The canary is the largest single feature since FR-021 and it
ships **complete**: all six phases, including the capability announcement and the typed UI form that an
earlier draft of these notes listed as missing. No breaking change. Five migrations, all additive.

### ⚠️ Upgrade Notes

- **The order of a canary rollout no longer matters.** A canary reaches only an executor that
  ANNOUNCED it can run one, so declaring a canary before a region is upgraded is safe: the run is
  refused with one bounded DOWN per attempt — `no_capable_runner` when nothing there announced a canary
  runner, `capability_mismatch` when what is there speaks another version — and it starts working by
  itself when the executors arrive. An earlier draft of these notes told you to upgrade the region
  first; that instruction is retired, not merely relaxed.
- **An AMQP `worker` older than this release never receives a canary at all.** Canaries ride their own
  queue (`checks.canary.<kind>@<version>.<region>`), which only a current binary binds, and on the
  HTTP-pull transport a job carries the capability it requires while a claim carries what the agent
  declared. That is the point: in a mixed fleet the old executor cannot take a job it would fail.
- **A repeated incident acknowledgement is now a genuine no-op.** It used to rewrite the incident's
  `updated_at` on every retry. The acknowledger and the instant stay the FIRST ones, and the
  modification time no longer moves. If anything of yours sorts incidents by `updated_at` and relied on
  a re-acknowledgement bumping them, it will not any more.
- **Two identical Alertmanager deliveries that arrive at the same moment now both answer HTTP 200** —
  one reporting `opened: 1` (or `resolved: 1`) and the other `ignored: 1`. The loser of that race used
  to answer 500, while the sequential retry a millisecond later answered 200. If you alert on 5xx from
  the receiver, that source of noise is gone.
- **The `golang` build image moves to 1.27.0** and `docker/setup-buildx-action` to 4.3.0. Neither
  changes the language version in `go.mod`.

### ✨ Added

**A typed external canary for async API journeys (FR-029 / NFR-024)**

A new monitor type, `async_canary`, runs ONE asynchronous transaction end to end and reports it as an
ordinary monitor: submit, take a correlation id, await a terminal outcome, assert the declared fields,
validate the cleanup boundary — and return ONE heartbeat carrying up/down, total latency, the failed
stage and a bounded code class. It is declared in a Monitoring-as-Code bundle as a nested, typed
`workflow:` block with closed unions and no free-form field anywhere: no `settings` map, no JSON string,
and a key the schema does not name refuses the whole bundle by name.

- **The contract is a type, not a convention.** Two submit kinds (`http_json`, `multipart_fixture`), two
  completion kinds (`sse`, `poll_json`), two correlation sources, three assertion kinds, two restricted
  grammars, and every bound with a number. `{{ correlation_id }}` is legal in exactly one field — the
  completion URL — because nothing has produced an id at submit time.
- **Credentials are bindings, never values.** A binding is declared once under `workflow.secrets` and
  referenced by name at each position; the value is resolved at dispatch, delivered in the existing
  credential envelope, held in memory for one execution and wiped. A credential-bearing header accepts a
  binding and nothing else. **What is not protected, stated plainly:** a credential pasted into an
  ordinary header or under an innocuous body key is not detectable and is not refused — the same
  residual FR-028 named.
- **The URL policy is strict and has no off switch.** HTTPS only; loopback, link-local, private ranges
  and cloud metadata are refused AFTER DNS resolution and re-validated on every redirect hop. There is
  no setting that relaxes it, in v1 or as a hidden flag, because a flag reachable in production is the
  policy's own bypass — tests reach a local fixture through an injected dialer at the seam, never
  through a product option. The executor also drops EVERY binding-backed header on a cross-host
  redirect, which `net/http` does not do: it strips `Authorization` and has never heard of `x-api-key`.
- **One run per monitor, four per region**, decided by the scheduler at dispatch. A refused run writes
  one ordinary DOWN with a bounded reason (`region_saturated`, `already_in_flight`, `no_capable_runner`,
  `capability_mismatch`) and the monitor's own
  `failure_threshold` decides the flip, so the sample counts as unavailable in the SLI like any other
  DOWN. Every submit carries an `Idempotency-Key` derived from the monitor, its execution revision and
  the scheduled window — whether a second submit with that key creates a second task is the target's
  contract, not cerbix's.
- **Nothing it touches leaks.** No heartbeat, log line, error or metric label carries a URL, a body, a
  header value, a secret, the correlation id or the result object path.
- **New metrics** `cerbix_canary_stage_total` and `cerbix_canary_dispatch_refused_total`, both
  low-cardinality and carrying no monitor id, URL or correlation id.

**An executor receives a canary only if it announced it can run one** (the last of the six phases).
The announcement is a set of `<kind>@<version>` tokens, and an executor makes it from the runner it
actually has: a pull agent in its heartbeat and again on every claim, an AMQP worker by consuming
`checks.canary.[v3.]<token>.<region>`, and `--role=all` by construction. The scheduler dispatches only
into a region that announced the token the DOCUMENT needs, and a region that announced nothing gets
`no_capable_runner` while a version skew gets `capability_mismatch` — two reasons because the fix
differs: start a runner, or finish the upgrade. The filter is not treated as the whole barrier, for the
reason the credential envelopes already established: a capability CHECK does not stop a consumer from
consuming, so an incapable executor is made unable to RECEIVE the job — a queue it does not bind on
AMQP, and a per-claim capability filter on the pull transport.

**A canary is declared in the SPA, in a bundle, or through the API.** The typed form is typed only:
no JSON editor on the create view or the read view, the five stages laid out as stages, bindings as
stage 0, and every refusal met AT THE FIELD rather than as a 400 after Create. A saved canary reads
back into the same form, with the binding halves recombined from the document's marker and the flat
reference key's name.

**A monitor says what it is for.** A monitor carries an optional `description` — plain text, at most
200 characters counted as Unicode code points, so a Cyrillic sentence is as long as a Latin one to the
person writing it. It appears under the name on the monitor list (one line, the whole text as its
tooltip), as the beginning of a line on a dashboard panel, and in full on the monitor's own page; it is
editable on the create and edit forms with a live count, and declarable in a Monitoring-as-Code bundle.
Every monitor that exists reads back with an empty description and every surface renders exactly as it
did — the absence of an element is asserted per surface, not assumed. It is deliberately absent from
public status pages, notification payloads and search.

### 🔒 Security

**An incident write says who wrote it (FR-026 / NFR-021)**

FR-022 promised, as its invariant 14, that "every write is audited with actor and tenant, in the
mutating transaction". That was false of the PRODUCT rather than merely unimplemented: an incident
write left **no** `audit_logs` row, for a monitor incident or a service one. A member could resolve
someone else's incident, publish a postmortem or acknowledge a page, and the organization's audit trail
said nothing.

- **Every incident mutation made by a PRINCIPAL now writes exactly one audit row in the same
  transaction** — the manual create, the Alertmanager receiver's create and its resolve, a status
  change, a note, the first acknowledgement, and a postmortem create or update. A committed change
  without its row cannot exist, and a rolled-back one leaves none.
- **The vocabulary is five words** — `incident.create`, `incident.status`, `incident.note`,
  `incident.acknowledge`, `incident.postmortem` — and the target carries ids and both ends of a
  transition and **never a body**: no note text, postmortem text or alert annotation reaches the trail.
- **Machine writes are excluded by decision and enumerated**: the reconciler's auto-open and
  auto-resolve, the service auto-incident and its resolve, the `⚡ Context:` note, both `⏸ Suppressed:`
  writers, `🚀 Changes:` and `🕸 Impact:`. Their record is the incident's own timeline, which names
  `system` as the author. Auditing them would bury a tenant's log under a flapping service's heartbeat.
- **No read is added.** The rows appear in the organization's existing audit listing and never in the
  instance one. `docs/runbook.md` now answers "who resolved this incident" directly.
- Two AST guards hold the door surface, each driven by a fixture that contains the violation. The first
  version of one guard exempted the Alertmanager receiver by name — and the exemption hid the exact
  defect the requirement exists to prevent, because Alertmanager posts with a project-write token and a
  token is a principal.

**And a monitor write says who wrote it, by the same rules**

Creating, editing or deleting a monitor through the API or the SPA left no audit row either. It now
writes exactly one, in the mutating transaction, with three words — `monitor.create`,
`monitor.update`, `monitor.delete`.

- **The target names the document and never its contents**: the monitor's id, slug, type and region;
  `enabled true→false` when the write was a pause or a resume, because that is the edit an operator
  asks about; and, for an async canary whose workflow declares `cleanup.kind: none` with
  `acknowledged: true`, the clause `cleanup=none acknowledged` — which is what makes that
  acknowledgement visible in the trail, as its requirement promised. No config value, credential
  reference, target URL, scenario or workflow body appears in a target, for any type.
- **What the row says is read from the row the writer HOLDS**, not from what the caller passed: the
  `FOR UPDATE` statement for a delete, the returned row for an update. Independent review found the
  first version taking a whole monitor from the caller — a concurrent edit could make the audited region
  stale, and a careless caller could file the row under another project's organization. The delete door
  takes an id now, so there is nowhere to put a foreign project.
- **A monitor applied from a Monitoring-as-Code bundle writes no row**: it is a machine write, and its
  record is the bundle. Deleting a project leaves the organization's trail intact.

### 🔧 Changed

- **A pull monitor with a timeout past 30 seconds is no longer re-claimable mid-probe.** The agent's
  claim lease was hardcoded at 30 s, so any pull monitor slower than that could be handed to a second
  agent while the first was still working. The lease is now per job. This is older than the canary; the
  canary is what made it visible.
- `async_canary` joins the `monitors_type_check` database constraint. Every Go test passed while the
  real table refused the type, because no store test writes to it — a live E2E found it, and the type
  vocabulary is now asserted against the database itself so the next new type cannot repeat it.
- **A red CI job now names the tests that failed**, as annotations the check-runs API serves without
  repository-admin rights. Two failures that had been unreadable from outside turned out to be tests
  measuring the MACHINE rather than the product: one read a legitimate deferral of a partition drop —
  correct behaviour while any older transaction is open — as a crash that never happened, and one gave a
  repair slice two seconds and failed when the closing write missed it, where production keeps the range
  under a sixty-second lease and resumes. Both tests are corrected; no product code changed.

### 📦 Dependencies

Seven of the eight open dependabot branches, verified one group and one major at a time (iter-0170).

- go-modules: `rabbitmq/amqp091-go` 1.13.0 → 1.14.0, `google.golang.org/grpc` 1.83.0 → 1.83.1
- github-actions: `docker/setup-buildx-action` 4.2.0 → 4.3.0 (SHA-pinned)
- docker: the `golang` build image 1.26.6-bookworm → **1.27.0-bookworm**
- frontend: `@types/node` → 26.4.1, `eslint` → 10.9.1, `vue-tsc` → 3.3.11, and three MAJORS —
  `jsdom` 26 → **30**, `vite` 6.4 → **8.2**, `vue-router` 4.6 → **5.3**. The last two are one decision,
  not two: vue-router 5 declares `peerOptional vite@"^7.3.0 || ^8.0.0"` and will not install on Vite 6.
- **Not taken: TypeScript 7.** `vue-tsc` 3.3.11 cannot drive the native compiler port —
  `npm run type-check` dies with `ERR_PACKAGE_PATH_NOT_EXPORTED` before checking a file. Upstream of
  this repository; the bump waits for a `vue-tsc` that supports it.

The committed SPA snapshot (`internal/web/dist`) is regenerated with this: every asset filename hash
moved, because Vite 8 hashes differently.

### API · Metrics · Schema

- **API:** `Monitor.description` on read, create and update (`maxLength: 200`, counted as code points;
  omitted on update leaves it unchanged, `""` clears it, and a longer value is 400 naming the field).
  The monitor `config` description documents the `async_canary` `workflow` document and its
  `canary_secret_<binding>_ref` keys; the server canonicalizes the document on write, so an
  API-created canary and a bundle-declared one store byte-identical documents. The agent protocol
  gains one capability declaration in both directions: `workflow_kinds` in the heartbeat and
  `X-Cerbix-Workflow-Kinds` on every job claim, bounded and grammar-checked before it reaches a
  column.
- **Metrics:** `cerbix_canary_stage_total` and `cerbix_canary_dispatch_refused_total`, both
  low-cardinality and carrying no monitor id, URL or correlation id. The refusal metric's reasons are
  the four bounded ones a heartbeat can carry.
- **Schema:** five additive migrations — `00095` the canary in-flight lease, `00096` the per-job pull
  claim lease, `00097` `async_canary` in `monitors_type_check`, `00098` `pull_jobs.workflow_kind` (NULL
  for every job any agent may run), `00099` `monitors.description` (`NOT NULL DEFAULT ''`, which is the
  whole compatibility promise in one default). No index added: nothing reads by a description, and
  search over it was declined.

<sub>Decisions D-0218 … D-0234 · FR-029, NFR-024, FR-026 (+ its §10 monitor amendment), NFR-021 and
FR-030 DONE · iterations iter-0168 … iter-0173, all CLOSED, every range approved by the independent
reviewer · full `-race` suite green (33 packages), vitest 46 files / 514 tests, browser suite 66 passed
/ 1 skipped, geo topology suite 12 passed · hosted CI green on the pushed head, all seven jobs,
including `Backend (timescaledb hypertables)` — the job whose two failures D-0225 could not read until
the annotations step made a red run legible</sub>

### Part 2 — a rendering claims no more than the facts behind it (FR-031 / NFR-025)

Three surfaces drew two different states identically, so a reader could not tell them apart — and
one of them quoted availability over a range it had never stored.

- **The reliability timeline is on CLOCK TIME.** Cells come from the requested range at the rollup
  grain, so a step with nothing stored occupies its own real width in its own encoding instead of
  vanishing and letting its neighbours stretch over it. Five encodings that cannot be confused:
  `unknown` is a solid neutral slice (a decided verdict, never a status hue), `not-stored` is a
  hatch with an outline, and opacity means `provisional` and nothing else. Height carries QUANTITY.
  **A problem is never hidden:** a slice too small to draw is MARKED non-geometrically and named in
  the readout rather than being silently rounded away.
- **A segment states its STORAGE verdict and withholds availability while that storage is
  incomplete.** This closed a real defect in the old numbers: a segment could quote
  `availability 100%` over a range it never materialized. Coverage is still printed, as its own
  separately named fraction.
- **The Response time panel draws every heartbeat at its real timestamp** — including the
  zero-latency failures that used to be filtered out and disappear — as points only, with no
  connecting stroke and no fill, because neither can span time nothing was measured in. Absence is
  drawn POSITIVELY by an observation ruler: one tick per recorded check, and the empty spans
  between them are focusable and say only what is known.
- **The `/sla` objective card says which state it is in.** Read-only with an explicit Edit, a
  guarded save, the draft cleared on success, and both writers gated on their load generation — so
  a save that started under one project can no longer land under another.
- **NFR-025 — no timestamp is rendered without naming its zone, and it is enforced rather than
  fixed.** One mechanism, a NAMED RENDERER PER SUBJECT and deliberately no generic date formatter,
  with the UTC offset resolved AT the instant (a 30-day window in late March or October crosses a
  DST change, so this is the ordinary case). Identity stays UTC; presentation is local and always
  names its offset. **Every hand-rolled date site in the SPA is gone**: outside two modules — one
  for renderings, one for keys, wire values and HTML control values — no product file calls
  `toISOString` or pulls a field off a `Date` at all. The suite runs green at `TZ=UTC` and at
  `TZ=Asia/Yekaterinburg`, which is what makes that a fact rather than a claim.

<sub>Decisions D-0235 … D-0236, D-0246 · FR-031, NFR-025a/b/c DONE · iterations iter-0174 and the
NFR-025c half in iter-0178 · no Go code and no API change in the FR-031 half: all four surfaces are
the SPA and the storage verdict reads a field the payload already carried</sub>

### Part 3 — cerbix records that a run was expected (FR-032)

Until now a check that never ran left nothing behind. A gap in the heartbeats meant "we do not
know", and the product could not tell "the monitor was fine and nothing was due" from "a run was
due and never happened" — so no rendering could honestly connect two points across it.

- **An expected-run ledger.** The scheduler now persists the window it already computed:
  `expected_runs`, range-partitioned by `due_at`, one row per `(monitor, due window)`, with a
  `monitor_schedule` segment history behind it so a monitor whose interval changed is read against
  the interval that was in force. Every window ends in a verdict — covered, covered late, missed,
  withheld, reserved — and the ledger **withholds** rather than guesses whenever it cannot defend
  an answer.
- **RESERVE → PUBLISH → CONFIRM.** The window is recorded BEFORE the job leaves the process, and
  `issued_at` is written only by the CONFIRM that follows a successful publish. A running instance
  produced a false `expected_never_issued` under the older advance-then-publish ordering; this is
  the fix, and only the windows whose reservation was proved durable are published.
- **A fourth carrier generation that announces itself.** `checks.jobs.v4.<region>` and its
  HTTP-pull twin carry job identity; a region gets ledger-eligible jobs only where an executor has
  ANNOUNCED it can consume them, so a half-upgraded fleet degrades to "not eligible" instead of
  losing runs. Rolling back the migration REFUSES while generation-4 rows are pending rather than
  discarding them.
- **The panel may draw a connecting stroke again — but only across a span the ledger says was
  covered.** That is the whole point of the requirement: the stroke returns as a claim the product
  can defend.
- **Reading it:** `GET …/expected-runs` with a versioned cursor, a `ledger_from` fence so nothing
  before the ledger existed is presented as a missed run, retention that includes the DEFAULT
  partition, and an unlabelled HOT-ratio gauge sampled by the leader.

<sub>Decisions D-0237 … D-0245 · FR-032 DONE · iterations iter-0174 … iter-0177 · schema `00100`
`monitor_execution_revisions`, `00101` the generation-4 pull boundary, `00102` the ledger itself,
`00103` the reservation columns — all additive</sub>

### Fixed — two things only a live distributed stack could show

- **A credentialed Test Connection failed in the distributed topology with `no worker queue for
  region "core"`.** The API enforced credential envelopes and the core worker's config did not, so
  the API published on a carrier that worker had never bound. The two halves of one topology now
  agree, and a regression fails if they ever disagree again — in either direction, and also if the
  executor is handed the at-rest master key it must never hold.
- **Every generation-3 Test Connection was dead-lettered by the consumer bound to its own queue.**
  One function serves both envelope test carriers and its admission check compared against a
  hardcoded generation, so the newer carrier accepted nothing. Because the caller is answered only
  on success, this surfaced as a ten-second timeout reported as `no worker responded in region …` —
  the same message an empty region gives. The queue is the generation now, as it already was on the
  jobs path, and a table-driven regression publishes on every carrier an executor serves.

- **An envelope OLDER than its carrier defines was accepted on every path.** The mapping is
  explicit — carrier generation 2 carries envelope v1, generation 3 carries v2 — and the producer
  had implemented it exactly since generation 3 shipped, while every consumer enforced only a
  floor. So a generation-1 envelope on a generation-3 carrier opened normally and its credential
  reached the prober WITHOUT the execution-body binding that generation exists to add: the property
  that stops a credential being replayed against a different target. One owner holds the mapping
  now, the gate every executor crosses refuses a mismatch, and both AMQP consumers dead-letter it.
- **A refused dispatch is answered instead of being met with silence.** It used to publish nothing,
  so the caller waited out its RPC timeout and reported `no worker responded in region …` — the
  same sentence an EMPTY region gives, which made a refused delivery indistinguishable from a dead
  region. It now returns a typed reason immediately, from the same bounded vocabulary executors
  already answer with, and the poison body is still dead-lettered for inspection. **If you alert on
  Test Connection latency, refusals stop costing a full timeout.**
- **Every operator-typed timestamp control now names the zone it is read in.** Maintenance windows,
  gate overrides, backfill instants and the instance-silence deadline are entered in controls whose
  HTML value carries no offset, and they said only "Starts", "Ends", "Until", "from". The date
  ranges on the change and gate-decision views are read as UTC calendar days and said only
  "From"/"To". Each now states its interpretation, with the offset resolved AT the instant typed, so
  a window entered across a DST change is not labelled with the wrong one.

<sub>iter-0178, `D-0246` · `make dev-test-distributed` 11 passed / 1 skipped · geo topology 14
passed, including credentialed dispatch on both remote transports — a path no geo run exercised
before · `make secret-smoke` and `make mac-smoke` green · full `-race` 33 packages exit 0 ·
`iter-0178` CLOSED by the owner</sub>

### Part 4 — the repairs a two-axis review of this range found (audit gap package 3)

Fifty-two findings from an independent review of everything since `v0.1.8`, in seven clusters. The
package adds no requirement: it repairs FR-020, FR-026, FR-029, FR-030, FR-031/NFR-025 and FR-032,
which is why it carries an iteration number and no `FR-`. Three of the findings were P0.

#### ⚠️ Upgrade Notes

- **Migration `00104` can REFUSE the upgrade, deliberately.** It narrows the `pull_tests` carrier
  ceiling to generations 1–3 and stops with a count if the table holds a row at
  `protocol_version = 4`. No build emits a generation-4 TEST carrier, so such a row was not written
  by this product, and the migration will not discard it for you: silently deleting an unexplained
  row destroys the evidence of whatever wrote it. Nothing is lost when this happens — the database
  stays at `00103` — and `runbook.md` carries the query to inspect the rows and the reason the
  asymmetry with `pull_jobs` is correct.
- **Migration `00105` drops `expected_runs_job_idx`**, which served no query in the tree: every
  statement that mentions `job_id` also constrains `due_at`, and the primary key is
  `(monitor_id, due_at)`.
- **`ON DELETE SET NULL` column-list migrations: SIX, not five.** `00093` added the sixth when the
  reliability gate landed, and only the README and the refusal message were corrected then. Eight
  other statements — the overview, the runbook's count and its list, two rows of `status.md`, two
  passages of `decisions.md`, and a test comment — still said five. The PostgreSQL 15 floor itself
  is unchanged; what was wrong was every document's count of why.

#### 🩹 Fixed

- **A credentialed-by-SCHEMA monitor with no credential value was stamped with the wrong carrier**
  (P0). One producer branch skipped the stamp, so the ledger read those windows as `unknown` and
  coverage was lost, silently, for a whole class of monitors — probes ran and results correlated.
- **An external canary kept its binding headers across a scheme-downgrading redirect** (P0). The hop
  is now refused before any header operation, and the origin comparison includes the scheme, so a
  redirect from `https` to `http` on the same host and port is cross-origin rather than "the same
  place".
- **An undispatchable canary reported nothing at all** (P0). A canary in a region with no capable
  runner now flips the monitor DOWN through the ordinary result pipeline instead of sitting on a
  queue until its TTL — the indefinite pending the invariant forbids.
- **A canary workflow with no completion block dereferenced a nil pointer**, which one crafted
  message could use to take down a region's whole prober pool. It is refused structurally now.
- **The expected-run ledger's read API listed rows it declared unanswerable.** The retained floor
  ignored the DEFAULT partition, so rows stored there were returned by the list while
  `ledger_from` said the ledger could not speak for that span — two answers, one of them provably
  wrong. The retention cutoff is also midnight-aligned everywhere, matching the purge that drops
  partitions on that boundary.
- **A batch of expectation advances failed as a whole when one item was unrepresentable.** The
  healthy items reserve and publish; the rejected one is named in the log with its reason.
- **The reliability timeline drew cells wider than the windows they belonged to**, so a covered cell
  painted over the missed windows beside it and the pointer targets overlapped identically — the
  readout named a window the pointer was not over. Cell width now comes from the window grid, and
  each pointer target is bounded by half the space to its neighbour, so two targets can touch and
  never overlap.
- **An on-call rotation anchor moved by the viewer's offset on a cosmetic edit.** The control is
  pre-filled in the viewer's zone and saved back as an instant; CI now runs the frontend suite a
  second time in a non-UTC zone, without which the test proved nothing.
- **Six more rendering repairs**: a storage verdict printed from a series that had not been read; a
  panel subtitle describing strokes it had not drawn; a legend naming all observations where the
  figure was computed from measured ones; a timeout declared in scale from an unrelated average; a
  UTC day range that hid its clock; and a retention bound the API description had hardcoded.

#### 🔧 Changed

- **The carrier decision has one owner, and the pull-region exclusion one reader.** The scheduler
  held three independent resolvers for "what can this region's executors consume"; they now share
  one record, and a source guard fails by name if any of them goes back to reading the map directly.
- **Four guards were widened to what they claim.** The `Test…` citation guard reads Go comments in
  both spellings; the declared-door guard follows embedded interfaces at any depth and reports an
  element it cannot read rather than treating it as absence; the PG15 migration guard derives its
  sites from the tree instead of a hardcoded pair; and the rendering guard matches the locale
  formatter with or without `new`.

<sub>iter-0179, `D-0247` · 52 of 52 discharge rows built, each `behaviour` row with a recorded
killing mutation · independent review COMPLETE, 52 of 52, no open findings · full `-race` 33
packages exit 0 (`internal/store` 755.8 s) · `make docs-check` OK · SPA 683 tests at UTC and
`Asia/Kolkata` · `make dev-test` 70 passed / 1 skipped on an image rebuilt from the CLOSING tree,
verified by CONTENT rather than by build timestamp — the live server serves the closing SPA build
and answers the pre-E4 asset with the index fallback · `make geo-test` 14 passed,
run by the independent reviewer on a stack raised for him · `iter-0179` CLOSED by the owner, on his
word and not on the review's result</sub>

---

## [v0.1.8] - 2026-09-03

A credential inside a synthetic monitor's scenario used to be stored in cleartext, returned to every
principal who could READ the monitor, skipped by key rotation, and echoed into the heartbeat message
with the whole request URL whenever a step's transport failed. This release closes all four, in three
stages that were built and reviewed separately, and gives the editor a way to declare a credential
without ever typing one. It BREAKS a synthetic monitor that keeps a token in an authorization-style
header — read the upgrade note. No migration.

This was a **spec-versus-code defect, not a new feature**: `func-oncall-synthetic-pull.md` FR-SYN-1
already promised "encryption like the other types" and its §217 promised inclusion in `reencrypt`, and
D-0090 promised the failure message "never echoes bodies/headers". None of the three was true of the
code, and the SYN requirements had no rows in `docs/status.md` at all, which is how a false promise
survived unnoticed. They have rows now.

### ⚠️ Upgrade Notes

- **A synthetic monitor whose credential-bearing header holds a LITERAL now fails validation on its
  next write.** The affected headers are the finite credential-bearing set — `authorization`,
  `proxy-authorization`, `cookie`, `x-api-key`, `api-key`, `x-auth-token`, `auth-token`,
  `x-access-token`, `access-token`, `private-token` — whose value must now be exactly one
  `{{secret:<binding>}}` placeholder. **Existing monitors keep probing**: nothing re-validates on
  read, so the refusal appears the next time such a monitor is EDITED, and it names the step and the
  header without echoing the value. Move the token into the project secret inventory and reference it
  as a binding ([b3c99b6](https://github.com/teamlead-com/cerbix/commit/b3c99b6))
- **No migration, and no readiness coupling.** The scenario stays in `monitors.config`; only its form
  changes, to ciphertext. An instance with no `security.encryption_key` starts, reports ready and keeps
  probing every monitor it was probing: what it refuses is a scenario WRITE it cannot protect. Legacy
  plaintext scenarios stay plaintext until a key is supplied — that cost is stated rather than traded
  for an outage ([cc90e4a](https://github.com/teamlead-com/cerbix/commit/cc90e4a))
- **Probe failure messages changed shape for every monitor type, not only synthetic.** A transport
  failure now reads as a bounded class plus the target's host (`dns: no such host (api.internal)`)
  instead of Go's error text. If you have alert rules or dashboards matching on `heartbeat.msg`
  substrings, check them. Nothing in the product parses that field to make a decision ([e6a3db8](https://github.com/teamlead-com/cerbix/commit/e6a3db8))

### 🔒 Security

**A credential in a scenario is a secret at rest, on read, and in the record (FR-028 / NFR-023)**

- **Stage 0 — no probe result carries a request URL, for any type.** `net/http` embeds the request URL
  in every error it returns, so `Msg: err.Error()` published whatever the target's query string
  carried — reproduced on an ordinary `http` monitor and on `promql`, not only on synthetic. Every
  failure is now composed from a bounded class plus a host, asserted per type through the real prober
  registry with a secret planted in the URL, the query, a header and the body ([e6a3db8](https://github.com/teamlead-com/cerbix/commit/e6a3db8))
- **Stage 1 — the scenario is ciphertext at rest, and withheld from anyone who cannot write the
  monitor.** One secret set became three classifications by MEANING (encrypted-at-rest,
  write-only-on-read, writer-only-display) and the store reader became an explicit MODE named by what
  it decrypts. A viewer receives no scenario at all — not plaintext, not ciphertext — through a store
  call chosen after the authorization decision rather than by redacting a decrypted document. Key
  rotation covers scenarios, and an idempotent, compare-and-set, NON-fatal startup backfill converts
  existing rows ([cc90e4a](https://github.com/teamlead-com/cerbix/commit/cc90e4a))
- **Stage 2 — a declared credential is a NAMED BINDING resolved from the project inventory.** The
  document carries `{{secret:<binding>}}` and the secret's NAME lives in a flat config key,
  `scenario_secret_<binding>_ref`, so rename, delete-counting and rotation run on the path
  `password_ref` already runs on. The value is delivered in the credential envelope, substituted into
  the scenario by the executor, and the substituted copy is dropped when the probe ends ([b3c99b6](https://github.com/teamlead-com/cerbix/commit/b3c99b6))
- **A moved placeholder cannot survive a valid envelope.** The scenario and its reference keys became
  EXECUTION BINDING KEYS, so `EnvelopeV2`'s body digest covers the stored document: an attacker with a
  valid envelope who rewrites a step's URL produces a different document and the AEAD fails before any
  request. A binding therefore REQUIRES a body-bound envelope, and a region on an older carrier gets a
  per-monitor `carrier_too_old` rather than a job that looks protected and is not ([b3c99b6](https://github.com/teamlead-com/cerbix/commit/b3c99b6))
- **The binding belongs to a synthetic monitor and to nothing else**, decided once at the write
  boundary and gated in the store, in both derived key sets, and at the dispatch gate — which refuses
  rather than ignores such a job on any other type, permanently, on carrier integrity ([084b49d](https://github.com/teamlead-com/cerbix/commit/084b49d))
  ([4fdedff](https://github.com/teamlead-com/cerbix/commit/4fdedff))

**What this does NOT claim, stated because a security note that overstates is worse than none.** A
literal secret is not detectable by shape, so the enforceable rule is the header-NAME one. A credential
pasted into a header nobody would call a credential header, or into a body, is still legal: it is
encrypted at rest, withheld from viewers and kept out of probe results, and it travels to the prober
inside the ordinary job rather than in an envelope. Buying the stronger property needs a restrictive
typed request model for the scenario, which is an owner's decision and separate work — and a heuristic
over VALUES is refused rather than deferred ([900aa1b](https://github.com/teamlead-com/cerbix/commit/900aa1b))

### New Features

**Declaring a binding in the UI**

- **The synthetic monitor form has a Scenario secrets panel** above the steps: pick a project secret,
  name the binding, and the row then shows which secret fills it, where it is used, and the flat key it
  is stored as. A binding name is never displayed without the secret it resolves to ([3a67106](https://github.com/teamlead-com/cerbix/commit/3a67106))
- **A credential-bearing header stops being a free-text field.** Its value control is a binding
  selector from the first keystroke of the header name — empty and disabled with "Add a binding first"
  until one exists — so the rule is met before a token is pasted rather than after a failed save
  ([95ee945](https://github.com/teamlead-com/cerbix/commit/95ee945))
- **"Save before test" is stated at the button.** A scenario carrying bindings is deliberately not
  testable before it is saved: that path builds an unsaved monitor with no envelope, so a placeholder
  would travel to the target as literal text. The Test control is disabled with the reason and the way
  forward; a credential-free scenario still tests unchanged ([3a67106](https://github.com/teamlead-com/cerbix/commit/3a67106))
- **What is NOT protected is shown too**: a pasted-looking value in an ordinary header gets a hint
  offering the inventory — never a refusal, because cerbix cannot tell a credential from data there
  ([3a67106](https://github.com/teamlead-com/cerbix/commit/3a67106))

### Bug Fixes

- **A synthetic monitor could not be created from the SPA at all.** `canSubmit` required a target for
  every active type while the form deliberately hides that field for `synthetic` — whose
  `NeedsTarget()` is false — so **Create monitor was permanently disabled and unexplained**. Found by a
  new component test, and it survived because no unit test and no browser test had ever submitted this
  type ([3a67106](https://github.com/teamlead-com/cerbix/commit/3a67106))
- **The form's default scenario opened INVALID.** The scaffold shipped
  `Authorization: Bearer {{token}}`, which the new rule refuses, so merely choosing Synthetic
  produced a form whose own example could not be saved. It now demonstrates `extract` → interpolate
  with an id used in the next step's path, which is what `extract` is for ([95ee945](https://github.com/teamlead-com/cerbix/commit/95ee945))
- **A malformed binding reference was silently ignored.** `scenario_secret_Login_ref` — capitalised, so
  outside the grammar — meant the operator declared a binding, saw no error, and shipped a scenario the
  credential was never wired into. It is refused by name now ([084b49d](https://github.com/teamlead-com/cerbix/commit/084b49d))

### Improvements

**Documentation that stopped lying**

- **FR-SYN-1, NFR-SYN-2 and AC-SYN-2 corrected in place**, and the five SYN requirements given the
  `docs/status.md` rows they never had — including two gaps stated rather than implied: no test names
  the whole-scenario deadline, and no browser test puts a synthetic monitor on a GEO worker
  ([4e6def8](https://github.com/teamlead-com/cerbix/commit/4e6def8))
- **The binding key is documented in `openapi.yaml`** on all three monitor config schemas. The feature
  was API-reachable and undocumented, which makes it unusable rather than merely un-designed
  ([084b49d](https://github.com/teamlead-com/cerbix/commit/084b49d))
- **The runbook gained an FR-028 section** covering what is protected at rest, on read and in the
  record; the detection query and one-edit repair for a stale reference; and — as plainly — what is not
  protected ([258adb5](https://github.com/teamlead-com/cerbix/commit/258adb5))

**Repository hygiene**

- **The SPA build runs as the developer, not as root.** Every docker build wrote
  `frontend/node_modules` and its caches as root, so any tool later run by a developer failed with
  EACCES on a tree it owned nothing in — it stopped an independent reviewer from running the frontend
  tests at all. `make spa-snapshot` now passes `--user` and an in-container npm cache ([c321931](https://github.com/teamlead-com/cerbix/commit/c321931))
- **The first browser coverage a synthetic monitor has ever had** (`e2e/tests/synthetic-bindings.spec.ts`):
  declare a binding through the UI, meet the refusal, see the test blocked, save, and find the flat key
  and the placeholder on the wire with no value anywhere ([3a67106](https://github.com/teamlead-com/cerbix/commit/3a67106))

### API · Metrics · Schema

- **API:** the monitor `config` description documents `scenario_secret_<binding>_ref` and its rules on
  create, update and test; a `scenario_secret_*` key on any non-synthetic type is refused with 400
  naming the key; test-before-save answers 400 naming the binding for a scenario that declares one.
- **Metrics:** unchanged. A binding that cannot be materialized surfaces as the existing per-monitor
  reason (`carrier_too_old`, `missing_reference`, `decrypt_failed`), never as a readiness flip.
- **Schema:** no migration and no new column. `monitor_secret_refs` carries a binding through the same
  `setting_key` shape as `password_ref`. The scenario's VALUE in `monitors.config` becomes
  self-describing ciphertext, converted in place by the startup backfill.

<sub>15 commits · decisions D-0216 (+ addendum) and D-0217 · FR-028 and NFR-023 DONE, FR-SYN-1/2/3 and
NFR-SYN-1/2 given their first rows · iterations iter-0166 and iter-0167, both CLOSED and both approved
by the independent reviewer after five and four rounds · full `-race` suite green (33 packages, with
`internal/store` re-run idle to separate a pre-existing load-dependent FR-024 flake), vitest 38 files /
418 tests, browser suite 60 passed / 1 skipped</sub>

---

## [v0.1.7] - 2026-09-02

PromQL grew up: it is expressible in a Monitoring-as-Code bundle and can authenticate to a Prometheus
behind basic auth. One security fix rides with it, and it BREAKS a configuration that works today —
read the upgrade note first. No migration.

### ⚠️ Upgrade Notes

- **A monitor target may no longer carry credentials in its URL userinfo.**
  `https://user:pass@prom.internal:9090` is refused on every surface now, not only in bundles. It used
  to work — Go's `net/http` turns such a URL into an `Authorization: Basic` header on its own — and the
  password was stored as plaintext in `monitors.target`, which the API's redaction does not blank, so
  every VIEWER of the project could read it in the monitor list. **Stored monitors keep probing**:
  nothing re-validates on read, so the refusal appears the next time such a monitor is EDITED. Move the
  credential to the type's own settings (`promql` now has them) or to a target without userinfo before
  editing ([f827d96](https://github.com/teamlead-com/cerbix/commit/f827d96))
- **No migration, no configuration change.** A `promql` monitor with no `auth_mode` behaves exactly as
  before, at validation and at the dispatch gate — the default is resolved, never written, so no
  canonical hash moves and no monitor is rescheduled ([754e5dc](https://github.com/teamlead-com/cerbix/commit/754e5dc))
- **Worth knowing if you deploy the release BINARIES:** the `v0.1.6` assets were compiled with Go
  1.25.12, which carries seven known standard-library vulnerabilities this release closes by moving the
  pin. The container image was never affected — it is built on `golang:1.26.6` — so an installation
  running the image was not exposed by this ([be75d51](https://github.com/teamlead-com/cerbix/commit/be75d51))

### New Features

**PromQL: bundles and basic auth**

- **A `promql` monitor can live in a Monitoring-as-Code bundle.** It carries `query` — required,
  bounded at 1024 characters, never blank. The type was excluded because a 2026-08 classification
  grouped it with the credentialed types; the prober had in fact never had a credential slot, so what
  stood between it and a bundle was one typed field ([39245fe](https://github.com/teamlead-com/cerbix/commit/39245fe))
- **Optional HTTP basic auth against Prometheus**, through `auth_mode: none | basic`. `basic` requires
  a `username` and a credential — a project-secret reference in a bundle, value or reference in the
  UI/API — and the prober sends the header only when a username is configured, so an unauthenticated
  Prometheus is never handed an empty one. Bearer tokens and mTLS are deliberately NOT supported: basic
  is what Prometheus implements natively, and for anything else the answer remains a regional agent
  plus an unauthenticated path for the prober ([754e5dc](https://github.com/teamlead-com/cerbix/commit/754e5dc))
- **In the SPA:** the PromQL section gained an Authentication selector, a username field and the same
  credential control the database types use — value or project secret, with the dangling-secret warning
  ([05db534](https://github.com/teamlead-com/cerbix/commit/05db534))

### Security

- **The Go pin carries the standard-library fixes `govulncheck` asks for.** Under the version the
  workflows install from `go.mod` (1.25.12) it reported SEVEN called vulnerabilities — `crypto/tls` ×2,
  `net/http` ×2, `encoding/xml`, `encoding/asn1`, `html/template` — reached through ordinary product
  paths: the HTTP prober's `Client.Do`, the mailer's TLS handshake, the operational server's
  `ListenAndServe`. All seven are fixed in 1.25.13, and one line moves the scan AND the release
  binaries, because all three workflows read the version from `go.mod` ([be75d51](https://github.com/teamlead-com/cerbix/commit/be75d51))
- **The full-history secret scan is clean, without weakening it.** Its seven findings were read one by
  one and are fabricated test fixtures — two sequential-hex AES keys, the same two base64-encoded, and
  an `actor_label` in a committed CLI transcript, which is the server's derived name for a bearer and
  never the token. Nothing needed rotating. The allowlist entries are anchored to those exact literals,
  so any other high-entropy string in the same files still fails the scan ([7a9350d](https://github.com/teamlead-com/cerbix/commit/7a9350d))

### Improvements

**Correctness**

- **The file provider no longer conflates "has settings" with "is credentialed".** One entry point
  routes a type to the credential registry, to its own schema, or to an error naming the key — which is
  what the specification has said in words since the beginning ([39245fe](https://github.com/teamlead-com/cerbix/commit/39245fe))
- **A blank-after-trim `query` is refused.** A presence check accepts `"   "`, and a whitespace-only
  expression makes the prober report "no query configured" on every run: a monitor that is configured,
  scheduled and permanently meaningless ([754e5dc](https://github.com/teamlead-com/cerbix/commit/754e5dc))
- **A rejection reason is decided by a typed error, not by matching message text**, so a reworded
  validator can no longer silently change which reason a bundle is refused with ([754e5dc](https://github.com/teamlead-com/cerbix/commit/754e5dc))

**Repository hygiene**

- **The documented test command is the one that finishes.** CI has passed `-timeout 40m` since
  iter-0163 because `internal/store` needs about eleven minutes under `-race`; `make race`, `CLAUDE.md`
  and `AGENTS.md` did not, so a developer running the documented command met
  `panic: test timed out` naming whichever test was running — a name that sends the reader after the
  wrong bug ([9608fbf](https://github.com/teamlead-com/cerbix/commit/9608fbf))
- **Dependabot got quieter without hiding anything**: monthly instead of weekly, all MAJOR bumps in one
  PR per ecosystem instead of one each, lower open-PR limits, and a cooldown so a version released
  yesterday is not proposed today ([18e3564](https://github.com/teamlead-com/cerbix/commit/18e3564))
- **A roadmap exists** (`docs/roadmap.md`) and the PRD points at it; the red Security workflow is its
  first item ([6e89c84](https://github.com/teamlead-com/cerbix/commit/6e89c84), [1efd5dc](https://github.com/teamlead-com/cerbix/commit/1efd5dc))
- **A flake left the suite by being understood rather than retried.** A scheduler test waited on the
  gate pass's sink events and then asserted on the leader gauge, which the leadership loop publishes on
  an unordered path — so under load it read the state before the step-down landed. The assertion now
  waits for the signal it asserts on, with the same requirement and its own deadline ([aa3cbfb](https://github.com/teamlead-com/cerbix/commit/aa3cbfb))

### API · Metrics · Schema

- **API:** the monitor `config` description now names promql's settings (`query`, and with
  `auth_mode: "basic"` a username plus `password` | `password_ref`); a monitor target with URL userinfo
  is refused with 400 on create and update.
- **Metrics:** unchanged.
- **Schema:** no migration. `promql` joins the credential registry, so `monitor_secret_refs` covers its
  `password_ref` through the same normalization every credentialed type uses.

<sub>14 commits · decisions D-0145 (addendum) and D-0215 · no requirement row: the type boundary is
FR-017's, and extending it is an addendum to its decision rather than a new requirement · full `-race`
suite green under the new pin, browser suite 59 passed / 1 skipped, `govulncheck` and `gitleaks` both
clean</sub>

---

## [v0.1.6] - 2026-09-01

Two requirements that turn reliability facts into something a pipeline can act on: a **release gate**
that answers whether the error budget allows a deploy, and **change intelligence** that records the
deploy went and lets the service's own facts say what followed. Eighty-five commits since `v0.1.5`.

### ⚠️ Upgrade Notes

- **Two additive migrations, no data repair, nothing to stop.** `00093` creates the gate's policy,
  override and decision tables plus the partition registry; `00094` creates the change tables and adds
  `api_tokens.actions`. Run `cerbix migrate` with the new binary and start as usual — every role applies
  migrations on startup anyway. On a database where no service has a gate policy, nothing evaluates and
  nothing is written ([16eecaf](https://github.com/teamlead-com/cerbix/commit/16eecaf), [c6c74dd](https://github.com/teamlead-com/cerbix/commit/c6c74dd))
- **`00094` builds a UNIQUE index on `incidents`.** The constraint `(id, project_id)` is what lets an
  incident↔change link be tenant-safe by the schema rather than by a query. It is built
  non-concurrently and takes a brief exclusive lock on `incidents`; the guard skips the build entirely
  if an equivalent constraint already exists ([c6c74dd](https://github.com/teamlead-com/cerbix/commit/c6c74dd))
- **The scheduler leader gains one background pass.** Gate-ledger partition maintenance runs on its own
  fenced advisory session — daily partitions created a week ahead, dropped past
  `gate.decision_retention_days` (default 90). Watch `cerbix_gate_decisions_writable_horizon_seconds`
  and `cerbix_gate_decisions_partitions_pending_drop`; a healthy pass keeps the first well above zero
  ([a6a9915](https://github.com/teamlead-com/cerbix/commit/a6a9915))
- **Existing API tokens are unchanged.** The new `actions` allow-list is optional: omitted or `null`
  means the token's role decides, exactly as before. A token is only ever NARROWED by it — the list is
  intersected with the role, never added to it ([7260e68](https://github.com/teamlead-com/cerbix/commit/7260e68))
- **`gate.*` and `change.*` ship with defaults**, so no YAML edit is required. The ones worth knowing:
  gate decisions retained 90 days and purged hourly; change groups retained by whole identity; the
  record endpoint bounded at 300 requests/minute per process and 30 per principal ([16eecaf](https://github.com/teamlead-com/cerbix/commit/16eecaf),
  [c6c74dd](https://github.com/teamlead-com/cerbix/commit/c6c74dd))

### New Features

**Reliability Gate — a deploy asks whether the error budget allows it (FR-024)**

- **One call, one machine-readable answer.** `cerbix gate check --project <id> --service <id>` (or
  `POST /api/v1/projects/{p}/services/{s}/gate`) returns an observed `state` — `ALLOW`, `WARN`,
  `BLOCK`, `UNKNOWN`, `NOT_CONFIGURED` — an effective `action`, every matching reason and the evidence
  under it. The CLI's exit code follows the action (`0` allow/warn, `2` block, `4` not configured,
  `1` transport/auth), so a CI step is one command; credentials come from the environment only
  ([d926568](https://github.com/teamlead-com/cerbix/commit/d926568), [229b33e](https://github.com/teamlead-com/cerbix/commit/229b33e))
- **What blocks is declared, not guessed.** A per-service policy names ONE SLO window and assigns each
  clause of a closed vocabulary — budget exhausted, budget consumed over a threshold, page-burn firing,
  ticket-burn firing, an open service incident — to `block`, `warn` or `ignore`, with a mandatory
  `unknown_behavior` and a seal-lag bound past which the budget is UNAVAILABLE rather than quoted stale
  ([8cb12d6](https://github.com/teamlead-com/cerbix/commit/8cb12d6))
- **The gate derives nothing.** The service row, the policy, the active override, the report, the burn
  latches, the incident and the ledger write all happen in ONE `REPEATABLE READ` transaction whose
  first snapshot-bearing statement is the decision's `evaluated_at` — so a gate answer and the service
  page cannot disagree about the same instant ([8cb12d6](https://github.com/teamlead-com/cerbix/commit/8cb12d6), [b7518b9](https://github.com/teamlead-com/cerbix/commit/b7518b9))
- **An override changes the action and never the facts.** At most seven days, one active per service,
  bound to the policy revision, project-admin only; the decision still records the state that was
  observed and that somebody overrode it ([229b33e](https://github.com/teamlead-com/cerbix/commit/229b33e))
- **Every decision is an immutable ledger row**, in a daily-partitioned bounded table, readable by id
  after the service is renamed or deleted — the moment the evidence is actually wanted. Partition
  maintenance runs as a fenced pass with a 30-second lifecycle and ownership proved by marker rather
  than by OID ([a6a9915](https://github.com/teamlead-com/cerbix/commit/a6a9915), [24e901f](https://github.com/teamlead-com/cerbix/commit/24e901f))
- **In the SPA:** a `Release gate` card on the service page with the policy editor, the latest decision
  and the override panel; a `Gate decisions` browser with a server-side state filter and keyset paging;
  the by-id record; and the per-service override history. Opening a page never creates a decision — only
  a pipeline does ([9793758](https://github.com/teamlead-com/cerbix/commit/9793758), [84adac1](https://github.com/teamlead-com/cerbix/commit/84adac1), [3fc19e3](https://github.com/teamlead-com/cerbix/commit/3fc19e3))

**Change Intelligence — the pipeline says what it changed (FR-025)**

- **A change is a fact about time, not a catalog.** `cerbix change record` (or one `POST`) reports a
  `deploy`, `rollback` or `flag` in one of its phases — `started`, `succeeded`, `failed`, `cancelled` —
  under an external identity `(source, external_id)`, optionally naming the gate decision the release
  rested on. Phases are append-only and idempotent: an identical retry returns the original row, a
  contradictory one is refused by name, and two runners reporting different endings for one run cannot
  both pass ([c6c74dd](https://github.com/teamlead-com/cerbix/commit/c6c74dd), [74ce187](https://github.com/teamlead-com/cerbix/commit/74ce187))
- **The service timeline** is a bounded `[from, to)` read of change groups with an opaque cursor that
  never returns a group twice, each group carrying its live gate decision and the incidents it preceded
  ([7260e68](https://github.com/teamlead-com/cerbix/commit/7260e68))
- **Incident correlation says "preceded", never "caused".** When a service auto-incident opens, the
  changes within the correlation window on that service and on its `probable_root` upstreams are linked
  and named in one `🚀 Changes:` note. It is fail-open in both directions: the incident opens and
  resolves exactly as before whatever the correlation does ([7260e68](https://github.com/teamlead-com/cerbix/commit/7260e68), [3b43b70](https://github.com/teamlead-com/cerbix/commit/3b43b70),
  [f5654d7](https://github.com/teamlead-com/cerbix/commit/f5654d7))
- **Before/after SLI around a change**, computed from SEALED buckets through the same query the
  reliability page uses — never a second implementation. Each side is a figure, or withheld with the
  page's own word, or `pending` until the seal reaches it; a delta only when both sides are figures
  ([c6c74dd](https://github.com/teamlead-com/cerbix/commit/c6c74dd), [5cace76](https://github.com/teamlead-com/cerbix/commit/5cace76))
- **A CI token can be narrower than a role.** An optional `actions` allow-list on an API token is
  intersected with the role in `authz.Can`, so a pipeline token can be exactly "ask the gate, record a
  change" and nothing else ([7260e68](https://github.com/teamlead-com/cerbix/commit/7260e68), [a1cfe00](https://github.com/teamlead-com/cerbix/commit/a1cfe00))
- **In the SPA:** a `Changes` card beside the release gate with terminal-only marks on the facts strip,
  the timeline view, the comparison view, and `Preceded by` on the incident page ([d2e0f3c](https://github.com/teamlead-com/cerbix/commit/d2e0f3c),
  [42ae4ab](https://github.com/teamlead-com/cerbix/commit/42ae4ab))

**Notification channels are edited in place**

- **A channel's name and config are editable**, so rotating a bot token or a hook URL no longer means
  delete-and-recreate — which silently dropped every monitor link, escalation step and alert route
  pointing at the channel. A secret left blank keeps the stored value, because the API never sends one
  out; the merged config is validated, so an edit cannot leave a channel undeliverable ([3e76791](https://github.com/teamlead-com/cerbix/commit/3e76791))

### Improvements

**UI**

- **The alerting panel keeps an operator's unsaved edits** when a late prop arrives instead of
  discarding them ([dd83bfa](https://github.com/teamlead-com/cerbix/commit/dd83bfa))
- **The gate ledger's state filter is the server's**, so a page of results is a page of matches and the
  cursor continues the filtered set ([84adac1](https://github.com/teamlead-com/cerbix/commit/84adac1))

**Documentation & Gates**

- **Every surface now says what the product is.** D-0174's positioning — a service reliability platform,
  not "uptime & SLA monitoring" — reached the README at iter-0160 and stopped there; the CLI's help, the
  OpenAPI description, the overview, the onboarding doc, the systemd unit and the OIDC client all still
  carried the pre-FR-021 framing. Claims that the repository is private are gone with them; they told a
  reader to authenticate for things that need no authentication ([92edc5b](https://github.com/teamlead-com/cerbix/commit/92edc5b))
- **The PRD describes the product as it is now** — services, their incidents, their escalation ladder
  and change intelligence — and points at a roadmap that exists ([4066527](https://github.com/teamlead-com/cerbix/commit/4066527), [59d05c4](https://github.com/teamlead-com/cerbix/commit/59d05c4))
- **`make docs-check` compares the FR-025 acceptance map as a SET** and refuses the spellings the design
  retired, in the specification and in every living document ([056eff5](https://github.com/teamlead-com/cerbix/commit/056eff5), [b320290](https://github.com/teamlead-com/cerbix/commit/b320290))
- **The incident-audit gap has a requirement.** FR-026 / NFR-021 are specified and approved at revision
  four after three review rounds; no product code changes until the iteration opens ([9208171](https://github.com/teamlead-com/cerbix/commit/9208171))

### API · Metrics · Schema

- **API:** eleven gate routes (the decision, the policy CRUD with `expected_revision`, the override
  lifecycle and history, the project-scoped ledger read and listing); four change routes (record,
  timeline, compare, an incident's preceding changes); `ApiToken.actions`; `PATCH
  /api/v1/notification-channels/{id}` now accepts `name` and `config` as well as `enabled`; the
  service detail carries its `sla_targets` inventory.
- **Metrics:** the gate family — `cerbix_gate_decisions_total{state,action,overridden}`,
  `cerbix_gate_decision_duration_seconds` (this project's first histogram),
  `cerbix_gate_evaluate_rejected_total`, `cerbix_gate_evaluate_errors_total`,
  `cerbix_gate_maintenance_errors_total` and four ledger gauges; and the change family —
  `cerbix_change_correlations_total`, `cerbix_change_correlation_errors_total`,
  `cerbix_change_compare_total`, `cerbix_change_record_rejected_total` ([db16dfa](https://github.com/teamlead-com/cerbix/commit/db16dfa)).
- **Schema:** migrations `00093`–`00094` — gate policies, overrides, the daily-partitioned decision
  ledger and its ownership registry; `service_changes`, `incident_changes`, `api_tokens.actions`, and
  `UNIQUE (id, project_id)` on `incidents`.

<sub>85 commits · decisions D-0188…D-0214 · independent review: every FR-024 range approved, FR-025
approved as four effective slices plus the live-evidence correction · full account in
`docs/iterations/iter-0163.md`, `docs/iterations/iter-0164.md`, `docs/iterations/iter-0165.md`</sub>

---

## [v0.1.5] - 2026-08-28

### ⚠️ Upgrade Notes

- **Stop the outbox owners before migrating.** Roles `all`, `api` and `scheduler` run the outbox worker; `worker` and `agent` do not and can keep running. Run `cerbix migrate` once with the new binary, then start the owners. Migration `00088` hands ownership of a class of outbox rows to the database and cannot reach a delivery an old worker already has in flight. Skipping the stop loses nothing; it risks out-of-order delivery for at most one already-claimed batch (≤50 rows) per old owner ([fc6608d](https://github.com/teamlead-com/cerbix/commit/fc6608d), [88ec4ad](https://github.com/teamlead-com/cerbix/commit/88ec4ad))
- **Migration `00090` repairs incident data written by earlier versions.** Incidents resolved and then walked backwards, and service incidents stranded open after their alert ended, are resolved with a `🔧 Repaired:` timeline note. Two classes are reported in the migration output but deliberately left alone — member snapshots that may name a not-yet-governing revision, and auto-incidents with no monitor or service left — because fixing them would mean guessing at history. Queries and the manual procedure are in `docs/runbook.md`. On a database that never hit the races the migration is a no-op ([af7a7a2](https://github.com/teamlead-com/cerbix/commit/af7a7a2))
- **PostgreSQL 15 or newer is required.** 14 is not supported and will not be; `cerbix migrate` refuses before applying anything ([e53244b](https://github.com/teamlead-com/cerbix/commit/e53244b))
- **Armed services keep their coverage across the upgrade.** `00089` seeds delivery tracking as "delivered" for existing rows, so no member monitors start paging in the minute after the upgrade ([7a9e87d](https://github.com/teamlead-com/cerbix/commit/7a9e87d))

### New Features

**Service Alerting: Coverage Means Somebody Was Told**

- **A route must name a live channel.** A schedule pointing at a deleted or disabled channel no longer counts as a route; members keep paging instead of being silenced in favour of a replacement that can reach nobody ([fb9e94b](https://github.com/teamlead-com/cerbix/commit/fb9e94b), [08a8b31](https://github.com/teamlead-com/cerbix/commit/08a8b31))
- **An alert nobody can receive is withheld, not sent into the void.** Counted as `cerbix_service_alert_withheld_total{signal,reason}` with `unroutable` or `no_governing_revision`, and announced as soon as a route exists — on both the health and burn signals ([44dfdad](https://github.com/teamlead-com/cerbix/commit/44dfdad), [a3aecfc](https://github.com/teamlead-com/cerbix/commit/a3aecfc), [19d4943](https://github.com/teamlead-com/cerbix/commit/19d4943))
- **Coverage requires a delivered announcement.** A service suppresses its members only once its own alert *reached* at least one recipient — a channel row that exists is not a delivery, and a 500 from the only channel is not a delivery either ([7a9e87d](https://github.com/teamlead-com/cerbix/commit/7a9e87d), [5ec101b](https://github.com/teamlead-com/cerbix/commit/5ec101b), [35de54d](https://github.com/teamlead-com/cerbix/commit/35de54d))
- **Coverage follows the state the service is in.** A delivered DEGRADED announcement no longer covers a service that has since observed DOWN and is still confirming it ([6e6339f](https://github.com/teamlead-com/cerbix/commit/6e6339f), [46c50de](https://github.com/teamlead-com/cerbix/commit/46c50de))
- **An outage nobody heard about is announced again** once there is somebody to tell — channel deleted mid-flight, every send failed, or retries exhausted — with a fresh recipient list and a new episode. A partial delivery that reached some recipients is never re-sent to them ([23aa3cc](https://github.com/teamlead-com/cerbix/commit/23aa3cc), [425a59f](https://github.com/teamlead-com/cerbix/commit/425a59f), [2b2594c](https://github.com/teamlead-com/cerbix/commit/2b2594c))
- **One vocabulary for "why did my monitor page".** The service badge and `cerbix_alert_delegation_fail_open_total{reason}` are computed from the same clause evaluation. New values `no_owning_service`, `onset_pending`, `onset_undelivered`, `latch_inconsistent`; `stale_lease` on the burn arm now means an expired lease and nothing else ([18e3aef](https://github.com/teamlead-com/cerbix/commit/18e3aef), [3192ebb](https://github.com/teamlead-com/cerbix/commit/3192ebb), [6e0b6a4](https://github.com/teamlead-com/cerbix/commit/6e0b6a4), [4c4bae3](https://github.com/teamlead-com/cerbix/commit/4c4bae3))

**Service Escalation: Repeat Cadence**

- **Services can repeat the last escalation step.** `renotify_seconds` on the service — 0 is off and the default, otherwise 60..86400 — read live, so turning it down mid-incident takes effect immediately. Available in the UI, the API and monitoring-as-code bundles (`alerting.renotify_seconds`). Previously `repeat_last` on a service-attached policy did nothing ([90bf146](https://github.com/teamlead-com/cerbix/commit/90bf146), [425a59f](https://github.com/teamlead-com/cerbix/commit/425a59f))
- **An incident climbs the ladder it started with.** The escalation policy is snapshotted when the incident opens, so editing a policy mid-outage cannot re-time a page already in flight. Incidents open across the upgrade start their ladder at the upgrade instant instead of firing every overdue step at once ([0c6e5dd](https://github.com/teamlead-com/cerbix/commit/0c6e5dd), [d3f428f](https://github.com/teamlead-com/cerbix/commit/d3f428f), [118c55c](https://github.com/teamlead-com/cerbix/commit/118c55c))

**Outbox: Ordered and Bounded Delivery**

- **Incident webhooks are dispatched in order.** Every `incident.*` payload carries `seq`; the claim will not release an event while an earlier one for the same incident is undelivered, and a dead predecessor blocks too. Arrival order over the network is not promised — `(incident.id, seq)` is what lets a receiver dedupe and order, and the runbook describes two receiver strategies ([554e609](https://github.com/teamlead-com/cerbix/commit/554e609), [8ed191a](https://github.com/teamlead-com/cerbix/commit/8ed191a), [02bc005](https://github.com/teamlead-com/cerbix/commit/02bc005), [4762f1a](https://github.com/teamlead-com/cerbix/commit/4762f1a), [64349a0](https://github.com/teamlead-com/cerbix/commit/64349a0))
- **A delivery is bounded by the lease that authorised it.** A deposed worker can no longer keep an HTTP request or SMTP session open while the new owner sends the same event. The lease is measured in database time, the settle is never bounded, and a claim whose turn came after its lease is handed back with its attempt refunded ([b17e0e2](https://github.com/teamlead-com/cerbix/commit/b17e0e2), [425a59f](https://github.com/teamlead-com/cerbix/commit/425a59f), [2b2594c](https://github.com/teamlead-com/cerbix/commit/2b2594c))

### Improvements

**Incident Lifecycle**

- **`resolved` is terminal and status only moves forward**, enforced in the write rather than in a stale read. A plain comment keeps the current status instead of carrying whatever the client last saw ([b21b09f](https://github.com/teamlead-com/cerbix/commit/b21b09f), [183b9f8](https://github.com/teamlead-com/cerbix/commit/183b9f8), [451406b](https://github.com/teamlead-com/cerbix/commit/451406b))
- **Service incidents are a full lifecycle.** They announce open *and* resolve to webhooks and status-page subscribers, and resolve when their alert ends — including through disown and delete, which used to leave them open forever ([e405d85](https://github.com/teamlead-com/cerbix/commit/e405d85), [744980f](https://github.com/teamlead-com/cerbix/commit/744980f))
- **The postmortem names the declaration that governed the outage**, not the newest one; a foreign revision is refused ([0a8ba9b](https://github.com/teamlead-com/cerbix/commit/0a8ba9b), [335d4db](https://github.com/teamlead-com/cerbix/commit/335d4db))
- **Every incident write stamps its times after the row lock**, so a writer that waited cannot date its action before the wait ([3ad2a4b](https://github.com/teamlead-com/cerbix/commit/3ad2a4b), [5ec101b](https://github.com/teamlead-com/cerbix/commit/5ec101b))

**Status Pages**

- **A page, its feed and its subscriber mail agree on what the page reports.** A page made only of Service components used to show an incident and email nobody about it. One project axis now, with the subscriber query as its exact inverse ([c7ce059](https://github.com/teamlead-com/cerbix/commit/c7ce059))

**UI**

- **Search hits bring their workspace.** Opening a monitor or incident from another project switches to it, so edit controls are not hidden from a legitimate editor; detail views follow the URL when navigating between two of the same kind ([2dbc7ce](https://github.com/teamlead-com/cerbix/commit/2dbc7ce))
- **A partly unmeasured hour no longer renders green** on the Reliability card ([27c63f7](https://github.com/teamlead-com/cerbix/commit/27c63f7))
- **The service picker in status-page components works again**, and the escalation form says what "repeat last step" does on a service ([a26260d](https://github.com/teamlead-com/cerbix/commit/a26260d), [a331af0](https://github.com/teamlead-com/cerbix/commit/a331af0))

**Documentation & Gates**

- `make docs-check` compares the FR-021 invariant set in the spec against the discharge map exactly — missing, extra, duplicate or skipped numbers all fail; invariants 92–105 moved into the spec ([46c50de](https://github.com/teamlead-com/cerbix/commit/46c50de), [35de54d](https://github.com/teamlead-com/cerbix/commit/35de54d))
- Four documents that still described the product as it was before FR-022/FR-023 shipped are corrected, and a gate catches the class ([afc8cd1](https://github.com/teamlead-com/cerbix/commit/afc8cd1))

### API · Metrics · Schema

- **API:** `ServiceAlertPolicy.renotify_seconds`; alerting-state `reason` gains `onset_pending`, `onset_undelivered`, `latch_inconsistent`; `incident.*` webhook payloads carry `seq`.
- **Metrics:** new `cerbix_service_alert_withheld_total{signal,reason}`; `cerbix_alert_delegation_fail_open_total{reason}` also emits `error`, `record_failed`, `unspecified` for lookup-level failures.
- **Schema:** migrations `00085`–`00092` — incident escalation snapshots, `incidents.event_seq`, `CHECK ((status = 'resolved') = (resolved_at IS NOT NULL))`, `delivered_seq`/`undelivered_seq` on both service latch tables, `services.renotify_seconds`, `undelivered` as an episode close reason.

<sub>57 commits · decisions D-0175…D-0187 · independent review: product approved at `35de54d`, follow-on work at `eba2b69` · full account in `docs/iterations/iter-0161.md`</sub>

---

## [v0.1.5-beta.2] - 2026-08-19

Three defects found by running `v0.1.5-beta.1` in production rather than by a test. The first blocked the
upgrade outright.

### Fixed

- **PostgreSQL 15 is now enforced instead of assumed.** A production upgrade to `v0.1.5-beta.1` on
  PostgreSQL 14 applied `00061`…`00069` and died on `00070` with `syntax error at or near "("`: five
  migrations use the column-list `ON DELETE SET NULL (col)` form introduced in PG15. Every document, image
  and CI job already said 16, but nothing checked it and nothing said it out loud. `cerbix migrate` now
  reads `server_version_num` before the first file and refuses with the version, the requirement and the
  fact that nothing was applied. README, `runbook.md` and `overview.md` state the requirement; the runbook
  also carries the recovery note for a system left partially migrated (`00065` makes `monitors.slug` NOT
  NULL, which an older binary does not write).
- **A status-page component could not be created from a Service.** The service picker rendered a blank
  option AND carried no value, because the view read `sv.name`/`sv.id` from a list endpoint that answers
  `ServiceSummary` (the service wrapped with its rollup counts). An `as Service[]` cast on the load is what
  stopped the compiler from reporting it, and the test fixture repeated the same wrong shape, so six
  passing tests never saw it.
- **A stale claim on the service page.** The footer said availability, the error budget and the burn rate
  "arrive with the next iteration". They arrived in iter-0144 and the page already renders them; what was
  actually missing on a fresh service is sealed facts and a declared objective, which is what it says now.

---

## [v0.1.5-beta.1] - 2026-08-19

242 commits since `v0.1.0-beta.5`. This is the release where a **Service** becomes the object
reliability is defined on, measured for, and paged about — and where the product's own
positioning was corrected to match (**D-0174**).

### Added

- **Service reliability, phases 3–5 (FR-021 / NFR-016, D-0169)** — closed against an ENFORCED
  discharge map of 91 acceptance invariants and 24 required scenarios, each naming a test that
  exists; `make docs-check` fails if a number lacks a row or a row cites a test the tree lacks.
  - **dependency impact graph** — a same-project service DAG (schema-enforced tenancy, bounded,
    outside the declaration), symmetric open-time correlation into structured incident↔service
    links with 🕸 timeline notes. It annotates and links: it records **candidates**, never elects
    a culprit, and never suppresses or hides.
  - **status-page projection (§15.0)** — a component renders from ONE of three sources under a
    discriminator (`monitor`/`service`/`manual`) with the replaced binding kept dormant for
    revert. **Public-output change:** the page summary is worst-of-MEASURED plus an unmeasured
    count, and measurement ABSENT is the public status `no_data` — never `operational`.
  - **alerting ownership (§16)** — a Service can be the thing that pages, and its declared SLI
    members can stop delivering their own alerts for the same failure. Suppression is per
    SIGNAL (live health, sealed burn), per POLARITY (onset-like only; a recovery is never
    suppressed) and only while a replacement is demonstrably ARMED. Anything ambiguous **fails
    open** — the member pages.
  - **service burn alerting** — arbitrary long/short windows over one burn-math owner, with the
    hold matrix and the watermark every number was computed from.
- **Service incidents (FR-022 / NFR-017, D-0170, D-0171)** — an incident can be an incident OF a
  Service. At most one anchor, enforced by CHECK; opened in the SAME transaction as the
  announcement and resolved by its close; **never on a burn breach**; at most one open
  auto-incident per service; a member snapshot a postmortem can still name after the world moved;
  impact links through the service graph, with no link ever naming its own subject. Closed
  against 16 invariants + 16 scenarios.
- **Escalation for services (FR-023 / NFR-018, D-0172, D-0173)** — a Service with an escalation
  policy escalates its own auto-opened incident: steps from the incident's start, durable
  progress, acknowledgement or resolution ends it, every step names the SERVICE. The ladder
  **fails closed** where delegation fails open, and the service graph does **not** pause it.
  Closed against 16 invariants + 19 scenarios.
- **Project-level SLO objective** and an **instance-wide audit surface** for a global admin's own
  actions, which had been recorded for months and shown nowhere.
- **`job_id` correlation** end to end, and `observed_at` ordering that refuses a result older
  than the issue it answers.
- **A write path for a service's escalation policy** — the column existed since phase 5 and was
  reachable only at create time or from a file provider; a change to who gets woken is now
  audited with what moved, inside the mutating transaction.
- **`cerbix_service_incidents_total{action}`** and **`cerbix_escalation_steps_total{subject}`** —
  the on-call ladder had no metric at all before, only a log line.

### Changed

- **Positioning (D-0174)** — cerbix is a **service reliability platform**, not "uptime & SLA
  monitoring". The README states its NON-GOALS publicly, quoted from the specification: no
  arbitrary time-series queries, no generic telemetry, no query language, no metrics backend, no
  service catalog, no trace or log ingestion, and **no automatic root-cause analysis**.
- **`ServiceDetail.reliability`** stays `null` by design and now SAYS so: SLO, error budget and
  burn rate live on `GET …/services/{id}/reliability` with the honesty context a bare number
  would lack. The previous description claimed they were unbuilt.
- **Dependencies** — `golang.org/x/crypto` 0.55.0, `x/net` 0.58.0, `x/text` 0.41.0; build image
  golang 1.26.6; pinia 4.0.3; and four frontend majors (`@vitejs/plugin-vue` 6, `npm-run-all2` 9,
  `unplugin-auto-import` 21, `@vueuse/core` 14), each merged and verified one at a time.

### Fixed

- **A public leak found by reviewing our own invariant:** `Incident.PublicRedacted` cleared
  `project_id`, `monitor_id`, the external key and the ack actor — and not the `service_id` added
  days earlier, so every unauthenticated render of a page with a service incident shipped the
  service's internal UUID.
- **CI had never run on this line of work**: tests triggered only on `pull_request`, `docs-check`
  ran only by hand, one storage mode was covered, and readiness was awaited with `pg_isready`,
  which this project's own discipline calls a non-barrier. All four repaired.
- **Two flaky tests fixed at their cause**, not re-run: a fence test that bet a budget refusal on
  5ms of wall clock (2 failures in 12 runs under load), and scheduler telemetry waits that
  asserted more series than they waited for.

### Migrations

24 new migrations (`00061`…`00084`), forward-only and applied automatically by every role.

### Compatibility

FR-021 §17 makes backward compatibility an acceptance criterion, not a footnote: zero Services is
a valid installation state, every existing Monitor stays valid without a service, bundle format 1
stays valid, existing composites and monitor SLOs keep their semantics. **The one intentional
break is the public status-page output** described above — a consumer that read `operational` for
an unmeasured component will now read `no_data`.

---

## [v0.1.0-beta.1 … v0.1.0-beta.5] — released 2026-07-25 … 2026-08-12

> **Corrected on 2026-08-19.** This block sat under `[Unreleased]` while its contents were
> shipping across the five `v0.1.0-beta.*` tags — nobody moved it out. It is relabelled rather
> than rewritten, because it is a record of what happened, not a plan. The per-beta split is
> not reconstructed here: the tag messages carry it, and inventing a division after the fact
> would be a worse claim than admitting the block covers the whole beta train.

### Added
- **Geo-Distributed HTTP Pull Agent** (`--role agent`) with Long-Polling (`LISTEN/NOTIFY`), Edge Ring-Buffer (`bufferCap=10000`), and historical backfill (`POST /agent/backfill`).
- **Observability for Pull Transport**: Prometheus gauges `cerbix_pull_jobs_pending{region}` and `cerbix_pull_agent_lag_seconds{region}` with automatic lagging alerts.
- **Database Agent Tokens**: Table `agent_tokens` and Admin API (`POST/GET/DELETE /api/v1/agent-tokens`) for issuing, listing, and revoking agent tokens without redeploy.
- **Region Scoping**: Enforcement of `monitor.region == agent.region` on `/agent/results` and `/agent/backfill` (403 Forbidden on mismatch).
- **16 Prober Types**: Added probers for PostgreSQL, MySQL, Redis, RabbitMQ, PromQL, gRPC, WebSocket, SSH, DNS, TLS cert expiry, Composite, and Synthetic multi-step HTTP scenarios.
- **On-Call & Escalation Engine**: Escalation ladders, on-call schedules with vacation overrides, and acknowledge-to-stop incident handling.
- **Prometheus Alertmanager Receiver**: Inbound webhook receiver (`firing` -> auto-incident, `resolved` -> auto-close by fingerprint).
- **Instance Settings Framework**: Database singleton `instance_settings` for branding, auth policies, SMTP mailer, and global silence toggle.

### Changed
- **OIDC Provider Independence**: Identity provider is now any OpenID Connect issuer (Keycloak, Auth0, Okta, Google, Entra ID) discovered via `oidc.issuer`.
- **Database Schema**: Renamed `keycloak_sub` to `oidc_sub`.
- **Heartbeat Retention & Partitioning**: Switched `heartbeats` to native daily RANGE partitioning with automatic retention purging (`retention_days`).

### Security
- **SSRF Guard**: Prober target resolution validated by [`prober.Guard`](internal/prober/guard.go), blocking cloud metadata (`169.254.169.254`) and link-local ranges by default.
- **AES-256-GCM Secrets at Rest**: Keyring encryption for webhook secrets and channel credentials with zero-downtime key rotation (`cerbix reencrypt`).

---

> **Note on the two entries below.** `v0.35.0` and `v0.10.0` belong to an EARLIER numbering
> scheme and correspond to no git tag in this repository — the tag line is `v0.1.0-beta.*`.
> They are kept because they document real work; treat their version numbers as historical
> labels, not as releases anybody can check out.

## [v0.35.0] - 2026-08-01

### Added
- **Global Search**: Tenant-scoped search endpoint (`GET /api/v1/search`) across monitors, projects, and incidents.
- **p95 Latency**: SLA reporting enriched with `p95_latency_ms` via `percentile_cont(0.95)`.
- **UI 1:1 Design Sync**: Vue 3 SPA views rebuilt matching modern dark-theme design artifacts with bespoke inline-SVG charts.

---

## [v0.10.0] - 2026-07-25

### Added
- **Transactional Outbox**: Outbox delivery pipeline for notifications and incident webhooks with exponential backoff and dead-letter queue.
- **SLA & SLO**: Error budgets, maintenance window exclusion, and daily availability rollup aggregation.
- **Single Binary Multi-Role Execution**: `--role all|api|scheduler|worker` process execution model.
