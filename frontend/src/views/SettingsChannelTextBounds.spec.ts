import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// FR-044 I10 (func-alert-text-bounds.md §3 D1/D3, §8): a notification channel's name, 120 code points,
// counted as its door counts it — trimmed first, for the text types and for sms / voice alike. The
// text form shows D2's sentence under its fields and keeps Create/Save disabled; a phone channel's
// form (PhoneChannelForm) shows it and blocks its own submit, because the shared Name input has no
// error line or button for those types. An old over-long name left as loaded saves, with the hint
// under the shared Name input.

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
    user: { id: "u-ada", email: "ada@example.com", display_name: "Ada Park" },
    telephonyEnabled: true,
    telephonyCanCall: false,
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

const EMOJI = "🙂";
const SENTENCE = "Name must be at most 120 characters";
const HINT = "This name is longer than 120 characters. Shorten it to change it.";
const OLD_LONG = "legacy-" + "x".repeat(150);

const telegram = { id: "nc-tg", project_id: "p1", type: "telegram" as const, name: "oncall-tg", config: { bot_token: "", chat_id: "42" }, enabled: true };
const smsChannel = {
  id: "nc-sms",
  project_id: "p1",
  type: "sms" as const,
  name: "SMS — Ada",
  config: {},
  enabled: true,
  recipient: "user" as const,
  recipient_user_id: "u-ada",
  recipient_display_name: "Ada Park",
  deliverable: { route: true },
};
const recipients = [{ user_id: "u-ada", display_name: "Ada Park", email: "ada@example.com", phone_verified: true }];

async function mountChannels(list: Record<string, unknown>[]) {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  apiMock.GET.mockImplementation(async (path: string) =>
    path === "/api/v1/projects/{projectID}/phone-recipients" ? { data: recipients, response: { ok: true, status: 200 } } : { data: list },
  );
  apiMock.POST.mockImplementation(async (_p: string, init: { body: Record<string, unknown> }) => ({
    data: { id: "nc-new", project_id: "p1", config: {}, enabled: true, recipient: "user", ...init.body },
    response: { ok: true, status: 201 },
  }));
  apiMock.PATCH.mockImplementation(async (_p: string, init: { body: Record<string, unknown> }) => ({
    data: { ...list[0], ...init.body },
    response: { ok: true, status: 200 },
  }));
  const w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}

const nameInput = (w: VueWrapper) => w.get('[data-testid="channel-name"]');
const textError = (w: VueWrapper) => w.find('[data-testid="channel-name-bound-error"]');
const hint = (w: VueWrapper) => w.find('[data-testid="channel-name-bound-hint"]');
const phoneError = (w: VueWrapper) => w.find('[data-testid="phone-channel-name-bound-error"]');
const button = (w: VueWrapper, label: string) => w.findAll("button").find((b) => b.text() === label)!;

async function openAdd(w: VueWrapper, type = "webhook") {
  await button(w, "Add channel").trigger("click");
  await w.get('[data-testid="channel-type"]').setValue(type);
  await flushPromises();
}
async function openEdit(w: VueWrapper) {
  await button(w, "Edit").trigger("click");
  await flushPromises();
}

