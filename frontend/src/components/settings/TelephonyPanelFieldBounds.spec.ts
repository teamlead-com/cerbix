import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import TelephonyPanel from "@/components/settings/TelephonyPanel.vue";

// FR-046 I10 (func-field-bounds.md §3 D1–D3, §4.3): the instance telephony settings' public base URL,
// 2,000 code points. The settings are a PUT of the whole object: an over-long value is sent only when
// it is byte for byte the loaded one — what the GET returned, then what each save returned — with the
// hint under the field; anything else over the limit is refused before sending, under the field and
// under Save, with the server's sentence.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const sessionState = vi.hoisted(() => ({
  value: null as null | Record<string, unknown>,
}));
vi.mock("@/stores/session", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useSession: () => {
      if (!sessionState.value) {
        sessionState.value = reactive({
          isGlobalAdmin: true,
          user: { id: "u1", email: "admin@cerbix.local" },
          phone: { number_masked: "+90•••••6869", verified: true, language: null },
          telephonyEnabled: true,
          fetchMe: vi.fn(async () => {}),
        });
      }
      return sessionState.value;
    },
  };
});

type View = Record<string, unknown>;
type Body = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

// A provider account identifier of the right shape, spelled in two parts so the tree holds no
// string that reads as a real one (iter-0222).
const ACCOUNT_SID = "AC" + "7f3e0c1b9a4d6e2f8a0b3c5d7e9f1a2b";

function twilioView(over: View = {}): View {
  return {
    configured: true,
    encryption_key_configured: true,
    enabled: true,
    provider: "twilio",
    twilio: { account_sid: ACCOUNT_SID, auth_token_set: true, auth_token_unreadable: false, from: "+15550100" },
    generic_http: { method: "POST", url: "", headers_set: false, headers_unreadable: false, content_type: "application/json", body_template: "", from: "", response_code_field: "" },
    public_base_url: "",
    voice_language: "en-US",
    sms_encoding: "transliterate",
    sms_max_segments: 2,
    storm: { per_incident_per_hour: 5, per_number_per_hour: 20 },
    ...over,
  };
}

let telephonyView: View;
let mailURL: string;
// FR-041c: the usage read, or a failure of it (1u).
let usageRead: View | null;

function counter(used: number, limit: number | null, warned: 80 | 100 | null = null) {
  return { used, limit, warned };
}
function usageView(over: View = {}): View {
  return {
    month: "2026-11",
    resets_at: "2026-12-01T00:00:00Z",
    sms_segments: counter(412, 1000),
    call_minutes: counter(37, 120),
    own_provider_projects: [],
    ...over,
  };
}

function ok<T>(data: T) {
  return { data, error: undefined, response: { status: 200, ok: true } };
}
function fail(status: number, error: unknown) {
  return { data: undefined, error, response: { status, ok: false } };
}

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  sessionState.value = null;
  telephonyView = twilioView();
  mailURL = "https://cerbix.example.com";
  usageRead = usageView();
  apiMock.GET.mockImplementation(async (path: string) => {
    if (path === "/api/v1/settings/telephony") return ok(telephonyView);
    if (path === "/api/v1/settings/telephony/usage") return usageRead ? ok(usageRead) : fail(500, { error: "internal error" });
    if (path === "/api/v1/settings/mail") return ok({ public_base_url: mailURL });
    return ok({});
  });
});

async function mountPanel(): Promise<VueWrapper> {
  const w = mount(TelephonyPanel);
  await flushPromises();
  // the mock session is created by the panel's first useSession()
  return w;
}

const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const tid = (w: VueWrapper, id: string) => w.get(`[data-testid="${id}"]`);
const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
const text = (w: VueWrapper, id: string) => norm(tid(w, id).text());

function putBodies(): Body[] {
  return apiMock.PUT.mock.calls.map((c) => (c[1] as { body: Body }).body);
}
async function save(w: VueWrapper) {
  await tid(w, "telephony-save").trigger("click");
  await flushPromises();
}

const SENTENCE = "Public base URL must be at most 2000 characters";
const HINT = "This public base URL is longer than 2000 characters. Shorten it to change it.";
const url = (n: number) => `https://x.example/${"a".repeat(n - 18)}`; // a URL of exactly n characters
const input = (w: VueWrapper) => tid(w, "telephony-public-base-url");

