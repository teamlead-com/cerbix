import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import ProjectTelephonyPanel from "@/components/settings/ProjectTelephonyPanel.vue";

// Review P2-2 and P3-1 of FR-041c: Settings → Project → Telephony across a project switch and on
// leaving the page. What is pinned: no answer, no error and no end of a loading flag from a request
// of a previous project changes the current one; on a switch the previous project's block, form,
// baseline and usage are dropped at once, before the new answer; after unmount the typed secrets are
// blank, the read with its inbound addresses is gone, and a late answer refills nothing. Every
// answer here is a promise the test resolves by hand, in the order the case needs.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const sessionState = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/session", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useSession: () => {
      if (!sessionState.value) {
        sessionState.value = reactive({
          user: { id: "u1", email: "dara@example.com" },
          phone: { number_masked: "+1•••••0142", verified: true, language: null },
          telephonyEnabled: true,
          fetchMe: vi.fn(async () => {}),
        });
      }
      return sessionState.value;
    },
  };
});

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

// ── Hand-resolved answers ───────────────────────────────────────────────────────────────────────
interface Pending {
  method: string;
  path: string;
  pid: string;
  body: unknown;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: { projectID?: string } }; body?: unknown }) =>
    new Promise((resolve, reject) => {
      pending.push({ method, path, pid: opts?.params?.path?.projectID ?? "", body: opts?.body, resolve, reject });
    });
}
/** The first request still waiting for `method path` of project `pid`, taken off the list. */
function take(method: string, path: string, pid: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.pid === pid);
  expect(i, `a pending ${method} ${path} for ${pid}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const READ = "/api/v1/projects/{projectID}/telephony";
const USAGE = "/api/v1/projects/{projectID}/telephony/usage";

function ok<T>(data: T, status = 200) {
  return { data, error: undefined, response: { status, ok: true } };
}
function fail(status: number, error: unknown) {
  return { data: undefined, error, response: { status, ok: false } };
}

// ── Three projects, each with its own block ─────────────────────────────────────────────────────
const PA = "0a0a0a0a-1111-4111-8111-aaaaaaaaaaaa";
const PB = "0b0b0b0b-2222-4222-8222-bbbbbbbbbbbb";
const PC = "0c0c0c0c-3333-4333-8333-cccccccccccc";
// Built from parts: no literal account id in the tree.
const sid = (pair: string) => "AC" + pair.repeat(16);
const SID = { [PA]: sid("a1"), [PB]: sid("b2"), [PC]: sid("c3") } as Record<string, string>;
const FROM = { [PA]: "+15550101", [PB]: "+15550102", [PC]: "+15550103" } as Record<string, string>;
const KEY = { [PA]: "keyAAAAAAAAAAAAAAAAAAA", [PB]: "keyBBBBBBBBBBBBBBBBBBB", [PC]: "keyCCCCCCCCCCCCCCCCCCC" } as Record<string, string>;
const BASE = "https://cerbix.example.com/api/v1/telephony/";

function blockRead(pid: string): Obj {
  return {
    own: {
      encryption_key_configured: true,
      enabled: true,
      provider: "twilio",
      twilio: { account_sid: SID[pid], auth_token_set: true, auth_token_unreadable: false, from: FROM[pid] },
      generic_http: { method: "POST", url: "", headers_set: false, headers_unreadable: false, content_type: "application/json", body_template: "", from: "", response_code_field: "" },
      voice_language: "en-US",
      sms_encoding: "transliterate",
      sms_max_segments: 2,
      storm: { per_incident_per_hour: 5, per_number_per_hour: 20 },
      quota_sms_segments: null,
      quota_call_minutes: null,
      inbound: { state: "active", sms_url: `${BASE}${KEY[pid]}/sms`, gather_url: `${BASE}${KEY[pid]}/voice/gather`, status_url: `${BASE}${KEY[pid]}/status` },
    },
    effective: { enabled: true, can_call: true, inbound_state: "active", own_block: true, encryption_key_configured: true },
  };
}
const USED = { [PA]: 11, [PB]: 22, [PC]: 33 } as Record<string, number>;
const usageOf = (pid: string): Obj => ({
  month: "2026-11",
  resets_at: "2026-12-01T00:00:00Z",
  sms_segments: { used: USED[pid], limit: null, warned: null },
  call_minutes: { used: 0, limit: null, warned: null },
});

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  sessionState.value = null;
  pending = [];
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.PUT.mockImplementation(deferredCall("PUT"));
  apiMock.POST.mockImplementation(deferredCall("POST"));
  apiMock.DELETE.mockImplementation(deferredCall("DELETE"));
});

function mountPanel(pid: string): VueWrapper {
  return mount(ProjectTelephonyPanel, { props: { projectId: pid, canWrite: true, canManage: true } });
}
/** Answers the read and the usage of `pid` that are waiting. */
async function answerLoad(pid: string) {
  take("GET", READ, pid).resolve(ok(blockRead(pid)));
  take("GET", USAGE, pid).resolve(ok(usageOf(pid)));
  await flushPromises();
}

const tid = (w: VueWrapper, id: string) => w.get(`[data-testid="${id}"]`);
const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
const inputValue = (w: VueWrapper, id: string) => (tid(w, id).element as HTMLInputElement).value;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;

/** Nothing of any project is held: no read, an empty form and baseline, no usage. */
function expectNoProjectState(w: VueWrapper, what: string) {
  const v = vm(w);
  expect(v.read, `${what}: no read is held`).toBeNull();
  expect(v.form.twilio.account_sid, `${what}: no account id in the form`).toBe("");
  expect(v.form.twilio.from, `${what}: no sender in the form`).toBe("");
  expect(v.form.twilio.auth_token, `${what}: no typed token`).toBe("");
  expect(v.form.generic.headers, `${what}: no typed headers`).toBe("");
  for (const pid of [PA, PB, PC]) {
    expect(v.baseline, `${what}: the baseline is no project's`).not.toContain(SID[pid]);
    expect(JSON.stringify(v.form), `${what}: the form is no project's`).not.toContain(SID[pid]);
  }
  expect(v.usage, `${what}: no usage is held`).toBeNull();
}

