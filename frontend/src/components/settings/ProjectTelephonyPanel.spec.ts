import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import ProjectTelephonyPanel from "@/components/settings/ProjectTelephonyPanel.vue";

// FR-041c §6.5, mock §10 (10a–10k): Settings → Project → Telephony. What is pinned: every state is
// drawn from the server's read (`effective` for an editor, `own` for an admin, `/me` for the
// instance's switch), a reader is never asked for the read, the body that leaves the page carries
// no secret nobody retyped, a confirmed save or removal is the refused request plus
// `confirm_unroutable`, and refusals are the server's sentence.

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

const PID = "6f1d2c3b-4a5e-4f60-8a7b-9c0d1e2f3a4b";
const BASE = "https://cerbix.example.com/api/v1/telephony/";
const KEY = "Hp4Rz8VbN2xKc7WqT5mJ9d";
// Built from parts: no literal SID in the tree.
const SID = "AC" + "7f3e0c1b".repeat(4);

function eff(over: Obj = {}): Obj {
  return { enabled: true, can_call: true, inbound_state: "active", own_block: false, encryption_key_configured: true, ...over };
}
function ownBlock(over: Obj = {}): Obj {
  return {
    encryption_key_configured: true,
    enabled: true,
    provider: "twilio",
    twilio: { account_sid: SID, auth_token_set: true, auth_token_unreadable: false, from: "+15550150" },
    generic_http: { method: "POST", url: "", headers_set: false, headers_unreadable: false, content_type: "application/json", body_template: "", from: "", response_code_field: "" },
    voice_language: "en-US",
    sms_encoding: "transliterate",
    sms_max_segments: 2,
    storm: { per_incident_per_hour: 5, per_number_per_hour: 20 },
    quota_sms_segments: 500,
    quota_call_minutes: null,
    inbound: { state: "active", sms_url: `${BASE}${KEY}/sms`, gather_url: `${BASE}${KEY}/voice/gather`, status_url: `${BASE}${KEY}/status` },
    ...over,
  };
}
const noBlock = (e: Obj = {}): Obj => ({ own: null, effective: eff(e) });
const withBlock = (o: Obj = {}, e: Obj = {}): Obj => ({ own: ownBlock(o), effective: eff({ own_block: true, ...e }) });

const counter = (used: number, limit: number | null, warned: 80 | 100 | null = null) => ({ used, limit, warned });
function usageView(over: Obj = {}): Obj {
  return { month: "2026-11", resets_at: "2026-12-01T00:00:00Z", sms_segments: counter(41, 200), call_minutes: counter(6, null), ...over };
}

function ok<T>(data: T, status = 200) {
  return { data, error: undefined, response: { status, ok: true } };
}
function fail(status: number, error: unknown) {
  return { data: undefined, error, response: { status, ok: false } };
}

let telRead: Obj | null; // null: the read answers 403
let usageRead: Obj | null; // null: the usage read fails

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  sessionState.value = null;
  telRead = noBlock();
  usageRead = usageView();
  apiMock.GET.mockImplementation(async (path: string) => {
    if (path === "/api/v1/projects/{projectID}/telephony") return telRead ? ok(telRead) : fail(403, { error: "forbidden" });
    if (path === "/api/v1/projects/{projectID}/telephony/usage") return usageRead ? ok(usageRead) : fail(500, { error: "internal error" });
    return ok({});
  });
});

async function mountPanel(role: "admin" | "editor" | "viewer" = "admin"): Promise<VueWrapper> {
  const w = mount(ProjectTelephonyPanel, {
    props: { projectId: PID, canWrite: role !== "viewer", canManage: role === "admin" },
  });
  await flushPromises();
  return w;
}

const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const tid = (w: VueWrapper, id: string) => w.get(`[data-testid="${id}"]`);
const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
const text = (w: VueWrapper, id: string) => norm(tid(w, id).text());
const session = () => sessionState.value as Obj;
const telCalls = () => apiMock.GET.mock.calls.filter((c) => c[0] === "/api/v1/projects/{projectID}/telephony");

