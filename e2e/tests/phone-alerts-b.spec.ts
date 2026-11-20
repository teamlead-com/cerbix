import { test, expect } from "./fixtures";
import type { APIRequestContext, APIResponse, Page } from "@playwright/test";
import { randomBytes } from "node:crypto";
import { E2E_WORKSPACE } from "./helpers";

// FR-041b (phone alerts, part b) against the live dev stack: a reply SMS acknowledges, a keypress
// snoozes or acknowledges, an unanswered call is placed again, and Settings → Telephony shows the
// inbound addresses — every one of them through the provider stub standing for Twilio.
//
// NO REAL PROVIDER IS EVER CALLED. `make dev-up` starts docker/phone-stub (service `phonestub`,
// :8026) and gives the cerbix container CERBIX_TELEPHONY_TWILIO_API_BASE=http://phonestub:8026, so a
// Twilio configuration sends its Messages and Calls to the stub, which records them; on this spec's
// command the stub posts SIGNED inbound requests back (an SMS reply, a keypress, a status callback),
// signed with the auth token this run makes up. The Account SID is made up at run time as well and
// carries this spec's mark, so an aborted run is recognised. beforeAll REFUSES to run when the stack
// holds a Twilio account that is not this spec's, or telephony is on with anything but the stub.
// afterAll puts the telephony settings back as it found them and clears the stub's token.
// The variable itself cannot be seen from here: `make dev-test` checks the running container for it
// and refuses to start without it; running ./e2e/run.sh directly does not, and a cerbix started
// without it would send the run's first request (the verification SMS) to the real API under an
// account that does not exist, which sends nothing — and the run stops at once, because the stub
// did not record it.
//
// The suite's one sign-in is reused (the stored admin session; the hooks an API context built from
// it). Nothing here signs in or calls /auth/logout.
//
// Codes: one verification code (the admin's number). Part (a) asks for two, and the hourly limit is
// 3 per requester; `make dev-ready-single` resets the admin's code rows before every dev-test.
// Inbound requests are limited per route key; this run sends about a dozen.
//
// The stub's records are shared with part (a), whose beforeAll clears them: the two files run
// serially (workers: 1), and this one makes no assumption about what ran before it.

const BASE = process.env.CERBIX_URL || "http://localhost:8080";
const STUB = process.env.PHONESTUB_URL || "http://localhost:8026";
const STUB_IN_STACK = "http://phonestub:8026/";
const ADMIN_SESSION = ".auth/admin.json";

// The SID is "A"+"C" and 32 hex digits, built here and never written out; the mark makes it ours.
const SID_MARK = "e2eb0b";
const ACCOUNT_SID = ["A", "C"].join("") + SID_MARK + randomBytes(16).toString("hex").slice(SID_MARK.length);
const AUTH_TOKEN = randomBytes(16).toString("hex");
const TWILIO_FROM = "+15005550006";
const PUBLIC_URL = "http://localhost:8080";

const stamp = Date.now();
const randomNumber = () => `+1555${String(Math.floor(Math.random() * 1e7)).padStart(7, "0")}`;
const ADMIN_NUMBER = randomNumber();
let STRANGER = randomNumber();
while (STRANGER === ADMIN_NUMBER) STRANGER = randomNumber();

const PREFIX = "e2e-phoneb-";
const PROJECT_SLUG = `${PREFIX}${stamp}`;
const SMS_CHANNEL = `${PREFIX}sms-${stamp}`;
const VOICE_CHANNEL = `${PREFIX}voice-${stamp}`;
const POLICY_NAME = `${PREFIX}ladder-${stamp}`;
const MON_SMS = `${PREFIX}sms-down-${stamp}`;
const MON_LADDER = `${PREFIX}ladder-down-${stamp}`;
const MON_FLAT = `${PREFIX}flat-down-${stamp}`;

const CODE_TEXT = /^\[cerbix\] Your verification code is (\d{6})\. It expires in 10 minutes\.$/;
const ACK_SUFFIX = / ACK (\d{6})$/;
const PRESS_1 = "Press 1 to acknowledge.";
const PRESS_2 = "Press 2 to snooze for 30 minutes.";

type StubRecord = {
  seq: number;
  path: string;
  provider?: string;
  kind?: "sms" | "call";
  to: string | null;
  text: string | null;
  say?: string[];
  gather_action?: string | null;
  status_callback?: string | null;
};
type Inbound = { status: number; content_type: string; body: string };

// ── state shared by the serial tests ────────────────────────────────────────────────────────────
let api: APIRequestContext;
let original: any = null; // the stack's telephony view before the run
let guardPassed = false;
let orgID = "";
let projectID = "";
let adminID = "";
let adminName = "";
let adminMask = "";
let smsURL = "";
let smsChannelID = "";
let voiceChannelID = "";
let policyID = "";
const monitors: Record<"sms" | "ladder" | "flat", string> = { sms: "", ladder: "", flat: "" };
const incidents: Record<"sms" | "ladder" | "flat", { id: string; ref: string } | null> = { sms: null, ladder: null, flat: null };
let flatFirstCall: { delivery: string; seq: number } | null = null;

