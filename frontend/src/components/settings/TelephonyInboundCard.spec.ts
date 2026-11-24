import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import TelephonyInboundCard from "@/components/settings/TelephonyInboundCard.vue";

// FR-041b §5.1, mock §1 (1j–1n, 1k-1/2/3): the "Replies and keypresses" block of Settings →
// Administration → Telephony. What is pinned: the pill follows `inbound.state` word for word, the
// three addresses appear exactly when the server returns them, the route key is highlighted and
// copied as part of the full address, Regenerate sends nothing before its confirmation and shows the
// server's own phrase on a refusal, and the answer replaces the addresses.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

type Inbound = {
  state: "active" | "unsupported_by_provider" | "no_public_url" | "telephony_disabled";
  sms_url: string | null;
  gather_url: string | null;
  status_url: string | null;
};

const BASE = "https://cerbix.example.com/api/v1/telephony/";
const KEY = "q7Xf2Kc9LmW4tRb8NzJ3aV";
const NEW_KEY = "Tn5wRb2Yx8KdQe3MvL9cHs";

function urls(key: string) {
  return { sms_url: `${BASE}${key}/sms`, gather_url: `${BASE}${key}/voice/gather`, status_url: `${BASE}${key}/status` };
}
const active = (): Inbound => ({ state: "active", ...urls(KEY) });
const disabled = (): Inbound => ({ state: "telephony_disabled", ...urls(KEY) });
const noURL = (): Inbound => ({ state: "no_public_url", sms_url: null, gather_url: null, status_url: null });
const unsupported = (): Inbound => ({ state: "unsupported_by_provider", sms_url: null, gather_url: null, status_url: null });

const writeText = vi.fn(async (_: string) => {});

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  writeText.mockClear();
  Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
});
afterEach(() => {
  vi.useRealTimers();
});

function mountCard(inbound: Inbound, over: { dirty?: boolean; publicUrlTyped?: boolean } = {}): VueWrapper {
  return mount(TelephonyInboundCard, {
    props: { inbound, dirty: over.dirty ?? false, publicUrlTyped: over.publicUrlTyped ?? false },
  });
}

const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const tid = (w: VueWrapper, id: string) => w.get(`[data-testid="${id}"]`);
const has = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`).exists();
const text = (w: VueWrapper, id: string) => norm(tid(w, id).text());

describe("TelephonyInboundCard · 1j active", () => {
  it("reads 'Active' with the ACK/SNOOZE sentence and the fixed-number explanation", () => {
    const w = mountCard(active());
    expect(text(w, "telephony-inbound-pill")).toBe("Active");
    expect(tid(w, "telephony-inbound-pill").classes()).toContain("text-up");
    expect(text(w, "telephony-inbound-lead")).toBe(
      "People can reply ACK or SNOOZE to an alert SMS and press 1 or 2 during an alert call.",
    );
    expect(text(w, "telephony-inbound-fixed")).toBe(
      "Only alerts sent to a person's own verified number carry a reply code. A fixed number, such as a shared duty phone, gets the alert without one, because a reply from it would name nobody.",
    );
  });

  it("lists the three full addresses; only the SMS one is to be pasted", () => {
    const w = mountCard(active());
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}${KEY}/sms`);
    expect(text(w, "telephony-inbound-url-gather")).toBe(`${BASE}${KEY}/voice/gather`);
    expect(text(w, "telephony-inbound-url-status")).toBe(`${BASE}${KEY}/status`);
    expect(text(w, "telephony-inbound-row-sms")).toContain("Incoming SMS");
    expect(text(w, "telephony-inbound-row-sms")).toContain("the only one to paste into Twilio");
    expect(text(w, "telephony-inbound-row-gather")).toContain("Keypresses");
    expect(text(w, "telephony-inbound-row-gather")).toContain("sent by cerbix with each call · no entry anywhere");
    expect(text(w, "telephony-inbound-row-status")).toContain("Call and SMS status");
    expect(text(w, "telephony-inbound-row-status")).toContain("sent by cerbix with each call and SMS · no entry anywhere");
  });

  it("highlights the route key — and only the key — in every address", () => {
    const w = mountCard(active());
    const keys = w.findAll('[data-testid="telephony-inbound-key"]');
    expect(keys).toHaveLength(3);
    for (const k of keys) expect(k.text()).toBe(KEY);
  });

  it("explains where the SMS address goes, that the other two need nothing, and that an address alone opens nothing", () => {
    const w = mountCard(active());
    const guide = text(w, "telephony-inbound-guide");
    expect(guide).toContain(
      "Where the SMS address goes: Twilio console → Phone numbers → your From number → Messaging → “A message comes in”, method HTTP POST. With a Messaging Service as From, paste it in the service's Integration settings instead.",
    );
    expect(guide).toContain(
      "The other two need nothing from you. They are listed so you can allow them through a proxy or a firewall. Without the status address cerbix cannot learn that a call went unanswered, and no call is placed again.",
    );
    expect(guide).toContain(
      "The address alone opens nothing. A request is accepted only with a valid Twilio signature for this account; anything else gets the same refusal.",
    );
  });

  it("offers Regenerate URLs with its consequence", () => {
    const w = mountCard(active());
    expect(text(w, "telephony-inbound-regenerate")).toBe("Regenerate URLs");
    expect(text(w, "telephony-inbound-regenerate-row")).toContain(
      "Makes new addresses. The current ones stop working when you confirm.",
    );
  });
});

