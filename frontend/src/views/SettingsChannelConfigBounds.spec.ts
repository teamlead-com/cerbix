import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// FR-047 I10 (func-channel-config-bounds.md §3 D1–D3, §4.2): the text channel form judges each config
// field before sending, on the value it sends — trimmed, as today — and refuses with the server's
// sentence, the field named as §4.2's table names it, where it shows its errors, with Create/Save
// disabled. In the edit form a non-secret field whose text is still exactly the loaded value is sent as
// loaded (untrimmed) and not judged; when it breaks its rule the hint is under it. Once edited it is
// judged. The assertions on what is sent are on the request body that leaves the page.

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
    telephonyEnabled: false,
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

const EMOJI = "🙂"; // one code point, two UTF-16 units, four bytes
const PORT_SENTENCE = "SMTP port must be a number from 1 to 65535";
const COUNT_SENTENCE = "To must name at most 50 addresses";
const addresses = (n: number) => Array.from({ length: n }, (_, i) => `a${i}@x.example`).join(", ");

type TextType = "webhook" | "slack" | "telegram" | "email";
type Body = { name: string; config: Record<string, string> };

async function mountChannels(list: Record<string, unknown>[] = []) {
  for (const fn of Object.values(apiMock)) fn.mockReset();
  apiMock.GET.mockImplementation(async () => ({ data: list }));
  apiMock.POST.mockImplementation(async (_p: string, init: { body: Record<string, unknown> }) => ({
    data: { id: `nc-${apiMock.POST.mock.calls.length}`, project_id: "p1", enabled: true, ...init.body },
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

const button = (w: VueWrapper, label: string) => w.findAll("button").find((b) => b.text() === label)!;
const field = (w: VueWrapper, key: string) => w.get(`[data-testid="channel-field-${key}"]`);
const fieldError = (w: VueWrapper, key: string) => w.find(`[data-testid="channel-field-${key}-bound-error"]`);
const fieldHint = (w: VueWrapper, key: string) => w.find(`[data-testid="channel-field-${key}-bound-hint"]`);
const posted = (): Body[] => apiMock.POST.mock.calls.map((c) => c[1].body as Body);
const patched = (): Body[] => apiMock.PATCH.mock.calls.map((c) => c[1].body as Body);

async function openAdd(w: VueWrapper, type: TextType) {
  await button(w, "Add channel").trigger("click");
  await w.get('[data-testid="channel-type"]').setValue(type);
  await w.get('[data-testid="channel-name"]').setValue("e2e-bounds");
  await flushPromises();
}
async function type(w: VueWrapper, key: string, value: string) {
  await field(w, key).setValue(value);
  await flushPromises();
}
async function create(w: VueWrapper) {
  await button(w, "Create").trigger("click");
  await flushPromises();
}
async function save(w: VueWrapper) {
  await button(w, "Save").trigger("click");
  await flushPromises();
}

/** The field's refusal is the sentence, Create is disabled, and a click sends nothing. */
async function expectRefusedOnCreate(w: VueWrapper, key: string, sentence: string) {
  expect(fieldError(w, key).exists(), `${key}: a refusal is shown`).toBe(true);
  expect(fieldError(w, key).text()).toBe(sentence);
  expect(button(w, "Create").attributes("disabled"), `${key}: Create is disabled`).toBeDefined();
  const before = apiMock.POST.mock.calls.length;
  await create(w);
  expect(apiMock.POST.mock.calls.length, `${key}: nothing is sent`).toBe(before);
}

describe("channel config bounds — a value one over its length is refused, one at it is sent", () => {
  beforeEach(() => vi.clearAllMocks());

  const rows: [type: TextType, key: string, max: number, name: string, value: (n: number) => string][] = [
    ["webhook", "url", 2000, "URL", (n) => `https://${EMOJI.repeat(n - 8)}`],
    ["slack", "url", 2000, "Slack webhook URL", (n) => `https://${EMOJI.repeat(n - 8)}`],
    ["telegram", "bot_token", 200, "Bot token", (n) => EMOJI.repeat(n)],
    ["telegram", "chat_id", 100, "Chat ID", (n) => EMOJI.repeat(n)],
    ["email", "to", 15000, "To", (n) => EMOJI.repeat(n)],
    ["email", "from", 320, "From", (n) => EMOJI.repeat(n)],
    ["email", "smtp_host", 253, "SMTP host", (n) => EMOJI.repeat(n)],
    ["email", "smtp_username", 255, "SMTP username", (n) => EMOJI.repeat(n)],
    ["email", "smtp_password", 1024, "SMTP password", (n) => EMOJI.repeat(n)],
  ];
  for (const [t, key, max, name, value] of rows) {
    it(`${t} ${key}: ${max + 1} characters are refused naming "${name}", ${max} are sent`, async () => {
      const w = await mountChannels();
      await openAdd(w, t);
      await type(w, key, value(max + 1));
      await expectRefusedOnCreate(w, key, `${name} must be at most ${max} characters`);
      await type(w, key, `  ${value(max)}\t`);
      expect(fieldError(w, key).exists(), `${key}: the trimmed value is at the limit`).toBe(false);
      await create(w);
      expect(posted()).toHaveLength(1);
      expect(posted()[0].config[key]).toBe(value(max));
    });
  }

  it("an edited field of a stored channel is judged on its new value: a secret, and a loaded non-secret", async () => {
    const tg = { id: "nc-tg", project_id: "p1", type: "telegram", name: "oncall-tg", config: { bot_token: "", chat_id: "42" }, enabled: true };
    const w = await mountChannels([tg]);
    await button(w, "Edit").trigger("click");
    await flushPromises();
    await type(w, "chat_id", EMOJI.repeat(101));
    await type(w, "bot_token", EMOJI.repeat(201));
    expect(fieldError(w, "chat_id").text()).toBe("Chat ID must be at most 100 characters");
    expect(fieldError(w, "bot_token").text()).toBe("Bot token must be at most 200 characters");
    expect(button(w, "Save").attributes("disabled")).toBeDefined();
    await save(w);
    expect(apiMock.PATCH).not.toHaveBeenCalled();
    await type(w, "chat_id", EMOJI.repeat(100));
    await type(w, "bot_token", EMOJI.repeat(200));
    await save(w);
    expect(patched()).toEqual([{ name: "oncall-tg", config: { chat_id: EMOJI.repeat(100), bot_token: EMOJI.repeat(200) } }]);
  });
});

describe("channel config bounds — smtp_port", () => {
  beforeEach(() => vi.clearAllMocks());

  it("refuses every port of I2 that survives the trim, with the server's sentence naming SMTP port", async () => {
    const w = await mountChannels();
    await openAdd(w, "email");
    const refused = ["0", "65536", "99999", "abc", "+587", "5.0", "0465", "0587", "٥٨٧", "9".repeat(100000), `${"0".repeat(99999)}1`];
    for (const v of refused) {
      await type(w, "smtp_port", v);
      await expectRefusedOnCreate(w, "smtp_port", PORT_SENTENCE);
    }
  });

  it("sends 1, 587, 65535 and a port typed with spaces around it trimmed; an empty port is left out", async () => {
    const w = await mountChannels();
    const cases: [typed: string, sent: string | undefined][] = [
      ["1", "1"],
      ["587", "587"],
      ["65535", "65535"],
      [" 587", "587"],
      ["587 ", "587"],
      ["", undefined],
    ];
    for (const [typed] of cases) {
      await openAdd(w, "email");
      await type(w, "smtp_port", typed);
      expect(fieldError(w, "smtp_port").exists(), JSON.stringify(typed)).toBe(false);
      await create(w);
    }
    expect(posted().map((b) => b.config.smtp_port)).toEqual(cases.map(([, sent]) => sent));
  });

  it("an edit sends an emptied port as empty, which the rule admits", async () => {
    const mail = { id: "nc-mail", project_id: "p1", type: "email", name: "ops-mail", config: { to: "a@x.example", from: "c@x.example", smtp_host: "mail", smtp_port: "587", smtp_password: "" }, enabled: true };
    const w = await mountChannels([mail]);
    await button(w, "Edit").trigger("click");
    await flushPromises();
    await type(w, "smtp_port", "");
    expect(fieldError(w, "smtp_port").exists()).toBe(false);
    await save(w);
    expect(patched()[0].config.smtp_port).toBe("");
  });
});

describe("channel config bounds — to", () => {
  beforeEach(() => vi.clearAllMocks());

  it("sends 50 addresses and refuses 51 with the count sentence", async () => {
    const w = await mountChannels();
    await openAdd(w, "email");
    await type(w, "to", addresses(51));
    await expectRefusedOnCreate(w, "to", COUNT_SENTENCE);
    await type(w, "to", addresses(50));
    expect(fieldError(w, "to").exists()).toBe(false);
    await create(w);
    expect(posted()[0].config.to).toBe(addresses(50));
  });

  it("does not count empty elements — trimmed with the server's spaces, U+0085 among them", async () => {
    const w = await mountChannels();
    await openAdd(w, "email");
    const value = `${addresses(50)}, , ,\u0085,,`;
    await type(w, "to", value);
    expect(fieldError(w, "to").exists()).toBe(false);
    await create(w);
    expect(posted()[0].config.to).toBe(value);
  });

  it("refuses over 15,000 characters with the length sentence, before the count", async () => {
    const w = await mountChannels();
    await openAdd(w, "email");
    const long = addresses(2000);
    expect([...long].length).toBeGreaterThan(15000);
    await type(w, "to", long);
    await expectRefusedOnCreate(w, "to", "To must be at most 15000 characters");
  });
});

describe("channel config bounds — an untouched loaded value is sent as loaded", () => {
  beforeEach(() => vi.clearAllMocks());

  // Every non-secret email key stored with a space at its end, each breaking its rule.
  const oldMail = {
    id: "nc-mail",
    project_id: "p1",
    type: "email",
    name: "ops-mail",
    config: {
      to: `${addresses(51)} `,
      from: `${"f".repeat(321)} `,
      smtp_host: `${"h".repeat(254)} `,
      smtp_port: "abc ",
      smtp_username: `${"u".repeat(256)} `,
      smtp_password: "",
    },
    enabled: true,
  };
  const hints: Record<string, string> = {
    to: "This recipient list names more than 50 addresses. Shorten it to change it.",
    from: "This sender address is longer than 320 characters. Shorten it to change it.",
    smtp_host: "This SMTP host is longer than 253 characters. Shorten it to change it.",
    smtp_port: "This SMTP port is not a number from 1 to 65535. Correct it to change it.",
    smtp_username: "This SMTP username is longer than 255 characters. Shorten it to change it.",
  };

  async function openOld(channel: Record<string, unknown>) {
    const w = await mountChannels([channel]);
    await button(w, "Edit").trigger("click");
    await flushPromises();
    return w;
  }

  it("byte for byte, whatever rule it breaks, with §4.2's hint under each field and no refusal", async () => {
    const w = await openOld(oldMail);
    for (const [key, hint] of Object.entries(hints)) {
      expect(fieldHint(w, key).text(), key).toBe(hint);
      expect(fieldError(w, key).exists(), key).toBe(false);
    }
    expect(fieldHint(w, "smtp_password").exists(), "a secret has no hint").toBe(false);
    expect(button(w, "Save").attributes("disabled")).toBeUndefined();
    await save(w);
    const { smtp_password: _secret, ...sent } = oldMail.config;
    void _secret;
    expect(patched()).toEqual([{ name: "ops-mail", config: sent }]);
  });

  it("an over-long recipient list gets the length hint, which comes before the count", async () => {
    const long = `${addresses(2000)} `;
    const w = await openOld({ ...oldMail, config: { ...oldMail.config, to: long } });
    expect(fieldHint(w, "to").text()).toBe("This recipient list is longer than 15000 characters. Shorten it to change it.");
    await save(w);
    expect(patched()[0].config.to).toBe(long);
  });

  it("an old chat ID over its length is sent as loaded with its hint", async () => {
    const chat = `${"c".repeat(101)} `;
    const w = await openOld({ id: "nc-tg", project_id: "p1", type: "telegram", name: "oncall-tg", config: { bot_token: "", chat_id: chat }, enabled: true });
    expect(fieldHint(w, "chat_id").text()).toBe("This chat ID is longer than 100 characters. Shorten it to change it.");
    await save(w);
    expect(patched()).toEqual([{ name: "oncall-tg", config: { chat_id: chat } }]);
  });

  it("a loaded value within its rule but with a space at its end is sent with that space, and no hint", async () => {
    const ok = { ...oldMail, config: { to: "a@x.example ", from: "c@x.example ", smtp_host: "mail ", smtp_port: "587", smtp_username: "", smtp_password: "" } };
    const w = await openOld(ok);
    for (const key of Object.keys(hints)) expect(fieldHint(w, key).exists(), key).toBe(false);
    await save(w);
    expect(patched()[0].config).toEqual({ to: "a@x.example ", from: "c@x.example ", smtp_host: "mail ", smtp_port: "587", smtp_username: "" });
  });

  it("once edited it is judged on the trimmed value: refused while it breaks the rule, sent trimmed once within it", async () => {
    const w = await openOld(oldMail);
    // The text without its trailing space differs from the loaded value: it is judged, and still breaks.
    await type(w, "smtp_port", "abc");
    await type(w, "to", addresses(51));
    await type(w, "from", "f".repeat(321));
    expect(fieldError(w, "smtp_port").text()).toBe(PORT_SENTENCE);
    expect(fieldError(w, "to").text()).toBe(COUNT_SENTENCE);
    expect(fieldError(w, "from").text()).toBe("From must be at most 320 characters");
    expect(fieldHint(w, "smtp_port").exists()).toBe(false);
    expect(fieldHint(w, "smtp_host").text(), "an untouched field keeps its hint").toBe(hints.smtp_host);
    expect(button(w, "Save").attributes("disabled")).toBeDefined();
    await save(w);
    expect(apiMock.PATCH).not.toHaveBeenCalled();

    await type(w, "smtp_port", " 2525 ");
    await type(w, "to", ` ${addresses(50)} `);
    await type(w, "from", " c@x.example ");
    for (const key of ["smtp_port", "to", "from"]) expect(fieldError(w, key).exists(), key).toBe(false);
    await save(w);
    expect(patched()[0].config).toEqual({
      to: addresses(50),
      from: "c@x.example",
      smtp_host: oldMail.config.smtp_host,
      smtp_port: "2525",
      smtp_username: oldMail.config.smtp_username,
    });
  });

  it("typed over and typed back to exactly the loaded text is untouched again", async () => {
    const w = await openOld(oldMail);
    await type(w, "smtp_port", "abc");
    expect(fieldError(w, "smtp_port").text()).toBe(PORT_SENTENCE);
    await type(w, "smtp_port", "abc ");
    expect(fieldError(w, "smtp_port").exists()).toBe(false);
    expect(fieldHint(w, "smtp_port").text()).toBe(hints.smtp_port);
    await save(w);
    expect(patched()[0].config.smtp_port).toBe("abc ");
  });
});
