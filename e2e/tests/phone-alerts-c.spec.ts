import { test, expect } from "./fixtures";
import type { APIRequestContext, APIResponse, BrowserContext, Page } from "@playwright/test";
import { existsSync } from "node:fs";
import { E2E_WORKSPACE } from "./helpers";

// FR-041c (phone alerts, part c) against the live dev stack: a monthly quota stops a delivery and
// hands it to the fallback channel, one fallback message per event and fallback channel, quiet hours
// defer an alert and let a critical one ring through, a project's own provider block, the instance's
// switch as the master switch, and a channel that is a fallback is not deleted.
//
// NO REAL PROVIDER IS EVER CALLED. The instance's telephony is pointed at the provider stub of
// docker/phone-stub (service `phonestub`, started by `make dev-up`) as a generic HTTP SMS gateway, as
// part (a) does; the project's own block is a generic gateway at another path of the same stub; the
// fallback is a webhook channel whose URL is a third path of the stub, so every fallback message is
// recorded there and read back via /_stub/messages. beforeAll REFUSES to run when the stack's
// telephony names any other gateway or a Twilio account that is not part (b)'s. afterAll puts the
// telephony settings — quotas included — back as it found them.
//
// Two people, no new sign-in: the admin (the suite's stored session) does everything an operator
// does; the PERSON on call is the Keycloak fixture user (testuser@example.com), whose session
// auth.setup.ts stores beside the admin's when it provisions that user. The person's own number, its
// verification code and its quiet hours are written through the person's session; the `user` phone
// channels are addressed to it, and it is made a viewer of this run's projects so that it is an
// eligible recipient (§4.3). Nothing here signs in or calls /auth/logout, for either session.
//
// Codes: ONE verification code, the person's — so it counts against testuser's hourly budget, and
// the admin's stays with parts (a) and (b) (3 per requester an hour). `make dev-ready-single` resets
// both users' code rows before every dev-test (e2e/seed/e2e-phone-reset.sql). Every run uses a fresh
// random number.
//
// The stub's records are shared with parts (a) and (b): the three files run serially (workers: 1),
// this one clears the records before and after, and makes no assumption about what ran before it.

const BASE = process.env.CERBIX_URL || "http://localhost:8080";
const STUB = process.env.PHONESTUB_URL || "http://localhost:8026";
const STUB_IN_STACK = "http://phonestub:8026/";
const ADMIN_SESSION = ".auth/admin.json";
const PERSON_SESSION = ".auth/oidc-user.json";
const PERSON_EMAIL = "testuser@example.com";

// Three paths of the one stub: the instance's gateway (part (a)'s), the project's own gateway, and
// the webhook fallback.
const INSTANCE_PATH = "/sms";
const PROJECT_PATH = "/phonec-project-sms";
const FALLBACK_PATH = "/phonec-fallback";
const BODY_TEMPLATE = '{"to": "{{to}}", "from": "{{from}}", "text": "{{text}}"}';
// Part (b)'s Twilio SID mark: a SID that carries it is that spec's own, made up at run time.
const SID_MARK_B = "e2eb0b";

const stamp = Date.now();
const PERSON_NUMBER = `+1555${String(Math.floor(Math.random() * 1e7)).padStart(7, "0")}`;

const PREFIX = "e2e-phonec-";
const PROJ_QUOTA = `${PREFIX}quota-${stamp}`; // quota, fallback, quiet hours deferred, fallback_in_use
const PROJ_CRIT = `${PREFIX}crit-${stamp}`; // default impact critical: rings through quiet hours
const PROJ_OWN = `${PREFIX}own-${stamp}`; // its own provider block
// Phone channels are named so that "a" sorts before "b": the fallback's lines follow the names.
const CH_A = `${PREFIX}a-${stamp}`;
const CH_B = `${PREFIX}b-${stamp}`;
const CH_HOOK = `${PREFIX}hook-${stamp}`;
const CH_CRIT = `${PREFIX}crit-sms-${stamp}`;
const CH_OWN = `${PREFIX}own-sms-${stamp}`;
const MON_QUOTA = `${PREFIX}quota-down-${stamp}`;
const MON_QUIET = `${PREFIX}quiet-down-${stamp}`;
const MON_CRIT = `${PREFIX}crit-down-${stamp}`;
const MON_OWN = `${PREFIX}own-down-${stamp}`;
const MON_OFF = `${PREFIX}off-down-${stamp}`;

const CODE_TEXT = /^\[cerbix\] Your verification code is (\d{6})\. It expires in 10 minutes\.$/;
const QUOTA_LINE = (name: string) => `📵 Not phoned via "${name}": the monthly phone quota is spent. Sent here as its fallback.`;
const QUIET_LINE = "📵 Not phoned: quiet hours. Sent here as a fallback.";
const WEBHOOK_KEYS = ["event", "monitor", "monitor_id", "project_id", "text", "up"];

type StubRecord = { seq: number; method: string; path: string; content_type: string; to: string | null; text: string | null; body: string };
type Hook = { event: string; monitor: string; monitor_id: string; project_id: string; up: boolean; text: string };

// ── state shared by the serial tests ────────────────────────────────────────────────────────────
let api: APIRequestContext;
let original: any = null; // the stack's telephony view before the run
let guardPassed = false;
let orgID = "";
let person: APIRequestContext; // the person's own session
let personID = "";
let personMask = "";
const memberships: { project: string; id: string }[] = [];
let personBrowser: BrowserContext | null = null; // the person's browser, while test 3 runs
const projects: Record<"quota" | "crit" | "own", string> = { quota: "", crit: "", own: "" };
const channels: Record<"a" | "b" | "hook" | "crit" | "own", string> = { a: "", b: "", hook: "", crit: "", own: "" };
const monitors: Record<"quota" | "quiet" | "crit" | "own" | "off", string> = { quota: "", quiet: "", crit: "", own: "", off: "" };
const incidents: Record<"quota" | "quiet" | "crit" | "own" | "off", string> = { quota: "", quiet: "", crit: "", own: "", off: "" };
let quotaDeliveries: { a: string; b: string } = { a: "", b: "" };