describe("TelephonyInboundCard · 1l no_public_url", () => {
  it("reads 'Off · no public URL', explains why, and draws no address and no Regenerate", () => {
    const w = mountCard(noURL());
    expect(text(w, "telephony-inbound-pill")).toBe("Off · no public URL");
    expect(tid(w, "telephony-inbound-pill").classes()).toContain("text-ink-3");
    expect(text(w, "telephony-inbound-note")).toBe(
      "Replies and keypresses need a Public base URL on this card: the provider signs the exact address it calls, and cerbix checks that signature against this field. Links in messages keep using Email's URL. Until this is set, alerts carry no reply code and calls offer no keys.",
    );
    expect(has(w, "telephony-inbound-urls")).toBe(false);
    expect(has(w, "telephony-inbound-regenerate")).toBe(false);
    expect(has(w, "telephony-inbound-lead")).toBe(false);
    expect(has(w, "telephony-inbound-guide")).toBe(false);
    expect(has(w, "telephony-inbound-typed")).toBe(false);
  });

  it("variant typed, not saved: says the save turns replies on", () => {
    const w = mountCard(noURL(), { publicUrlTyped: true, dirty: true });
    expect(text(w, "telephony-inbound-typed")).toBe("Save to turn replies on. The addresses appear after the save.");
    // no Regenerate here, so no word about it either
    expect(has(w, "telephony-inbound-unsaved")).toBe(false);
  });
});

describe("TelephonyInboundCard · 1m unsupported_by_provider", () => {
  it("reads 'Not available' and draws no address and no Regenerate", () => {
    const w = mountCard(unsupported());
    expect(text(w, "telephony-inbound-pill")).toBe("Not available");
    expect(text(w, "telephony-inbound-note")).toBe(
      "A generic HTTP gateway only sends: it cannot receive replies or report what happened to a message. Alerts carry no reply code.",
    );
    expect(has(w, "telephony-inbound-urls")).toBe(false);
    expect(has(w, "telephony-inbound-regenerate")).toBe(false);
    expect(has(w, "telephony-inbound-lead")).toBe(false);
  });
});