describe("ProjectTelephonyPanel · a project switch (review P2-2)", () => {
  it("A → B → C with answers in reverse order (C, B, A): each switch drops the previous state at once, and the screen and the next Save carry only C's", async () => {
    const w = mountPanel(PA);
    await flushPromises();
    await answerLoad(PA);
    expect(inputValue(w, "project-twilio-account-sid")).toBe(SID[PA]);
    // A's own Save is in flight when the user moves on; then A's usage is read again by a Try again.
    await tid(w, "project-twilio-auth-token").setValue("tok-typed-for-A");
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    const saveA = take("PUT", READ, PA);

    await w.setProps({ projectId: PB });
    expectNoProjectState(w, "right after the switch to B");
    expect(w.text()).toContain("Loading…");
    await w.setProps({ projectId: PC });
    expectNoProjectState(w, "right after the switch to C");

    // C answers first, then B, then A (its read was answered already: its Save answers last).
    await answerLoad(PC);
    expect(inputValue(w, "project-twilio-account-sid")).toBe(SID[PC]);
    await answerLoad(PB);
    saveA.resolve(ok(blockRead(PA)));
    await flushPromises();

    expect(inputValue(w, "project-twilio-account-sid")).toBe(SID[PC]);
    expect(inputValue(w, "project-twilio-from")).toBe(FROM[PC]);
    expect(inputValue(w, "project-twilio-auth-token")).toBe("");
    expect(w.text()).toContain(KEY[PC]);
    expect(w.text()).not.toContain(KEY[PA]);
    expect(w.text()).not.toContain(KEY[PB]);
    expect(vm(w).usage.sms_segments.used).toBe(USED[PC]);
    expect(has(w, "project-telephony-saved")).toBe(false);

    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    const saveC = take("PUT", READ, PC);
    const body = saveC.body as Obj;
    expect(body.twilio.account_sid).toBe(SID[PC]);
    expect(body.twilio.from).toBe(FROM[PC]);
    expect(body.twilio.auth_token).toBeUndefined();
    expect(JSON.stringify(body)).not.toContain(SID[PA]);
    expect(JSON.stringify(body)).not.toContain(SID[PB]);
  });

  it("a previous project's load that ends first does not end the current one's Loading…, so no Save can carry its fields", async () => {
    const w = mountPanel(PA);
    await flushPromises();
    // A's read answers; A's usage is still out when the user moves on to B.
    take("GET", READ, PA).resolve(ok(blockRead(PA)));
    await flushPromises();
    await w.setProps({ projectId: PB });
    // A's usage answers now, while B's read and usage are still out.
    take("GET", USAGE, PA).resolve(ok(usageOf(PA)));
    await flushPromises();
    expect(w.text(), "B is still loading").toContain("Loading…");
    expect(has(w, "project-telephony-save")).toBe(false);
    await answerLoad(PB);
    expect(inputValue(w, "project-twilio-account-sid")).toBe(SID[PB]);
  });

  it("a late error of project A does not appear on project B", async () => {
    const w = mountPanel(PA);
    await flushPromises();
    // A's read fails; A's usage is still out when the user switches to B.
    take("GET", READ, PA).resolve(fail(500, { error: "internal error" }));
    await flushPromises();
    await w.setProps({ projectId: PB });
    expect(vm(w).loadError, "A's failure is dropped at the switch").toBe("");
    take("GET", USAGE, PA).reject(new Error("network"));
    await flushPromises();
    expect(has(w, "project-telephony-load-error"), "no error of A on B").toBe(false);
    expect(w.text()).toContain("Loading…");
    await answerLoad(PB);
    expect(has(w, "project-telephony-load-error")).toBe(false);
    expect(w.text()).not.toContain("Could not load this project's phone settings.");
    expect(inputValue(w, "project-twilio-account-sid")).toBe(SID[PB]);
  });

  it("a 403 or a failed read of the next project leaves no form or baseline of the previous one", async () => {
    const w = mountPanel(PA);
    await flushPromises();
    await answerLoad(PA);
    await tid(w, "project-twilio-auth-token").setValue("tok-typed-for-A");
    await w.setProps({ projectId: PB });
    take("GET", READ, PB).resolve(fail(403, { error: "forbidden" }));
    take("GET", USAGE, PB).resolve(ok(usageOf(PB)));
    await flushPromises();
    expect(vm(w).read).toBeNull();
    expect(vm(w).form.twilio.account_sid).toBe("");
    expect(vm(w).form.twilio.auth_token).toBe("");
    expect(vm(w).baseline).not.toContain(SID[PA]);
    await w.setProps({ projectId: PC });
    take("GET", READ, PC).resolve(fail(502, { error: "bad gateway" }));
    take("GET", USAGE, PC).resolve(ok(usageOf(PC)));
    await flushPromises();
    expect(vm(w).read).toBeNull();
    expect(JSON.stringify(vm(w).form)).not.toContain(SID[PA]);
    expect(vm(w).baseline).not.toContain(SID[PA]);
  });

  it("losing project:write drops the read, the form and the baseline at once", async () => {
    const w = mountPanel(PA);
    await flushPromises();
    await answerLoad(PA);
    await w.setProps({ canWrite: false, canManage: false });
    expect(vm(w).read).toBeNull();
    expect(vm(w).form.twilio.account_sid).toBe("");
    expect(vm(w).baseline).not.toContain(SID[PA]);
  });
});

