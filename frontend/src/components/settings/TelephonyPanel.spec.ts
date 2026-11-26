import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import TelephonyPanel from "@/components/settings/TelephonyPanel.vue";

// FR-041a §4.1, mock §1 (1a–1i, 1c′, 1c″): Settings → Administration → Telephony. The assertions
// are on what the admin sees and on the BODY that leaves the page: a secret nobody retyped is
// absent from it, both provider blocks always travel, and a confirmed save is the refused body plus
// `confirm_unroutable: true`. The server's sentences are shown as they come (rulings 8 and 9).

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

function gatewayView(over: View = {}): View {
  return twilioView({
    provider: "generic_http",
    generic_http: {
      method: "POST",
      url: "https://sms-gw.example.net/v2/messages",
      headers_set: true,
      headers_unreadable: false,
      content_type: "application/json",
      body_template: '{"to": "{{to}}", "from": "{{from}}", "message": "{{text}}"}',
      from: "CERBIX",
      response_code_field: "error_code",
    },
    ...over,
  });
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

function session() {
  return sessionState.value as { phone: unknown; fetchMe: ReturnType<typeof vi.fn> };
}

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

describe("TelephonyPanel · 1a not configured", () => {
  it("opens on Twilio with the §4.1 defaults and the 'Off · not configured' pill", async () => {
    telephonyView = {
      configured: false,
      encryption_key_configured: true,
      enabled: false,
      provider: "",
      twilio: { account_sid: "", auth_token_set: false, from: "" },
      generic_http: { method: "", url: "", headers_set: false, content_type: "", body_template: "", from: "", response_code_field: "" },
    };
    const w = await mountPanel();
    expect(text(w, "telephony-pill")).toBe("Off · not configured");
    expect((tid(w, "telephony-provider-twilio").element as HTMLInputElement).checked).toBe(true);
    expect((tid(w, "telephony-provider-generic").element as HTMLInputElement).checked).toBe(false);
    expect((tid(w, "telephony-enabled").element as HTMLInputElement).checked).toBe(false);
    expect((tid(w, "telephony-voice-language").element as HTMLInputElement).value).toBe("en-US");
    expect((tid(w, "telephony-encoding-transliterate").element as HTMLInputElement).checked).toBe(true);
    expect((tid(w, "telephony-max-segments").element as HTMLSelectElement).value).toBe("2");
    expect((tid(w, "telephony-storm-incident").element as HTMLInputElement).value).toBe("5");
    expect((tid(w, "telephony-storm-number").element as HTMLInputElement).value).toBe("20");
    expect(text(w, "telephony-save-note")).toBe("Nothing is stored until you save.");
    expect((tid(w, "twilio-auth-token").attributes("placeholder"))).toBe("auth token");
    expect(has(w, "twilio-auth-token-stored")).toBe(false);
  });

  it("pills read 'On · Twilio', 'On · Generic HTTP' and 'Off'", async () => {
    let w = await mountPanel();
    expect(text(w, "telephony-pill")).toBe("On · Twilio");
    telephonyView = gatewayView();
    w = await mountPanel();
    expect(text(w, "telephony-pill")).toBe("On · Generic HTTP");
    telephonyView = twilioView({ enabled: false });
    w = await mountPanel();
    expect(text(w, "telephony-pill")).toBe("Off");
  });
});

describe("TelephonyPanel · 1b secrets and the whole-group body", () => {
  it("marks a stored token, never echoes it, and keeps it by leaving the key out of the body", async () => {
    apiMock.PUT.mockResolvedValue(ok(telephonyView));
    const w = await mountPanel();
    expect(text(w, "twilio-auth-token-stored")).toBe("✓ stored");
    const token = tid(w, "twilio-auth-token");
    expect(token.attributes("placeholder")).toBe("•••••••• (unchanged)");
    expect((token.element as HTMLInputElement).value).toBe("");
    await save(w);
    const [body] = putBodies();
    expect(body.twilio).toEqual({ account_sid: ACCOUNT_SID, from: "+15550100" });
    expect("auth_token" in body.twilio).toBe(false);
    // both provider blocks travel, so switching provider never wipes the other's stored fields
    expect(body.generic_http).toEqual({
      method: "POST",
      url: "",
      content_type: "application/json",
      body_template: "",
      from: "",
      response_code_field: "",
    });
    expect(body).toMatchObject({
      enabled: true,
      provider: "twilio",
      public_base_url: "",
      voice_language: "en-US",
      sms_encoding: "transliterate",
      sms_max_segments: 2,
      storm: { per_incident_per_hour: 5, per_number_per_hour: 20 },
    });
    expect("confirm_unroutable" in body).toBe(false);
  });

  it("sends a typed token, then clears the field after the save", async () => {
    apiMock.PUT.mockResolvedValue(ok(telephonyView));
    const w = await mountPanel();
    await tid(w, "twilio-auth-token").setValue("tok-123");
    await save(w);
    expect(putBodies()[0].twilio.auth_token).toBe("tok-123");
    expect((tid(w, "twilio-auth-token").element as HTMLInputElement).value).toBe("");
  });

  it("names a Messaging Service From as SMS only", async () => {
    const w = await mountPanel();
    expect(has(w, "telephony-messaging-note")).toBe(false);
    await tid(w, "twilio-from").setValue("MG0123456789abcdef0123456789abcdef");
    expect(text(w, "telephony-messaging-note")).toContain("SMS only.");
  });
});

describe("TelephonyPanel · unreadable secrets", () => {
  it("a token the keys cannot open is not shown as stored and healthy", async () => {
    telephonyView = twilioView({ twilio: { account_sid: ACCOUNT_SID, auth_token_set: true, auth_token_unreadable: true, from: "+15550100" } });
    const w = await mountPanel();
    const mark = tid(w, "twilio-auth-token-stored");
    expect(norm(mark.text())).toBe("stored · cannot be read");
    expect(mark.text()).not.toContain("✓");
    expect(mark.classes()).toContain("text-down");
    expect(mark.classes()).not.toContain("text-up");
    expect(tid(w, "twilio-auth-token").attributes("placeholder")).toBe("stored, but unreadable — type it again");
  });

  it("headers the keys cannot open read the same", async () => {
    telephonyView = gatewayView({ generic_http: { ...(gatewayView().generic_http as View), headers_unreadable: true } });
    const w = await mountPanel();
    expect(text(w, "generic-headers-stored")).toBe("stored · cannot be read");
    expect(tid(w, "generic-headers-stored").classes()).toContain("text-down");
    expect(tid(w, "generic-headers").attributes("placeholder")).toBe("stored, but unreadable — type it again");
  });
});

describe("TelephonyPanel · the gateway block while Twilio is selected", () => {
  beforeEach(() => {
    telephonyView = gatewayView({ enabled: false });
    apiMock.PUT.mockResolvedValue(ok(telephonyView));
  });

  it("a header line that does not parse, left in the hidden block, does not stop Save", async () => {
    const w = await mountPanel();
    await tid(w, "generic-headers").setValue("not a header");
    await tid(w, "telephony-provider-twilio").setValue(true);
    await save(w);
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    const g = putBodies()[0].generic_http;
    expect("headers" in g).toBe(false);
    expect("headers_clear" in g).toBe(false);
  });

  it("a removal marked in the hidden block is not sent", async () => {
    const w = await mountPanel();
    await tid(w, "generic-headers-remove").trigger("click");
    await tid(w, "telephony-provider-twilio").setValue(true);
    await save(w);
    const g = putBodies()[0].generic_http;
    expect("headers_clear" in g).toBe(false);
    expect("headers" in g).toBe(false);
  });

  it("typed headers in the hidden block are not sent", async () => {
    const w = await mountPanel();
    await tid(w, "generic-headers").setValue("X-Api-Key: abc");
    await tid(w, "telephony-provider-twilio").setValue(true);
    await save(w);
    expect("headers" in putBodies()[0].generic_http).toBe(false);
  });
});

describe("TelephonyPanel · 1c generic HTTP headers", () => {
  beforeEach(() => {
    telephonyView = gatewayView();
    apiMock.PUT.mockResolvedValue(ok(telephonyView));
  });

  it("shows the gateway's SMS-only line and the stored headers' mark", async () => {
    const w = await mountPanel();
    expect(text(w, "telephony-gateway-note")).toContain("SMS only.");
    expect(text(w, "generic-headers-stored")).toBe("✓ stored");
    expect(tid(w, "generic-headers").attributes("placeholder")).toBe("•••••••• (unchanged)");
  });

  it("keeps the stored headers when nothing is typed", async () => {
    const w = await mountPanel();
    await save(w);
    const g = putBodies()[0].generic_http;
    expect("headers" in g).toBe(false);
    expect("headers_clear" in g).toBe(false);
    expect(g).toMatchObject({ method: "POST", url: "https://sms-gw.example.net/v2/messages", from: "CERBIX", response_code_field: "error_code" });
  });

  it("replaces them with the typed map", async () => {
    const w = await mountPanel();
    await tid(w, "generic-headers").setValue("X-Api-Key: abc\nAuthorization: Bearer 9f2c");
    await save(w);
    expect(putBodies()[0].generic_http.headers).toEqual({ "X-Api-Key": "abc", Authorization: "Bearer 9f2c" });
  });

  it("refuses a line that is not 'Name: value' before sending", async () => {
    const w = await mountPanel();
    await tid(w, "generic-headers").setValue("X-Api-Key: abc\nnot a header");
    await save(w);
    expect(apiMock.PUT).not.toHaveBeenCalled();
    expect(text(w, "generic-headers-error")).toContain("Line 2");
  });

  it("1c′: Remove stored headers locks the field and sends headers_clear alone; Undo restores", async () => {
    const w = await mountPanel();
    await tid(w, "generic-headers-remove").trigger("click");
    expect(tid(w, "generic-headers").attributes("disabled")).toBeDefined();
    expect(text(w, "generic-headers-removal")).toContain("Removed when you save. The gateway will be called with no extra headers.");
    await tid(w, "generic-headers-undo").trigger("click");
    expect(tid(w, "generic-headers").attributes("disabled")).toBeUndefined();
    expect(has(w, "generic-headers-removal")).toBe(false);
    await save(w);
    expect("headers_clear" in putBodies()[0].generic_http).toBe(false);

    await tid(w, "generic-headers-remove").trigger("click");
    await save(w);
    const g = putBodies()[1].generic_http;
    expect(g.headers_clear).toBe(true);
    expect("headers" in g).toBe(false);
  });

  it("offers no removal when no headers are stored", async () => {
    telephonyView = gatewayView({ generic_http: { ...(gatewayView().generic_http as View), headers_set: false } });
    const w = await mountPanel();
    expect(has(w, "generic-headers-remove")).toBe(false);
    expect(has(w, "generic-headers-stored")).toBe(false);
  });
});

describe("TelephonyPanel · 1d / 1c″ refusals", () => {
  beforeEach(() => {
    telephonyView = gatewayView();
  });

  it("1d: template_invalid shows the server's sentence under the field and the note under Save", async () => {
    const sentence = "generic_http.body_template: {{to}} is outside a JSON string";
    apiMock.PUT.mockResolvedValue(fail(400, { error: sentence, reason: "template_invalid" }));
    const w = await mountPanel();
    await save(w);
    expect(text(w, "generic-template-error")).toBe(sentence);
    expect(text(w, "telephony-save-note")).toBe("Not saved: the body template has a placeholder outside a value.");
    expect(has(w, "telephony-saved")).toBe(false);
  });

  it("1c″: headers_conflict shows its sentence under Save", async () => {
    apiMock.PUT.mockResolvedValue(fail(400, { error: "generic_http.headers_clear cannot be sent together with new headers", reason: "headers_conflict" }));
    const w = await mountPanel();
    await save(w);
    expect(text(w, "telephony-save-note")).toBe(
      "Not saved: remove the stored headers or type new ones, not both. To replace them, type the new headers and leave “Remove stored headers” off.",
    );
  });

  it("any other refusal shows the server's sentence as it is", async () => {
    apiMock.PUT.mockResolvedValue(fail(400, { error: "twilio.from must be an E.164 number or a Messaging Service SID" }));
    const w = await mountPanel();
    await save(w);
    expect(text(w, "telephony-save-note")).toBe("twilio.from must be an E.164 number or a Messaging Service SID");
  });
});

describe("TelephonyPanel · 1e no encryption key", () => {
  it("says so on load and disables every field and Save", async () => {
    telephonyView = twilioView({ configured: false, enabled: false, encryption_key_configured: false });
    const w = await mountPanel();
    expect(text(w, "telephony-key-missing")).toContain("Phone alerts need an encryption key, and this server has none.");
    expect(tid(w, "telephony-save").attributes("disabled")).toBeDefined();
    // every field sits in one disabled <fieldset>
    for (const id of ["telephony-enabled", "telephony-provider-generic", "twilio-account-sid", "twilio-auth-token", "telephony-storm-number"]) {
      expect(tid(w, id).element.matches(":disabled"), id).toBe(true);
    }
    expect(text(w, "telephony-save-note")).toBe("Needs the encryption key.");
    // the guard inside save() holds even when the button's disabled attribute is gone
    tid(w, "telephony-save").element.removeAttribute("disabled");
    await tid(w, "telephony-save").trigger("click");
    await flushPromises();
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });

  it("a 409 encryption_key_missing at save reads the same sentence under Save", async () => {
    apiMock.PUT.mockResolvedValue(fail(409, { error: "telephony settings need security.encryption_key to be configured", reason: "encryption_key_missing" }));
    const w = await mountPanel();
    await save(w);
    expect(text(w, "telephony-save-note")).toContain("Phone alerts need an encryption key, and this server has none.");
  });
});

const threeServices = [
  { project: "prod", service: "Checkout", slug: "checkout" },
  { project: "prod", service: "Payments", slug: "payments" },
  { project: "staging", service: "Search", slug: "search" },
];
function unroutable(services: object[], total: number) {
  return fail(409, {
    error: `this change leaves ${total} paging service(s) without a route; resend with confirm_unroutable to save it`,
    reason: "services_without_route",
    services_without_route: services,
    services_without_route_total: total,
  });
}

describe("TelephonyPanel · 1f switching phone alerts off", () => {
  it("shows the services grouped by project, and 'Turn off anyway' resends the same body confirmed", async () => {
    apiMock.PUT.mockResolvedValueOnce(unroutable(threeServices, 3)).mockResolvedValueOnce(ok(twilioView({ enabled: false })));
    const w = await mountPanel();
    await tid(w, "telephony-enabled").setValue(false);
    await save(w);
    const warn = text(w, "telephony-unroutable");
    expect(warn).toContain("Not saved yet — 3 services would be left with no route.");
    // 1v-1: from FR-041c a phone channel with a live fallback stays a route, and the card says so.
    expect(warn).toContain(
      "Phone channels stay, but they would not be called or texted. A phone channel that names a fallback channel sends its alerts there and stays a route; one without stops counting as a route. These services' incidents would not be announced, and their members' own alerts page as usual:",
    );
    const groups = w.findAll('[data-testid="telephony-unroutable-group"]');
    expect(groups).toHaveLength(2);
    expect(norm(groups[0].text())).toContain("checkout");
    expect(norm(groups[0].text())).toContain("payments");
    expect(norm(groups[0].text())).toContain("project prod");
    expect(norm(groups[1].text())).toContain("search");
    expect(norm(groups[1].text())).toContain("project staging");
    expect(has(w, "telephony-saved")).toBe(false);
    expect(text(w, "telephony-unroutable-confirm")).toBe("Turn off anyway");
    expect(text(w, "telephony-unroutable-keep")).toBe("Keep phone alerts on");

    await tid(w, "telephony-unroutable-confirm").trigger("click");
    await flushPromises();
    const [first, second] = putBodies();
    expect(first.enabled).toBe(false);
    expect(second).toEqual({ ...first, confirm_unroutable: true });
    expect(has(w, "telephony-unroutable")).toBe(false);
    expect(text(w, "telephony-saved")).toBe("✓ Saved");
    expect(text(w, "telephony-pill")).toBe("Off");
  });

  it("'Keep phone alerts on' ticks Enable again and sends nothing", async () => {
    apiMock.PUT.mockResolvedValueOnce(unroutable(threeServices, 3));
    const w = await mountPanel();
    await tid(w, "telephony-enabled").setValue(false);
    await save(w);
    await tid(w, "telephony-unroutable-keep").trigger("click");
    await flushPromises();
    expect((tid(w, "telephony-enabled").element as HTMLInputElement).checked).toBe(true);
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    expect(has(w, "telephony-unroutable")).toBe(false);
  });

  it("more than 50: '… and 23 more.'", async () => {
    const fifty = Array.from({ length: 50 }, (_, i) => ({ project: "prod", service: `S${i}`, slug: `s-${String(i).padStart(2, "0")}` }));
    apiMock.PUT.mockResolvedValueOnce(unroutable(fifty, 73));
    const w = await mountPanel();
    await tid(w, "telephony-enabled").setValue(false);
    await save(w);
    expect(text(w, "telephony-unroutable")).toContain("Not saved yet — 73 services would be left with no route.");
    expect(text(w, "telephony-unroutable-more")).toBe("… and 23 more.");
  });

  it("nobody loses a route: no 409, saved at once", async () => {
    apiMock.PUT.mockResolvedValueOnce(ok(twilioView({ enabled: false })));
    const w = await mountPanel();
    await tid(w, "telephony-enabled").setValue(false);
    await save(w);
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    expect(text(w, "telephony-saved")).toBe("✓ Saved");
  });

  it("a change of the form withdraws a warning the server gave for another body", async () => {
    apiMock.PUT.mockResolvedValueOnce(unroutable(threeServices, 3));
    const w = await mountPanel();
    await tid(w, "telephony-enabled").setValue(false);
    await save(w);
    await tid(w, "telephony-storm-number").setValue("30");
    expect(has(w, "telephony-unroutable")).toBe(false);
  });
});

describe("TelephonyPanel · 1g switching to the generic HTTP gateway", () => {
  it("names the gateway's missing calls; 'Keep Twilio' resets the provider and sends nothing", async () => {
    apiMock.PUT.mockResolvedValueOnce(unroutable([{ project: "prod", service: "Payments", slug: "payments" }], 1));
    const w = await mountPanel();
    await tid(w, "telephony-provider-generic").setValue(true);
    await tid(w, "generic-url").setValue("https://sms-gw.example.net/v2/messages");
    await tid(w, "generic-body-template").setValue('{"to": "{{to}}", "message": "{{text}}"}');
    await save(w);
    const warn = text(w, "telephony-unroutable");
    expect(warn).toContain("Not saved yet — 1 service would be left with no route.");
    expect(warn).toContain("The generic HTTP gateway cannot place calls");
    expect(warn).toContain("SMS channels are not affected.");
    expect(text(w, "telephony-unroutable-confirm")).toBe("Switch anyway");
    expect(text(w, "telephony-unroutable-keep")).toBe("Keep Twilio");
    await tid(w, "telephony-unroutable-keep").trigger("click");
    await flushPromises();
    expect((tid(w, "telephony-provider-twilio").element as HTMLInputElement).checked).toBe(true);
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
  });

  it("'Switch anyway' resends confirmed", async () => {
    apiMock.PUT.mockResolvedValueOnce(unroutable([{ project: "prod", service: "Payments", slug: "payments" }], 1)).mockResolvedValueOnce(ok(gatewayView()));
    const w = await mountPanel();
    await tid(w, "telephony-provider-generic").setValue(true);
    await save(w);
    await tid(w, "telephony-unroutable-confirm").trigger("click");
    await flushPromises();
    const [first, second] = putBodies();
    expect(first.provider).toBe("generic_http");
    expect(second).toEqual({ ...first, confirm_unroutable: true });
    expect(text(w, "telephony-saved")).toBe("✓ Saved");
  });

  it("enabled → off dominates when both changed", async () => {
    apiMock.PUT.mockResolvedValueOnce(unroutable(threeServices, 3));
    const w = await mountPanel();
    await tid(w, "telephony-provider-generic").setValue(true);
    await tid(w, "telephony-enabled").setValue(false);
    await save(w);
    expect(text(w, "telephony-unroutable-confirm")).toBe("Turn off anyway");
  });
});

describe("TelephonyPanel · a Messaging Service From and a 409 of unknown cause", () => {
  const mg = "MG0123456789abcdef0123456789abcdef";

  it("a 409 for an MG From names the Messaging Service; 'Keep the From number' restores the saved From", async () => {
    apiMock.PUT.mockResolvedValueOnce(unroutable([{ project: "prod", service: "Payments", slug: "payments" }], 1));
    const w = await mountPanel();
    await tid(w, "twilio-from").setValue(mg);
    await save(w);
    expect(putBodies()[0].twilio.from).toBe(mg);
    const warn = text(w, "telephony-unroutable");
    expect(warn).toContain("Not saved yet — 1 service would be left with no route.");
    expect(warn).toContain("A Messaging Service cannot place calls");
    expect(text(w, "telephony-unroutable-confirm")).toBe("Switch anyway");
    expect(text(w, "telephony-unroutable-keep")).toBe("Keep the From number");
    await tid(w, "telephony-unroutable-keep").trigger("click");
    await flushPromises();
    expect((tid(w, "twilio-from").element as HTMLInputElement).value).toBe("+15550100");
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    expect(has(w, "telephony-unroutable")).toBe(false);
  });

  it("a 409 the form cannot attribute shows the server's sentence; Save anyway confirms, Cancel sends nothing", async () => {
    const sentence = "this change leaves 2 paging service(s) without a route; resend with confirm_unroutable to save it";
    apiMock.PUT.mockResolvedValueOnce(unroutable(threeServices.slice(0, 2), 2)).mockResolvedValueOnce(unroutable(threeServices.slice(0, 2), 2));
    const w = await mountPanel();
    await tid(w, "telephony-storm-number").setValue("30");
    await save(w);
    const warn = text(w, "telephony-unroutable");
    expect(warn.startsWith(sentence)).toBe(true);
    expect(warn).not.toContain("Not saved yet");
    expect(w.findAll('[data-testid="telephony-unroutable-group"]')).toHaveLength(1);
    expect(text(w, "telephony-unroutable-confirm")).toBe("Save anyway");
    expect(text(w, "telephony-unroutable-keep")).toBe("Cancel");
    await tid(w, "telephony-unroutable-keep").trigger("click");
    await flushPromises();
    expect(has(w, "telephony-unroutable")).toBe(false);
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    expect((tid(w, "telephony-storm-number").element as HTMLInputElement).value).toBe("30");

    apiMock.PUT.mockReset();
    apiMock.PUT.mockResolvedValueOnce(unroutable(threeServices.slice(0, 2), 2)).mockResolvedValueOnce(ok(twilioView({ storm: { per_incident_per_hour: 5, per_number_per_hour: 30 } })));
    await save(w);
    await tid(w, "telephony-unroutable-confirm").trigger("click");
    await flushPromises();
    const [first, second] = putBodies();
    expect(second).toEqual({ ...first, confirm_unroutable: true });
    expect(text(w, "telephony-saved")).toBe("✓ Saved");
  });
});

describe("TelephonyPanel · while a save is in flight", () => {
  it("locks the form, and an edit that slips in anyway withdraws the warning instead of being confirmed", async () => {
    let resolve!: (v: unknown) => void;
    apiMock.PUT.mockReturnValueOnce(new Promise((r) => (resolve = r)));
    const w = await mountPanel();
    await tid(w, "telephony-enabled").setValue(false);
    await tid(w, "telephony-save").trigger("click");
    await flushPromises();
    for (const id of ["telephony-enabled", "twilio-from", "telephony-storm-number"]) {
      expect(tid(w, id).element.matches(":disabled"), id).toBe(true);
    }
    // an edit the lock did not stop (dispatched straight at the element)
    const storm = tid(w, "telephony-storm-number").element as HTMLInputElement;
    storm.value = "31";
    storm.dispatchEvent(new Event("input"));
    resolve(unroutable(threeServices, 3));
    await flushPromises();
    expect(has(w, "telephony-unroutable")).toBe(false);
    expect(storm.value).toBe("31");
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
  });

  it("without an edit meanwhile, the warning is shown", async () => {
    let resolve!: (v: unknown) => void;
    apiMock.PUT.mockReturnValueOnce(new Promise((r) => (resolve = r)));
    const w = await mountPanel();
    await tid(w, "telephony-enabled").setValue(false);
    await tid(w, "telephony-save").trigger("click");
    resolve(unroutable(threeServices, 3));
    await flushPromises();
    expect(has(w, "telephony-unroutable")).toBe(true);
    expect(tid(w, "telephony-enabled").element.matches(":disabled")).toBe(false);
  });
});

describe("TelephonyPanel · 1h no public URL anywhere", () => {
  it("warns iff this field and Email's public URL are both empty; Save stays enabled", async () => {
    mailURL = "";
    const w = await mountPanel();
    expect(text(w, "telephony-no-link-warning")).toContain("Messages will carry no link.");
    expect(tid(w, "telephony-save").attributes("disabled")).toBeUndefined();
    await tid(w, "telephony-public-base-url").setValue("https://alerts.example.com");
    expect(has(w, "telephony-no-link-warning")).toBe(false);
  });

  it("names the mail URL in the hint when it is set", async () => {
    const w = await mountPanel();
    expect(has(w, "telephony-no-link-warning")).toBe(false);
    expect(text(w, "telephony-public-url-hint")).toContain("Empty: links use https://cerbix.example.com from Email settings.");
  });
});

describe("TelephonyPanel · 1i Send test SMS", () => {
  it("no verified number: disabled, with the way to Account → Phone", async () => {
    const w0 = mount(TelephonyPanel);
    session().phone = null;
    await flushPromises();
    const btn = tid(w0, "telephony-test-send");
    expect(norm(btn.text())).toBe("Send test SMS");
    expect(btn.attributes("disabled")).toBeDefined();
    expect(text(w0, "telephony-test-note")).toBe("You have no verified number. Add one under Account → Phone.");
    expect(has(w0, "telephony-test-phone-link")).toBe(true);
  });

  it("an unverified number reads the same", async () => {
    const w0 = mount(TelephonyPanel);
    session().phone = { number_masked: "+90•••••6869", verified: false, language: null };
    await flushPromises();
    expect(text(w0, "telephony-test-note")).toBe("You have no verified number. Add one under Account → Phone.");
  });

  it("ready: names the masked number", async () => {
    const w = await mountPanel();
    expect(text(w, "telephony-test-send")).toBe("Send test SMS to +90•••••6869");
    expect(tid(w, "telephony-test-send").attributes("disabled")).toBeUndefined();
    expect(text(w, "telephony-test-note")).toBe(
      "Sends a fixed text to your own verified number, with the saved settings. It counts one segment against this instance's SMS limit.",
    );
  });

  it("unsaved changes: disabled until saved", async () => {
    const w = await mountPanel();
    await tid(w, "twilio-from").setValue("+15550111");
    expect(tid(w, "telephony-test-send").attributes("disabled")).toBeDefined();
    expect(text(w, "telephony-test-note")).toBe("Save first — the test uses the saved settings.");
  });

  it("phone alerts off: disabled", async () => {
    telephonyView = twilioView({ enabled: false });
    const w = await mountPanel();
    expect(tid(w, "telephony-test-send").attributes("disabled")).toBeDefined();
    expect(text(w, "telephony-test-note")).toBe("Turn phone alerts on and save to send a test.");
  });

  it("sending: 'Sending…' and disabled", async () => {
    let resolve!: (v: unknown) => void;
    apiMock.POST.mockReturnValue(new Promise((r) => (resolve = r)));
    const w = await mountPanel();
    await tid(w, "telephony-test-send").trigger("click");
    expect(text(w, "telephony-test-send")).toBe("Sending…");
    expect(tid(w, "telephony-test-send").attributes("disabled")).toBeDefined();
    resolve(ok({ outcome: "sent", http_status: 201, provider_code: "" }));
    await flushPromises();
    expect(apiMock.POST.mock.calls[0][0]).toBe("/api/v1/settings/telephony/test-sms");
  });

  const rows: [string, View, Record<string, unknown>, string][] = [
    ["accepted", twilioView(), { outcome: "sent", http_status: 201, provider_code: "" }, "✓ Accepted by the provider · HTTP 201. Check your phone."],
    ["rejected with a code", twilioView(), { outcome: "rejected", http_status: 400, provider_code: "21211" }, "Rejected by the provider · HTTP 400 · code 21211. Check the From number and the account."],
    [
      "rejected by a gateway without an error code field",
      gatewayView({ generic_http: { ...(gatewayView().generic_http as View), response_code_field: "" } }),
      { outcome: "rejected", http_status: 400, provider_code: "" },
      "Rejected by the gateway · HTTP 400. Set “Error code field” to see the gateway's own code.",
    ],
    ["a redirect", gatewayView(), { outcome: "rejected", http_status: 302, provider_code: "" }, "Rejected · HTTP 302. A redirect is not followed; put the final URL in the settings."],
    [
      "unreachable with its transport class",
      twilioView(),
      { outcome: "unreachable", http_status: 0, provider_code: "", transport_class: "DNS lookup failed" },
      "No answer from the provider (DNS lookup failed). The message may or may not have been sent.",
    ],
    ["unreachable without a class", twilioView(), { outcome: "unreachable", http_status: 0, provider_code: "" }, "No answer from the provider. The message may or may not have been sent."],
  ];
  for (const [name, v, answer, line] of rows) {
    it(`answer: ${name}`, async () => {
      telephonyView = v;
      apiMock.POST.mockResolvedValue(ok(answer));
      const w = await mountPanel();
      await tid(w, "telephony-test-send").trigger("click");
      await flushPromises();
      const got = text(w, "telephony-test-result");
      expect(got).toBe(line);
      expect(got).not.toContain("5 s");
      expect(got).not.toContain("within");
      expect(text(w, "telephony-test-send")).toBe("Send test SMS to +90•••••6869");
    });
  }

  it("a 409 telephony_disabled reads the 'off' pre-state and re-reads /me", async () => {
    apiMock.POST.mockResolvedValue(fail(409, { error: "phone alerts are turned off on this instance", reason: "telephony_disabled" }));
    const w = await mountPanel();
    await tid(w, "telephony-test-send").trigger("click");
    await flushPromises();
    expect(text(w, "telephony-test-note")).toBe("Turn phone alerts on and save to send a test.");
    expect(session().fetchMe).toHaveBeenCalled();
  });

  it("a 409 no_verified_number reads the 'no number' pre-state", async () => {
    apiMock.POST.mockResolvedValue(fail(409, { error: "verify your own phone number in your profile first; the test message goes only there", reason: "no_verified_number" }));
    const w = await mountPanel();
    await tid(w, "telephony-test-send").trigger("click");
    await flushPromises();
    expect(text(w, "telephony-test-note")).toBe("You have no verified number. Add one under Account → Phone.");
    expect(session().fetchMe).toHaveBeenCalled();
  });

  it("a 503 shows the server's sentence under the action", async () => {
    apiMock.POST.mockResolvedValue(fail(503, { error: "the stored telephony credential cannot be decrypted with the configured keys" }));
    const w = await mountPanel();
    await tid(w, "telephony-test-send").trigger("click");
    await flushPromises();
    expect(text(w, "telephony-test-error")).toBe("the stored telephony credential cannot be decrypted with the configured keys");
  });
});

describe("TelephonyPanel · after a save", () => {
  it("re-reads /me, shows '✓ Saved' and takes the server's view", async () => {
    apiMock.PUT.mockResolvedValue(ok(twilioView({ twilio: { account_sid: ACCOUNT_SID, auth_token_set: true, from: "+15550199" } })));
    const w = await mountPanel();
    await tid(w, "twilio-from").setValue("+15550199");
    await save(w);
    expect(session().fetchMe).toHaveBeenCalledTimes(1);
    expect(text(w, "telephony-saved")).toBe("✓ Saved");
    // the form equals the saved view again, so the test is offered
    expect(tid(w, "telephony-test-send").attributes("disabled")).toBeUndefined();
  });

  it("a refused save does not re-read /me", async () => {
    apiMock.PUT.mockResolvedValue(fail(400, { error: "nope" }));
    const w = await mountPanel();
    await save(w);
    expect(session().fetchMe).not.toHaveBeenCalled();
  });
});

// FR-041b §5.1, mock §1 (1j–1n): the "Replies and keypresses" block sits directly after Messages and
// before Storm limits, drawn from the read's `inbound`. The block's own states are pinned in
// TelephonyInboundCard.spec.ts; here: where it sits, that Regenerate never saves the form, that a
// save's answer redraws it, and the Public base URL's words in part (b).
describe("TelephonyPanel · part (b) replies and keypresses", () => {
  const BASE = "https://cerbix.example.com/api/v1/telephony/";
  const KEY = "q7Xf2Kc9LmW4tRb8NzJ3aV";
  const NEW_KEY = "Tn5wRb2Yx8KdQe3MvL9cHs";
  const inbound = (state: string, key: string | null) => ({
    state,
    sms_url: key ? `${BASE}${key}/sms` : null,
    gather_url: key ? `${BASE}${key}/voice/gather` : null,
    status_url: key ? `${BASE}${key}/status` : null,
  });

  it("a view without inbound draws no block", async () => {
    const w = await mountPanel();
    expect(has(w, "telephony-inbound")).toBe(false);
    expect(w.text()).not.toContain("Replies and keypresses");
  });

  it("sits after Messages and before Storm limits, under its own heading", async () => {
    telephonyView = twilioView({ public_base_url: "https://cerbix.example.com", inbound: inbound("active", KEY) });
    const w = await mountPanel();
    expect(has(w, "telephony-inbound")).toBe(true);
    const html = w.html();
    const messages = html.indexOf("Messages</div>");
    const heading = html.indexOf("Replies and keypresses</div>");
    const block = html.indexOf('data-testid="telephony-inbound"');
    const storm = html.indexOf("Storm limits</div>");
    expect(messages).toBeGreaterThan(-1);
    expect(heading).toBeGreaterThan(messages);
    expect(block).toBeGreaterThan(heading);
    expect(storm).toBeGreaterThan(block);
    expect(text(w, "telephony-inbound-pill")).toBe("Active");
  });

  it("Copy and Regenerate are not form controls: they stay usable while the key is missing", async () => {
    telephonyView = twilioView({ encryption_key_configured: false, inbound: inbound("telephony_disabled", KEY) });
    const w = await mountPanel();
    expect(tid(w, "telephony-inbound-copy-sms").element.matches(":disabled")).toBe(false);
    expect(tid(w, "telephony-inbound-regenerate").element.matches(":disabled")).toBe(false);
  });

  it("Regenerate replaces the addresses with the answer and leaves the form alone", async () => {
    telephonyView = twilioView({ public_base_url: "https://cerbix.example.com", inbound: inbound("active", KEY) });
    apiMock.POST.mockImplementation(async (path: string) => {
      if (path === "/api/v1/settings/telephony/regenerate-routes") return ok(inbound("active", NEW_KEY));
      return ok({});
    });
    const w = await mountPanel();
    await tid(w, "telephony-voice-language").setValue("de-DE");
    expect(text(w, "telephony-inbound-unsaved")).toContain("Regenerate works on the saved configuration and does not save the form.");

    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();

    expect(apiMock.PUT).not.toHaveBeenCalled();
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}${NEW_KEY}/sms`);
    expect(text(w, "telephony-inbound-regenerated")).toContain("New URLs generated.");
    // the typed value survives: Regenerate does not reload or save the form
    expect((tid(w, "telephony-voice-language").element as HTMLInputElement).value).toBe("de-DE");
  });

  it("a save's answer redraws the block (1l → 1j)", async () => {
    telephonyView = twilioView({ inbound: inbound("no_public_url", null) });
    apiMock.PUT.mockResolvedValue(ok(twilioView({ public_base_url: "https://cerbix.example.com", inbound: inbound("active", KEY) })));
    const w = await mountPanel();
    expect(text(w, "telephony-inbound-pill")).toBe("Off · no public URL");
    expect(has(w, "telephony-inbound-typed")).toBe(false);

    await tid(w, "telephony-public-base-url").setValue("https://cerbix.example.com");
    expect(text(w, "telephony-inbound-typed")).toBe("Save to turn replies on. The addresses appear after the save.");

    await save(w);
    expect(text(w, "telephony-inbound-pill")).toBe("Active");
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}${KEY}/sms`);
    expect(has(w, "telephony-inbound-typed")).toBe(false);
  });

  it("the Public base URL is for the incident link and for replies", async () => {
    const w = await mountPanel();
    const label = norm(tid(w, "telephony-public-base-url").element.closest("label")!.textContent ?? "");
    expect(label).toContain("Public base URL(for the incident link and for replies)");
  });

  it("its hint: Email's URL while empty, and the provider's reach once filled", async () => {
    const w = await mountPanel();
    expect(text(w, "telephony-public-url-hint")).toBe("Empty: links use https://cerbix.example.com from Email settings.");
    await tid(w, "telephony-public-base-url").setValue("https://alerts.example.com");
    expect(text(w, "telephony-public-url-hint")).toBe(
      "Your provider must be able to reach this address. https unless the host is loopback.",
    );
  });
});

