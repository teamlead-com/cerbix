import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// The notification channel form while its save is in flight. The answer of a create or an edit
// closes the form and clears it (`showChannelAdd = false; resetChannelForm()`), so nothing that
// re-opens or closes the form may be offered until that answer has come: a Cancel followed by an
// Edit on another row would be closed — or, for a refusal, given the first channel's error — by the
// answer of the first save. Cancel and every row's Edit are disabled while the form is saving, and
// enabled again when the answer has come. So are "Add channel" above the list and a phone row's
// Verify (iter-0227 L): the first re-opens or closes the form, the second re-opens it on that phone
// channel's verification steps, and the answer of the save in flight then closed or cleared either.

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
// Verify is offered to a project admin only (`canVerify`); the L tests turn it on.
const sessionFlags = vi.hoisted(() => ({ projectAdmin: false }));
vi.mock("@/stores/session", () => ({
  useSession: () => ({
    canProjectWrite: () => true,
    isOrgAdmin: () => true,
    canProjectAdmin: () => sessionFlags.projectAdmin,
    isGlobalAdmin: false,
    totpEnabled: false,
    user: { id: "u-admin", email: "admin@cerbix.local", display_name: "Admin" },
    telephonyEnabled: false,
    fetchMe: vi.fn(async () => true),
  }),
}));
vi.mock("@/stores/workspace", () => ({
  useWorkspace: () => ({
    init: () => Promise.resolve(),
    orgId: "o1",
    projectId: "p1",
    orgName: "Acme",
    projectName: "API",
    projects: [{ id: "p1", name: "API", slug: "api" }],
  }),
}));
vi.mock("@/stores/branding", () => ({ useBranding: () => ({ load: () => Promise.resolve() }) }));

const telegram = { id: "nc-tg", project_id: "p1", type: "telegram" as const, name: "oncall-tg", config: { bot_token: "", chat_id: "42" }, enabled: true };
const webhook = { id: "nc-wh", project_id: "p1", type: "webhook" as const, name: "ops-hook", config: { url: "https://hooks.example/a" }, enabled: true };
// A number channel whose number is not confirmed: its row offers Verify to a project admin.
const noc = {
  id: "nc-noc",
  project_id: "p1",
  type: "sms" as const,
  name: "NOC duty phone",
  config: {},
  enabled: false,
  recipient: "number",
  number_masked: "+44•••••0199",
  number_verified: false,
  disabled_reason: "number_unverified",
  deliverable: { route: false, reason: "disabled" },
  only_route_for: [],
  only_route_for_total: 0,
};

let answer: (v: unknown) => void = () => {};

async function mountChannels(list: unknown[] = [telegram, webhook]): Promise<VueWrapper> {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  apiMock.GET.mockImplementation(async (path: string) =>
    path === "/api/v1/projects/{projectID}/notification-channels" ? { data: list } : { data: [], response: { ok: true, status: 200 } },
  );
  apiMock.PATCH.mockImplementation(() => new Promise((r) => (answer = r)));
  apiMock.POST.mockImplementation(() => new Promise((r) => (answer = r)));
  const w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  expect(w.text(), "the channels tab is the one that rendered").toContain(`${list.length} channel(s)`);
  return w;
}

const buttons = (w: VueWrapper, text: string) => w.findAll("button").filter((b) => b.text() === text);
const isDisabled = (b: ReturnType<VueWrapper["find"]>) => (b.element as HTMLButtonElement).disabled;
function rowEdits(w: VueWrapper) {
  const edits = w.findAll('[data-testid="channel-row"]').map((r) => r.findAll("button").find((b) => b.text() === "Edit"));
  expect(edits.length, "both rows are drawn").toBe(2);
  for (const e of edits) expect(e, "every row offers Edit").toBeTruthy();
  return edits.map((e) => e!);
}
function cancel(w: VueWrapper) {
  const c = w.get('[data-testid="channel-form"]').findAll("button").find((b) => b.text() === "Cancel");
  expect(c, "the form offers Cancel").toBeTruthy();
  return c!;
}