describe("TelephonyPanel · public base URL bound", () => {
  it("saves a new URL of 2,000 characters", async () => {
    apiMock.PUT.mockImplementation(async (_p: string, init: { body: Body }) => ok(twilioView({ public_base_url: init.body.public_base_url })));
    const w = await mountPanel();
    await input(w).setValue(url(2000));
    await flushPromises();
    expect(has(w, "telephony-public-base-url-bound-error")).toBe(false);
    await save(w);
    expect(putBodies()).toHaveLength(1);
    expect(putBodies()[0].public_base_url).toBe(url(2000));
  });

  it("refuses 2,001 with the server's sentence under the field and under Save; nothing is sent", async () => {
    const w = await mountPanel();
    await input(w).setValue(url(2001));
    await flushPromises();
    expect(text(w, "telephony-public-base-url-bound-error")).toBe(SENTENCE);
    await save(w);
    expect(apiMock.PUT).not.toHaveBeenCalled();
    expect(text(w, "telephony-save-note")).toBe(SENTENCE);
  });

  it("sends an old over-long URL back byte for byte, with the hint, while another field changes", async () => {
    const old = `${url(2500)} `;
    telephonyView = twilioView({ public_base_url: old });
    apiMock.PUT.mockImplementation(async (_p: string, init: { body: Body }) => ok(twilioView({ public_base_url: init.body.public_base_url, voice_language: init.body.voice_language })));
    const w = await mountPanel();
    expect(text(w, "telephony-public-base-url-bound-hint")).toBe(HINT);
    await tid(w, "telephony-voice-language").setValue("de-DE");
    await save(w);
    expect(putBodies()).toHaveLength(1);
    expect(putBodies()[0].public_base_url).toBe(old);
  });

  it("refuses it trimmed or changed to another over-long URL", async () => {
    const old = `${url(2500)} `;
    telephonyView = twilioView({ public_base_url: old });
    const w = await mountPanel();
    await input(w).setValue(old.trim());
    await flushPromises();
    expect(text(w, "telephony-public-base-url-bound-error")).toBe(SENTENCE);
    expect(has(w, "telephony-public-base-url-bound-hint")).toBe(false);
    await input(w).setValue(`${old}x`);
    await save(w);
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });

  it("takes what the save returned as the loaded value", async () => {
    const old = url(2500);
    telephonyView = twilioView({ public_base_url: old });
    apiMock.PUT.mockImplementation(async () => ok(twilioView({ public_base_url: "" })));
    const w = await mountPanel();
    await save(w);
    expect(putBodies()).toHaveLength(1);
    await input(w).setValue(old);
    await flushPromises();
    expect(text(w, "telephony-public-base-url-bound-error"), "the stored value is now empty, so the old one is a change").toBe(SENTENCE);
  });
});

// Review P2-1: the server stores the public base URL with the white space at its ends removed and
// measures it so; an over-long one passes only when sent byte for byte as its GET returns it.
describe("TelephonyPanel · public base URL, measured trimmed", () => {
  it("accepts a new URL at the limit with white space at an end", async () => {
    apiMock.PUT.mockImplementation(async (_p: string, init: { body: Body }) => ok(twilioView({ public_base_url: init.body.public_base_url.trim() })));
    const w = await mountPanel();
    await input(w).setValue(`${url(2000)} `);
    await flushPromises();
    expect(has(w, "telephony-public-base-url-bound-error")).toBe(false);
    await save(w);
    expect(putBodies()).toHaveLength(1);
    expect(putBodies()[0].public_base_url).toBe(`${url(2000)} `);
  });

  it("an old over-long URL with a trailing space, saved untouched, is not an error afterwards", async () => {
    const old = `${url(2500)} `;
    telephonyView = twilioView({ public_base_url: old });
    apiMock.PUT.mockImplementation(async (_p: string, init: { body: Body }) =>
      ok(twilioView({ public_base_url: init.body.public_base_url.trim(), voice_language: init.body.voice_language })),
    );
    const w = await mountPanel();
    await tid(w, "telephony-voice-language").setValue("de-DE");
    await save(w);
    expect(putBodies()[0].public_base_url).toBe(old);
    expect((input(w).element as HTMLInputElement).value).toBe(old.trim());
    expect(has(w, "telephony-public-base-url-bound-error")).toBe(false);
    expect(text(w, "telephony-public-base-url-bound-hint")).toBe(HINT);
  });
});

// Review P3-N3: after a save the panel takes the public base URL from the server's answer, so a
// keystroke made while the request is in flight would be overwritten without a word. While it is in
// flight the field is disabled.
describe("TelephonyPanel · public base URL while a save is in flight (P3-N3)", () => {
  it("is disabled during the request and enabled again after it", async () => {
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    apiMock.PUT.mockImplementation(async (_p: string, init: { body: Body }) => {
      await gate;
      return ok(twilioView({ public_base_url: init.body.public_base_url }));
    });
    const w = await mountPanel();
    // As a person meets it: a disabled input, or one inside a disabled fieldset.
    const disabled = () => input(w).element.matches(":disabled");
    expect(disabled(), "before the save").toBe(false);
    await tid(w, "telephony-save").trigger("click");
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    expect(disabled(), "during the save").toBe(true);
    release();
    await flushPromises();
    expect(disabled(), "after the save").toBe(false);
  });
});