// FR-041c §4.1, §6.1, mock §1 (1o–1w): the monthly quotas and the month's usage. The read-out's own
// states are pinned in PhoneQuotaUsage.spec.ts and the fields' in PhoneQuotaLimitsFields.spec.ts;
// here: what the PUT carries (omitted keeps, null removes, a bad text sends nothing), where the
// usage comes from and that its failure blocks nothing, and the test SMS's quota refusal.
describe("TelephonyPanel · 1o monthly quotas and usage", () => {
  const val = (w: VueWrapper, id: string) => (tid(w, id).element as HTMLInputElement).value;

  it("shows the four stored limits, empty for none, and reads the usage beside the settings", async () => {
    telephonyView = twilioView({ quota_sms_segments: 1000, quota_call_minutes: 120, project_quota_sms_segments: 200, project_quota_call_minutes: null });
    const w = await mountPanel();
    expect(val(w, "telephony-quota-sms")).toBe("1000");
    expect(val(w, "telephony-quota-minutes")).toBe("120");
    expect(val(w, "telephony-project-quota-sms")).toBe("200");
    expect(val(w, "telephony-project-quota-minutes")).toBe("");
    expect(tid(w, "telephony-project-quota-minutes").attributes("placeholder")).toBe("no limit");
    expect(apiMock.GET.mock.calls.map((c) => c[0])).toContain("/api/v1/settings/telephony/usage");
    expect(text(w, "telephony-usage-sms_segments-line")).toBe("this instance · limit 1,000");
    expect(text(w, "telephony-usage-sms_segments-count")).toBe("412 of 1,000");
    expect(text(w, "telephony-usage-call_minutes-count")).toBe("37 of 120");
    expect(text(w, "telephony-usage-month")).toBe("November 2026 · UTC");
    expect(text(w, "telephony-usage-resets")).toBe("resets 1 December, 00:00 UTC");
    expect(text(w, "telephony-usage-warnings")).toBe("warnings this month: none");
    expect(text(w, "telephony-usage-counted")).toMatch(/^Counted here: the alerts of every project that uses this provider/);
    // no project on its own account: no list
    expect(has(w, "telephony-own-provider")).toBe(false);
  });

  it("leaves an untouched limit out of the PUT, so the server keeps it", async () => {
    telephonyView = twilioView({ quota_sms_segments: 1000, quota_call_minutes: null, project_quota_sms_segments: 200, project_quota_call_minutes: null });
    apiMock.PUT.mockResolvedValue(ok(telephonyView));
    const w = await mountPanel();
    await save(w);
    const [body] = putBodies();
    for (const k of ["quota_sms_segments", "quota_call_minutes", "project_quota_sms_segments", "project_quota_call_minutes"]) {
      expect(k in body, k).toBe(false);
    }
  });

  it("sends a changed limit as a number and an emptied one as null", async () => {
    telephonyView = twilioView({ quota_sms_segments: 1000, quota_call_minutes: 120, project_quota_sms_segments: 200, project_quota_call_minutes: null });
    apiMock.PUT.mockResolvedValue(ok(twilioView({ quota_sms_segments: 1500, quota_call_minutes: null, project_quota_sms_segments: 200, project_quota_call_minutes: 30 })));
    const w = await mountPanel();
    await tid(w, "telephony-quota-sms").setValue("1,500");
    await tid(w, "telephony-quota-minutes").setValue("");
    await tid(w, "telephony-project-quota-minutes").setValue("30");
    await save(w);
    const [body] = putBodies();
    expect(body.quota_sms_segments).toBe(1500);
    expect(body.quota_call_minutes).toBeNull();
    expect(body.project_quota_call_minutes).toBe(30);
    expect("project_quota_sms_segments" in body).toBe(false);
    expect(text(w, "telephony-saved")).toBe("✓ Saved");
    // the answer's limits fill the form, and the usage is read again for the new limits
    expect(val(w, "telephony-quota-minutes")).toBe("");
    expect(val(w, "telephony-project-quota-minutes")).toBe("30");
    expect(apiMock.GET.mock.calls.filter((c) => c[0] === "/api/v1/settings/telephony/usage")).toHaveLength(2);
  });

  it("1t-1 · 0, above 1,000,000,000 or a word: the error under the field and under Save, nothing sent, the other fields keep what was typed", async () => {
    const w = await mountPanel();
    for (const bad of ["0", "1000000001", "ten", "2.5", "-5"]) {
      await tid(w, "telephony-quota-sms").setValue(bad);
      expect(text(w, "telephony-quota-sms-error")).toBe("A monthly limit is a whole number from 1 to 1,000,000,000. Leave it empty for no limit.");
      await tid(w, "telephony-storm-number").setValue("30");
      await save(w);
      expect(apiMock.PUT).not.toHaveBeenCalled();
      expect(text(w, "telephony-save-note")).toBe("Not saved: a monthly limit is a whole number from 1 to 1,000,000,000; leave it empty for no limit.");
      expect(val(w, "telephony-quota-sms")).toBe(bad);
      expect(val(w, "telephony-storm-number")).toBe("30");
    }
  });

  it("1t-1 · each of the four limits — the instance's pair and each project's — refuses before anything is sent", async () => {
    const w = await mountPanel();
    const ids = ["telephony-quota-sms", "telephony-quota-minutes", "telephony-project-quota-sms", "telephony-project-quota-minutes"];
    for (const id of ids) {
      for (const bad of ["0", "1000000001", "2.5"]) {
        for (const other of ids) await tid(w, other).setValue("");
        await tid(w, id).setValue(bad);
        expect(text(w, `${id}-error`), `${id} ${bad}`).toBe("A monthly limit is a whole number from 1 to 1,000,000,000. Leave it empty for no limit.");
        await save(w);
        expect(apiMock.PUT, `${id} ${bad}`).not.toHaveBeenCalled();
        expect(text(w, "telephony-save-note")).toBe("Not saved: a monthly limit is a whole number from 1 to 1,000,000,000; leave it empty for no limit.");
      }
    }
  });

  it("1t-1 · a 400 the server still gives shows its sentence under Save", async () => {
    apiMock.PUT.mockResolvedValue(fail(400, { error: "quota_sms_segments must be a whole number from 1 to 1,000,000,000, or null for no limit" }));
    const w = await mountPanel();
    await tid(w, "telephony-quota-sms").setValue("500");
    await save(w);
    expect(text(w, "telephony-save-note")).toBe("quota_sms_segments must be a whole number from 1 to 1,000,000,000, or null for no limit");
    expect(val(w, "telephony-quota-sms")).toBe("500");
  });

  it("1r · a limit typed below this month's use says when SMS stops; the save is not asked first", async () => {
    telephonyView = twilioView({ quota_sms_segments: 1000 });
    const w = await mountPanel();
    expect(has(w, "telephony-quota-sms-below")).toBe(false);
    await tid(w, "telephony-quota-sms").setValue("300");
    expect(text(w, "telephony-quota-sms-below")).toBe(
      "Below this month's use (412 segments): SMS on this instance's provider stops as soon as you save, until 1 December, 00:00 UTC.",
    );
    // the per-project pair has no usage on this card: no such line
    await tid(w, "telephony-project-quota-sms").setValue("1");
    expect(has(w, "telephony-project-quota-sms-below")).toBe(false);
  });

  it("1o′ · the call-minute line follows the saved inbound state", async () => {
    const states: [string, string][] = [
      ["active", "A call reserves one minute when it is placed; the provider's report then sets it to the minutes spoken, rounded up. A call nobody answered gives its minute back."],
      ["no_public_url", "Every call counts one minute, answered or not and however long it lasted: without a Public base URL on this card the provider cannot report a call's length to cerbix."],
      ["unsupported_by_provider", "A generic HTTP gateway places no calls. The limit is kept, and counts nothing while this provider is in use."],
      ["telephony_disabled", "Phone alerts are off: nothing is texted or called, and nothing is counted."],
    ];
    for (const [state, line] of states) {
      telephonyView = twilioView({ inbound: { state, sms_url: null, gather_url: null, status_url: null } });
      const w = await mountPanel();
      expect(text(w, "telephony-quota-minutes-hint"), state).toBe(line);
      expect(has(w, "telephony-quota-sms-hint")).toBe(false);
      w.unmount();
    }
  });

  it("1p/1q · warned from the server: the footer and the refuse box", async () => {
    usageRead = usageView({ sms_segments: counter(1000, 1000, 100), call_minutes: counter(112, 100, 100) });
    const w = await mountPanel();
    expect(text(w, "telephony-usage-sms_segments-count")).toBe("1,000 of 1,000 · limit reached");
    expect(text(w, "telephony-usage-call_minutes-count")).toBe("112 of 100 · over the limit");
    expect(text(w, "telephony-usage-warnings")).toBe("warnings this month: SMS 100 %, minutes 100 %");
    expect(text(w, "telephony-usage-refused")).toMatch(/^Monthly limits reached\./);
  });

  it("lists the projects on their own provider account with their usage", async () => {
    usageRead = usageView({
      own_provider_projects: [
        { project: "payments", slug: "payments", sms_segments: counter(500, 500, 100), call_minutes: counter(63, 60, 100) },
        { project: "Edge proxies", slug: "edge", sms_segments: counter(12, null), call_minutes: counter(0, null) },
      ],
    });
    const w = await mountPanel();
    const rows = w.findAll('[data-testid="telephony-own-provider-row"]');
    expect(rows).toHaveLength(2);
    const cells = (i: number) => rows[i].findAll("td").map((td) => norm(td.text()));
    expect(cells(0)).toEqual(["payments payments", "500 of 500", "63 of 60"]);
    expect(cells(1)).toEqual(["Edge proxies edge", "12 used · no limit", "0 used · no limit"]);
  });

  it("1u · a failed usage read: 'not zero' and Try again; limits stay editable, Save works, no 1r line", async () => {
    usageRead = null;
    telephonyView = twilioView({ quota_sms_segments: 1000 });
    apiMock.PUT.mockResolvedValue(ok(twilioView({ quota_sms_segments: 300 })));
    const w = await mountPanel();
    expect(norm(tid(w, "telephony-usage-failed").text())).toBe("Usage could not be read — this is not zero. Try again");
    expect(has(w, "telephony-usage-counted")).toBe(false);
    await tid(w, "telephony-quota-sms").setValue("300");
    expect(has(w, "telephony-quota-sms-below")).toBe(false);
    expect(tid(w, "telephony-quota-sms").element.matches(":disabled")).toBe(false);
    await save(w);
    expect(putBodies()[0].quota_sms_segments).toBe(300);
    // Try again reads it once more and draws it
    usageRead = usageView();
    await tid(w, "telephony-usage-retry").trigger("click");
    await flushPromises();
    expect(has(w, "telephony-usage-failed")).toBe(false);
    expect(text(w, "telephony-usage-sms_segments-count")).toBe("412 of 1,000");
  });

  it("1t-2 · no encryption key: the quota fields are disabled and no usage is drawn", async () => {
    telephonyView = twilioView({ configured: false, enabled: false, encryption_key_configured: false });
    const w = await mountPanel();
    for (const id of ["telephony-quota-sms", "telephony-quota-minutes", "telephony-project-quota-sms", "telephony-project-quota-minutes"]) {
      expect(tid(w, id).element.matches(":disabled"), id).toBe(true);
    }
    expect(has(w, "telephony-usage")).toBe(false);
  });

  it("1v-2 · the gateway's 409 says a voice channel with a fallback stays a route", async () => {
    apiMock.PUT.mockResolvedValueOnce(unroutable([{ project: "prod", service: "Payments", slug: "payments" }], 1));
    const w = await mountPanel();
    await tid(w, "telephony-provider-generic").setValue(true);
    await save(w);
    expect(text(w, "telephony-unroutable")).toContain(
      "The generic HTTP gateway cannot place calls: Voice call channels stay, but they would not be called. One that names a fallback channel sends its alerts there and stays a route; one without stops counting as a route. SMS channels are not affected.",
    );
  });

  it("1w · a test SMS on a spent quota: 'Not sent:' and the server's sentence; the button stays enabled", async () => {
    usageRead = usageView({ sms_segments: counter(1000, 1000, 100) });
    apiMock.POST.mockResolvedValue(
      fail(409, {
        error: "this instance's SMS limit for November is reached (1,000 of 1,000 segments). It resets on 1 December, 00:00 UTC.",
        reason: "quota_exceeded",
      }),
    );
    const w = await mountPanel();
    expect(tid(w, "telephony-test-send").attributes("disabled")).toBeUndefined();
    await tid(w, "telephony-test-send").trigger("click");
    await flushPromises();
    expect(text(w, "telephony-test-error")).toBe(
      "Not sent: this instance's SMS limit for November is reached (1,000 of 1,000 segments). It resets on 1 December, 00:00 UTC.",
    );
    expect(tid(w, "telephony-test-send").attributes("disabled")).toBeUndefined();
    expect(session().fetchMe).not.toHaveBeenCalled();
  });

  it("1r · a limit already stored says nothing, even with use above it; a lower one does; a saved one says nothing again", async () => {
    // 112 of 100 minutes: §6.1's unconditional adjustment after the calls ended.
    telephonyView = twilioView({ quota_call_minutes: 100 });
    usageRead = usageView({ call_minutes: counter(112, 100, 100) });
    apiMock.PUT.mockResolvedValue(ok(twilioView({ quota_call_minutes: 90 })));
    const w = await mountPanel();
    expect(has(w, "telephony-quota-minutes-below")).toBe(false);
    await tid(w, "telephony-quota-minutes").setValue("90");
    expect(text(w, "telephony-quota-minutes-below")).toBe(
      "Below this month's use (112 minutes): calls on this instance's provider stop as soon as you save, until 1 December, 00:00 UTC.",
    );
    usageRead = usageView({ call_minutes: counter(112, 90, 100) });
    await save(w);
    expect(putBodies()[0].quota_call_minutes).toBe(90);
    expect(val(w, "telephony-quota-minutes")).toBe("90");
    expect(has(w, "telephony-quota-minutes-below")).toBe(false);
  });

  it("an older usage answer arriving after a newer one is dropped; Try again is disabled while a read runs", async () => {
    usageRead = null; // the mount's read fails
    const w = await mountPanel();
    expect(has(w, "telephony-usage-failed")).toBe(true);
    // two reads in flight: Try again, then a save's re-read; the first answers last
    const pending: ((v: unknown) => void)[] = [];
    apiMock.GET.mockImplementation(async (path: string) => {
      if (path === "/api/v1/settings/telephony/usage") return new Promise((r) => pending.push(r));
      if (path === "/api/v1/settings/telephony") return ok(telephonyView);
      return ok({});
    });
    apiMock.PUT.mockResolvedValue(ok(telephonyView));
    await tid(w, "telephony-usage-retry").trigger("click");
    await flushPromises();
    expect(tid(w, "telephony-usage-retry").attributes("disabled")).toBeDefined();
    await tid(w, "telephony-storm-number").setValue("30");
    await save(w);
    expect(pending).toHaveLength(2);
    pending[1](ok(usageView({ sms_segments: counter(500, 1000) })));
    await flushPromises();
    expect(text(w, "telephony-usage-sms_segments-count")).toBe("500 of 1,000");
    pending[0](ok(usageView({ sms_segments: counter(1, 1000) })));
    await flushPromises();
    expect(text(w, "telephony-usage-sms_segments-count")).toBe("500 of 1,000");
  });

  it("an accepted test SMS reads the usage again: it spent a segment", async () => {
    apiMock.POST.mockResolvedValue(ok({ outcome: "sent", http_status: 201, provider_code: "" }));
    const w = await mountPanel();
    const reads = () => apiMock.GET.mock.calls.filter((c) => c[0] === "/api/v1/settings/telephony/usage").length;
    expect(reads()).toBe(1);
    usageRead = usageView({ sms_segments: counter(413, 1000) });
    await tid(w, "telephony-test-send").trigger("click");
    await flushPromises();
    expect(reads()).toBe(2);
    expect(text(w, "telephony-usage-sms_segments-count")).toBe("413 of 1,000");
  });
});

