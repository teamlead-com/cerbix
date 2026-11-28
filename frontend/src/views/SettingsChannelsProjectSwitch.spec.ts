import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// Review P2-2 of FR-041c: Settings → Notification channels across a project switch. What is pinned:
// the list, its row notes, the project's phone flags and the open channel form belong to ONE
// project — on a switch they are dropped at once, before the new project's answer, and no answer,
// error or `finally` of a request of the previous project changes the current one. The answers are
// promises the test resolves by hand.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ query: { tab: "channels" } }),
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({
    canProjectWrite: () => true,
    isOrgAdmin: () => true,
    canProjectAdmin: () => true,
    isGlobalAdmin: false,
    totpEnabled: false,
    memberships: [],
    user: { id: "u-admin", email: "admin@example.com", display_name: "Admin" },
    telephonyEnabled: true,
    telephonyCanCall: true,
    fetchMe: vi.fn(async () => true),
  }),
}));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        wsHolder.value = reactive({
          init: () => Promise.resolve(),
          orgId: "o1",
          projectId: "pA",
          orgName: "Acme",
          projectName: "alpha",
          projects: [
            { id: "pA", name: "alpha", slug: "alpha" },
            { id: "pB", name: "beta", slug: "beta" },
          ],
        });
      }
      return wsHolder.value;
    },
  };
});
vi.mock("@/stores/branding", () => ({ useBranding: () => ({ load: () => Promise.resolve() }) }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

// ── Hand-resolved answers ───────────────────────────────────────────────────────────────────────
interface Pending {
  method: string;
  path: string;
  key: string;
  body: unknown;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
const CHANNELS = "/api/v1/projects/{projectID}/notification-channels";
const TELEPHONY = "/api/v1/projects/{projectID}/telephony";
const RECIPIENTS = "/api/v1/projects/{projectID}/phone-recipients";
const CHANNEL = "/api/v1/notification-channels/{channelID}";

function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> }; body?: unknown }) => {
    // The recipients of a phone form answer at once: they are not what these cases are about.
    if (path === RECIPIENTS) return Promise.resolve({ data: [], response: { ok: true, status: 200 } });
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.projectID ?? p.channelID ?? "", body: opts?.body, resolve, reject });
    });
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const ok = (data: unknown, status = 200) => ({ data, error: undefined, response: { ok: true, status } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { ok: false, status } });

const slack = (id: string, name: string, project: string) => ({ id, project_id: project, type: "slack", name, config: { webhook_url: "" }, enabled: true });
const A_SLACK = slack("nc-a-slack", "alpha-slack", "pA");
const B_SLACK = slack("nc-b-slack", "beta-slack", "pB");
const eff = (enabled: boolean, can_call: boolean) => ({ own: null, effective: { enabled, can_call, inbound_state: "active", own_block: false, encryption_key_configured: true } });

const ws = () => wsHolder.value as Obj;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const rowNames = (w: VueWrapper) => w.findAll('[data-testid="channel-row"]').map((r) => r.attributes("data-name"));
const vm = (w: VueWrapper) => w.vm as unknown as Obj;

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  wsHolder.value = null;
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.POST.mockImplementation(deferredCall("POST"));
  apiMock.PATCH.mockImplementation(deferredCall("PATCH"));
  apiMock.DELETE.mockImplementation(deferredCall("DELETE"));
});
afterEach(() => {
  w?.unmount();
  w = null;
  vi.restoreAllMocks();
});

/** Mounts on project A and answers A's list and A's phone flags. */
async function mountOnA(list: unknown[] = [A_SLACK], telephony: unknown = eff(true, true)): Promise<VueWrapper> {
  w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  take("GET", TELEPHONY, "pA").resolve(ok(telephony));
  take("GET", CHANNELS, "pA").resolve(ok(list));
  await flushPromises();
  return w;
}
async function switchTo(pid: string) {
  ws().projectId = pid;
  await flushPromises();
}
async function openAdd(v: VueWrapper) {
  await v.findAll("button").find((b) => norm(b.text()) === "Add channel")!.trigger("click");
  await flushPromises();
}
const typeOption = (v: VueWrapper, t: string) =>
  v.findAll('[data-testid="channel-type"] option').find((o) => (o.element as HTMLOptionElement).value === t)!.element as HTMLOptionElement;