async function readJSON(r: APIResponse) {
  const text = await r.text();
  return text ? JSON.parse(text) : null;
}
async function aget(path: string): Promise<any> {
  const r = await api.get(path);
  expect(r.ok(), `GET ${path} -> ${r.status()} ${await r.text()}`).toBeTruthy();
  return (await readJSON(r)) ?? [];
}
/** A write as the person, through its own session. */
async function psendOK(method: "PUT" | "POST" | "PATCH" | "DELETE", path: string, data?: unknown) {
  const r = await person.fetch(path, { method, data });
  expect(r.ok(), `${method} ${path} (person) -> ${r.status()} ${await r.text()}`).toBeTruthy();
  return readJSON(r);
}
function asend(method: "POST" | "PUT" | "PATCH" | "DELETE", path: string, data?: unknown) {
  return api.fetch(path, { method, data });
}
async function asendOK(method: "POST" | "PUT" | "PATCH" | "DELETE", path: string, data?: unknown) {
  const r = await asend(method, path, data);
  expect(r.ok(), `${method} ${path} -> ${r.status()} ${await r.text()}`).toBeTruthy();
  return readJSON(r);
}

async function stubRecords(): Promise<StubRecord[]> {
  const r = await api.get(`${STUB}/_stub/messages`);
  expect(r.ok(), "the phone stub answers").toBeTruthy();
  return (await r.json()) as StubRecord[];
}
/** The webhook fallback messages the stub recorded for one monitor's DOWN. */
async function hooksFor(monitorName: string): Promise<Hook[]> {
  return (await stubRecords())
    .filter((m) => m.path === FALLBACK_PATH)
    .map((m) => JSON.parse(m.body) as Hook)
    .filter((h) => h.monitor === monitorName && h.up === false);
}
/** Exactly one fallback message for the monitor's DOWN, and still one a few seconds later: a second
 *  copy sent late would otherwise pass unseen. */
async function onlyOneHook(monitorName: string, what: string): Promise<Hook> {
  let hooks = await hooksFor(monitorName);
  expect(hooks, what).toHaveLength(1);
  for (let i = 0; i < 5; i++) {
    await new Promise((r) => setTimeout(r, 1_000));
    hooks = await hooksFor(monitorName);
    expect(hooks, `${what} — still one after ${i + 1} s`).toHaveLength(1);
  }
  return hooks[0];
}
/** The SMS the stub recorded at `path` for one monitor's DOWN. */
async function smsFor(path: string, monitorName: string): Promise<StubRecord[]> {
  return (await stubRecords()).filter((m) => m.path === path && (m.text ?? "").startsWith(`[cerbix] DOWN ${monitorName}`));
}

/** The instance's telephony as this run wants it: the stub's gateway, everything else as found. */
function telephonyBody(over: Record<string, unknown> = {}) {
  const o = original ?? {};
  return {
    enabled: true,
    provider: "generic_http",
    generic_http: {
      method: "POST", url: `http://phonestub:8026${INSTANCE_PATH}`, content_type: "application/json",
      body_template: BODY_TEMPLATE, from: "CERBIX", response_code_field: "",
    },
    public_base_url: "http://localhost:8080",
    voice_language: o.voice_language || "en-US",
    sms_encoding: o.sms_encoding || "transliterate",
    sms_max_segments: o.sms_max_segments || 2,
    storm: { per_incident_per_hour: 5, per_number_per_hour: 20 },
    quota_sms_segments: null,
    quota_call_minutes: null,
    project_quota_sms_segments: null,
    project_quota_call_minutes: null,
    confirm_unroutable: true,
    ...over,
  };
}

async function openInProject(page: Page, projectID: string, path: string) {
  // The workspace is remembered per browser; point it at the wanted project first.
  await page.goto("/settings?tab=phone");
  await page.evaluate(
    ([o, p]) => {
      localStorage.setItem("cerbix.org", o);
      localStorage.setItem("cerbix.project", p);
    },
    [orgID, projectID] as [string, string],
  );
  await page.goto(path);
}
async function openIncident(page: Page, projectID: string, incidentID: string) {
  const activity = page.waitForResponse((r) => r.url().endsWith(`/api/v1/incidents/${incidentID}/phone-activity`));
  await openInProject(page, projectID, `/incidents/${incidentID}`);
  expect((await activity).status()).toBe(200);
  const panel = page.getByTestId("incident-phone-panel");
  await expect(panel).toBeVisible();
  return panel;
}
function channelRow(page: Page, name: string) {
  return page.locator(`[data-testid="channel-row"][data-name="${name}"]`);
}