// Review P3-1 of FR-041c: leaving Administration → Telephony blanks the typed secrets, drops the
// read with its inbound addresses and invalidates every request in flight — as Account → Phone, the
// phone channel form and Secrets do. A late answer refills nothing.
describe("TelephonyPanel · leaving the page (review P3-1)", () => {
  const INBOUND_KEY = "kLeave" + "Q7xF2c9LmW4tRb";
  const withInbound = () =>
    twilioView({
      inbound: {
        state: "active",
        sms_url: `https://cerbix.example.com/api/v1/telephony/${INBOUND_KEY}/sms`,
        gather_url: `https://cerbix.example.com/api/v1/telephony/${INBOUND_KEY}/voice/gather`,
        status_url: `https://cerbix.example.com/api/v1/telephony/${INBOUND_KEY}/status`,
      },
    });
  const vmOf = (w: VueWrapper) => w.vm as unknown as Body;

  it("blanks the typed token and headers, drops the read and its addresses, and a late save answer refills nothing", async () => {
    telephonyView = withInbound();
    const w = await mountPanel();
    expect(w.text()).toContain(INBOUND_KEY);
    await tid(w, "twilio-auth-token").setValue("typed-token-before-leaving");
    let releaseSave: (v: unknown) => void = () => {};
    apiMock.PUT.mockImplementation(() => new Promise((r) => (releaseSave = r)));
    await tid(w, "telephony-save").trigger("click");
    await flushPromises();
    const vm = vmOf(w);
    vm.form.generic.headers = "X-Typed: value-before-leaving";
    w.unmount();
    expect(vm.form.twilio.auth_token).toBe("");
    expect(vm.form.generic.headers).toBe("");
    expect(vm.view).toBeNull();
    expect(vm.unroutable).toBeNull();
    releaseSave(ok(withInbound()));
    await flushPromises();
    expect(vm.view, "a late save answer refills no read").toBeNull();
    expect(vm.form.twilio.account_sid).toBe("");
    expect(JSON.stringify(vm.form)).not.toContain((twilioView().twilio as Body).account_sid);
    expect(vm.saved).toBe(false);
  });

  it("a read that answers after the page is left refills nothing", async () => {
    let releaseRead: (v: unknown) => void = () => {};
    apiMock.GET.mockImplementation((path: string) => {
      if (path === "/api/v1/settings/telephony") return new Promise((r) => (releaseRead = r));
      if (path === "/api/v1/settings/telephony/usage") return Promise.resolve(ok(usageView()));
      return Promise.resolve(ok({ public_base_url: mailURL }));
    });
    const w = mount(TelephonyPanel);
    await flushPromises();
    const vm = vmOf(w);
    w.unmount();
    releaseRead(ok(withInbound()));
    await flushPromises();
    expect(vm.view).toBeNull();
    expect(vm.form.twilio.account_sid).toBe("");
  });

  it("a test SMS answering after the page is left sets no result", async () => {
    const w = await mountPanel();
    let releaseTest: (v: unknown) => void = () => {};
    apiMock.POST.mockImplementation(() => new Promise((r) => (releaseTest = r)));
    await tid(w, "telephony-test-send").trigger("click");
    await flushPromises();
    const vm = vmOf(w);
    w.unmount();
    releaseTest(fail(502, { error: "provider unreachable" }));
    await flushPromises();
    expect(vm.testError).toBe("");
    expect(vm.testing).toBe(false);
  });
});