describe("10a · no block, the instance's provider (admin)", () => {
  it("says where the project's phone alerts go, its usage under the instance's per-project limit, and offers its own account", async () => {
    const w = await mountPanel();
    expect(text(w, "project-telephony-title")).toBe("Phone alerts for this project");
    expect(text(w, "project-telephony-pill")).toBe("On · instance's provider");
    expect(text(w, "project-telephony-expl")).toBe(
      "This project's SMS and calls go through the instance's provider account, set up by a global admin. Phone alerts are on for the instance, and calls can be placed. You can give this project its own provider account instead: its own credentials and sender, and its own monthly limits.",
    );
    expect(text(w, "project-telephony-usage-sms_segments-line")).toBe("limit 200 · set for each project by the instance's administrator");
    expect(text(w, "project-telephony-usage-sms_segments-count")).toBe("41 of 200");
    expect(text(w, "project-telephony-usage-call_minutes-line")).toBe("no limit");
    expect(text(w, "project-telephony-counted")).toContain("Counted here: this project's alerts and the codes sent to its fixed-number channels.");
    expect(text(w, "project-telephony-open-form")).toBe("Use this project's own provider account");
    expect(text(w, "project-telephony-open-note")).toBe("Opens the form. Nothing changes until you save it.");
    // G36: no test without a block of its own; no form yet
    expect(has(w, "project-telephony-test")).toBe(false);
    expect(has(w, "project-telephony-save")).toBe(false);
    expect(apiMock.GET.mock.calls.find((c) => c[0] === "/api/v1/projects/{projectID}/telephony")?.[1]).toEqual({
      params: { path: { projectID: PID } },
    });
  });

  it("10a-3: the instance cannot call — SMS only, without naming its provider", async () => {
    telRead = noBlock({ can_call: false, inbound_state: "unsupported_by_provider" });
    const w = await mountPanel();
    expect(text(w, "project-telephony-pill")).toBe("On · instance's provider");
    expect(text(w, "project-telephony-expl")).not.toContain("calls can be placed");
    expect(text(w, "project-telephony-sms-only")).toBe(
      "Phone alerts are on for the instance, SMS only: its provider cannot place calls, so this project's Voice call channels are not called. Give this project its own provider account to call from it.",
    );
    expect(w.text()).not.toMatch(/Twilio|Generic HTTP/);
  });
});

describe("10a-2 / 10f · the instance's switch is the master switch", () => {
  it("10a-2: instance off, no block — the master-switch box, and the button stays", async () => {
    telRead = noBlock({ enabled: false, can_call: false, inbound_state: "telephony_disabled" });
    session(); // created on mount
    const w = await mountPanel();
    expect(text(w, "project-telephony-pill")).toBe("Off · instance's provider");
    expect(has(w, "project-telephony-expl")).toBe(false);
    expect(text(w, "project-telephony-instance-off")).toBe(
      "Phone alerts are off for the instance, so this project's phone channels are not texted or called, and new ones cannot be created. A global admin turns them on under Administration → Telephony. A provider account of this project's own would not change this: the instance's switch is the master switch.",
    );
    expect(text(w, "project-telephony-open-note")).toBe("It can be stored now; it takes effect once phone alerts are on for the instance.");
  });

  it("10f: block on, instance off — warn box, the block stays editable, the test is disabled with the instance's reason", async () => {
    telRead = withBlock({}, { enabled: false, can_call: false, inbound_state: "telephony_disabled" });
    const w = await mountPanel();
    session().telephonyEnabled = false;
    await flushPromises();
    expect(text(w, "project-telephony-pill")).toBe("On here · off for the instance");
    expect(text(w, "project-telephony-master-off")).toContain("Phone alerts are off for the instance, so this project's are not in effect.");
    expect((tid(w, "project-telephony-save").element as HTMLButtonElement).disabled).toBe(false);
    expect((tid(w, "project-telephony-test-send").element as HTMLButtonElement).disabled).toBe(true);
    expect(text(w, "project-telephony-test-send")).toBe("Send test SMS to +1•••••0142");
    expect(text(w, "project-telephony-test-note")).toBe(
      "Phone alerts are off for the instance; nothing is sent through this project's account until they are on.",
    );
  });

  it("10e: block off, instance on — 'Off · this project' and the project's own off text", async () => {
    telRead = withBlock({ enabled: false }, { enabled: false, can_call: false, inbound_state: "telephony_disabled" });
    const w = await mountPanel();
    expect(text(w, "project-telephony-pill")).toBe("Off · this project");
    expect(text(w, "project-telephony-project-off")).toContain(
      "Phone alerts are on for the instance, but this project's own settings are off, which switches this project off.",
    );
    expect(text(w, "project-telephony-test-note")).toBe("Turn this project's phone alerts on and save to send a test.");
  });
});

describe("10b · an editor and a viewer", () => {
  it("an editor reads effective: pill and status line, usage, no form, no provider, no 'who set the limit'", async () => {
    const w = await mountPanel("editor");
    expect(text(w, "project-telephony-pill")).toBe("On · instance's provider");
    expect(text(w, "project-telephony-status-line")).toBe("calls can be placed · replies active");
    expect(text(w, "project-telephony-usage-sms_segments-line")).toBe("limit 200");
    expect(has(w, "project-telephony-usage-warnings")).toBe(false);
    expect(text(w, "project-telephony-managed")).toBe("This project's phone settings are managed by its admins.");
    for (const id of ["project-telephony-open-form", "project-telephony-save", "project-telephony-test", "project-telephony-enabled"]) {
      expect(has(w, id)).toBe(false);
    }
  });

  it("an editor of a project with its own block sees whose account, not its provider", async () => {
    telRead = { own: null, effective: eff({ own_block: true }) };
    const w = await mountPanel("editor");
    expect(text(w, "project-telephony-pill")).toBe("On · this project's account");
    expect(w.text()).not.toMatch(/Twilio|Generic HTTP/);
  });

  it("a viewer is not asked for the read (it would answer 403) and sees the usage only, no error", async () => {
    const w = await mountPanel("viewer");
    expect(telCalls()).toHaveLength(0);
    expect(has(w, "project-telephony-status")).toBe(false);
    expect(has(w, "project-telephony-pill")).toBe(false);
    expect(has(w, "project-telephony-load-error")).toBe(false);
    expect(text(w, "project-telephony-usage-sms_segments-count")).toBe("41 of 200");
  });

  it("a 403 on the read is not an error either", async () => {
    telRead = null;
    const w = await mountPanel("editor");
    expect(has(w, "project-telephony-load-error")).toBe(false);
    expect(has(w, "project-telephony-usage")).toBe(true);
  });
});