describe("SettingsView channels · loadChannels across a switch", () => {
  it("A's list answering after B's is not drawn on B", async () => {
    w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
    await flushPromises();
    await switchTo("pB");
    take("GET", CHANNELS, "pB").resolve(ok([B_SLACK]));
    await flushPromises();
    take("GET", CHANNELS, "pA").resolve(ok([A_SLACK]));
    await flushPromises();
    expect(rowNames(w)).toEqual(["beta-slack"]);
  });

  it("A's list is gone at once on a switch, before B answers", async () => {
    const v = await mountOnA();
    expect(rowNames(v)).toEqual(["alpha-slack"]);
    await switchTo("pB");
    expect(rowNames(v)).toEqual([]);
  });

  it("A's late refusal is not B's error", async () => {
    w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
    await flushPromises();
    await switchTo("pB");
    take("GET", CHANNELS, "pB").resolve(ok([B_SLACK]));
    await flushPromises();
    take("GET", CHANNELS, "pA").resolve(fail(403, { error: "forbidden" }));
    await flushPromises();
    expect(w.text()).not.toContain("You need editor rights on this project to view channels.");
    expect(rowNames(w)).toEqual(["beta-slack"]);
  });
});

describe("SettingsView channels · loadProjectPhone across a switch", () => {
  it("A's phone flags are dropped at the switch: until B answers, /me decides", async () => {
    const v = await mountOnA([A_SLACK], eff(false, false));
    await openAdd(v);
    expect(typeOption(v, "sms").disabled, "A's phone alerts are off").toBe(true);
    await switchTo("pB");
    // (The switch closes the form; it is opened again on B.)
    if (!v.find('[data-testid="channel-type"]').exists()) await openAdd(v);
    expect(typeOption(v, "sms").disabled, "B is not judged by A's flags").toBe(false);
  });

  it("A's late failure does not wipe B's flags", async () => {
    w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
    await flushPromises();
    await switchTo("pB");
    take("GET", TELEPHONY, "pB").resolve(ok(eff(true, false)));
    take("GET", CHANNELS, "pB").resolve(ok([B_SLACK]));
    await flushPromises();
    take("GET", TELEPHONY, "pA").reject(new Error("network"));
    await flushPromises();
    await openAdd(w);
    expect(typeOption(w, "voice").disabled, "B's provider cannot call").toBe(true);
    expect(norm(w.get('[data-testid="channel-type"]').text())).toContain("Voice call — the provider in use cannot place calls");
  });
});

describe("SettingsView channels · loadProjectPhone within one project", () => {
  it("a re-read of the same project keeps its flags until it answers (no flicker to /me's)", async () => {
    const v = await mountOnA([A_SLACK], eff(true, false));
    await openAdd(v);
    expect(typeOption(v, "voice").disabled, "A's provider cannot call").toBe(true);
    void vm(v).loadProjectPhone();
    await flushPromises();
    expect(typeOption(v, "voice").disabled, "while A's re-read runs, A's flags hold").toBe(true);
    take("GET", TELEPHONY, "pA").resolve(ok(eff(true, true)));
    await flushPromises();
    expect(typeOption(v, "voice").disabled, "A's new answer decides").toBe(false);
  });
});