describe("the channel form while it is saving", () => {
  beforeEach(() => {
    answer = () => {};
    sessionFlags.projectAdmin = false;
  });

  it("an edit in flight disables Cancel and every row's Edit, and its answer enables them again", async () => {
    const w = await mountChannels();
    await rowEdits(w)[0].trigger("click");
    await w.get('[data-testid="channel-name"]').setValue("oncall-tg-2");
    await buttons(w, "Save")[0].trigger("click");
    await flushPromises();
    expect(apiMock.PATCH).toHaveBeenCalledTimes(1);
    expect(buttons(w, "Saving…").length, "the save is in flight").toBe(1);

    expect(isDisabled(cancel(w)), "Cancel while saving").toBe(true);
    for (const e of rowEdits(w)) expect(isDisabled(e), "a row's Edit while saving").toBe(true);

    answer({ data: { ...telegram, name: "oncall-tg-2" } });
    await flushPromises();
    expect(w.find('[data-testid="channel-form"]').exists(), "the answer closes the form").toBe(false);
    for (const e of rowEdits(w)) expect(isDisabled(e), "a row's Edit after the answer").toBe(false);
  });

  it("a create in flight disables Cancel and every row's Edit", async () => {
    const w = await mountChannels();
    await buttons(w, "Add channel")[0].trigger("click");
    await w.get('[data-testid="channel-type"]').setValue("webhook");
    await w.get('[data-testid="channel-name"]').setValue("new-hook");
    await w.get('[data-testid="channel-field-url"]').setValue("https://hooks.example/new");
    await buttons(w, "Create")[0].trigger("click");
    await flushPromises();
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(buttons(w, "Creating…").length, "the create is in flight").toBe(1);

    expect(isDisabled(cancel(w)), "Cancel while creating").toBe(true);
    for (const e of rowEdits(w)) expect(isDisabled(e), "a row's Edit while creating").toBe(true);

    answer({ error: { error: "refused" } });
    await flushPromises();
    expect(w.get('[data-testid="channel-form"]').text(), "the refusal stays on the form it belongs to").toContain("refused");
    expect(isDisabled(cancel(w)), "Cancel after the answer").toBe(false);
    for (const e of rowEdits(w)) expect(isDisabled(e), "a row's Edit after the answer").toBe(false);
  });

  it("a click on another row's Edit during the save does not re-open the form on it", async () => {
    const w = await mountChannels();
    await rowEdits(w)[0].trigger("click");
    await buttons(w, "Save")[0].trigger("click");
    await flushPromises();
    await rowEdits(w)[1].trigger("click");
    await flushPromises();
    expect((w.get('[data-testid="channel-name"]').element as HTMLInputElement).value, "the form stays on the channel being saved").toBe("oncall-tg");
  });
});

describe("Add channel and a phone row's Verify while the channel form is saving (iter-0227 L)", () => {
  beforeEach(() => {
    answer = () => {};
    sessionFlags.projectAdmin = true;
  });

  const addChannel = (w: VueWrapper) => {
    const b = buttons(w, "Add channel")[0];
    expect(b, "the page offers Add channel").toBeTruthy();
    return b;
  };
  const verify = (w: VueWrapper) => w.get('[data-testid="channel-verify"]');
  /** Opens the form on the Telegram channel and sends its save, which stays in flight. */
  async function saveTelegram(w: VueWrapper) {
    const edit = w.findAll('[data-testid="channel-row"]').find((r) => r.text().includes("oncall-tg"))!.findAll("button").find((b) => b.text() === "Edit");
    expect(edit, "the Telegram row offers Edit").toBeTruthy();
    await edit!.trigger("click");
    await buttons(w, "Save")[0].trigger("click");
    await flushPromises();
    expect(apiMock.PATCH).toHaveBeenCalledTimes(1);
    expect(buttons(w, "Saving…").length, "the save is in flight").toBe(1);
  }
  const nameValue = (w: VueWrapper) => {
    const n = w.find('[data-testid="channel-name"]');
    return n.exists() ? (n.element as HTMLInputElement).value : "<no Name input>";
  };

  it("a save in flight disables Add channel and Verify, and its answer enables them again", async () => {
    const w = await mountChannels([telegram, webhook, noc]);
    expect(isDisabled(addChannel(w)), "Add channel before the save").toBe(false);
    expect(isDisabled(verify(w)), "Verify before the save").toBe(false);
    await saveTelegram(w);

    expect(isDisabled(addChannel(w)), "Add channel while saving").toBe(true);
    expect(isDisabled(verify(w)), "Verify while saving").toBe(true);

    answer({ data: { ...telegram, name: "oncall-tg" } });
    await flushPromises();
    expect(w.find('[data-testid="channel-form"]').exists(), "the answer closes the form").toBe(false);
    expect(isDisabled(addChannel(w)), "Add channel after the answer").toBe(false);
    expect(isDisabled(verify(w)), "Verify after the answer").toBe(false);
  });

  it("a click on Add channel during the save neither closes the form nor re-opens it empty", async () => {
    const w = await mountChannels([telegram, webhook, noc]);
    await saveTelegram(w);
    await addChannel(w).trigger("click");
    await flushPromises();
    expect(w.find('[data-testid="channel-form"]').exists(), "the form stays open while it saves").toBe(true);
    await addChannel(w).trigger("click");
    await flushPromises();
    expect(nameValue(w), "the form stays on the channel being saved").toBe("oncall-tg");
  });

  it("a click on a phone row's Verify during the save does not re-open the form on that channel", async () => {
    const w = await mountChannels([telegram, webhook, noc]);
    await saveTelegram(w);
    await verify(w).trigger("click");
    await flushPromises();
    expect(nameValue(w), "the form stays on the channel being saved").toBe("oncall-tg");
  });
});