describe("10c · the first block's form (admin)", () => {
  it("opens unticked with §4.1's defaults and the storm limits empty — the instance's (§6.5); Cancel closes it with nothing sent", async () => {
    const w = await mountPanel();
    await tid(w, "project-telephony-open-form").trigger("click");
    expect(text(w, "project-telephony-title")).toBe("This project's own provider");
    expect(text(w, "project-telephony-pill")).toBe("Not saved");
    expect((tid(w, "project-telephony-enabled").element as HTMLInputElement).checked).toBe(false);
    expect((tid(w, "project-telephony-storm-incident").element as HTMLInputElement).value).toBe("");
    expect((tid(w, "project-telephony-storm-number").element as HTMLInputElement).value).toBe("");
    expect(text(w, "project-telephony-public-url-note")).toContain("use the instance's Public base URL");
    expect(has(w, "telephony-public-base-url")).toBe(false);
    expect(text(w, "project-telephony-save-note")).toBe("Nothing is stored until you save.");
    expect(has(w, "project-telephony-test")).toBe(false);
    expect(has(w, "project-telephony-remove")).toBe(false);
    await tid(w, "project-telephony-cancel").trigger("click");
    expect(has(w, "project-telephony-open-form")).toBe(true);
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });

  it("Save sends the whole block with the typed secret and only the limits typed; the answer becomes the block", async () => {
    const w = await mountPanel();
    await tid(w, "project-telephony-open-form").trigger("click");
    await tid(w, "project-telephony-enabled").setValue(true);
    await tid(w, "project-twilio-account-sid").setValue(SID);
    await tid(w, "project-twilio-auth-token").setValue("tok-1");
    await tid(w, "project-twilio-from").setValue("+15550150");
    await tid(w, "project-telephony-quota-sms").setValue("500");
    apiMock.PUT.mockResolvedValue(ok(withBlock()));
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();

    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    const [path, opts] = apiMock.PUT.mock.calls[0];
    expect(path).toBe("/api/v1/projects/{projectID}/telephony");
    expect(opts.params).toEqual({ path: { projectID: PID } });
    expect(opts.body).toMatchObject({
      enabled: true,
      provider: "twilio",
      twilio: { account_sid: SID, auth_token: "tok-1", from: "+15550150" },
      storm: { per_incident_per_hour: 0, per_number_per_hour: 0 },
      quota_sms_segments: 500,
    });
    expect("quota_call_minutes" in opts.body).toBe(false);
    expect("public_base_url" in opts.body).toBe(false);
    expect(text(w, "project-telephony-saved")).toBe("✓ Saved");
    expect(text(w, "project-telephony-pill")).toBe("On · Twilio · this project's account");
  });

  it("a limit that is not one is refused before anything is sent", async () => {
    const w = await mountPanel();
    await tid(w, "project-telephony-open-form").trigger("click");
    await tid(w, "project-telephony-quota-sms").setValue("ten");
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    expect(apiMock.PUT).not.toHaveBeenCalled();
    expect(text(w, "project-telephony-save-note")).toContain("Not saved: a monthly limit is a whole number");
  });
});