describe("SettingsView channels · deleteChannel across a switch", () => {
  it("A's delete refused after the switch leaves no note on B", async () => {
    const v = await mountOnA();
    vi.spyOn(window, "confirm").mockReturnValue(true);
    const row = v.findAll('[data-testid="channel-row"]').find((r) => r.attributes("data-name") === "alpha-slack")!;
    await row.findAll("button").find((b) => norm(b.text()) === "Delete")!.trigger("click");
    await flushPromises();
    const del = take("DELETE", CHANNEL, "nc-a-slack");
    await switchTo("pB");
    take("GET", CHANNELS, "pB").resolve(ok([B_SLACK]));
    await flushPromises();
    del.resolve(fail(409, { error: "a phone channel names this channel as its fallback", reason: "fallback_in_use", phone_channels: [{ id: "nc-a-sms", name: "alpha-sms" }] }));
    await flushPromises();
    expect(vm(v).fallbackInUse).toEqual({});
    expect(vm(v).rowErrors).toEqual({});
    expect(rowNames(v)).toEqual(["beta-slack"]);
  });

  it("A's delete failing after the switch leaves no row error on B", async () => {
    const v = await mountOnA();
    vi.spyOn(window, "confirm").mockReturnValue(true);
    const row = v.findAll('[data-testid="channel-row"]').find((r) => r.attributes("data-name") === "alpha-slack")!;
    await row.findAll("button").find((b) => norm(b.text()) === "Delete")!.trigger("click");
    await flushPromises();
    const del = take("DELETE", CHANNEL, "nc-a-slack");
    await switchTo("pB");
    del.resolve(fail(500, { error: "internal error" }));
    await flushPromises();
    expect(vm(v).rowErrors).toEqual({});
  });
});

describe("SettingsView channels · the open channel form across a switch", () => {
  it("a new number channel's form with a typed number is closed and empty after a switch", async () => {
    const v = await mountOnA();
    await openAdd(v);
    await v.get('[data-testid="channel-type"]').setValue("sms");
    await v.get('[data-testid="channel-name"]').setValue("alpha duty phone");
    await flushPromises();
    await v.get('[data-testid="phone-send-to-number"]').setValue(true);
    await v.get('[data-testid="phone-number-input"]').setValue("+15550101");
    const form = v.getComponent({ name: "PhoneChannelForm" });
    const formVm = form.vm as unknown as Obj;
    expect(formVm.typed).toBe("+15550101");

    await switchTo("pB");
    expect(v.find('[data-testid="phone-channel-form"]').exists(), "the form is closed").toBe(false);
    expect(v.find('[data-testid="channel-form"]').exists()).toBe(false);
    expect(formVm.typed, "the typed number is blanked").toBe("");
    await openAdd(v);
    expect((v.get('[data-testid="channel-name"]').element as HTMLInputElement).value).toBe("");
    const input = v.find('[data-testid="phone-number-input"]');
    if (input.exists()) expect((input.element as HTMLInputElement).value).toBe("");
  });

  it("a created number channel's verify step with a typed code is closed and empty after a switch", async () => {
    const v = await mountOnA();
    await openAdd(v);
    await v.get('[data-testid="channel-type"]').setValue("sms");
    await v.get('[data-testid="channel-name"]').setValue("alpha duty phone");
    await flushPromises();
    await v.get('[data-testid="phone-send-to-number"]').setValue(true);
    await v.get('[data-testid="phone-number-input"]').setValue("+15550101");
    await v.get('[data-testid="phone-channel-submit"]').trigger("click");
    await flushPromises();
    take("POST", CHANNELS, "pA").resolve(
      ok({ id: "nc-a-noc", project_id: "pA", type: "sms", name: "alpha duty phone", config: {}, enabled: false, recipient: "number", number_masked: "+1•••••0101", number_verified: false, disabled_reason: "number_unverified", deliverable: { route: false, reason: "disabled" } }),
    );
    await flushPromises();
    await v.get('[data-testid="phone-verify-send"]').trigger("click");
    await flushPromises();
    take("POST", "/api/v1/notification-channels/{channelID}/verify/send", "nc-a-noc").resolve({ data: undefined, error: undefined, response: { ok: true, status: 204 } });
    await flushPromises();
    await v.get('[data-testid="phone-verify-code"]').setValue("4" + "8" + "1" + "5" + "2" + "6");
    const formVm = v.getComponent({ name: "PhoneChannelForm" }).vm as unknown as Obj;
    expect(formVm.code).not.toBe("");

    await switchTo("pB");
    expect(v.find('[data-testid="phone-channel-form"]').exists(), "the steps are closed").toBe(false);
    expect(formVm.code, "the typed code is blanked").toBe("");
    expect(formVm.typed).toBe("");
    expect(vm(v).phoneVerifying).toBe(false);
    expect(vm(v).channelForm.name).toBe("");
  });
});