describe("TelephonyInboundCard · 1n telephony_disabled", () => {
  it("reads 'Off', keeps the addresses dimmed with Copy, and Regenerate stays available", () => {
    const w = mountCard(disabled());
    expect(text(w, "telephony-inbound-pill")).toBe("Off");
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}${KEY}/sms`);
    for (const r of ["sms", "gather", "status"]) {
      expect(tid(w, `telephony-inbound-url-${r}`).classes()).toContain("text-ink-3");
      expect(has(w, `telephony-inbound-copy-${r}`)).toBe(true);
    }
    expect(text(w, "telephony-inbound-note")).toBe(
      "While phone alerts are off, these addresses refuse every request. The SMS address can be pasted into the console now: it stays the same when phone alerts are turned on.",
    );
    expect(has(w, "telephony-inbound-regenerate")).toBe(true);
    expect(has(w, "telephony-inbound-lead")).toBe(false);
  });

  it("the active state does not dim the addresses", () => {
    const w = mountCard(active());
    expect(tid(w, "telephony-inbound-url-sms").classes()).not.toContain("text-ink-3");
  });
});

describe("TelephonyInboundCard · Copy", () => {
  it("copies the full address, route key included", async () => {
    const w = mountCard(active());
    await tid(w, "telephony-inbound-copy-gather").trigger("click");
    await flushPromises();
    expect(writeText).toHaveBeenCalledWith(`${BASE}${KEY}/voice/gather`);
    expect(text(w, "telephony-inbound-copy-gather")).toBe("Copied ✓");
    expect(text(w, "telephony-inbound-copy-sms")).toBe("Copy");
  });

  it("returns to 'Copy' after a moment", async () => {
    vi.useFakeTimers();
    const w = mountCard(active());
    await tid(w, "telephony-inbound-copy-sms").trigger("click");
    await flushPromises();
    expect(text(w, "telephony-inbound-copy-sms")).toBe("Copied ✓");
    vi.advanceTimersByTime(1600);
    await flushPromises();
    expect(text(w, "telephony-inbound-copy-sms")).toBe("Copy");
  });
});

describe("TelephonyInboundCard · 1k Regenerate URLs", () => {
  it("1k-1: asks first, inline, and sends nothing until the danger button; Cancel sends nothing", async () => {
    const w = mountCard(active());
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    const confirm = tid(w, "telephony-inbound-confirm");
    expect(norm(confirm.get("b").text())).toBe("Regenerate the inbound URLs?");
    expect(norm(confirm.text())).toContain(
      "Regenerate the inbound URLs? The current addresses stop working as soon as you confirm. Until the new SMS address is in the Twilio console, replies are refused.",
    );
    expect(confirm.findAll("li").map((li) => norm(li.text()))).toEqual([
      "Calls placed before now still report to the old addresses: a keypress or a “no answer” from them is refused, so such a call is not placed again.",
      "Reply codes already sent keep working once the new SMS address is pasted.",
    ]);
    expect(text(w, "telephony-inbound-confirm-go")).toBe("Regenerate URLs");
    expect(text(w, "telephony-inbound-confirm-cancel")).toBe("Cancel");
    expect(has(w, "telephony-inbound-regenerate")).toBe(false);
    expect(apiMock.POST).not.toHaveBeenCalled();

    await tid(w, "telephony-inbound-confirm-cancel").trigger("click");
    expect(has(w, "telephony-inbound-confirm")).toBe(false);
    expect(has(w, "telephony-inbound-regenerate")).toBe(true);
    expect(apiMock.POST).not.toHaveBeenCalled();
  });

  it("1k-2: the answer is the new inbound object; the SMS row is marked", async () => {
    const answer: Inbound = { state: "active", ...urls(NEW_KEY) };
    apiMock.POST.mockResolvedValue({ data: answer, error: undefined, response: { status: 200, ok: true } });
    const w = mountCard(active());
    expect(tid(w, "telephony-inbound-copy-sms").classes()).not.toContain("bg-accent");

    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();

    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(apiMock.POST.mock.calls[0][0]).toBe("/api/v1/settings/telephony/regenerate-routes");
    expect(w.emitted("update:inbound")).toEqual([[answer]]);
    await w.setProps({ inbound: answer });

    expect(has(w, "telephony-inbound-confirm")).toBe(false);
    expect(text(w, "telephony-inbound-regenerated")).toBe(
      "✓ New URLs generated. Paste the new SMS address into the Twilio console now.",
    );
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}${NEW_KEY}/sms`);
    for (const k of w.findAll('[data-testid="telephony-inbound-key"]')) expect(k.text()).toBe(NEW_KEY);
    // marked: the SMS row's Copy is the primary one, the other two rows are dimmed
    expect(tid(w, "telephony-inbound-copy-sms").classes()).toContain("bg-accent");
    expect(tid(w, "telephony-inbound-url-gather").classes()).toContain("text-ink-3");
    expect(tid(w, "telephony-inbound-url-status").classes()).toContain("text-ink-3");
    expect(tid(w, "telephony-inbound-url-sms").classes()).not.toContain("text-ink-3");
  });

  it("1k-3: a refusal shows the server's own phrase under the button and changes nothing", async () => {
    apiMock.POST.mockResolvedValue({
      data: undefined,
      error: { error: "phone alerts are not configured", reason: "telephony_not_configured" },
      response: { status: 409, ok: false },
    });
    const w = mountCard(active());
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();

    expect(text(w, "telephony-inbound-regenerate-error")).toBe("Not regenerated: phone alerts are not configured.");
    expect(has(w, "telephony-inbound-regenerate")).toBe(true);
    expect(has(w, "telephony-inbound-confirm")).toBe(false);
    expect(has(w, "telephony-inbound-regenerated")).toBe(false);
    expect(w.emitted("update:inbound")).toBeUndefined();
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}${KEY}/sms`);
  });

  it("1k-3: an answer without a phrase, or no answer, still says it was not regenerated", async () => {
    apiMock.POST.mockResolvedValueOnce({ data: undefined, error: {}, response: { status: 500, ok: false } });
    const w = mountCard(active());
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();
    expect(text(w, "telephony-inbound-regenerate-error")).toBe("Not regenerated.");

    apiMock.POST.mockRejectedValueOnce(new Error("network"));
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();
    expect(text(w, "telephony-inbound-regenerate-error")).toBe("Not regenerated.");
  });

  it("a new attempt clears the previous refusal", async () => {
    apiMock.POST.mockResolvedValueOnce({ data: undefined, error: { error: "nope" }, response: { status: 409, ok: false } });
    const w = mountCard(active());
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();
    expect(has(w, "telephony-inbound-regenerate-error")).toBe(true);
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    expect(has(w, "telephony-inbound-regenerate-error")).toBe(false);
  });

  it("unsaved changes on the card: says Regenerate works on the saved configuration", () => {
    const w = mountCard(active(), { dirty: true });
    expect(text(w, "telephony-inbound-unsaved")).toBe(
      "Regenerate works on the saved configuration and does not save the form. The addresses are built from the saved Public base URL.",
    );
    expect(has(mountCard(active()), "telephony-inbound-unsaved")).toBe(false);
  });
});

// FR-041c §6.5, mock 10d, 10d-2/3/4, 10d-5: a project's own block draws the same card for its own
// route key. The project's card regenerates through the PROJECT's route and speaks of "this
// project"; the instance's card (no projectId) is pinned unchanged by every test above.
describe("TelephonyInboundCard · a project's own block (10d)", () => {
  const PID = "6f1d2c3b-4a5e-4f60-8a7b-9c0d1e2f3a4b";
  function mountProject(inbound: Inbound, over: { dirty?: boolean } = {}): VueWrapper {
    return mount(TelephonyInboundCard, {
      props: { inbound, dirty: over.dirty ?? false, publicUrlTyped: false, projectId: PID },
    });
  }

  it("10d active: the project's lead, its SMS row, and the three notes of the project's account", () => {
    const w = mountProject(active());
    expect(text(w, "telephony-inbound-pill")).toBe("Active");
    expect(text(w, "telephony-inbound-lead")).toBe(
      "People can reply ACK or SNOOZE to this project's alert SMS and press 1 or 2 during its alert calls.",
    );
    expect(text(w, "telephony-inbound-row-sms")).toContain("the only one to paste into this project's Twilio account");
    // the addresses are drawn exactly as the instance's card draws them
    expect(text(w, "telephony-inbound-url-sms")).toBe(`${BASE}${KEY}/sms`);
    expect(tid(w, "telephony-inbound-guide").findAll("li").map((li) => norm(li.text()))).toEqual([
      "Where the SMS address goes: this project's Twilio console → Phone numbers → its From number → Messaging → “A message comes in”, method HTTP POST. The instance's address does not work for this number: a request is accepted only with a signature of the account its key belongs to.",
      "Changing the credentials keeps the addresses.",
      "“Regenerate URLs” gives this project a new route key; the instance's addresses are not touched.",
    ]);
    expect(text(w, "telephony-inbound-regenerate-row")).toContain(
      "Makes new addresses for this project. The current ones stop working when you confirm.",
    );
  });

  it("10d-2 no_public_url: names the instance's Public base URL and that every call counts one minute", () => {
    const w = mountProject(noURL());
    expect(text(w, "telephony-inbound-pill")).toBe("Off · no public URL");
    expect(text(w, "telephony-inbound-note")).toBe(
      "Replies and keypresses need the instance's Public base URL, and it is not set. A global admin sets it under Administration → Telephony. Until then this project's alerts carry no reply code, calls offer no keys, and every call counts one minute.",
    );
    expect(has(w, "telephony-inbound-urls")).toBe(false);
    expect(has(w, "telephony-inbound-regenerate")).toBe(false);
  });

  it("10d-3 unsupported_by_provider: this project's alerts carry no reply code", () => {
    const w = mountProject(unsupported());
    expect(text(w, "telephony-inbound-pill")).toBe("Not available");
    expect(text(w, "telephony-inbound-note")).toBe(
      "A generic HTTP gateway only sends: it cannot receive replies or report what happened to a message. This project's alerts carry no reply code.",
    );
  });

  it("10d-4 telephony_disabled: the addresses stay, dimmed, and refuse every request", () => {
    const w = mountProject(disabled());
    expect(text(w, "telephony-inbound-pill")).toBe("Off");
    expect(tid(w, "telephony-inbound-url-sms").classes()).toContain("text-ink-3");
    expect(text(w, "telephony-inbound-note")).toBe(
      "While this project's phone alerts are off, its addresses refuse every request. The SMS address can be pasted into the console now.",
    );
    expect(has(w, "telephony-inbound-regenerate")).toBe(true);
  });

  it("10d-5: asks for this project's key, then posts to the project's route — never the instance's", async () => {
    const answer: Inbound = { state: "active", ...urls(NEW_KEY) };
    apiMock.POST.mockResolvedValue({ data: answer, error: undefined, response: { status: 200, ok: true } });
    const w = mountProject(active());
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    const confirm = tid(w, "telephony-inbound-confirm");
    expect(norm(confirm.get("b").text())).toBe("Regenerate this project's inbound URLs?");
    expect(norm(confirm.text())).toContain(
      "Regenerate this project's inbound URLs? Its current addresses stop working as soon as you confirm. Until the new SMS address is in this project's Twilio console, replies to its messages are refused.",
    );
    expect(confirm.findAll("li").map((li) => norm(li.text()))).toEqual([
      "Calls placed before now still report to the old addresses: a keypress or a “no answer” from them is refused, so such a call is not placed again.",
      "Reply codes already sent keep working once the new SMS address is pasted.",
      "The instance's addresses, and those of other projects, are not touched.",
    ]);
    expect(apiMock.POST).not.toHaveBeenCalled();

    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(apiMock.POST.mock.calls[0][0]).toBe("/api/v1/projects/{projectID}/telephony/regenerate-routes");
    expect(apiMock.POST.mock.calls[0][1]).toEqual({ params: { path: { projectID: PID } } });
    expect(w.emitted("update:inbound")).toEqual([[answer, PID]]);
    await w.setProps({ inbound: answer });
    expect(text(w, "telephony-inbound-regenerated")).toBe(
      "✓ New URLs generated. Paste the new SMS address into this project's Twilio console now.",
    );
  });

  it("10d-5: an answer for a project the card no longer shows is dropped", async () => {
    let release: (v: unknown) => void = () => {};
    apiMock.POST.mockImplementation(() => new Promise((r) => (release = r)));
    const w = mountProject(active());
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await w.setProps({ projectId: "0a1b2c3d-0000-4000-8000-000000000002" });
    release({ data: { state: "active", ...urls(NEW_KEY) }, error: undefined, response: { status: 200, ok: true } });
    await flushPromises();
    expect(w.emitted("update:inbound")).toBeUndefined();
    expect(has(w, "telephony-inbound-regenerated")).toBe(false);
  });

  it("10d-5: an answer that comes back after the card is gone is dropped", async () => {
    let release: (v: unknown) => void = () => {};
    apiMock.POST.mockImplementation(() => new Promise((r) => (release = r)));
    const w = mountProject(active());
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    w.unmount();
    release({ data: { state: "active", ...urls(NEW_KEY) }, error: undefined, response: { status: 200, ok: true } });
    await flushPromises();
    expect(w.emitted("update:inbound")).toBeUndefined();
  });

  it("10d-5: a refusal reads the server's phrase", async () => {
    apiMock.POST.mockResolvedValue({
      data: undefined,
      error: { error: "this project has no route key of its own", reason: "telephony_not_configured" },
      response: { status: 409, ok: false },
    });
    const w = mountProject(active());
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
    await flushPromises();
    expect(text(w, "telephony-inbound-regenerate-error")).toBe("Not regenerated: this project has no route key of its own.");
  });

  it("unsaved changes: Regenerate does not save the form; no Public base URL is named", () => {
    const w = mountProject(active(), { dirty: true });
    expect(text(w, "telephony-inbound-unsaved")).toBe("Regenerate works on the saved configuration and does not save the form.");
  });
});

// Review P2-2 of FR-041c: a regenerate belongs to the project it was sent for. Its failure and the
// end of its "Regenerating…" never reach the card once it shows another project or is gone, and a
// project change drops the card's own state at once.
describe("TelephonyInboundCard · a regenerate of the previous project", () => {
  const PA = "0a1b2c3d-0000-4000-8000-00000000000a";
  const PB = "0a1b2c3d-0000-4000-8000-00000000000b";
  type Hand = { resolve: (v: unknown) => void; reject: (e: unknown) => void; pid: string };
  let hands: Hand[] = [];
  beforeEach(() => {
    hands = [];
    apiMock.POST.mockImplementation(
      (_path: string, opts: { params: { path: { projectID: string } } }) =>
        new Promise((resolve, reject) => hands.push({ resolve, reject, pid: opts.params.path.projectID })),
    );
  });
  const mountFor = (pid: string) => mount(TelephonyInboundCard, { props: { inbound: active(), dirty: false, publicUrlTyped: false, projectId: pid } });
  async function startRegenerate(w: VueWrapper) {
    await tid(w, "telephony-inbound-regenerate").trigger("click");
    await tid(w, "telephony-inbound-confirm-go").trigger("click");
  }

  it("a project change closes the confirmation and ends the previous project's Regenerating at once", async () => {
    const w = mountFor(PA);
    await startRegenerate(w);
    expect(tid(w, "telephony-inbound-confirm-go").attributes("disabled")).toBeDefined();
    await w.setProps({ projectId: PB, inbound: { state: "active", ...urls(NEW_KEY) } });
    expect(has(w, "telephony-inbound-confirm")).toBe(false);
    // B's own regenerate can be asked for and is sent at once.
    await startRegenerate(w);
    expect(hands.map((h) => h.pid)).toEqual([PA, PB]);
  });

  it("a late failure of the previous project's regenerate shows nothing on the next project's card", async () => {
    const w = mountFor(PA);
    await startRegenerate(w);
    await w.setProps({ projectId: PB, inbound: { state: "active", ...urls(NEW_KEY) } });
    hands[0].reject(new Error("network"));
    await flushPromises();
    expect(has(w, "telephony-inbound-regenerate-error")).toBe(false);
    expect(w.emitted("update:inbound")).toBeUndefined();
  });

  it("the previous project's late finally does not end the next project's Regenerating", async () => {
    const w = mountFor(PA);
    await startRegenerate(w);
    await w.setProps({ projectId: PB, inbound: { state: "active", ...urls(NEW_KEY) } });
    await startRegenerate(w);
    expect(hands.map((h) => h.pid)).toEqual([PA, PB]);
    hands[0].reject(new Error("network"));
    await flushPromises();
    // B's request is still out: its confirmation stays, its buttons stay disabled.
    expect(has(w, "telephony-inbound-confirm")).toBe(true);
    expect(tid(w, "telephony-inbound-confirm-go").attributes("disabled")).toBeDefined();
    hands[1].resolve({ data: { state: "active", ...urls(KEY) }, error: undefined, response: { status: 200, ok: true } });
    await flushPromises();
    expect(w.emitted("update:inbound")).toEqual([[{ state: "active", ...urls(KEY) }, PB]]);
  });

  it("a failure that comes back after the card is gone changes nothing", async () => {
    const w = mountFor(PA);
    await startRegenerate(w);
    const vm = w.vm as unknown as { refusal: string | null };
    w.unmount();
    hands[0].reject(new Error("network"));
    await flushPromises();
    expect(vm.refusal).toBeNull();
  });
});
