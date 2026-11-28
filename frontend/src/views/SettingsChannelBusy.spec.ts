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
// The iter-0229 tests turn phone alerts on, for the SMS and Voice call types.
const sessionFlags = vi.hoisted(() => ({ projectAdmin: false, telephonyEnabled: false }));
vi.mock("@/stores/session", () => ({
  useSession: () => ({
    canProjectWrite: () => true,
    isOrgAdmin: () => true,
    canProjectAdmin: () => sessionFlags.projectAdmin,
    isGlobalAdmin: false,
    totpEnabled: false,
    user: { id: "u-admin", email: "admin@cerbix.local", display_name: "Admin" },
    get telephonyEnabled() {
      return sessionFlags.telephonyEnabled;
    },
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

beforeEach(() => {
  sessionFlags.telephonyEnabled = false;
});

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

// iter-0229 (D-0294), defect A. The Type select was disabled only on an edit, and the Name and config
// fields never: during a NEW channel's create the type could be switched and the fields typed over,
// so the answer of the request sent closed or wrote into a form that no longer showed it. A refusal
// stayed on the form after the type was switched, above the fields of a type it was never about. And
// a phone channel's save (PhoneChannelForm) was not seen by the view at all: Add channel, Edit, Verify,
// Type, Name and the phone form's own Cancel stayed live while it was in flight.
const field = (w: VueWrapper, testid: string) => w.get(`[data-testid="${testid}"]`).element as HTMLInputElement | HTMLSelectElement;
const formText = (w: VueWrapper) => w.get('[data-testid="channel-form"]').text();

describe("the text channel form's Type and fields while it is saving (iter-0229 A)", () => {
  beforeEach(() => {
    answer = () => {};
    sessionFlags.projectAdmin = false;
  });

  /** Opens a new webhook channel and sends its create, which stays in flight. */
  async function createWebhook(w: VueWrapper) {
    await buttons(w, "Add channel")[0].trigger("click");
    await w.get('[data-testid="channel-type"]').setValue("webhook");
    await w.get('[data-testid="channel-name"]').setValue("new-hook");
    await w.get('[data-testid="channel-field-url"]').setValue("https://hooks.example/new");
    await buttons(w, "Create")[0].trigger("click");
    await flushPromises();
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(buttons(w, "Creating…").length, "the create is in flight").toBe(1);
  }

  it("a create in flight disables Type, Name and the type's fields, and its answer enables them again", async () => {
    const w = await mountChannels();
    await createWebhook(w);
    expect(field(w, "channel-type").disabled, "Type while creating").toBe(true);
    expect(field(w, "channel-name").disabled, "Name while creating").toBe(true);
    expect(field(w, "channel-field-url").disabled, "URL while creating").toBe(true);

    answer({ error: { error: "refused" } });
    await flushPromises();
    expect(field(w, "channel-type").disabled, "Type after the answer").toBe(false);
    expect(field(w, "channel-name").disabled, "Name after the answer").toBe(false);
    expect(field(w, "channel-field-url").disabled, "URL after the answer").toBe(false);
  });

  it("an edit in flight disables Name and the type's fields", async () => {
    const w = await mountChannels();
    await rowEdits(w)[0].trigger("click");
    await buttons(w, "Save")[0].trigger("click");
    await flushPromises();
    expect(buttons(w, "Saving…").length, "the save is in flight").toBe(1);
    expect(field(w, "channel-name").disabled, "Name while saving").toBe(true);
    expect(field(w, "channel-field-bot_token").disabled, "Bot token while saving").toBe(true);
    expect(field(w, "channel-field-chat_id").disabled, "Chat ID while saving").toBe(true);

    answer({ error: { error: "refused" } });
    await flushPromises();
    expect(field(w, "channel-name").disabled, "Name after the answer").toBe(false);
    expect(field(w, "channel-field-chat_id").disabled, "Chat ID after the answer").toBe(false);
  });

  it("the type cannot be switched during a create, so its refusal lands on the form it was sent from", async () => {
    const w = await mountChannels();
    await createWebhook(w);
    await w.get('[data-testid="channel-type"]').setValue("telegram");
    await flushPromises();
    answer({ error: { error: "refused" } });
    await flushPromises();
    expect(field(w, "channel-type").value, "the type stays the one being created").toBe("webhook");
    expect(w.find('[data-testid="channel-field-bot_token"]').exists(), "no Telegram field under the webhook's refusal").toBe(false);
    expect(formText(w), "the refusal is shown on the webhook form").toContain("refused");
  });

  it("a refusal is not shown above the fields of the type switched to after it", async () => {
    const w = await mountChannels();
    await createWebhook(w);
    answer({ error: { error: "refused" } });
    await flushPromises();
    expect(formText(w), "the refusal is shown on the webhook form").toContain("refused");

    await w.get('[data-testid="channel-type"]').setValue("telegram");
    await flushPromises();
    expect(w.find('[data-testid="channel-field-bot_token"]').exists(), "the Telegram fields are drawn").toBe(true);
    expect(formText(w), "the webhook's refusal above the Telegram fields").not.toContain("refused");
  });
});

describe("a phone channel's save reaches the view (iter-0229 A)", () => {
  beforeEach(() => {
    answer = () => {};
    sessionFlags.projectAdmin = true;
    sessionFlags.telephonyEnabled = true;
  });

  const list = () => [telegram, webhook, noc];
  const phoneSubmit = (w: VueWrapper) => w.get('[data-testid="phone-channel-submit"]');
  const phoneCancel = (w: VueWrapper) => w.get('[data-testid="phone-channel-cancel"]');
  const verify = (w: VueWrapper) => w.get('[data-testid="channel-verify"]');
  const allRowEdits = (w: VueWrapper) =>
    w.findAll('[data-testid="channel-row"]').map((r) => r.findAll("button").find((b) => b.text() === "Edit")!).filter(Boolean);

  /** Opens a new SMS channel to a fixed number and sends its create, which stays in flight. */
  async function createSms(w: VueWrapper) {
    await buttons(w, "Add channel")[0].trigger("click");
    await w.get('[data-testid="channel-type"]').setValue("sms");
    await w.get('[data-testid="channel-name"]').setValue("Night desk");
    await w.get('[data-testid="phone-send-to-number"]').setValue(true);
    await w.get('[data-testid="phone-number-input"]').setValue("+447700900123");
    await phoneSubmit(w).trigger("click");
    await flushPromises();
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(phoneSubmit(w).text(), "the create is in flight").toBe("Creating…");
  }
  /** Opens the number channel's edit and sends its save, which stays in flight. */
  async function saveNoc(w: VueWrapper) {
    const edit = w.findAll('[data-testid="channel-row"]').find((r) => r.text().includes("NOC duty phone"))!.findAll("button").find((b) => b.text() === "Edit");
    expect(edit, "the number row offers Edit").toBeTruthy();
    await edit!.trigger("click");
    await w.get('[data-testid="channel-name"]').setValue("NOC desk");
    await phoneSubmit(w).trigger("click");
    await flushPromises();
    expect(apiMock.PATCH).toHaveBeenCalledTimes(1);
    expect(phoneSubmit(w).text(), "the save is in flight").toBe("Saving…");
  }

  it("a phone create in flight disables Add channel, every row's Edit, Verify, Type, Name and its Cancel; its answer enables them", async () => {
    const w = await mountChannels(list());
    await createSms(w);
    expect(isDisabled(buttons(w, "Add channel")[0]), "Add channel while the phone form creates").toBe(true);
    for (const e of allRowEdits(w)) expect(isDisabled(e), "a row's Edit while the phone form creates").toBe(true);
    expect(isDisabled(verify(w)), "Verify while the phone form creates").toBe(true);
    expect(field(w, "channel-type").disabled, "Type while the phone form creates").toBe(true);
    expect(field(w, "channel-name").disabled, "Name while the phone form creates").toBe(true);
    expect(isDisabled(phoneCancel(w)), "the phone form's Cancel while it creates").toBe(true);

    answer({ error: { error: "refused-sms" } });
    await flushPromises();
    expect(w.get('[data-testid="phone-channel-error"]').text()).toContain("refused-sms");
    expect(isDisabled(buttons(w, "Add channel")[0]), "Add channel after the answer").toBe(false);
    for (const e of allRowEdits(w)) expect(isDisabled(e), "a row's Edit after the answer").toBe(false);
    expect(isDisabled(verify(w)), "Verify after the answer").toBe(false);
    expect(field(w, "channel-type").disabled, "Type after the answer").toBe(false);
    expect(field(w, "channel-name").disabled, "Name after the answer").toBe(false);
    expect(isDisabled(phoneCancel(w)), "the phone form's Cancel after the answer").toBe(false);
  });

  it("a phone edit in flight disables Add channel, Edit, Verify and Name; its answer closes the form and enables them", async () => {
    const w = await mountChannels(list());
    await saveNoc(w);
    expect(isDisabled(buttons(w, "Add channel")[0]), "Add channel while the phone form saves").toBe(true);
    for (const e of allRowEdits(w)) expect(isDisabled(e), "a row's Edit while the phone form saves").toBe(true);
    expect(isDisabled(verify(w)), "Verify while the phone form saves").toBe(true);
    expect(field(w, "channel-name").disabled, "Name while the phone form saves").toBe(true);

    answer({ data: { ...noc, name: "NOC desk" } });
    await flushPromises();
    expect(w.find('[data-testid="channel-form"]').exists(), "the answer closes the form").toBe(false);
    expect(isDisabled(buttons(w, "Add channel")[0]), "Add channel after the answer").toBe(false);
    for (const e of allRowEdits(w)) expect(isDisabled(e), "a row's Edit after the answer").toBe(false);
    expect(isDisabled(verify(w)), "Verify after the answer").toBe(false);
  });

  it("no click during a phone save resets, closes or re-opens the form", async () => {
    const w = await mountChannels(list());
    await saveNoc(w);
    const stillOnNoc = (what: string) => {
      expect(w.find('[data-testid="phone-channel-form"]').exists(), `${what}: the phone form stays open`).toBe(true);
      expect(field(w, "channel-name").value, `${what}: the form stays on the channel being saved`).toBe("NOC desk");
    };
    await buttons(w, "Add channel")[0].trigger("click");
    await flushPromises();
    stillOnNoc("Add channel");
    await allRowEdits(w)[0].trigger("click");
    await flushPromises();
    stillOnNoc("a text row's Edit");
    await verify(w).trigger("click");
    await flushPromises();
    stillOnNoc("Verify");
    await phoneCancel(w).trigger("click");
    await flushPromises();
    stillOnNoc("the phone form's Cancel");
  });

  it("a phone refusal is not shown above the fields of the type switched to after it", async () => {
    const w = await mountChannels(list());
    await createSms(w);
    answer({ error: { error: "refused-sms" } });
    await flushPromises();
    expect(formText(w), "the refusal is shown on the SMS form").toContain("refused-sms");

    await w.get('[data-testid="channel-type"]').setValue("voice");
    await flushPromises();
    expect(w.find('[data-testid="phone-channel-form"]').exists(), "the Voice call form is drawn").toBe(true);
    expect(formText(w), "the SMS refusal above the Voice call fields").not.toContain("refused-sms");

    await w.get('[data-testid="channel-type"]').setValue("webhook");
    await flushPromises();
    await w.get('[data-testid="channel-type"]').setValue("sms");
    await flushPromises();
    expect(formText(w), "the SMS refusal after leaving the type").not.toContain("refused-sms");
  });

  it("a text refusal is not shown again after a phone type was picked in between", async () => {
    const w = await mountChannels(list());
    await buttons(w, "Add channel")[0].trigger("click");
    await w.get('[data-testid="channel-type"]').setValue("webhook");
    await w.get('[data-testid="channel-name"]').setValue("new-hook");
    await w.get('[data-testid="channel-field-url"]').setValue("https://hooks.example/new");
    await buttons(w, "Create")[0].trigger("click");
    await flushPromises();
    answer({ error: { error: "refused" } });
    await flushPromises();
    expect(formText(w)).toContain("refused");
    await w.get('[data-testid="channel-type"]').setValue("sms");
    await flushPromises();
    await w.get('[data-testid="channel-type"]').setValue("slack");
    await flushPromises();
    expect(formText(w), "the webhook's refusal above the Slack fields").not.toContain("refused");
  });
});