describe("SettingsView channels · other writes across a switch (sweep)", () => {
  // iter-0229 (D-0294): the view holds Add channel, Edit and Verify disabled while PhoneChannelForm
  // saves; a switch during that save unmounts the form, and B's actions are not left disabled by it.
  it("A's phone create in flight at the switch leaves B's Add channel and Edit enabled", async () => {
    const v = await mountOnA();
    await openAdd(v);
    await v.get('[data-testid="channel-type"]').setValue("sms");
    await v.get('[data-testid="channel-name"]').setValue("alpha duty phone");
    await flushPromises();
    await v.get('[data-testid="phone-send-to-number"]').setValue(true);
    await v.get('[data-testid="phone-number-input"]').setValue("+15550101");
    await v.get('[data-testid="phone-channel-submit"]').trigger("click");
    await flushPromises();
    const create = take("POST", CHANNELS, "pA");
    const addChannel = () => v.findAll("button").find((b) => norm(b.text()) === "Add channel")!.element as HTMLButtonElement;
    expect(addChannel().disabled, "Add channel while A's phone create is in flight").toBe(true);

    await switchTo("pB");
    take("GET", TELEPHONY, "pB").resolve(ok(eff(true, true)));
    take("GET", CHANNELS, "pB").resolve(ok([B_SLACK]));
    await flushPromises();
    expect(addChannel().disabled, "B's Add channel").toBe(false);
    const edit = v.findAll('[data-testid="channel-row"]')[0].findAll("button").find((b) => norm(b.text()) === "Edit")!;
    expect((edit.element as HTMLButtonElement).disabled, "B's row Edit").toBe(false);

    create.resolve(fail(400, { error: "alpha refused" }));
    await flushPromises();
    expect(addChannel().disabled, "B's Add channel after A's answer").toBe(false);
    expect(v.text()).not.toContain("alpha refused");
  });

  it("A's text channel created after the switch is not added to B's list", async () => {
    const v = await mountOnA();
    await openAdd(v);
    await v.get('[data-testid="channel-type"]').setValue("webhook");
    await v.get('[data-testid="channel-name"]').setValue("alpha-hook");
    await v.findAll("button").find((b) => norm(b.text()) === "Create")!.trigger("click");
    await flushPromises();
    const create = take("POST", CHANNELS, "pA");
    await switchTo("pB");
    take("GET", CHANNELS, "pB").resolve(ok([B_SLACK]));
    await flushPromises();
    create.resolve(ok({ id: "nc-a-hook", project_id: "pA", type: "webhook", name: "alpha-hook", config: {}, enabled: true }));
    await flushPromises();
    expect(rowNames(v)).toEqual(["beta-slack"]);
  });

  it("A's switch refused after the switch is not B's error and does not re-read (and reset) B's list", async () => {
    const v = await mountOnA();
    const row = v.findAll('[data-testid="channel-row"]').find((r) => r.attributes("data-name") === "alpha-slack")!;
    await row.get('[aria-label="Disable channel"]').trigger("click");
    await flushPromises();
    const patch = take("PATCH", CHANNEL, "nc-a-slack");
    await switchTo("pB");
    take("GET", CHANNELS, "pB").resolve(ok([B_SLACK]));
    await flushPromises();
    patch.resolve(fail(409, { error: "alpha's channel could not be switched" }));
    await flushPromises();
    expect(v.text()).not.toContain("alpha's channel could not be switched");
    expect(rowNames(v)).toEqual(["beta-slack"]);
    // The refusal's reload belongs to A: B's list (and its row notes) is not read again for it.
    expect(pending.filter((p) => p.method === "GET" && p.path === CHANNELS)).toEqual([]);
  });
});