describe("10c · storm limits: empty is the instance's (§6.5, review P1-1)", () => {
  const val = (w: VueWrapper, id: string) => (tid(w, id).element as HTMLInputElement).value;
  const STORM_HINT =
    "Empty: the instance's limits apply to this project's alerts. A limit set here applies to this project's own alerts; the per-number count it is compared with is every phone message sent to that number in the hour, from any project — a person's number receives alerts of many projects. A delivery past one is recorded as “Storm limit”.";

  it("a block whose read says 0 opens both fields empty, with the placeholder, “(optional)” and the hint", async () => {
    telRead = withBlock({ storm: { per_incident_per_hour: 0, per_number_per_hour: 0 } });
    const w = await mountPanel();
    for (const id of ["project-telephony-storm-incident", "project-telephony-storm-number"]) {
      expect(val(w, id)).toBe("");
      expect(tid(w, id).attributes("placeholder")).toBe("the instance's limit");
      expect(norm(tid(w, id).element.closest("label")!.textContent ?? "")).toContain("(optional)");
    }
    expect(text(w, "project-telephony-storm-hint")).toBe(STORM_HINT);
    expect(text(w, "project-telephony-storm-hint")).not.toMatch(/§/);
    expect(has(w, "project-telephony-storm-incident-error")).toBe(false);
  });

  it("a read without storm limits at all opens them empty too", async () => {
    telRead = withBlock({ storm: undefined });
    const w = await mountPanel();
    expect(val(w, "project-telephony-storm-incident")).toBe("");
    expect(val(w, "project-telephony-storm-number")).toBe("");
  });

  it("a stored 7 opens as 7; an emptied field is sent as 0 and a typed one as its number", async () => {
    telRead = withBlock({ storm: { per_incident_per_hour: 7, per_number_per_hour: 0 } });
    const w = await mountPanel();
    expect(val(w, "project-telephony-storm-incident")).toBe("7");
    expect(val(w, "project-telephony-storm-number")).toBe("");
    await tid(w, "project-telephony-storm-incident").setValue("");
    await tid(w, "project-telephony-storm-number").setValue("12");
    apiMock.PUT.mockResolvedValue(ok(withBlock({ storm: { per_incident_per_hour: 0, per_number_per_hour: 12 } })));
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    expect(apiMock.PUT.mock.calls[0][1].body.storm).toEqual({ per_incident_per_hour: 0, per_number_per_hour: 12 });
    expect(val(w, "project-telephony-storm-incident")).toBe("");
    expect(val(w, "project-telephony-storm-number")).toBe("12");
  });

  it("an empty field against a stored 5 is a change; the stored 5 typed back is none (empty ≠ 5)", async () => {
    telRead = withBlock({ storm: { per_incident_per_hour: 5, per_number_per_hour: 0 } });
    const w = await mountPanel();
    const testNote = () => text(w, "project-telephony-test-note");
    const ready = testNote();
    await tid(w, "project-telephony-storm-incident").setValue("");
    expect(testNote(), "emptying a stored 5 makes the form dirty").toBe("Save first — the test uses the saved settings.");
    await tid(w, "project-telephony-storm-incident").setValue("5");
    expect(testNote()).toBe(ready);
    await tid(w, "project-telephony-storm-number").setValue("20");
    expect(testNote(), "typing 20 into an empty limit is a change, not the old default").toBe("Save first — the test uses the saved settings.");
    await tid(w, "project-telephony-storm-number").setValue("");
    expect(testNote()).toBe(ready);
  });

  it("0, -1, 2.5 or a word: the line under the field and “Not saved:” under Save; nothing is sent", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    for (const [id, bad] of [
      ["project-telephony-storm-incident", "0"],
      ["project-telephony-storm-incident", "-1"],
      ["project-telephony-storm-number", "2.5"],
      ["project-telephony-storm-number", "ten"],
    ] as const) {
      await tid(w, "project-telephony-storm-incident").setValue("");
      await tid(w, "project-telephony-storm-number").setValue("");
      await tid(w, id).setValue(bad);
      expect(text(w, `${id}-error`), bad).toBe("A storm limit is a whole number from 1. Leave it empty for the instance's limit.");
      expect(tid(w, id).attributes("aria-invalid")).toBe("true");
      await tid(w, "project-telephony-save").trigger("click");
      await flushPromises();
      expect(apiMock.PUT, bad).not.toHaveBeenCalled();
      expect(text(w, "project-telephony-save-note")).toBe("Not saved: a storm limit is a whole number from 1; leave it empty for the instance's limit.");
      expect(val(w, id), "the field keeps what was typed").toBe(bad);
    }
  });

  it("every monthly limit of the block refuses before anything is sent, the first block's included", async () => {
    const w = await mountPanel();
    await tid(w, "project-telephony-open-form").trigger("click");
    for (const id of ["project-telephony-quota-sms", "project-telephony-quota-minutes"]) {
      for (const bad of ["0", "1000000001", "2.5"]) {
        await tid(w, "project-telephony-quota-sms").setValue("");
        await tid(w, "project-telephony-quota-minutes").setValue("");
        await tid(w, id).setValue(bad);
        await tid(w, "project-telephony-save").trigger("click");
        await flushPromises();
        expect(apiMock.PUT, `${id} ${bad}`).not.toHaveBeenCalled();
        expect(text(w, "project-telephony-save-note")).toBe(
          "Not saved: a monthly limit is a whole number from 1 to 1,000,000,000; leave it empty for no limit.",
        );
      }
    }
  });
});

