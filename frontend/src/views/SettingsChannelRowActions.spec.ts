import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// iter-0229 round 2 (D-0294), defect H: Settings → Notification channels.
// - `addChannel` and `editChannel` had no `catch`: a create or a save of a text channel whose request
//   was REJECTED (fetch threw) escaped as an unhandled rejection and the form said nothing. The form's
//   own error line now says it, under the same rules as a refusal: a create's error only while the
//   type is still the one sent, and nothing at all once the project it was sent for has been left.
// - A row's Delete and its enable switch stayed live while the channel form saved (a text channel's or
//   a phone channel's): an edit's answer replaces the row, so a switch flipped meanwhile was written
//   over by the older state the edit answered with. Both are disabled while either form saves.
// - The row actions themselves: a rejected delete or text switch escaped unhandled and said nothing;
//   a text switch REFUSED by the server wrote its sentence into the list's error and then re-read the
//   list, which cleared it at once, so the refusal was never seen. Each now says it under its row,
//   as a phone row's switch and every delete already did, and a row's Delete and switch are disabled
//   while that row's own delete or switch is in flight.
// The answers are promises the test resolves or rejects by hand.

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

interface Pending {
  method: string;
  path: string;
  key: string;
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
const CHANNELS = "/api/v1/projects/{projectID}/notification-channels";
const TELEPHONY = "/api/v1/projects/{projectID}/telephony";
const RECIPIENTS = "/api/v1/projects/{projectID}/phone-recipients";
const CHANNEL = "/api/v1/notification-channels/{channelID}";

function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    if (path === RECIPIENTS) return Promise.resolve({ data: [], response: { ok: true, status: 200 } });
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.projectID ?? p.channelID ?? "", resolve, reject });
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
const eff = { own: null, effective: { enabled: true, can_call: true, inbound_state: "active", own_block: false, encryption_key_configured: true } };

const A_SLACK = { id: "nc-a-slack", project_id: "pA", type: "slack", name: "alpha-slack", config: { webhook_url: "" }, enabled: true };
const A_HOOK = { id: "nc-a-hook", project_id: "pA", type: "webhook", name: "alpha-hook", config: { url: "https://hooks.example/a" }, enabled: true };
const A_SMS = {
  id: "nc-a-sms",
  project_id: "pA",
  type: "sms",
  name: "SMS — Admin",
  config: {},
  enabled: true,
  recipient: "user",
  recipient_user_id: "u-admin",
  recipient_display_name: "Admin",
  deliverable: { route: true },
  only_route_for: [],
  only_route_for_total: 0,
};
const B_SLACK = { id: "nc-b-slack", project_id: "pB", type: "slack", name: "beta-slack", config: { webhook_url: "" }, enabled: true };

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const buttons = (w: VueWrapper, text: string) => w.findAll("button").filter((b) => norm(b.text()) === text);
const isDisabled = (b: { element: Element }) => (b.element as HTMLButtonElement).disabled;
const row = (w: VueWrapper, name: string) => w.get(`[data-testid="channel-row"][data-name="${name}"]`);
const rowDelete = (w: VueWrapper, name: string) => row(w, name).findAll("button").find((b) => norm(b.text()) === "Delete")!;
const rowSwitch = (w: VueWrapper, name: string) => row(w, name).get('[data-testid="channel-status"] button');
/** The row error line under a row, or null when there is none. */
function errorUnder(w: VueWrapper, name: string): string | null {
  const trs = w.findAll("tbody tr");
  const at = trs.findIndex((t) => t.attributes("data-name") === name);
  const next = trs[at + 1]?.find('[data-testid="channel-row-error"]');
  return next?.exists() ? norm(next.text()) : null;
}
const formText = (w: VueWrapper) => w.get('[data-testid="channel-form"]').text();

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  wsHolder.value = null;
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.POST.mockImplementation(deferredCall("POST"));
  apiMock.PATCH.mockImplementation(deferredCall("PATCH"));
  apiMock.DELETE.mockImplementation(deferredCall("DELETE"));
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
  vi.spyOn(window, "confirm").mockReturnValue(true);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  w?.unmount();
  w = null;
  vi.restoreAllMocks();
});