async function readJSON(r: APIResponse) {
  const text = await r.text();
  return text ? JSON.parse(text) : null;
}
async function aget(path: string): Promise<any> {
  const r = await api.get(path);
  expect(r.ok(), `GET ${path} -> ${r.status()} ${await r.text()}`).toBeTruthy();
  return (await readJSON(r)) ?? [];
}
function asend(method: "POST" | "PUT" | "PATCH" | "DELETE", path: string, data?: unknown) {
  return api.fetch(path, { method, data });
}
async function asendOK(method: "POST" | "PUT" | "PATCH" | "DELETE", path: string, data?: unknown) {
  const r = await asend(method, path, data);
  expect(r.ok(), `${method} ${path} -> ${r.status()} ${await r.text()}`).toBeTruthy();
  return readJSON(r);
}

async function stubRecords(query = ""): Promise<StubRecord[]> {
  const r = await api.get(`${STUB}/_stub/messages${query}`);
  expect(r.ok(), "the phone stub answers").toBeTruthy();
  return (await r.json()) as StubRecord[];
}
/** A stub inbound command; the stub answers with what cerbix answered. */
async function stubInbound(command: "sms" | "press" | "status", body: Record<string, unknown>): Promise<Inbound> {
  const r = await api.post(`${STUB}/_stub/twilio/${command}`, { data: body });
  expect(r.status(), `stub ${command} -> ${r.status()} ${await r.text()}`).toBe(200);
  return (await r.json()) as Inbound;
}
const deliveryOf = (url: string | null | undefined) => (url ? new URL(url).searchParams.get("d") : null);

function telephonyBody(over: Record<string, unknown>) {
  const o = original ?? {};
  return {
    enabled: true,
    provider: "twilio",
    twilio: { account_sid: ACCOUNT_SID, from: TWILIO_FROM },
    public_base_url: PUBLIC_URL,
    voice_language: o.voice_language || "en-US",
    sms_encoding: o.sms_encoding || "transliterate",
    sms_max_segments: o.sms_max_segments || 2,
    storm: { per_incident_per_hour: 5, per_number_per_hour: 20 },
    confirm_unroutable: true,
    ...over,
  };
}
async function putTelephony(over: Record<string, unknown>) {
  const r = await asend("PUT", "/api/v1/settings/telephony", telephonyBody(over));
  expect(r.status(), `PUT telephony -> ${await r.text()}`).toBe(200);
  return readJSON(r);
}

async function openInProject(page: Page, path: string) {
  // The workspace is remembered per browser; point it at this run's project first.
  await page.goto("/settings?tab=channels");
  await page.evaluate(
    ([o, p]) => {
      localStorage.setItem("cerbix.org", o);
      localStorage.setItem("cerbix.project", p);
    },
    [orgID, projectID] as [string, string],
  );
  await page.goto(path);
}
async function openIncident(page: Page, id: string) {
  const activity = page.waitForResponse((r) => r.url().endsWith(`/api/v1/incidents/${id}/phone-activity`));
  await openInProject(page, `/incidents/${id}`);
  expect((await activity).status()).toBe(200);
  const panel = page.getByTestId("incident-phone-panel");
  await expect(panel).toBeVisible();
  return panel;
}

/** No reply code and no full number anywhere in the page (P9, P3). */
async function expectNoSecrets(page: Page, codes: string[] = []) {
  const html = await page.content();
  const text = await page.locator("body").innerText();
  for (const n of [ADMIN_NUMBER, STRANGER]) {
    expect(html, "no full number in the page").not.toContain(n.slice(1));
    expect(text, "no full number in the page").not.toContain(n.slice(1));
  }
  for (const c of codes) {
    expect(text, "no reply code in the page").not.toContain(c);
    expect(html, "no reply code in the page").not.toContain(`ACK ${c}`);
  }
  expect(html, "the auth token is never in the page").not.toContain(AUTH_TOKEN);
}

async function waitDown(id: string) {
  await expect
    .poll(async () => (await aget(`/api/v1/monitors/${id}`)).status, { message: "the monitor goes down", timeout: 150_000, intervals: [2_000] })
    .toBe("down");
}
async function waitIncident(key: "sms" | "ladder" | "flat") {
  await expect
    .poll(async () => {
      const inc = (await aget(`/api/v1/projects/${projectID}/incidents`)).find((i: any) => i.monitor_id === monitors[key] && i.status !== "resolved");
      if (inc?.ref) incidents[key] = { id: inc.id, ref: inc.ref };
      return !!incidents[key];
    }, { message: `the ${key} monitor's auto-incident opens with a ref`, timeout: 60_000, intervals: [2_000] })
    .toBe(true);
  return incidents[key]!;
}
async function activity(incidentID: string) {
  return aget(`/api/v1/incidents/${incidentID}/phone-activity`);
}
/** The incident's first sent voice delivery and the stub's record of that call (matched by `d`). */
async function sentCall(incidentID: string, exclude: string[] = []) {
  let found = null as { delivery: string; seq: number; record: StubRecord } | null;
  await expect
    .poll(async () => {
      const d = (await activity(incidentID)).deliveries.find((x: any) => x.kind === "voice" && x.reason === "sent" && !exclude.includes(x.id));
      if (!d) return false;
      const rec = (await stubRecords(`?to=${encodeURIComponent(ADMIN_NUMBER)}&kind=call`)).find((m) => deliveryOf(m.status_callback) === d.id);
      found = rec ? { delivery: d.id, seq: rec.seq, record: rec } : null;
      return !!found;
    }, { message: "the incident's call is placed and the stub recorded it", timeout: 90_000, intervals: [2_000] })
    .toBe(true);
  return found!;
}