describe("10d · the block saved and on (admin)", () => {
  it("draws stored secrets, the project's own addresses, its limits under 'this project' and the ready test", async () => {
    telRead = withBlock();
    usageRead = usageView({ sms_segments: counter(41, 500) });
    const w = await mountPanel();
    expect(text(w, "project-telephony-pill")).toBe("On · Twilio · this project's account");
    expect(text(w, "project-twilio-auth-token-stored")).toBe("✓ stored");
    expect((tid(w, "project-twilio-auth-token").element as HTMLInputElement).value).toBe("");
    expect((tid(w, "project-twilio-account-sid").element as HTMLInputElement).value).toBe(SID);
    expect(text(w, "telephony-inbound-lead")).toContain("this project's alert SMS");
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}${KEY}/sms`);
    expect((tid(w, "project-telephony-quota-sms").element as HTMLInputElement).value).toBe("500");
    expect(text(w, "project-telephony-quota-minutes-hint")).toContain("A call reserves one minute when it is placed");
    expect(text(w, "project-telephony-usage-sms_segments-line")).toBe("this project · limit 500");
    expect(text(w, "project-telephony-remove")).toBe("Remove this project's provider");
    expect(text(w, "project-telephony-test-send")).toBe("Send test SMS to +1•••••0142");
    expect(text(w, "project-telephony-test-note")).toBe(
      "Sends a fixed text to your own verified number through this project's account, with its saved settings. It counts one segment against this project's SMS limit.",
    );
  });

  it("the stored limit does not say it stops on save; a newly typed lower one does", async () => {
    telRead = withBlock({ quota_sms_segments: 30 });
    usageRead = usageView({ sms_segments: counter(41, 30) });
    const w = await mountPanel();
    expect(has(w, "project-telephony-quota-sms-below")).toBe(false);
    await tid(w, "project-telephony-quota-sms").setValue("20");
    expect(text(w, "project-telephony-quota-sms-below")).toContain("SMS for this project stops as soon as you save");
  });

  it("Regenerate goes through the project's route", async () => {
    telRead = withBlock();
    const answer = { state: "active", sms_url: `${BASE}NEW/sms`, gather_url: `${BASE}NEW/voice/gather`, status_url: `${BASE}NEW/status` };
    apiMock.POST.mockResolvedValue(ok(answer));
    const w = await mountPanel();
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();
    expect(apiMock.POST.mock.calls[0][0]).toBe("/api/v1/projects/{projectID}/telephony/regenerate-routes");
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}NEW/sms`);
  });

  it("unsaved changes: the test waits for Save", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    await tid(w, "project-telephony-voice-language").setValue("de-DE");
    expect(text(w, "project-telephony-test-note")).toBe("Save first — the test uses the saved settings.");
    expect((tid(w, "project-telephony-test-send").element as HTMLButtonElement).disabled).toBe(true);
  });

  it("no verified number: the test is disabled and links to Account → Phone", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    session().phone = null;
    await flushPromises();
    expect(text(w, "project-telephony-test-send")).toBe("Send test SMS");
    await tid(w, "project-telephony-test-phone-link").trigger("click");
    expect(w.emitted("open-tab")).toEqual([["phone"]]);
  });
});

describe("10h · no encryption key", () => {
  it("read from effective: the refuse box, the form and Save disabled, usage still shown", async () => {
    telRead = noBlock({ encryption_key_configured: false });
    const w = await mountPanel();
    await tid(w, "project-telephony-open-form").trigger("click");
    expect(text(w, "project-telephony-key-missing")).toBe(
      "A provider account needs an encryption key, and this server has none. cerbix keeps provider credentials only encrypted. The server's administrator sets security.encryption_key and restarts; this form opens once the key is there.",
    );
    expect((tid(w, "project-telephony-save").element as HTMLButtonElement).disabled).toBe(true);
    expect(text(w, "project-telephony-save-note")).toBe("Needs the encryption key.");
    expect(w.find("fieldset").attributes("disabled")).toBeDefined();
    expect(has(w, "project-telephony-usage-sms_segments")).toBe(true);
  });
});