async function mountOnA(list: unknown[] = [A_SLACK, A_HOOK]): Promise<VueWrapper> {
  w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  take("GET", TELEPHONY, "pA").resolve(ok(eff));
  take("GET", CHANNELS, "pA").resolve(ok(list));
  await flushPromises();
  return w;
}
async function switchToB(v: VueWrapper) {
  ws().projectId = "pB";
  ws().projectName = "beta";
  await flushPromises();
  take("GET", TELEPHONY, "pB").resolve(ok(eff));
  take("GET", CHANNELS, "pB").resolve(ok([B_SLACK]));
  await flushPromises();
  expect(v.find('[data-testid="channel-row"][data-name="beta-slack"]').exists(), "B's list is drawn").toBe(true);
}
/** A new webhook channel whose create stays in flight. */
async function createWebhook(v: VueWrapper): Promise<Pending> {
  await buttons(v, "Add channel")[0].trigger("click");
  await v.get('[data-testid="channel-type"]').setValue("webhook");
  await v.get('[data-testid="channel-name"]').setValue("new-hook");
  await v.get('[data-testid="channel-field-url"]').setValue("https://hooks.example/new");
  await buttons(v, "Create")[0].trigger("click");
  await flushPromises();
  expect(buttons(v, "Creating…").length, "the create is in flight").toBe(1);
  return take("POST", CHANNELS, "pA");
}
/** The Slack channel's edit, whose save stays in flight. */
async function saveSlack(v: VueWrapper): Promise<Pending> {
  await row(v, "alpha-slack").findAll("button").find((b) => norm(b.text()) === "Edit")!.trigger("click");
  await v.get('[data-testid="channel-name"]').setValue("alpha-slack-2");
  await buttons(v, "Save")[0].trigger("click");
  await flushPromises();
  expect(buttons(v, "Saving…").length, "the save is in flight").toBe(1);
  return take("PATCH", CHANNEL, "nc-a-slack");
}

describe("a text channel's create or save whose request is rejected (iter-0229 H)", () => {
  it("a rejected create says so in the form's error line and ends Creating…", async () => {
    const v = await mountOnA();
    const create = await createWebhook(v);
    create.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(formText(v), "the form says it").toContain("Could not create the channel.");
    expect(buttons(v, "Create").length, "Creating… ends").toBe(1);
    expect(vm(v).channelBusy).toBe(false);
  });

  it("a rejected save says so in the form's error line and ends Saving…", async () => {
    const v = await mountOnA();
    const save = await saveSlack(v);
    save.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(formText(v), "the form says it").toContain("Could not save the channel.");
    expect(buttons(v, "Save").length, "Saving… ends").toBe(1);
    expect(vm(v).channelBusy).toBe(false);
  });

  it("a rejected create is not shown above the fields of another type", async () => {
    const v = await mountOnA();
    const create = await createWebhook(v);
    // Type is disabled while the create is in flight; the rule is pinned for a change made anyway.
    vm(v).channelForm.type = "telegram";
    await flushPromises();
    create.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(formText(v), "the webhook's rejection above the Telegram fields").not.toContain("Could not create the channel.");
    expect(vm(v).channelBusy).toBe(false);
  });

  it("A's create rejected after the switch to B shows nothing on B and leaves B's form usable", async () => {
    const v = await mountOnA();
    const create = await createWebhook(v);
    await switchToB(v);
    create.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(v.find('[data-testid="channel-form"]').exists(), "A's form is closed on B").toBe(false);
    await buttons(v, "Add channel")[0].trigger("click");
    await flushPromises();
    expect(formText(v), "A's rejection is not B's").not.toContain("Could not create the channel.");
    expect(isDisabled(buttons(v, "Add channel")[0]), "B's Add channel").toBe(false);
  });

  it("A's save rejected after the switch to B shows nothing on B", async () => {
    const v = await mountOnA();
    const save = await saveSlack(v);
    await switchToB(v);
    await buttons(v, "Add channel")[0].trigger("click");
    await flushPromises();
    save.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(formText(v), "A's rejection is not B's").not.toContain("Could not save the channel.");
    expect(isDisabled(rowDelete(v, "beta-slack")), "B's Delete").toBe(false);
  });
});