/** A paused TCP monitor that fails at once, linked to `chans`, then resumed. */
async function failingMonitor(projectID: string, name: string, chans: string[]) {
  const id = (await asendOK("POST", `/api/v1/projects/${projectID}/monitors`, {
    name, type: "tcp", target: "127.0.0.1:1", region: "core",
    interval_seconds: 30, timeout_seconds: 5, retries: 0, failure_threshold: 1,
    confirm_interval_seconds: 0, auto_incident: true, renotify_seconds: 0, enabled: false,
  })).id as string;
  for (const ch of chans) {
    const link = await asend("POST", `/api/v1/monitors/${id}/notifications`, { channel_id: ch });
    expect(link.status(), await link.text()).toBe(204);
  }
  await asendOK("PATCH", `/api/v1/monitors/${id}`, { enabled: true });
  return id;
}
async function waitIncident(projectID: string, monitorID: string): Promise<string> {
  await expect
    .poll(async () => (await aget(`/api/v1/monitors/${monitorID}`)).status, { message: "the monitor goes down", timeout: 150_000, intervals: [2_000] })
    .toBe("down");
  let id = "";
  await expect
    .poll(async () => {
      const inc = (await aget(`/api/v1/projects/${projectID}/incidents`)).find((i: any) => i.monitor_id === monitorID && i.status !== "resolved");
      id = inc?.id ?? "";
      return id !== "";
    }, { message: "the monitor's auto-incident opens", timeout: 60_000, intervals: [2_000] })
    .toBe(true);
  return id;
}
/** The incident's delivery on `channelID`, once `ready` holds for it. */
async function deliveryOn(incidentID: string, channelID: string, ready: (d: any) => boolean, what: string) {
  let found: any = null;
  await expect
    .poll(async () => {
      const d = (await aget(`/api/v1/incidents/${incidentID}/phone-activity`)).deliveries.find((x: any) => x.channel_id === channelID);
      found = d ?? null;
      return d ? ready(d) : false;
    }, { message: what, timeout: 60_000, intervals: [2_000] })
    .toBe(true);
  return found;
}

async function deleteLeftovers() {
  for (const p of await aget(`/api/v1/organizations/${orgID}/projects`)) {
    if (!String(p.slug).startsWith(PREFIX)) continue;
    for (const m of await aget(`/api/v1/projects/${p.id}/monitors`)) await asend("DELETE", `/api/v1/monitors/${m.id}`);
    for (const i of await aget(`/api/v1/projects/${p.id}/incidents`)) {
      if (i.status !== "resolved") await asend("POST", `/api/v1/incidents/${i.id}/updates`, { status: "resolved", body: "e2e cleanup" });
    }
    await asend("DELETE", `/api/v1/projects/${p.id}`);
  }
}