describe("10g · services left without a route", () => {
  it("10g-1: a save refused with the project's services; Switch anyway resends the same body confirmed", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    await tid(w, "project-telephony-provider-generic").setValue(true);
    apiMock.PUT.mockResolvedValueOnce(
      fail(409, {
        error: "services would be left without a route",
        reason: "services_without_route",
        services_without_route: [{ project: "prod", service: "Payments", slug: "payments" }],
        services_without_route_total: 1,
      }),
    );
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    expect(text(w, "project-telephony-unroutable")).toContain("Not saved yet — 1 service of this project would be left with no route.");
    expect(text(w, "project-telephony-unroutable")).toContain("The generic HTTP gateway cannot place calls");
    expect(text(w, "project-telephony-unroutable-group")).toContain("payments");
    expect(text(w, "project-telephony-unroutable-group")).toContain("· project prod");
    expect(text(w, "project-telephony-unroutable-confirm")).toBe("Switch anyway");
    expect(text(w, "project-telephony-unroutable-keep")).toBe("Keep Twilio");

    apiMock.PUT.mockResolvedValueOnce(ok(withBlock({ provider: "generic_http" })));
    await tid(w, "project-telephony-unroutable-confirm").trigger("click");
    await flushPromises();
    expect(apiMock.PUT).toHaveBeenCalledTimes(2);
    const first = apiMock.PUT.mock.calls[0][1].body;
    const second = apiMock.PUT.mock.calls[1][1].body;
    expect(second).toEqual({ ...first, confirm_unroutable: true });
    expect(has(w, "project-telephony-unroutable")).toBe(false);
  });

  it("10g-1: Keep Twilio undoes the provider change and sends nothing", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    await tid(w, "project-telephony-provider-generic").setValue(true);
    apiMock.PUT.mockResolvedValueOnce(
      fail(409, { error: "x", reason: "services_without_route", services_without_route: [{ project: "prod", service: "P", slug: "p" }], services_without_route_total: 1 }),
    );
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    await tid(w, "project-telephony-unroutable-keep").trigger("click");
    expect((tid(w, "project-telephony-provider-twilio").element as HTMLInputElement).checked).toBe(true);
    expect(has(w, "project-telephony-unroutable")).toBe(false);
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
  });

  it("10g-2: remove asks first, counts what was used, then DELETE → 409 → Remove anyway with ?confirm_unroutable=true → 10a", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    await tid(w, "project-telephony-remove").trigger("click");
    expect(text(w, "project-telephony-remove-confirm")).toContain("Remove this project's own provider?");
    expect(text(w, "project-telephony-remove-limits")).toBe(
      "This project's limits become the instance's limits for each project. What it used this month on its own account counts toward them from now on (41 SMS segments so far).",
    );
    expect(text(w, "project-telephony-remove-replies")).toContain("Replies to messages sent from this project's number stop working");
    expect(apiMock.DELETE).not.toHaveBeenCalled();

    apiMock.DELETE.mockResolvedValueOnce(
      fail(409, {
        error: "x",
        reason: "services_without_route",
        services_without_route: [{ project: "prod", service: "Payments", slug: "payments" }],
        services_without_route_total: 1,
      }),
    );
    await tid(w, "project-telephony-remove-go").trigger("click");
    await flushPromises();
    expect(apiMock.DELETE.mock.calls[0][1]).toEqual({ params: { path: { projectID: PID }, query: undefined } });
    expect(text(w, "project-telephony-unroutable")).toContain("Not removed yet — 1 service of this project would be left with no route.");
    expect(text(w, "project-telephony-unroutable-confirm")).toBe("Remove anyway");
    expect(text(w, "project-telephony-unroutable-keep")).toBe("Keep this project's provider");

    apiMock.DELETE.mockResolvedValueOnce({ data: undefined, error: undefined, response: { status: 204, ok: true } });
    telRead = noBlock({ can_call: false });
    await tid(w, "project-telephony-unroutable-confirm").trigger("click");
    await flushPromises();
    expect(apiMock.DELETE.mock.calls[1][1]).toEqual({ params: { path: { projectID: PID }, query: { confirm_unroutable: true } } });
    expect(text(w, "project-telephony-title")).toBe("Phone alerts for this project");
    expect(has(w, "project-telephony-sms-only")).toBe(true);
  });
});

describe("10i · the project's test SMS", () => {
  it("accepted: the provider's answer, and the usage is read again", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    const usageCalls = () => apiMock.GET.mock.calls.filter((c) => c[0] === "/api/v1/projects/{projectID}/telephony/usage").length;
    const before = usageCalls();
    apiMock.POST.mockResolvedValue(ok({ outcome: "sent", http_status: 201, provider_code: "" }));
    await tid(w, "project-telephony-test-send").trigger("click");
    await flushPromises();
    expect(apiMock.POST.mock.calls[0][0]).toBe("/api/v1/projects/{projectID}/telephony/test-sms");
    expect(text(w, "project-telephony-test-result")).toBe("✓ Accepted by the provider · HTTP 201. Check your phone.");
    expect(usageCalls()).toBe(before + 1);
  });

  it("the project's limit reached: 'Not sent:' and the server's sentence; the button stays", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    apiMock.POST.mockResolvedValue(
      fail(409, {
        error: "this project's SMS limit for November is reached (500 of 500 segments). It resets on 1 December, 00:00 UTC.",
        reason: "quota_exceeded",
      }),
    );
    await tid(w, "project-telephony-test-send").trigger("click");
    await flushPromises();
    expect(text(w, "project-telephony-test-error")).toBe(
      "Not sent: this project's SMS limit for November is reached (500 of 500 segments). It resets on 1 December, 00:00 UTC.",
    );
    expect((tid(w, "project-telephony-test-send").element as HTMLButtonElement).disabled).toBe(false);
  });

  it("telephony_disabled: /me decides whose switch it was", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    session().fetchMe.mockImplementation(async () => {
      session().telephonyEnabled = false;
    });
    apiMock.POST.mockResolvedValue(fail(409, { error: "phone alerts are off", reason: "telephony_disabled" }));
    await tid(w, "project-telephony-test-send").trigger("click");
    await flushPromises();
    expect(text(w, "project-telephony-test-note")).toBe(
      "Phone alerts are off for the instance; nothing is sent through this project's account until they are on.",
    );
  });
});