async function deleteLeftovers() {
  const projects = await aget(`/api/v1/organizations/${orgID}/projects`);
  for (const p of projects) {
    if (!String(p.slug).startsWith(PREFIX)) continue;
    for (const m of await aget(`/api/v1/projects/${p.id}/monitors`)) await asend("DELETE", `/api/v1/monitors/${m.id}`);
    for (const i of await aget(`/api/v1/projects/${p.id}/incidents`)) {
      if (i.status !== "resolved") await asend("POST", `/api/v1/incidents/${i.id}/updates`, { status: "resolved", body: "e2e cleanup" });
    }
    await asend("DELETE", `/api/v1/projects/${p.id}`);
  }
}

test.describe.serial("phone alerts (FR-041b) — replies, keypresses, retry, inbound addresses, through the stub as Twilio", () => {
  test.beforeAll(async ({ playwright }) => {
    api = await playwright.request.newContext({ baseURL: BASE, storageState: ADMIN_SESSION });

    const health = await api.get(`${STUB}/_stub/health`).catch(() => null);
    if (!health || health.status() !== 200) {
      throw new Error("phone stub not running — `make dev-up` starts it (service phonestub, :8026)");
    }
    const stubTwilio = await api.get(`${STUB}/_stub/twilio/config`);
    if (stubTwilio.status() !== 200) {
      throw new Error("this phone stub does not stand for Twilio — `make dev-build && make dev-up` recreates it");
    }

    // Never overwrite or call a developer's real provider.
    original = await aget("/api/v1/settings/telephony");
    const sid = String(original?.twilio?.account_sid ?? "");
    const ourSid = sid === "" || sid.slice(2).startsWith(SID_MARK);
    const genericURL = String(original?.generic_http?.url ?? "");
    const genericAtStub = genericURL === "" || genericURL.startsWith(STUB_IN_STACK);
    if (!ourSid) throw new Error("refusing to run: a Twilio account that is not this spec's is configured on this stack");
    if (!genericAtStub) throw new Error(`refusing to run: telephony on this stack names another gateway (${genericURL})`);
    if (original?.enabled && !["twilio", "generic_http"].includes(original.provider)) {
      throw new Error(`refusing to run: telephony on this stack is ON with provider "${original.provider}"`);
    }
    guardPassed = true;

    const me = await aget("/api/v1/me");
    adminID = me.user.id;
    adminName = me.user.display_name ?? "";
    const orgs = await aget("/api/v1/organizations");
    const org = orgs.find((o: any) => o.slug === E2E_WORKSPACE.orgSlug);
    expect(org, "the E2E organization from global setup").toBeTruthy();
    orgID = org.id;

    // A clean slate: leftovers of an aborted run, the admin's phone, the stub's records.
    await deleteLeftovers();
    const del = await asend("DELETE", "/api/v1/me/phone");
    expect([204, 404], `DELETE /me/phone -> ${del.status()}`).toContain(del.status());
    expect((await api.delete(`${STUB}/_stub/messages`)).ok()).toBeTruthy();

    // Telephony: Twilio at the stub, with this run's token on both sides, inbound active.
    const cfg = await api.post(`${STUB}/_stub/twilio/config`, { data: { auth_token: AUTH_TOKEN } });
    expect(cfg.status(), "the stub takes the run's token").toBe(204);
    const view = await putTelephony({ twilio: { account_sid: ACCOUNT_SID, auth_token: AUTH_TOKEN, from: TWILIO_FROM } });
    expect(view.inbound.state, "inbound is active").toBe("active");
    smsURL = view.inbound.sms_url;
    expect(smsURL.startsWith(`${PUBLIC_URL}/api/v1/telephony/`)).toBe(true);

    // The admin's number, verified with the code the stub recorded (the stub stands for Twilio: a
    // Messages record of provider "twilio" proves the stack's Twilio root is the stub).
    await asendOK("PUT", "/api/v1/me/phone", { number: ADMIN_NUMBER });
    let code = "";
    await expect
      .poll(async () => {
        const hit = (await stubRecords(`?to=${encodeURIComponent(ADMIN_NUMBER)}&kind=sms`)).find((m) => CODE_TEXT.test(m.text ?? ""));
        code = hit ? CODE_TEXT.exec(hit.text!)![1] : "";
        return hit?.provider ?? null;
      }, { message: "the verification SMS reaches the stub as a Twilio Messages request", timeout: 20_000 })
      .toBe("twilio");
    const phone = await asendOK("POST", "/api/v1/me/phone/verify", { code });
    adminMask = phone.number_masked;
    expect(adminMask.endsWith(ADMIN_NUMBER.slice(-4))).toBe(true);

    // The run's project: an SMS and a voice channel to the admin, a one-step ladder on the voice channel.
    const created = await asendOK("POST", `/api/v1/organizations/${orgID}/projects`, { slug: PROJECT_SLUG, name: PROJECT_SLUG });
    projectID = created.id;
    smsChannelID = (await asendOK("POST", `/api/v1/projects/${projectID}/notification-channels`, {
      type: "sms", name: SMS_CHANNEL, recipient: "user", recipient_user_id: adminID,
    })).id;
    voiceChannelID = (await asendOK("POST", `/api/v1/projects/${projectID}/notification-channels`, {
      type: "voice", name: VOICE_CHANNEL, recipient: "user", recipient_user_id: adminID,
    })).id;
    policyID = (await asendOK("POST", `/api/v1/projects/${projectID}/escalation-policies`, {
      name: POLICY_NAME, repeat_last: false, steps: [{ after_seconds: 0, targets: [{ type: "channel", id: voiceChannelID }] }],
    })).id;

    // Three monitors that fail at once, created paused so no check runs before their links exist:
    // an SMS alert (no ladder), a call from the ladder, a call linked directly (no ladder).
    const mk = async (name: string, extra: Record<string, unknown> = {}) =>
      (await asendOK("POST", `/api/v1/projects/${projectID}/monitors`, {
        name, type: "tcp", target: "127.0.0.1:1", region: "core",
        interval_seconds: 30, timeout_seconds: 5, retries: 0, failure_threshold: 1,
        confirm_interval_seconds: 0, auto_incident: true, renotify_seconds: 0, enabled: false, ...extra,
      })).id as string;
    monitors.sms = await mk(MON_SMS);
    monitors.ladder = await mk(MON_LADDER, { escalation_policy_id: policyID });
    monitors.flat = await mk(MON_FLAT);
    for (const [m, ch] of [[monitors.sms, smsChannelID], [monitors.flat, voiceChannelID]]) {
      const link = await asend("POST", `/api/v1/monitors/${m}/notifications`, { channel_id: ch });
      expect(link.status(), await link.text()).toBe(204);
    }
    for (const m of Object.values(monitors)) await asendOK("PATCH", `/api/v1/monitors/${m}`, { enabled: true });
  });

  test.afterAll(async () => {
    if (!api) return;
    if (!guardPassed) {
      await api.dispose();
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
    // 1. Telephony back as it was found, OFF first if it was off, so nothing more is sent. Secrets
    //    omitted = kept (the run's token stays stored under a cleared SID; the stub forgets it below).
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
        confirm_unroutable: true,
      };
      const r = await asend("PUT", "/api/v1/settings/telephony", body);
      if (!r.ok()) throw new Error(`PUT telephony -> ${r.status()} ${await r.text()}`);
    });
    // 2. The run's entities: incidents resolved, monitors, the policy, the channels, the project.
    for (const inc of Object.values(incidents)) {
      if (inc) await tryStep(`resolve ${inc.id}`, () => asend("POST", `/api/v1/incidents/${inc.id}/updates`, { status: "resolved", body: "e2e cleanup" }));
    }
    for (const m of Object.values(monitors)) if (m) await tryStep("delete monitor", () => asend("DELETE", `/api/v1/monitors/${m}`));
    if (policyID) await tryStep("delete policy", () => asend("DELETE", `/api/v1/escalation-policies/${policyID}`));
    for (const c of [smsChannelID, voiceChannelID]) if (c) await tryStep("delete channel", () => asend("DELETE", `/api/v1/notification-channels/${c}`));
    if (projectID) await tryStep("delete project", () => asend("DELETE", `/api/v1/projects/${projectID}`));
    await tryStep("leftovers", () => deleteLeftovers());
    await tryStep("delete my phone", () => asend("DELETE", "/api/v1/me/phone"));
    // 3. The stub held only what this run sent, to the run's number — then it forgets it all.
    await tryStep("stub recipients", async () => {
      const all = await stubRecords();
      const strangers = all.filter((m) => m.to !== ADMIN_NUMBER);
      console.log(`[phone-alerts-b] the stub recorded ${all.length} request(s): ${all.filter((m) => m.kind === "sms").length} SMS, ${all.filter((m) => m.kind === "call").length} call(s); ${strangers.length} outside the run's number`);
      if (strangers.length) throw new Error(`the stub received ${strangers.length} request(s) to numbers outside the run`);
    });
    await tryStep("clear stub", () => api.delete(`${STUB}/_stub/messages`));
    await tryStep("forget the token", () => api.post(`${STUB}/_stub/twilio/config`, { data: { auth_token: null } }));
    await api.dispose();
    expect(problems, "afterAll cleanup").toEqual([]);
  });

  test("1 — an SMS reply ACK <code> acknowledges the incident; the Phone panel shows it (§5.2, 4h)", async ({ page }) => {
    test.setTimeout(4 * 60_000);
    await waitDown(monitors.sms);
    const { id: incidentID, ref } = await waitIncident("sms");

    // The alert SMS carries a code (a person's verified number, inbound active, no ladder: no SNOOZE).
    let alert = undefined as StubRecord | undefined;
    await expect
      .poll(async () => {
        alert = (await stubRecords(`?to=${encodeURIComponent(ADMIN_NUMBER)}&kind=sms`)).find((m) => (m.text ?? "").startsWith(`[cerbix] DOWN ${MON_SMS}`));
        return !!alert;
      }, { message: "the DOWN SMS reaches the stub", timeout: 60_000, intervals: [2_000] })
      .toBe(true);
    const m = ACK_SUFFIX.exec(alert!.text ?? "");
    expect(m, "the alert SMS ends with ACK <code>").not.toBeNull();
    expect(alert!.text, "no ladder: SNOOZE is not offered").not.toContain("SNOOZE");
    const code = m![1];
    expect(deliveryOf(alert!.status_callback), "the SMS carries its status callback").toBeTruthy();

    // A reply that is not signed by the account is the same 403, and acknowledges nothing (P10).
    const forged = await stubInbound("sms", { to_url: smsURL, from: ADMIN_NUMBER, to: TWILIO_FROM, body: `ACK ${code}`, signature: "bad" });
    expect(forged.status, "a badly signed reply").toBe(403);
    expect((await aget(`/api/v1/incidents/${incidentID}`)).acknowledged_at ?? null).toBeNull();

    // The signed reply: cerbix answers TwiML naming the incident, and the incident is acknowledged.
    const reply = await stubInbound("sms", { to_url: smsURL, from: ADMIN_NUMBER, to: TWILIO_FROM, body: `ACK ${code}` });
    expect(reply.status).toBe(200);
    expect(reply.content_type).toMatch(/^text\/xml/);
    expect(reply.body).toMatch(new RegExp(`^<Response><Message>Acknowledged: incident ${ref}\\b.*</Message></Response>$`));
    expect((await aget(`/api/v1/incidents/${incidentID}`)).acknowledged_at, "the incident is acknowledged").toBeTruthy();

    // The provider's handset report for the SMS.
    const delivered = await stubInbound("status", { seq: alert!.seq, kind: "sms", status: "delivered" });
    expect(delivered.status).toBe(200);
    expect(delivered.body).toBe("<Response/>");

    const act = await activity(incidentID);
    expect(act.actions).toHaveLength(1);
    expect(act.actions[0]).toMatchObject({ action: "ack", via: "sms", minutes: null });
    const smsRow = act.deliveries.find((d: any) => d.kind === "sms" && d.reason === "sent");
    expect(smsRow.ack, "the code is closed by the acknowledgement").toBe("closed");
    expect(JSON.stringify(act), "no read carries the code").not.toContain(code);

    const panel = await openIncident(page, incidentID);
    const action = panel.getByTestId("action-row");
    await expect(action).toHaveCount(1);
    await expect(action.getByTestId("action-chip")).toHaveText("Acknowledged");
    if (act.actions[0].user_display_name) await expect(action.getByTestId("action-who")).toHaveText(act.actions[0].user_display_name);
    await expect(action.getByTestId("action-via")).toHaveText("SMS reply");
    const row = panel.locator(`[data-testid="delivery-row"][data-id="${smsRow.id}"]`);
    await expect(row.getByTestId("delivery-reason")).toContainText("Sent");
    await expect(row.getByTestId("delivery-callback")).toHaveText("Delivered");
    await expect(row.getByTestId("delivery-mask")).toHaveText(adminMask);
    await expect(row.getByTestId("delivery-ack-state")).toHaveText("closed");
    const smsClock = (await row.getByTestId("delivery-clock").innerText()).trim();
    await expect(action.getByTestId("action-detail")).toHaveText(`answered the ${smsClock} SMS`);
    // The action follows the SMS it answered: one list, oldest first.
    const order = await panel.locator('[data-testid="delivery-row"], [data-testid="action-row"]').evaluateAll((els) => els.map((e) => e.getAttribute("data-testid")));
    expect(order.indexOf("action-row")).toBeGreaterThan(order.indexOf("delivery-row"));
    await expect(page.getByTestId("incident-snooze-chip")).toHaveCount(0);
    await expectNoSecrets(page, [code]);
  });

  test("2 — an unanswered call is reported: No answer, and the retry is scheduled (§5.4, 3i)", async ({ page }) => {
    test.setTimeout(4 * 60_000);
    await waitDown(monitors.flat);
    const { id: incidentID } = await waitIncident("flat");
    const call = await sentCall(incidentID);
    const say = (call.record.say ?? []).join(" ");
    expect(say, "the call names the monitor").toContain(MON_FLAT);
    expect(say, "key 1 is offered").toContain(PRESS_1);
    expect(say, "no ladder: key 2 is not offered").not.toContain("Press 2");
    expect(call.record.gather_action, "the keypress posts to the delivery").toContain(`d=${call.delivery}`);

    const st = await stubInbound("status", { seq: call.seq, kind: "call", status: "no-answer", duration: 0 });
    expect(st.status).toBe(200);
    expect(st.body).toBe("<Response/>");
    flatFirstCall = { delivery: call.delivery, seq: call.seq };

    const first = (await activity(incidentID)).deliveries.find((d: any) => d.id === call.delivery);
    expect(first.callback_status).toBe("no-answer");
    expect(first.retry_at, "a retry is due").toBeTruthy();
    const dueIn = new Date(first.retry_at).getTime() - Date.now();
    expect(dueIn, "about 120 s later").toBeGreaterThan(60_000);
    expect(dueIn).toBeLessThanOrEqual(125_000);

    const panel = await openIncident(page, incidentID);
    const row = panel.locator(`[data-testid="delivery-row"][data-id="${call.delivery}"]`);
    await expect(row.getByTestId("delivery-reason")).toContainText("Sent");
    await expect(row.getByTestId("delivery-callback")).toHaveText("No answer");
    await expect(row.getByTestId("delivery-kind")).toContainText("Call");
    await expect(row.getByTestId("delivery-retry-at")).toHaveText(/^calling again at \d{2}:\d{2}:\d{2}$/);
    await expect(row.getByTestId("delivery-ack-state"), "a call carries no code").toHaveCount(0);
    await expectNoSecrets(page);
  });

  test("3 — key 2 on a ladder's call snoozes it 30 min: the panel's row, the strip, the header chip (§5.3, 4h, 4j)", async ({ page }) => {
    test.setTimeout(4 * 60_000);
    await waitDown(monitors.ladder);
    const { id: incidentID } = await waitIncident("ladder");
    const call = await sentCall(incidentID);
    const say = (call.record.say ?? []).join(" ");
    expect(say, "the step's call names the monitor").toContain(MON_LADDER);
    expect(say).toContain(PRESS_1);
    expect(say, "a ladder: key 2 is offered").toContain(PRESS_2);

    const pressed = await stubInbound("press", { seq: call.seq, digits: "2" });
    expect(pressed.status).toBe(200);
    expect(pressed.content_type).toMatch(/^text\/xml/);
    expect(pressed.body).toMatch(/^<Response><Say[^>]*>Snoozed for 30 minutes\.<\/Say><\/Response>$/);
    // The call ends answered.
    expect((await stubInbound("status", { seq: call.seq, kind: "call", status: "completed", duration: 18 })).status).toBe(200);

    const act = await activity(incidentID);
    expect(act.actions).toHaveLength(1);
    expect(act.actions[0]).toMatchObject({ action: "snooze", via: "voice", minutes: 30, delivery_id: call.delivery });
    // The first snooze of this incident: granted is its whole 30-minute window, exactly (§5.5 revision 14).
    expect(act.snooze).toMatchObject({ active: true, granted_seconds: 1800, cap_seconds: 14400 });
    const inc = await aget(`/api/v1/incidents/${incidentID}`);
    expect(inc.acknowledged_at ?? null, "a snooze never acknowledges").toBeNull();

    const panel = await openIncident(page, incidentID);
    await expect(page.getByTestId("incident-snooze-chip")).toHaveText(/^⏸ escalation snoozed until \d{2}:\d{2} · (29|30)m left$/);
    const strip = panel.getByTestId("incident-snooze-strip");
    await expect(strip).toHaveAttribute("data-state", "running");
    await expect(strip.getByTestId("snooze-chip")).toHaveText("Escalation snoozed");
    await expect(strip.getByTestId("snooze-text")).toHaveText(/^until \d{2}:\d{2}:\d{2} \(.+\) · (29|30) min left$/);
    // The limit line comes from granted_seconds alone, never from the browser's clock: exact, whatever
    // minute the countdown above is on (§5.5 revision 14, the external review's P2).
    await expect(strip.getByTestId("snooze-cap-text")).toHaveText("30 min of the 4 h limit granted · 3 h 30 min left");
    await expect(strip.getByTestId("snooze-by")).toHaveText(
      act.actions[0].user_display_name ? `by ${act.actions[0].user_display_name}, key 2 on a call` : "by key 2 on a call",
    );
    const action = panel.getByTestId("action-row");
    await expect(action).toHaveCount(1);
    await expect(action.getByTestId("action-chip")).toHaveText("Snoozed 30 min");
    await expect(action.getByTestId("action-via")).toHaveText("key 2 on a call");
    const row = panel.locator(`[data-testid="delivery-row"][data-id="${call.delivery}"]`);
    await expect(row.getByTestId("delivery-callback")).toHaveText("Answered 0:18");
    const callClock = (await row.getByTestId("delivery-clock").innerText()).trim();
    await expect(action.getByTestId("action-detail")).toContainText(`answered the ${callClock} call`);
    await expect(action.getByTestId("action-detail")).toContainText(/escalation paused until \d{2}:\d{2}:\d{2}/);
    await expectNoSecrets(page);
  });

  test("4 — the unanswered call is placed again ~120 s later; key 1 on the retry acknowledges (§5.4, 4i)", async ({ page }) => {
    test.slow();
    test.setTimeout(6 * 60_000);
    expect(flatFirstCall, "test 2 reported the first call unanswered").toBeTruthy();
    const { id: incidentID } = incidents.flat!;

    // Poll, never sleep blindly: the retry row and the stub's second call, bounded at 4 minutes.
    const retry = await (async () => {
      let found = null as { delivery: string; seq: number; record: StubRecord } | null;
      await expect
        .poll(async () => {
          const d = (await activity(incidentID)).deliveries.find((x: any) => x.retry_of === flatFirstCall!.delivery);
          if (!d || d.reason !== "sent") return d ? `retry row ${d.reason}` : "no retry row";
          const rec = (await stubRecords(`?to=${encodeURIComponent(ADMIN_NUMBER)}&kind=call`)).find((m) => deliveryOf(m.status_callback) === d.id);
          found = rec ? { delivery: d.id, seq: rec.seq, record: rec } : null;
          return found ? "placed" : "retry row without a stub record";
        }, { message: "the retry call is placed", timeout: 4 * 60_000, intervals: [5_000] })
        .toBe("placed");
      return found!;
    })();
    expect(retry.seq).toBeGreaterThan(flatFirstCall!.seq);
    expect((retry.record.say ?? []).join(" ")).toContain(PRESS_1);
    const calls = (await stubRecords(`?to=${encodeURIComponent(ADMIN_NUMBER)}&kind=call`)).filter((m) =>
      [flatFirstCall!.delivery, retry.delivery].includes(deliveryOf(m.status_callback) ?? ""),
    );
    expect(calls, "one call and one retry, at most once (P8)").toHaveLength(2);

    const pressed = await stubInbound("press", { seq: retry.seq, digits: "1" });
    expect(pressed.status).toBe(200);
    expect(pressed.body).toMatch(/^<Response><Say[^>]*>Acknowledged\.<\/Say><\/Response>$/);
    expect((await stubInbound("status", { seq: retry.seq, kind: "call", status: "completed", duration: 9 })).status).toBe(200);
    expect((await aget(`/api/v1/incidents/${incidentID}`)).acknowledged_at, "the incident is acknowledged").toBeTruthy();

    const act = await activity(incidentID);
    expect(act.actions).toHaveLength(1);
    expect(act.actions[0]).toMatchObject({ action: "ack", via: "voice", delivery_id: retry.delivery });
    const firstRow = act.deliveries.find((d: any) => d.id === flatFirstCall!.delivery);
    expect(firstRow.retry_at, "the retry was placed: nothing is due any more").toBeNull();

    const panel = await openIncident(page, incidentID);
    const first = panel.locator(`[data-testid="delivery-row"][data-id="${flatFirstCall!.delivery}"]`);
    const child = panel.locator(`[data-testid="delivery-row"][data-id="${retry.delivery}"]`);
    await expect(first.getByTestId("delivery-callback")).toHaveText("No answer");
    await expect(first.getByTestId("delivery-retry-at")).toHaveCount(0);
    await expect(child).toHaveAttribute("data-child", "true");
    const firstClock = (await first.getByTestId("delivery-clock").innerText()).trim();
    await expect(child.getByTestId("delivery-retry-of")).toHaveText(`retry of the ${firstClock} call`);
    await expect(child.getByTestId("delivery-alert")).toHaveText("Called again");
    await expect(child.getByTestId("delivery-callback")).toHaveText("Answered 0:09");
    await expect(child.getByTestId("delivery-mask")).toHaveText(adminMask);
    // The retry sits under the call it repeats; the acknowledgement follows the retry it answered.
    const ids = await panel.locator('[data-testid="delivery-row"], [data-testid="action-row"]').evaluateAll((els) =>
      els.map((e) => (e.getAttribute("data-testid") === "action-row" ? "action" : e.getAttribute("data-id"))),
    );
    expect(ids.indexOf(retry.delivery)).toBe(ids.indexOf(flatFirstCall!.delivery) + 1);
    expect(ids.indexOf("action")).toBeGreaterThan(ids.indexOf(retry.delivery));
    const action = panel.getByTestId("action-row");
    await expect(action.getByTestId("action-chip")).toHaveText("Acknowledged");
    await expect(action.getByTestId("action-via")).toHaveText("key 1 on a call");
    const retryClock = (await child.getByTestId("delivery-clock").innerText()).trim();
    await expect(action.getByTestId("action-detail")).toHaveText(`answered the ${retryClock} call`);
    await expect(page.getByTestId("incident-snooze-chip")).toHaveCount(0);
    await expectNoSecrets(page);
  });

  test("5 — Settings → Telephony: the inbound states and Regenerate URLs (§5.1, 1j–1n, 1k)", async ({ page }) => {
    const card = page.getByTestId("telephony-inbound");
    const pill = page.getByTestId("telephony-inbound-pill");
    const openSettings = async () => {
      await page.goto("/settings?tab=telephony");
      await expect(page.getByTestId("telephony-panel")).toBeVisible();
      await expect(card).toBeVisible();
    };

    // 1j — active: three addresses carrying the route key.
    await openSettings();
    await expect(pill).toHaveText("Active");
    const before = await aget("/api/v1/settings/telephony");
    expect(before.inbound.state).toBe("active");
    const oldSMS = before.inbound.sms_url as string;
    const oldKey = /\/api\/v1\/telephony\/([^/]+)\/sms$/.exec(oldSMS)![1];
    expect(oldKey).toMatch(/^[A-Za-z0-9_-]{22}$/);
    await expect(card.getByTestId("telephony-inbound-url-sms")).toHaveText(oldSMS);
    await expect(card.getByTestId("telephony-inbound-url-gather")).toHaveText(before.inbound.gather_url);
    await expect(card.getByTestId("telephony-inbound-url-status")).toHaveText(before.inbound.status_url);
    await expect(card.getByTestId("telephony-inbound-key")).toHaveText([oldKey, oldKey, oldKey]);
    await expectNoSecrets(page);

    // 1k — Regenerate URLs, with its confirmation; the old key stops selecting anything at once.
    await card.getByTestId("telephony-inbound-regenerate").click();
    await expect(card.getByTestId("telephony-inbound-confirm")).toContainText("Regenerate the inbound URLs?");
    const regen = page.waitForResponse((r) => r.request().method() === "POST" && r.url().endsWith("/api/v1/settings/telephony/regenerate-routes"));
    await card.getByTestId("telephony-inbound-confirm-go").click();
    expect((await regen).status()).toBe(200);
    await expect(card.getByTestId("telephony-inbound-regenerated")).toHaveText("✓ New URLs generated. Paste the new SMS address into the Twilio console now.");
    const after = await aget("/api/v1/settings/telephony");
    const newSMS = after.inbound.sms_url as string;
    const newKey = /\/api\/v1\/telephony\/([^/]+)\/sms$/.exec(newSMS)![1];
    expect(newKey).not.toBe(oldKey);
    await expect(card.getByTestId("telephony-inbound-url-sms")).toHaveText(newSMS);
    await expect(card.getByTestId("telephony-inbound-key")).toHaveText([newKey, newKey, newKey]);
    smsURL = newSMS;

    const toOld = await stubInbound("sms", { to_url: oldSMS, from: STRANGER, to: TWILIO_FROM, body: "ACK" });
    expect(toOld.status, "a signed request to the old address").toBe(403);
    const toNew = await stubInbound("sms", { to_url: newSMS, from: STRANGER, to: TWILIO_FROM, body: "ACK" });
    expect(toNew.status, "a signed request to the new address").toBe(200);
    expect(toNew.body, "a number nobody holds gets no reply").toBe("<Response/>");

    // 1l — no Public base URL on the card.
    let view = await putTelephony({ public_base_url: "" });
    expect(view.inbound).toMatchObject({ state: "no_public_url", sms_url: null, gather_url: null, status_url: null });
    await openSettings();
    await expect(pill).toHaveText("Off · no public URL");
    await expect(card.getByTestId("telephony-inbound-urls")).toHaveCount(0);
    await expect(card.getByTestId("telephony-inbound-regenerate")).toHaveCount(0);

    // 1m — a generic HTTP gateway (the stub's, as part (a) uses it) cannot receive.
    const g = original?.generic_http ?? {};
    view = await putTelephony({
      provider: "generic_http",
      generic_http: {
        method: g.method || "POST", url: `${STUB_IN_STACK}sms`, content_type: g.content_type || "application/json",
        body_template: g.body_template || '{"to": "{{to}}", "from": "{{from}}", "text": "{{text}}"}',
        from: g.from || "CERBIX", response_code_field: g.response_code_field ?? "",
      },
    });
    expect(view.inbound).toMatchObject({ state: "unsupported_by_provider", sms_url: null, gather_url: null, status_url: null });
    await openSettings();
    await expect(pill).toHaveText("Not available");
    await expect(card.getByTestId("telephony-inbound-urls")).toHaveCount(0);
    await expect(card.getByTestId("telephony-inbound-regenerate")).toHaveCount(0);

    // 1n — Twilio with its own Public base URL, switched off: the addresses are shown, unchanged.
    view = await putTelephony({ enabled: false });
    expect(view.inbound.state).toBe("telephony_disabled");
    expect(view.inbound.sms_url, "the address survives the switch").toBe(newSMS);
    await openSettings();
    await expect(pill).toHaveText("Off");
    await expect(card.getByTestId("telephony-inbound-url-sms")).toHaveText(newSMS);
    await expect(card.getByTestId("telephony-inbound-regenerate")).toBeVisible();
    const off = await stubInbound("sms", { to_url: newSMS, from: STRANGER, to: TWILIO_FROM, body: "ACK" });
    expect(off.status, "while phone alerts are off the address refuses every request").toBe(403);
    await expectNoSecrets(page);
  });
});