test.describe.serial("phone alerts (FR-041c) — quotas, fallback, quiet hours, a project's own provider", () => {
  test.beforeAll(async ({ playwright }) => {
    api = await playwright.request.newContext({ baseURL: BASE, storageState: ADMIN_SESSION });
    if (!existsSync(PERSON_SESSION)) {
      throw new Error(`no ${PERSON_SESSION}: auth.setup.ts stores the Keycloak fixture user's session on the single stack`);
    }
    person = await playwright.request.newContext({ baseURL: BASE, storageState: PERSON_SESSION });

    const health = await api.get(`${STUB}/_stub/health`).catch(() => null);
    if (!health || health.status() !== 200) {
      throw new Error("phone stub not running — `make dev-up` starts it (service phonestub, :8026)");
    }

    // Never overwrite or call a developer's real provider.
    original = await aget("/api/v1/settings/telephony");
    const genericURL = String(original?.generic_http?.url ?? "");
    const sid = String(original?.twilio?.account_sid ?? "");
    if (genericURL !== "" && !genericURL.startsWith(STUB_IN_STACK)) {
      throw new Error(`refusing to run: telephony on this stack names another gateway (${genericURL})`);
    }
    if (sid !== "" && !sid.slice(2).startsWith(SID_MARK_B)) {
      throw new Error("refusing to run: a Twilio account that is not an E2E spec's is configured on this stack");
    }
    if (original?.enabled && !["twilio", "generic_http"].includes(original.provider)) {
      throw new Error(`refusing to run: telephony on this stack is ON with provider "${original.provider}"`);
    }
    // This run sets an instance quota (test 1) and clears it again. A quota found set means a run was
    // killed in between: restoring it as "original" would refuse every later SMS of the instance.
    const quotaKeys = ["quota_sms_segments", "quota_call_minutes", "project_quota_sms_segments", "project_quota_call_minutes"];
    if (quotaKeys.some((k) => original?.[k] !== null && original?.[k] !== undefined)) {
      throw new Error("refusing to run: instance quotas are set — a previous phone-alerts-c run was killed; clear them in Settings → Administration → Telephony");
    }

    const pme = await person.get("/api/v1/me");
    expect(pme.ok(), `the fixture user's stored session -> ${pme.status()}`).toBeTruthy();
    const personMe = await pme.json();
    expect(personMe.user.email, "the second session is the fixture user").toBe(PERSON_EMAIL);
    personID = personMe.user.id;
    const org = (await aget("/api/v1/organizations")).find((o: any) => o.slug === E2E_WORKSPACE.orgSlug);
    expect(org, "the E2E organization from global setup").toBeTruthy();
    orgID = org.id;
    // From here on this run writes: the cleanup has the org and the person it needs.
    guardPassed = true;

    // A clean slate: leftovers of an aborted run, the person's phone, the stub's records.
    await deleteLeftovers();
    const del = await person.delete("/api/v1/me/phone");
    expect([204, 404], `DELETE /me/phone -> ${del.status()}`).toContain(del.status());
    expect((await api.delete(`${STUB}/_stub/messages`)).ok()).toBeTruthy();

    // The instance: the stub's generic gateway, no quota.
    await asendOK("PUT", "/api/v1/settings/telephony", telephonyBody());

    // The person's number, verified through its own session with the code the stub recorded.
    await psendOK("PUT", "/api/v1/me/phone", { number: PERSON_NUMBER });
    let code = "";
    await expect
      .poll(async () => {
        const hit = (await stubRecords()).find((m) => m.to === PERSON_NUMBER && CODE_TEXT.test(m.text ?? ""));
        code = hit ? CODE_TEXT.exec(hit.text!)![1] : "";
        return code !== "";
      }, { message: "the verification SMS reaches the stub", timeout: 20_000 })
      .toBe(true);
    personMask = (await psendOK("POST", "/api/v1/me/phone/verify", { code })).number_masked;
    expect(personMask.endsWith(PERSON_NUMBER.slice(-4))).toBe(true);

    // Three projects; the second opens its monitors' incidents at critical.
    for (const [key, slug] of [["quota", PROJ_QUOTA], ["crit", PROJ_CRIT], ["own", PROJ_OWN]] as const) {
      projects[key] = (await asendOK("POST", `/api/v1/organizations/${orgID}/projects`, { slug, name: slug })).id;
    }
    await asendOK("PATCH", `/api/v1/projects/${projects.crit}`, { default_incident_impact: "critical" });
    // The person can open every project of the run: an eligible recipient of its phone channels.
    for (const p of Object.values(projects)) {
      const m = await asendOK("POST", `/api/v1/projects/${p}/members`, { user_id: personID, role: "viewer" });
      memberships.push({ project: p, id: m.id });
    }

    // The fallback: a webhook to the stub. The critical project's SMS channel to the person.
    channels.hook = (await asendOK("POST", `/api/v1/projects/${projects.quota}/notification-channels`, {
      type: "webhook", name: CH_HOOK, config: { url: `http://phonestub:8026${FALLBACK_PATH}` }, enabled: true,
    })).id;
    channels.crit = (await asendOK("POST", `/api/v1/projects/${projects.crit}/notification-channels`, {
      type: "sms", name: CH_CRIT, recipient: "user", recipient_user_id: personID,
    })).id;
  });

  test.afterAll(async () => {
    if (!api) return;
    if (!guardPassed) {
      await api.dispose();
      await person?.dispose();
      return;
    }
    const problems: string[] = [];
    const tryStep = async (what: string, fn: () => Promise<unknown>) => {
      try {
        await fn();
      } catch (e) {
        problems.push(`${what}: ${e}`);
      }
    };
    /** A cleanup request whose answer must be a 2xx — or a 404 where the thing is already gone. */
    const sendStep = (what: string, method: "POST" | "DELETE", path: string, data?: unknown, goneOK = true) =>
      tryStep(what, async () => {
        const r = await asend(method, path, data);
        if (!r.ok() && !(goneOK && r.status() === 404)) throw new Error(`${method} ${path} -> ${r.status()} ${await r.text()}`);
      });
    // 1. Telephony back as it was found — quotas included, OFF first if it was off, so nothing more is
    //    sent. Secrets omitted = kept. "Absent" cannot be restored through the API: a stack that was
    //    never configured stays configured:true, enabled:false.
    await tryStep("restore telephony", async () => {
      const o = original ?? {};
      const g = o.generic_http ?? {};
      const body: any = {
        enabled: !!o.enabled,
        provider: o.provider ?? "",
        twilio: { account_sid: o.twilio?.account_sid ?? "", from: o.twilio?.from ?? "" },
        generic_http: {
          method: g.method ?? "", url: g.url ?? "", content_type: g.content_type ?? "",
          body_template: g.body_template ?? "", from: g.from ?? "", response_code_field: g.response_code_field ?? "",
        },
        public_base_url: o.public_base_url ?? "",
        voice_language: o.voice_language ?? "",
        sms_encoding: o.sms_encoding ?? "",
        sms_max_segments: o.sms_max_segments ?? 0,
        storm: o.storm ?? { per_incident_per_hour: 0, per_number_per_hour: 0 },
        // None was set when the run began (beforeAll refuses otherwise): all four back to none.
        quota_sms_segments: null,
        quota_call_minutes: null,
        project_quota_sms_segments: null,
        project_quota_call_minutes: null,
        confirm_unroutable: true,
      };
      const r = await asend("PUT", "/api/v1/settings/telephony", body);
      if (!r.ok()) throw new Error(`PUT telephony -> ${r.status()} ${await r.text()}`);
    });
    // 2. The run's entities: incidents resolved, monitors, the phone channels before the fallback
    //    they name, the project's block, the projects.
    for (const id of Object.values(incidents)) {
      if (id) await tryStep(`resolve ${id}`, () => asend("POST", `/api/v1/incidents/${id}/updates`, { status: "resolved", body: "e2e cleanup" }));
    }
    for (const m of Object.values(monitors)) if (m) await sendStep("delete monitor", "DELETE", `/api/v1/monitors/${m}`);
    for (const c of [channels.a, channels.b, channels.crit, channels.own, channels.hook]) {
      if (c) await sendStep("delete channel", "DELETE", `/api/v1/notification-channels/${c}`);
    }
    await tryStep("close the person's browser", async () => personBrowser?.close());
    for (const m of memberships) {
      await sendStep("remove the person from a project", "DELETE", `/api/v1/projects/${m.project}/members/${m.id}`);
    }
    // 404: no block (test 4 never saved one) — nothing to remove.
    if (projects.own) await sendStep("delete the project's block", "DELETE", `/api/v1/projects/${projects.own}/telephony?confirm_unroutable=true`);
    for (const p of Object.values(projects)) if (p) await sendStep("delete project", "DELETE", `/api/v1/projects/${p}`);
    await tryStep("leftovers", () => deleteLeftovers());
    await tryStep("delete the person's phone", async () => {
      const r = await person.delete("/api/v1/me/phone");
      if (![204, 404].includes(r.status())) throw new Error(`DELETE /me/phone (person) -> ${r.status()}`);
    });
    // 3. The stub held only what this run sent: SMS to the run's number, and the webhook fallbacks.
    await tryStep("stub recipients", async () => {
      const all = await stubRecords();
      const strangers = all.filter((m) => m.path !== FALLBACK_PATH && m.to !== PERSON_NUMBER);
      console.log(`[phone-alerts-c] the stub recorded ${all.length} request(s): ${all.filter((m) => m.path === FALLBACK_PATH).length} fallback webhook(s), ${all.filter((m) => m.path === PROJECT_PATH).length} through the project's gateway; ${strangers.length} outside the run's number`);
      if (strangers.length) throw new Error(`the stub received ${strangers.length} request(s) to numbers outside the run`);
    });
    await tryStep("clear stub", () => api.delete(`${STUB}/_stub/messages`));
    await api.dispose();
    await person.dispose();
    expect(problems, "afterAll cleanup").toEqual([]);
  });

  test("1 — a quota set in Settings → Telephony stops the delivery, which goes to the fallback (§6.1, §6.3)", async ({ page }) => {
    test.setTimeout(5 * 60_000);

    // This month's instance usage holds at least the person's verification code (a person's own code
    // counts against the instance): a limit equal to it leaves no room for the next SMS.
    const before = await aget("/api/v1/settings/telephony/usage");
    const used = before.sms_segments.used as number;
    expect(used, "the verification SMS counted against the instance").toBeGreaterThanOrEqual(1);

    await page.goto("/settings?tab=telephony");
    await expect(page.getByTestId("telephony-panel")).toBeVisible();
    await page.getByTestId("telephony-quota-sms").fill(String(used));
    const put = page.waitForResponse((r) => r.request().method() === "PUT" && r.url().endsWith("/api/v1/settings/telephony"));
    await page.getByTestId("telephony-save").click();
    expect((await put).status(), "the settings PUT").toBe(200);
    await expect(page.getByTestId("telephony-saved")).toHaveText("✓ Saved");
    await expect(page.getByTestId("telephony-usage-refused")).toBeVisible();
    const view = await aget("/api/v1/settings/telephony");
    expect(view.quota_sms_segments).toBe(used);
    expect(view.project_quota_sms_segments, "the project pair is untouched").toBeNull();

    // Channel A through the channel editor, with the webhook as its fallback.
    await openInProject(page, projects.quota, "/settings?tab=channels");
    await expect(page.getByRole("button", { name: "Add channel" })).toBeVisible();
    await page.getByRole("button", { name: "Add channel" }).click();
    await page.getByTestId("channel-type").selectOption("sms");
    await page.getByTestId("channel-name").fill(CH_A);
    await expect(page.getByTestId("phone-channel-form")).toBeVisible();
    const recipient = page.getByTestId("phone-recipient-select");
    await expect(recipient.locator(`option[value="${personID}"]`)).toHaveCount(1);
    await recipient.selectOption(personID);
    await page.getByTestId("phone-fallback-select").selectOption(channels.hook);
    const created = page.waitForResponse((r) => r.request().method() === "POST" && r.url().endsWith(`/api/v1/projects/${projects.quota}/notification-channels`));
    await page.getByTestId("phone-channel-submit").click();
    const createdRes = await created;
    expect(createdRes.status(), "create channel A").toBe(201);
    channels.a = (await createdRes.json()).id;
    await expect(channelRow(page, CH_A)).toBeVisible();
    // Channel B through the API, naming the same fallback.
    channels.b = (await asendOK("POST", `/api/v1/projects/${projects.quota}/notification-channels`, {
      type: "sms", name: CH_B, recipient: "user", recipient_user_id: personID, fallback_channel_id: channels.hook,
    })).id;
    const listed = await aget(`/api/v1/projects/${projects.quota}/notification-channels`);
    for (const id of [channels.a, channels.b]) {
      expect(listed.find((c: any) => c.id === id), "the phone channel names the webhook").toMatchObject({ fallback_channel_id: channels.hook, fallback_live: true });
    }

    monitors.quota = await failingMonitor(projects.quota, MON_QUOTA, [channels.a, channels.b]);
    incidents.quota = await waitIncident(projects.quota, monitors.quota);

    const handed = (d: any) => d.reason === "quota_exceeded" && d.fallback_status === "delivered";
    const rowA = await deliveryOn(incidents.quota, channels.a, handed, "channel A's row: quota_exceeded, fallback delivered");
    const rowB = await deliveryOn(incidents.quota, channels.b, handed, "channel B's row: quota_exceeded, fallback delivered");
    quotaDeliveries = { a: rowA.id, b: rowB.id };
    for (const row of [rowA, rowB]) {
      expect(row.notes, "the instance's quota refused it").toContain("quota_instance");
      expect(row.fallback_channel_name).toBe(CH_HOOK);
      expect(row.provider_status, "the provider was never called").toBeNull();
    }
    expect(await smsFor(INSTANCE_PATH, MON_QUOTA), "no DOWN SMS was sent").toHaveLength(0);

    // The incident's Phone panel.
    const panel = await openIncident(page, projects.quota, incidents.quota);
    const row = panel.locator(`[data-testid="delivery-row"][data-id="${rowA.id}"]`);
    await expect(row.getByTestId("delivery-reason")).toHaveText("Quota spent");
    await expect(row.getByTestId("delivery-fallback")).toHaveText(`Fallback · delivered · ${CH_HOOK}`);
    await expect(row.getByTestId("delivery-fallback")).toHaveAttribute("data-status", "delivered");
    await expect(row.getByTestId("delivery-detail")).toContainText("Not phoned: the instance's monthly SMS quota is spent.");
    await expect(row.getByTestId("delivery-channel")).toHaveText(CH_A);
    await expect(row.getByTestId("delivery-mask")).toHaveText(personMask);
    expect(await page.content(), "no full number on the incident page").not.toContain(PERSON_NUMBER.slice(1));

    // The channel's own deliveries say the same.
    await openInProject(page, projects.quota, "/settings?tab=channels");
    await channelRow(page, CH_A).getByTestId("channel-deliveries-open").click();
    const deliveries = page.getByTestId("channel-deliveries");
    const drow = deliveries.locator(`[data-testid="delivery-row"][data-id="${rowA.id}"]`);
    await expect(drow.getByTestId("delivery-reason")).toHaveText("Quota spent");
    await expect(drow.getByTestId("delivery-fallback")).toHaveText(`Fallback · delivered · ${CH_HOOK}`);
  });

  test("2 — one fallback message for the event, however many phone channels were refused (§6.3)", async () => {
    expect(quotaDeliveries.a && quotaDeliveries.b, "test 1 handed two rows to the fallback").toBeTruthy();
    // Both rows say delivered, so every send of the event is over: what the stub holds is all there is.
    const hook = await onlyOneHook(MON_QUOTA, "ONE message for two refused channels naming one fallback");
    expect(Object.keys(hook).sort(), "the webhook's keys are the event's ordinary ones").toEqual(WEBHOOK_KEYS);
    expect(hook.event).toBe("monitor.transition");
    expect(hook.monitor_id).toBe(monitors.quota);
    expect(hook.project_id).toBe(projects.quota);
    const lines = hook.text.split("\n");
    expect(lines[0]).toBe(QUOTA_LINE(CH_A));
    expect(lines[1]).toBe(QUOTA_LINE(CH_B));
    const ordinary = lines.slice(2).join("\n");
    expect(ordinary, "then the event's ordinary text").toContain(MON_QUOTA);
    expect(ordinary).not.toContain("📵");

    // The quota back to none; the monitor is not needed any more.
    await asendOK("PUT", "/api/v1/settings/telephony", telephonyBody());
    expect((await aget("/api/v1/settings/telephony")).quota_sms_segments).toBeNull();
    await asendOK("PATCH", `/api/v1/monitors/${monitors.quota}`, { enabled: false });
  });

  test("3 — quiet hours in force: one alert deferred to the fallback, a critical one rings through (§6.4, D17)", async ({ page, browser }) => {
    test.setTimeout(5 * 60_000);
    // A window around the current time, in UTC; whether it is in force is the server's word.
    const hhmm = (ms: number) => new Date(ms).toISOString().slice(11, 16);
    const start = hhmm(Date.now() - 2 * 3600_000);
    const end = hhmm(Date.now() + 2 * 3600_000);

    // Account → Phone in the person's own browser: its stored session, never a new sign-in.
    personBrowser = await browser.newContext({ baseURL: BASE, storageState: PERSON_SESSION });
    const pp = await personBrowser.newPage();
    await pp.goto("/settings?tab=phone");
    await expect(pp.getByTestId("phone-pill")).toHaveText("Verified");
    await expect(pp.getByTestId("phone-masked")).toHaveText(personMask);
    await pp.getByTestId("quiet-set").click();
    await pp.getByTestId("quiet-tz").selectOption("UTC");
    await pp.getByTestId("quiet-start").fill(start);
    await pp.getByTestId("quiet-end").fill(end);
    const patch = pp.waitForResponse((r) => r.request().method() === "PATCH" && r.url().endsWith("/api/v1/me/phone/preferences"));
    await pp.getByTestId("quiet-save").click();
    expect((await patch).status(), "PATCH preferences").toBe(200);
    const saved = pp.getByTestId("quiet-saved");
    await expect(saved.getByTestId("quiet-pill")).toHaveText("On");
    await expect(saved.getByTestId("quiet-zone")).toHaveText("UTC");
    await expect(saved.getByTestId("quiet-active")).toHaveText("In force now");
    const quiet = (await (await person.get("/api/v1/me")).json()).phone.quiet_hours;
    expect(quiet).toEqual({ tz: "UTC", start, end, active: true });

    // A major incident (the project's default) is deferred; a critical one rings through.
    monitors.quiet = await failingMonitor(projects.quota, MON_QUIET, [channels.a]);
    monitors.crit = await failingMonitor(projects.crit, MON_CRIT, [channels.crit]);
    incidents.quiet = await waitIncident(projects.quota, monitors.quiet);
    incidents.crit = await waitIncident(projects.crit, monitors.crit);

    const deferred = await deliveryOn(incidents.quiet, channels.a,
      (d) => d.reason === "quiet_hours_deferred" && d.fallback_status === "delivered", "the deferred row, fallback delivered");
    expect(deferred.notes.filter((n: string) => n.startsWith("quiet_hours")), "a deferred row names no window").toEqual([]);
    const rang = await deliveryOn(incidents.crit, channels.crit, (d) => d.reason === "sent", "the critical alert is sent");
    expect(rang.notes).toContain("quiet_hours_broken:critical");

    // The stub: the critical DOWN reached the phone; the deferred one only the fallback, in one line
    // that names nobody.
    await expect.poll(async () => (await smsFor(INSTANCE_PATH, MON_CRIT)).filter((m) => m.to === PERSON_NUMBER).length,
      { message: "the critical DOWN SMS reaches the stub", timeout: 30_000 }).toBe(1);
    expect(await smsFor(INSTANCE_PATH, MON_QUIET), "the deferred alert rang no phone").toHaveLength(0);
    const quietHook = await onlyOneHook(MON_QUIET, "one fallback message for the deferred alert");
    const lines = quietHook.text.split("\n");
    expect(lines[0]).toBe(QUIET_LINE);
    expect(lines.slice(1).join("\n")).toContain(MON_QUIET);
    expect(quietHook.text, "the quiet-hours line names no channel").not.toContain(CH_A);
    expect(quietHook.text, "nor the window or the zone").not.toContain(start);
    expect(quietHook.text).not.toContain(end);
    expect(quietHook.text).not.toContain("UTC");

    // The Phone panels.
    let panel = await openIncident(page, projects.quota, incidents.quiet);
    let row = panel.locator(`[data-testid="delivery-row"][data-id="${deferred.id}"]`);
    await expect(row.getByTestId("delivery-reason")).toHaveText("Quiet hours");
    await expect(row.getByTestId("delivery-detail")).toContainText("Not phoned: the recipient's quiet hours.");
    await expect(row.getByTestId("delivery-fallback")).toHaveText(`Fallback · delivered · ${CH_HOOK}`);

    panel = await openIncident(page, projects.crit, incidents.crit);
    row = panel.locator(`[data-testid="delivery-row"][data-id="${rang.id}"]`);
    await expect(row.getByTestId("delivery-reason")).toHaveText("Sent");
    await expect(row.getByTestId("delivery-detail")).toContainText("Rang through quiet hours: the incident is critical.");
    await expect(row.getByTestId("delivery-fallback"), "a phoned row has no fallback outcome").toHaveCount(0);

    // Quiet hours off again, through the person's same card.
    await pp.goto("/settings?tab=phone");
    const patchOff = pp.waitForResponse((r) => r.request().method() === "PATCH" && r.url().endsWith("/api/v1/me/phone/preferences"));
    await pp.getByTestId("quiet-off").click();
    expect((await patchOff).status()).toBe(200);
    await expect(pp.getByTestId("quiet-none").getByTestId("quiet-pill")).toHaveText("Off");
    expect((await (await person.get("/api/v1/me")).json()).phone.quiet_hours).toBeNull();
    await personBrowser.close();
    personBrowser = null;
    for (const m of [monitors.quiet, monitors.crit]) await asendOK("PATCH", `/api/v1/monitors/${m}`, { enabled: false });
  });

  test("4 — a project's own provider block: its alert goes through the project's gateway and counts there only (§6.5)", async ({ page }) => {
    test.setTimeout(5 * 60_000);
    await openInProject(page, projects.own, "/settings?tab=projecttelephony");
    const panel = page.getByTestId("project-telephony-panel");
    await expect(panel).toBeVisible();
    await expect(page.getByTestId("project-telephony-pill")).toHaveText("On · instance's provider");
    await page.getByTestId("project-telephony-open-form").click();
    await page.getByTestId("project-telephony-enabled").check();
    await page.getByTestId("project-telephony-provider-generic").check();
    await page.getByTestId("project-generic-url").fill(`http://phonestub:8026${PROJECT_PATH}`);
    await page.getByTestId("project-generic-method").selectOption("POST");
    await page.getByTestId("project-generic-content-type").selectOption("application/json");
    await page.getByTestId("project-generic-body-template").fill(BODY_TEMPLATE);
    await page.getByTestId("project-generic-from").fill("CERBIXP");
    const put = page.waitForResponse((r) => r.request().method() === "PUT" && r.url().endsWith(`/api/v1/projects/${projects.own}/telephony`));
    await page.getByTestId("project-telephony-save").click();
    expect((await put).status(), "the project block PUT").toBe(200);
    await expect(page.getByTestId("project-telephony-saved")).toHaveText("✓ Saved");
    await expect(page.getByTestId("project-telephony-pill")).toHaveText("On · Generic HTTP · this project's account");
    const read = await aget(`/api/v1/projects/${projects.own}/telephony`);
    expect(read.effective).toMatchObject({ enabled: true, can_call: false, own_block: true });
    expect(read.own.generic_http.url).toBe(`http://phonestub:8026${PROJECT_PATH}`);

    const instanceBefore = (await aget("/api/v1/settings/telephony/usage")).sms_segments.used as number;
    expect((await aget(`/api/v1/projects/${projects.own}/telephony/usage`)).sms_segments.used).toBe(0);

    channels.own = (await asendOK("POST", `/api/v1/projects/${projects.own}/notification-channels`, {
      type: "sms", name: CH_OWN, recipient: "user", recipient_user_id: personID,
    })).id;
    monitors.own = await failingMonitor(projects.own, MON_OWN, [channels.own]);
    incidents.own = await waitIncident(projects.own, monitors.own);
    const sent = await deliveryOn(incidents.own, channels.own, (d) => d.reason === "sent", "the alert is sent");
    expect(sent.provider_status).toBe(201);

    // The stub recorded it at the project's path, never at the instance's.
    const viaProject = await smsFor(PROJECT_PATH, MON_OWN);
    expect(viaProject, "the DOWN SMS went through the project's gateway").toHaveLength(1);
    expect(viaProject[0].to).toBe(PERSON_NUMBER);
    expect(JSON.parse(viaProject[0].body).from, "with the block's own sender").toBe("CERBIXP");
    expect(await smsFor(INSTANCE_PATH, MON_OWN), "nothing through the instance's gateway").toHaveLength(0);

    // Counted in the project's scope only; the instance lists the project as on its own account.
    expect((await aget(`/api/v1/projects/${projects.own}/telephony/usage`)).sms_segments.used).toBe(sent.segments);
    const instanceAfter = await aget("/api/v1/settings/telephony/usage");
    expect(instanceAfter.sms_segments.used, "the instance's count did not move").toBe(instanceBefore);
    const listedOwn = instanceAfter.own_provider_projects.find((p: any) => p.slug === PROJ_OWN);
    expect(listedOwn?.sms_segments.used).toBe(sent.segments);

    const incidentPanel = await openIncident(page, projects.own, incidents.own);
    const row = incidentPanel.locator(`[data-testid="delivery-row"][data-id="${sent.id}"]`);
    await expect(row.getByTestId("delivery-reason")).toHaveText("Sent");
    await expect(row.getByTestId("delivery-detail")).toContainText("HTTP 201");

    // Project → Telephony: the project's own bar holds the segments.
    await openInProject(page, projects.own, "/settings?tab=projecttelephony");
    await expect(page.getByTestId("project-telephony-usage-sms_segments-count")).toHaveText(`${sent.segments} used · no limit`);
    // Administration → Telephony: the project is listed on its own account, with its figure.
    await page.goto("/settings?tab=telephony");
    const own = page.getByTestId("telephony-own-provider-row").filter({ hasText: PROJ_OWN });
    await expect(own).toHaveCount(1);
    await expect(own.getByTestId("telephony-own-provider-sms")).toHaveText(`${sent.segments} used · no limit`);
    await asendOK("PATCH", `/api/v1/monitors/${monitors.own}`, { enabled: false });
  });

  test("5 — the instance's switch off stops the project with its own block too (§6.5, D31 rule 1)", async ({ page }) => {
    test.setTimeout(5 * 60_000);
    expect(channels.own, "test 4 created the project's channel").toBeTruthy();

    await page.goto("/settings?tab=telephony");
    await expect(page.getByTestId("telephony-pill")).toHaveText("On · Generic HTTP");
    await page.getByTestId("telephony-enabled").uncheck();
    const put = page.waitForResponse((r) => r.request().method() === "PUT" && r.url().endsWith("/api/v1/settings/telephony"));
    await page.getByTestId("telephony-save").click();
    // Assumes no paging service on the whole instance is routed only through a phone channel (this
    // run creates none, and parts (a) and (b) delete theirs): on a database that holds one, the
    // switch-off answers 409 services_without_route instead and this test fails here.
    expect((await put).status(), "the switch-off (no paging service relies on a phone channel)").toBe(200);
    await expect(page.getByTestId("telephony-pill")).toHaveText("Off");

    // The project's block is still on, and not in effect.
    const read = await aget(`/api/v1/projects/${projects.own}/telephony`);
    expect(read.own.enabled, "the block's own switch is untouched").toBe(true);
    expect(read.effective).toMatchObject({ enabled: false, own_block: true });
    await openInProject(page, projects.own, "/settings?tab=projecttelephony");
    await expect(page.getByTestId("project-telephony-pill")).toHaveText("On here · off for the instance");
    await expect(page.getByTestId("project-telephony-master-off")).toContainText("Phone alerts are off for the instance, so this project's are not in effect.");

    const before = (await stubRecords()).length;
    monitors.off = await failingMonitor(projects.own, MON_OFF, [channels.own]);
    incidents.off = await waitIncident(projects.own, monitors.off);
    const off = await deliveryOn(incidents.off, channels.own, (d) => d.reason === "telephony_disabled" && d.fallback_status !== null,
      "the alert is recorded as telephony_disabled");
    expect(off.fallback_status, "the channel names no fallback").toBe("none");
    expect(off.provider_status).toBeNull();
    const after = await stubRecords();
    expect(after.filter((m) => (m.text ?? "").includes(MON_OFF)), "nothing reached any gateway").toHaveLength(0);
    expect(after.slice(before).filter((m) => m.path === PROJECT_PATH), "nothing through the project's gateway").toHaveLength(0);

    const panel = await openIncident(page, projects.own, incidents.off);
    const row = panel.locator(`[data-testid="delivery-row"][data-id="${off.id}"]`);
    await expect(row.getByTestId("delivery-reason")).toHaveText("Phone alerts off");
    await expect(row.getByTestId("delivery-detail")).toContainText("Phone alerts were switched off for this project.");
    await expect(row.getByTestId("delivery-fallback")).toHaveText("Fallback · none");
    await asendOK("PATCH", `/api/v1/monitors/${monitors.off}`, { enabled: false });
  });

  test("6 — a channel that is a phone channel's fallback is not deleted: 409 fallback_in_use, listed in the UI (§6.3)", async ({ page }) => {
    expect(channels.a && channels.b && channels.hook, "test 1 created the channels").toBeTruthy();
    await openInProject(page, projects.quota, "/settings?tab=channels");
    const hookRow = channelRow(page, CH_HOOK);
    await expect(hookRow).toBeVisible();
    page.once("dialog", (d) => d.accept());
    const del = page.waitForResponse((r) => r.request().method() === "DELETE" && r.url().endsWith(`/api/v1/notification-channels/${channels.hook}`));
    await hookRow.getByRole("button", { name: "Delete" }).click();
    const res = await del;
    expect(res.status(), "deleting a fallback").toBe(409);
    const body = await res.json();
    expect(body.reason).toBe("fallback_in_use");
    expect(body.phone_channels.map((c: any) => c.id).sort()).toEqual([channels.a, channels.b].sort());

    const refusal = page.getByTestId("channel-fallback-in-use");
    await expect(refusal).toContainText(`Not deleted: ${CH_HOOK} is the fallback of 2 phone channels.`);
    await expect(refusal.getByTestId("channel-fallback-in-use-channel")).toHaveCount(2);
    for (const name of [CH_A, CH_B]) {
      await expect(refusal.getByTestId("channel-fallback-in-use-channel").filter({ hasText: name })).toHaveCount(1);
    }
    await expect(hookRow, "the channel is still listed").toBeVisible();
    const listed = await aget(`/api/v1/projects/${projects.quota}/notification-channels`);
    expect(listed.some((c: any) => c.id === channels.hook), "nothing was deleted").toBe(true);
    expect(listed.find((c: any) => c.id === channels.a).fallback_channel_id, "nor any fallback cleared").toBe(channels.hook);
  });
});