describe("10j-4 · the usage read failed", () => {
  it("says it is not zero, blocks nothing, and Try again reads it again", async () => {
    telRead = withBlock();
    usageRead = null;
    const w = await mountPanel();
    expect(text(w, "project-telephony-usage-failed")).toContain("Usage could not be read — this is not zero.");
    expect(has(w, "project-telephony-counted")).toBe(false);
    expect((tid(w, "project-telephony-save").element as HTMLButtonElement).disabled).toBe(false);
    // the removal's count is not invented
    await tid(w, "project-telephony-remove").trigger("click");
    expect(text(w, "project-telephony-remove-limits")).not.toContain("so far");

    usageRead = usageView();
    await tid(w, "project-telephony-usage-retry").trigger("click");
    await flushPromises();
    expect(text(w, "project-telephony-usage-sms_segments-count")).toBe("41 of 200");
  });

  it("a viewer whose usage read failed sees only that line", async () => {
    usageRead = null;
    const w = await mountPanel("viewer");
    expect(has(w, "project-telephony-usage-failed")).toBe(true);
    expect(has(w, "project-telephony-load-error")).toBe(false);
  });

  it("an older usage answer never replaces a newer one", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    let releaseOld: (v: unknown) => void = () => {};
    apiMock.GET.mockImplementationOnce(() => new Promise((r) => (releaseOld = r)));
    apiMock.GET.mockImplementationOnce(async () => ok(usageView({ sms_segments: counter(60, 500) })));
    apiMock.POST.mockResolvedValue(ok({ outcome: "sent", http_status: 201, provider_code: "" }));
    await tid(w, "project-telephony-test-send").trigger("click"); // first usage read: held
    await flushPromises();
    await tid(w, "project-telephony-test-send").trigger("click"); // second usage read: answered
    await flushPromises();
    releaseOld(ok(usageView({ sms_segments: counter(59, 500) })));
    await flushPromises();
    expect(text(w, "project-telephony-usage-sms_segments-count")).toBe("60 of 500");
  });
});

describe("no block, on a project with no phone channel (10k)", () => {
  it("is the 10a tab with zeros", async () => {
    usageRead = usageView({ sms_segments: counter(0, 200), call_minutes: counter(0, null) });
    const w = await mountPanel();
    expect(text(w, "project-telephony-usage-sms_segments-count")).toBe("0 of 200");
    expect(text(w, "project-telephony-usage-call_minutes-count")).toBe("0 used · no limit");
  });
});