describe("a row's Delete and switch while the channel form saves (iter-0229 H)", () => {
  it("a text channel's save in flight disables every row's Delete and switch; its answer enables them", async () => {
    const v = await mountOnA();
    const save = await saveSlack(v);
    for (const n of ["alpha-slack", "alpha-hook"]) {
      expect(isDisabled(rowDelete(v, n)), `${n}'s Delete while saving`).toBe(true);
      expect(isDisabled(rowSwitch(v, n)), `${n}'s switch while saving`).toBe(true);
    }
    save.resolve(ok({ ...A_SLACK, name: "alpha-slack-2" }));
    await flushPromises();
    for (const n of ["alpha-slack-2", "alpha-hook"]) {
      expect(isDisabled(rowDelete(v, n)), `${n}'s Delete after the answer`).toBe(false);
      expect(isDisabled(rowSwitch(v, n)), `${n}'s switch after the answer`).toBe(false);
    }
  });

  it("a text channel's create in flight disables every row's Delete and switch", async () => {
    const v = await mountOnA();
    const create = await createWebhook(v);
    expect(isDisabled(rowDelete(v, "alpha-slack")), "Delete while creating").toBe(true);
    expect(isDisabled(rowSwitch(v, "alpha-slack")), "the switch while creating").toBe(true);
    create.resolve(fail(400, { error: "refused" }));
    await flushPromises();
    expect(isDisabled(rowDelete(v, "alpha-slack")), "Delete after the answer").toBe(false);
    expect(isDisabled(rowSwitch(v, "alpha-slack")), "the switch after the answer").toBe(false);
  });

  it("a phone channel's save in flight disables every row's Delete and switch; its answer enables them", async () => {
    const v = await mountOnA([A_SLACK, A_SMS]);
    await row(v, "SMS — Admin").findAll("button").find((b) => norm(b.text()) === "Edit")!.trigger("click");
    await flushPromises();
    await v.get('[data-testid="channel-name"]').setValue("SMS — Admin 2");
    await v.get('[data-testid="phone-channel-submit"]').trigger("click");
    await flushPromises();
    const save = take("PATCH", CHANNEL, "nc-a-sms");
    for (const n of ["alpha-slack", "SMS — Admin"]) {
      expect(isDisabled(rowDelete(v, n)), `${n}'s Delete while the phone form saves`).toBe(true);
      expect(isDisabled(rowSwitch(v, n)), `${n}'s switch while the phone form saves`).toBe(true);
    }
    save.resolve(ok({ ...A_SMS, name: "SMS — Admin 2" }));
    await flushPromises();
    for (const n of ["alpha-slack", "SMS — Admin 2"]) {
      expect(isDisabled(rowDelete(v, n)), `${n}'s Delete after the answer`).toBe(false);
      expect(isDisabled(rowSwitch(v, n)), `${n}'s switch after the answer`).toBe(false);
    }
  });

  it("a delete or a switch asked for while the form saves sends nothing", async () => {
    const v = await mountOnA();
    await saveSlack(v);
    const hook = vm(v).channels.find((c: Obj) => c.id === "nc-a-hook");
    void vm(v).deleteChannel(hook);
    void vm(v).toggleChannel(hook);
    await flushPromises();
    expect(apiMock.DELETE, "no delete").not.toHaveBeenCalled();
    expect(apiMock.PATCH, "only the save").toHaveBeenCalledTimes(1);
  });
});