describe("ProjectTelephonyPanel · leaving the page (review P3-1)", () => {
  it("after unmount the secrets are blank, the read and its addresses are gone, and a late answer changes nothing", async () => {
    const w = mountPanel(PA);
    await flushPromises();
    await answerLoad(PA);
    expect(w.text()).toContain(KEY[PA]);
    await tid(w, "project-twilio-auth-token").setValue("tok-typed-before-leaving");
    // A save and a test are in flight when the page is left.
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    const save = take("PUT", READ, PA);
    const v = vm(w);
    w.unmount();
    expect(v.form.twilio.auth_token).toBe("");
    expect(v.form.generic.headers).toBe("");
    expect(v.read).toBeNull();
    expect(v.unroutable).toBeNull();
    expect(JSON.stringify(v.form)).not.toContain(SID[PA]);
    save.resolve(ok(blockRead(PA)));
    await flushPromises();
    expect(v.read, "a late save answer refills no read").toBeNull();
    expect(JSON.stringify(v.form)).not.toContain(SID[PA]);
    expect(v.saved).toBe(false);
    expect(v.saving).toBe(false);
  });

  it("a read that answers after unmount refills nothing and ends no flag", async () => {
    const w = mountPanel(PA);
    await flushPromises();
    const v = vm(w);
    w.unmount();
    expect(v.loading).toBe(true);
    await answerLoad(PA);
    expect(v.read).toBeNull();
    expect(v.usage).toBeNull();
    expect(v.loading, "the old load's end is not this page's").toBe(true);
    expect(JSON.stringify(v.form)).not.toContain(SID[PA]);
  });
});