describe("channel name bound — a text channel", () => {
  beforeEach(() => vi.clearAllMocks());

  it("counts code points of the trimmed value: an emoji name of 120 with spaces at its ends is created", async () => {
    const w = await mountChannels([telegram]);
    await openAdd(w);
    await w.get('[data-testid="channel-field-url"]').setValue("https://hooks.example/x");
    await nameInput(w).setValue(`  ${EMOJI.repeat(120)}  `);
    await flushPromises();
    expect(textError(w).exists()).toBe(false);
    await button(w, "Create").trigger("click");
    await flushPromises();
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(apiMock.POST.mock.calls[0][1].body.name).toBe(EMOJI.repeat(120));
  });

  it("blocks 121 code points with the sentence where the form shows its errors, and does not submit", async () => {
    const w = await mountChannels([telegram]);
    await openAdd(w);
    await nameInput(w).setValue(EMOJI.repeat(121));
    await flushPromises();
    expect(textError(w).text()).toBe(SENTENCE);
    expect(button(w, "Create").attributes("disabled")).toBeDefined();
    await button(w, "Create").trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });

  it("saves an old over-long name left as loaded, with the hint under the name and no refusal", async () => {
    const w = await mountChannels([{ ...telegram, name: OLD_LONG }]);
    await openEdit(w);
    expect(hint(w).text()).toBe(HINT);
    expect(textError(w).exists()).toBe(false);
    await nameInput(w).setValue(OLD_LONG + "!");
    await flushPromises();
    expect(textError(w).text()).toBe(SENTENCE);
    await nameInput(w).setValue(` ${OLD_LONG}   `);
    await flushPromises();
    expect(textError(w).exists(), "typed over and typed back is not a change").toBe(false);
    expect(hint(w).text()).toBe(HINT);
    await button(w, "Save").trigger("click");
    await flushPromises();
    expect(apiMock.PATCH).toHaveBeenCalledTimes(1);
    expect(apiMock.PATCH.mock.calls[0][1].body.name).toBe(OLD_LONG);
  });

  it("blocks a changed over-long name on edit", async () => {
    const w = await mountChannels([{ ...telegram, name: OLD_LONG }]);
    await openEdit(w);
    await nameInput(w).setValue(OLD_LONG.replace("legacy", "LEGACY"));
    await flushPromises();
    expect(textError(w).text()).toBe(SENTENCE);
    expect(hint(w).exists()).toBe(false);
    expect(button(w, "Save").attributes("disabled")).toBeDefined();
    await button(w, "Save").trigger("click");
    await flushPromises();
    expect(apiMock.PATCH).not.toHaveBeenCalled();
  });
});

describe("channel name bound — a phone channel (PhoneChannelForm)", () => {
  beforeEach(() => vi.clearAllMocks());

  it("an emoji name of 120 creates the phone channel", async () => {
    const w = await mountChannels([telegram]);
    await openAdd(w, "sms");
    await nameInput(w).setValue(EMOJI.repeat(120));
    await flushPromises();
    expect(phoneError(w).exists()).toBe(false);
    await w.get('[data-testid="phone-channel-submit"]').trigger("click");
    await flushPromises();
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(apiMock.POST.mock.calls[0][1].body.name).toBe(EMOJI.repeat(120));
  });

  it("121 code points: the phone form shows the sentence and blocks its own submit", async () => {
    const w = await mountChannels([telegram]);
    await openAdd(w, "sms");
    await nameInput(w).setValue(EMOJI.repeat(121));
    await flushPromises();
    expect(phoneError(w).text()).toBe(SENTENCE);
    expect(textError(w).exists(), "the sentence is the phone form's, said once").toBe(false);
    expect(w.get('[data-testid="phone-channel-submit"]').attributes("disabled")).toBeDefined();
    await w.get('[data-testid="phone-channel-submit"]').trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });

  it("saves an old over-long name left as loaded, with the hint under the shared name; a changed one is blocked", async () => {
    const w = await mountChannels([{ ...smsChannel, name: OLD_LONG }]);
    await openEdit(w);
    expect(w.find('[data-testid="phone-channel-form"]').exists()).toBe(true);
    expect(hint(w).text()).toBe(HINT);
    expect(phoneError(w).exists()).toBe(false);

    await nameInput(w).setValue(OLD_LONG + "x");
    await flushPromises();
    expect(phoneError(w).text()).toBe(SENTENCE);
    expect(w.get('[data-testid="phone-channel-submit"]').attributes("disabled")).toBeDefined();

    await nameInput(w).setValue(`${OLD_LONG} `);
    await flushPromises();
    expect(phoneError(w).exists()).toBe(false);
    await w.get('[data-testid="phone-channel-submit"]').trigger("click");
    await flushPromises();
    expect(apiMock.PATCH).toHaveBeenCalledTimes(1);
    expect(apiMock.PATCH.mock.calls[0][1].body.name).toBe(OLD_LONG);
  });
});