describe("a row's delete and switch: a rejection, a refusal, and the row while it is in flight (iter-0229 H)", () => {
  it("a rejected delete says so under its row and keeps the row", async () => {
    const v = await mountOnA();
    await rowDelete(v, "alpha-hook").trigger("click");
    await flushPromises();
    take("DELETE", CHANNEL, "nc-a-hook").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(errorUnder(v, "alpha-hook")).toBe("Could not delete the channel.");
    expect(errorUnder(v, "alpha-slack"), "not under another row").toBeNull();
  });

  it("a rejected text switch says so under its row and keeps the switch as it was", async () => {
    const v = await mountOnA();
    await rowSwitch(v, "alpha-hook").trigger("click");
    await flushPromises();
    take("PATCH", CHANNEL, "nc-a-hook").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(errorUnder(v, "alpha-hook")).toBe("Could not update the channel.");
    expect(rowSwitch(v, "alpha-hook").attributes("aria-label"), "still enabled").toBe("Disable channel");
  });

  it("a refused text switch keeps the server's sentence under its row after the list is read again", async () => {
    const v = await mountOnA();
    await rowSwitch(v, "alpha-hook").trigger("click");
    await flushPromises();
    take("PATCH", CHANNEL, "nc-a-hook").resolve(fail(409, { error: "alpha-hook cannot be paused now" }));
    await flushPromises();
    // The refusal re-reads the list (the row's real state); the sentence outlives it.
    const reread = pending.find((p) => p.method === "GET" && p.path === CHANNELS);
    reread?.resolve(ok([A_SLACK, A_HOOK]));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(errorUnder(v, "alpha-hook")).toBe("alpha-hook cannot be paused now");
    expect(v.find('[data-testid="channel-row"][data-name="alpha-slack"]').exists(), "the list is shown").toBe(true);
  });

  it("a refused phone switch keeps the server's sentence when the list's re-read is rejected", async () => {
    const v = await mountOnA([A_SLACK, A_SMS]);
    await rowSwitch(v, "SMS — Admin").trigger("click");
    await flushPromises();
    take("PATCH", CHANNEL, "nc-a-sms").resolve(fail(409, { error: "phone alerts are off for this project", reason: "telephony_disabled" }));
    await flushPromises();
    take("GET", CHANNELS, "pA").reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(errorUnder(v, "SMS — Admin")).toBe("phone alerts are off for this project");
  });

  // iter-0230 (D-0295) E: the re-read after a row's answer is a re-read of the list on screen. Refused by
  // the server, it used to take the list's error line, which hides the whole section — rows, their
  // sentences and all; it now keeps the list and the row's sentence, as a rejected re-read does.
  it("a refused phone switch keeps the list and the server's sentence when the list's re-read is refused (iter-0230 E)", async () => {
    const v = await mountOnA([A_SLACK, A_SMS]);
    await rowSwitch(v, "SMS — Admin").trigger("click");
    await flushPromises();
    take("PATCH", CHANNEL, "nc-a-sms").resolve(fail(409, { error: "phone alerts are off for this project", reason: "telephony_disabled" }));
    await flushPromises();
    take("GET", CHANNELS, "pA").resolve(fail(500, { error: "database unavailable" }));
    await settle();
    expect(errorUnder(v, "SMS — Admin")).toBe("phone alerts are off for this project");
    expect(v.text(), "the list stays").toContain("alpha-slack");
  });

  it("a refused text switch keeps the list and its sentence when the list's re-read is refused (iter-0230 E)", async () => {
    const v = await mountOnA();
    await rowSwitch(v, "alpha-hook").trigger("click");
    await flushPromises();
    take("PATCH", CHANNEL, "nc-a-hook").resolve(fail(409, { error: "alpha-hook cannot be paused now" }));
    await flushPromises();
    take("GET", CHANNELS, "pA").resolve(fail(500, { error: "database unavailable" }));
    await settle();
    expect(errorUnder(v, "alpha-hook")).toBe("alpha-hook cannot be paused now");
    expect(v.text(), "the list stays").toContain("alpha-slack");
  });

  it("a row's own delete in flight disables its Delete and switch, and only its own", async () => {
    const v = await mountOnA();
    await rowDelete(v, "alpha-hook").trigger("click");
    await flushPromises();
    expect(isDisabled(rowDelete(v, "alpha-hook")), "its Delete while it is deleted").toBe(true);
    expect(isDisabled(rowSwitch(v, "alpha-hook")), "its switch while it is deleted").toBe(true);
    expect(isDisabled(rowDelete(v, "alpha-slack")), "another row's Delete").toBe(false);
    take("DELETE", CHANNEL, "nc-a-hook").resolve(fail(409, { error: "in use" }));
    await flushPromises();
    expect(isDisabled(rowDelete(v, "alpha-hook")), "its Delete after the answer").toBe(false);
    expect(isDisabled(rowSwitch(v, "alpha-hook")), "its switch after the answer").toBe(false);
  });

  it("a row's own switch in flight disables its switch and Delete; a second click sends nothing", async () => {
    const v = await mountOnA();
    await rowSwitch(v, "alpha-hook").trigger("click");
    await flushPromises();
    expect(isDisabled(rowSwitch(v, "alpha-hook")), "its switch while it is switched").toBe(true);
    expect(isDisabled(rowDelete(v, "alpha-hook")), "its Delete while it is switched").toBe(true);
    void vm(v).toggleChannel(vm(v).channels.find((c: Obj) => c.id === "nc-a-hook"));
    await flushPromises();
    expect(apiMock.PATCH, "one switch request").toHaveBeenCalledTimes(1);
    take("PATCH", CHANNEL, "nc-a-hook").resolve(ok({ ...A_HOOK, enabled: false }));
    await flushPromises();
    expect(isDisabled(rowSwitch(v, "alpha-hook")), "its switch after the answer").toBe(false);
    expect(rowSwitch(v, "alpha-hook").attributes("aria-label")).toBe("Enable channel");
  });
});

describe("a row's delete or switch rejected after the switch to another project (iter-0229 H)", () => {
  it("A's delete rejected after the switch to B leaves nothing on B", async () => {
    const v = await mountOnA();
    await rowDelete(v, "alpha-hook").trigger("click");
    await flushPromises();
    const del = take("DELETE", CHANNEL, "nc-a-hook");
    await switchToB(v);
    del.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(vm(v).rowErrors).toEqual({});
    expect(isDisabled(rowDelete(v, "beta-slack")), "B's Delete").toBe(false);
  });

  it("A's text switch rejected after the switch to B leaves nothing on B", async () => {
    const v = await mountOnA();
    await rowSwitch(v, "alpha-hook").trigger("click");
    await flushPromises();
    const patch = take("PATCH", CHANNEL, "nc-a-hook");
    await switchToB(v);
    patch.reject(new TypeError("Failed to fetch"));
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(vm(v).rowErrors).toEqual({});
    expect(isDisabled(rowSwitch(v, "beta-slack")), "B's switch").toBe(false);
  });
});