// Review P2: a project is a tenant boundary. An answer that comes back after the panel moved to
// another project is dropped — it must never be drawn as the new project's, or be saved into it.
describe("answers for a project the panel no longer shows", () => {
  const PID_B = "0a1b2c3d-0000-4000-8000-0000000000b2";
  const SID_B = "AC" + "0b0b";
  function held() {
    let release: (v: unknown) => void = () => {};
    const p = new Promise((r) => (release = r));
    return { p, release: (v: unknown) => release(v) };
  }

  it("a slow save for project A does not draw A's block, or '✓ Saved', on project B", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    await tid(w, "project-telephony-voice-language").setValue("de-DE");
    const put = held();
    apiMock.PUT.mockImplementationOnce(() => put.p);
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();

    telRead = withBlock({ twilio: { account_sid: SID_B, auth_token_set: true, from: "+15550199" } });
    await w.setProps({ projectId: PID_B });
    await flushPromises();
    put.release(ok(withBlock({ voice_language: "de-DE" })));
    await flushPromises();

    expect((tid(w, "project-twilio-account-sid").element as HTMLInputElement).value).toBe(SID_B);
    expect((tid(w, "project-telephony-voice-language").element as HTMLInputElement).value).toBe("en-US");
    expect(has(w, "project-telephony-saved")).toBe(false);
    expect((tid(w, "project-telephony-save").element as HTMLButtonElement).disabled).toBe(false);
    expect(text(w, "project-telephony-save")).toBe("Save project phone settings");
  });

  it("a slow save for project A does not open A's block on a project B that has none", async () => {
    const w = await mountPanel();
    await tid(w, "project-telephony-open-form").trigger("click");
    const put = held();
    apiMock.PUT.mockImplementationOnce(() => put.p);
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    telRead = noBlock();
    await w.setProps({ projectId: PID_B });
    await flushPromises();
    put.release(ok(withBlock()));
    await flushPromises();
    expect(text(w, "project-telephony-title")).toBe("Phone alerts for this project");
    expect(text(w, "project-telephony-pill")).toBe("On · instance's provider");
    expect(w.html()).not.toContain(SID);
  });

  it("a slow test SMS for project A draws no result on project B", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    const post = held();
    apiMock.POST.mockImplementationOnce(() => post.p);
    await tid(w, "project-telephony-test-send").trigger("click");
    await flushPromises();
    await w.setProps({ projectId: PID_B });
    await flushPromises();
    post.release(ok({ outcome: "sent", http_status: 201, provider_code: "" }));
    await flushPromises();
    expect(has(w, "project-telephony-test-result")).toBe(false);
    expect(text(w, "project-telephony-test-send")).toBe("Send test SMS to +1•••••0142");
    expect(text(w, "project-telephony-test-note")).toContain("through this project's account");
  });

  it("a slow regenerate for project A does not replace project B's addresses", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    const post = held();
    apiMock.POST.mockImplementationOnce(() => post.p);
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();

    const KEY_B = "Bq7Lm2Xc9Vr4Tn8Kd3Wz5H";
    telRead = withBlock({
      inbound: { state: "active", sms_url: `${BASE}${KEY_B}/sms`, gather_url: `${BASE}${KEY_B}/voice/gather`, status_url: `${BASE}${KEY_B}/status` },
    });
    await w.setProps({ projectId: PID_B });
    await flushPromises();
    post.release(ok({ state: "active", sms_url: `${BASE}NEWA/sms`, gather_url: `${BASE}NEWA/voice/gather`, status_url: `${BASE}NEWA/status` }));
    await flushPromises();
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}${KEY_B}/sms`);
    expect(has(w, "telephony-inbound-regenerated")).toBe(false);
  });
});

describe("review P3s", () => {
  it("a first block refused for a Messaging Service offers Cancel, which keeps the typed From", async () => {
    const MG = "MG" + "ab12".repeat(8);
    const w = await mountPanel();
    await tid(w, "project-telephony-open-form").trigger("click");
    await tid(w, "project-telephony-enabled").setValue(true);
    await tid(w, "project-twilio-from").setValue(MG);
    apiMock.PUT.mockResolvedValueOnce(
      fail(409, { error: "x", reason: "services_without_route", services_without_route: [{ project: "prod", service: "P", slug: "p" }], services_without_route_total: 1 }),
    );
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    expect(text(w, "project-telephony-unroutable")).toContain("A Messaging Service cannot place calls");
    expect(text(w, "project-telephony-unroutable-keep")).toBe("Cancel");
    await tid(w, "project-telephony-unroutable-keep").trigger("click");
    expect((tid(w, "project-twilio-from").element as HTMLInputElement).value).toBe(MG);
    expect(has(w, "project-telephony-unroutable")).toBe(false);
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
  });

  it("with a stored block, 'Keep the From number' goes back to the stored From", async () => {
    const MG = "MG" + "ab12".repeat(8);
    telRead = withBlock();
    const w = await mountPanel();
    await tid(w, "project-twilio-from").setValue(MG);
    apiMock.PUT.mockResolvedValueOnce(
      fail(409, { error: "x", reason: "services_without_route", services_without_route: [{ project: "prod", service: "P", slug: "p" }], services_without_route_total: 1 }),
    );
    await tid(w, "project-telephony-save").trigger("click");
    await flushPromises();
    expect(text(w, "project-telephony-unroutable-keep")).toBe("Keep the From number");
    await tid(w, "project-telephony-unroutable-keep").trigger("click");
    expect((tid(w, "project-twilio-from").element as HTMLInputElement).value).toBe("+15550150");
  });

  it("an admin whose read fails sees the error and Try again — not the reader's page", async () => {
    apiMock.GET.mockImplementation(async (path: string) => {
      if (path === "/api/v1/projects/{projectID}/telephony") return fail(500, { error: "internal error" });
      if (path === "/api/v1/projects/{projectID}/telephony/usage") return ok(usageView());
      return ok({});
    });
    const w = await mountPanel();
    expect(text(w, "project-telephony-load-error-text")).toBe("internal error");
    expect(text(w, "project-telephony-load-retry")).toBe("Try again");
    expect(has(w, "project-telephony-managed")).toBe(false);
    expect(has(w, "project-telephony-open-form")).toBe(false);
    expect(has(w, "project-telephony-usage-sms_segments")).toBe(true);

    apiMock.GET.mockImplementation(async (path: string) => {
      if (path === "/api/v1/projects/{projectID}/telephony") return ok(noBlock());
      if (path === "/api/v1/projects/{projectID}/telephony/usage") return ok(usageView());
      return ok({});
    });
    await tid(w, "project-telephony-load-retry").trigger("click");
    await flushPromises();
    expect(has(w, "project-telephony-load-error")).toBe(false);
    expect(text(w, "project-telephony-pill")).toBe("On · instance's provider");
    expect(has(w, "project-telephony-open-form")).toBe(true);
  });

  it("a test refused as telephony_disabled re-reads the project too, so the pill and the note agree", async () => {
    telRead = withBlock();
    const w = await mountPanel();
    expect(text(w, "project-telephony-pill")).toBe("On · Twilio · this project's account");
    // another admin switched this project's block off meanwhile
    telRead = withBlock({ enabled: false }, { enabled: false, can_call: false, inbound_state: "telephony_disabled" });
    apiMock.POST.mockResolvedValue(fail(409, { error: "phone alerts are off", reason: "telephony_disabled" }));
    const before = telCalls().length;
    await tid(w, "project-telephony-test-send").trigger("click");
    await flushPromises();
    expect(telCalls().length).toBe(before + 1);
    expect(session().fetchMe).toHaveBeenCalled();
    expect(text(w, "project-telephony-pill")).toBe("Off · this project");
    expect((tid(w, "project-telephony-enabled").element as HTMLInputElement).checked).toBe(false);
    expect(has(w, "project-telephony-project-off")).toBe(true);
    expect(text(w, "project-telephony-test-note")).toBe("Turn this project's phone alerts on and save to send a test.");
  });
});
