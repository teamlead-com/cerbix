import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// FR-046 I10 (func-field-bounds.md §3 D1–D3, §4.3): SettingsView's bounded fields.
//
// - An API token's name (120) and a webhook's URL (2,000) are written once: counted on the value sent
//   (trimmed), refused before sending with the server's sentence.
// - Branding (product name 60; footer and announcement text 500; support URL 2,000; logo URL 2,000, or
//   100,000 for a `data:` URI), the SSO button label (60) and issuer (1,024 BYTES), and the mail
//   settings' public base URL (2,000) are a PUT of the whole object: an over-long value is sent only
//   when it is byte for byte the loaded one — what the GET returned, then what each save returned —
//   with the hint under the field; nothing is trimmed for the comparison.

const route = vi.hoisted(() => ({ tab: "branding" }));
const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ query: { tab: route.tab } }),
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
    isGlobalAdmin: true,
    totpEnabled: false,
    memberships: [],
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

const EMOJI = "🙂";
const url = (n: number) => `https://x.example/${"a".repeat(n - 18)}`; // a URL of exactly n characters

let branding: Record<string, unknown>;
let oidc: Record<string, unknown>;
let mail: Record<string, unknown>;

async function mountTab(tab: string) {
  route.tab = tab;
  for (const fn of Object.values(apiMock)) fn.mockReset();
  apiMock.GET.mockImplementation(async (path: string) => {
    if (path === "/api/v1/settings/branding") return { data: branding };
    if (path === "/api/v1/settings/oidc") return { data: oidc };
    if (path === "/api/v1/settings/mail") return { data: mail };
    if (path === "/api/v1/settings/auth-policy") return { data: {} };
    return { data: [] };
  });
  apiMock.POST.mockImplementation(async (_p: string, init: { body: Record<string, unknown> }) => ({ data: { id: "new", ...init.body } }));
  apiMock.PUT.mockImplementation(async (_p: string, init: { body: Record<string, unknown> }) => ({ data: init.body }));
  const w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}

const button = (w: VueWrapper, label: string) => w.findAll("button").find((b) => b.text().trim() === label)!;
const tid = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`);
const byPlaceholder = (w: VueWrapper, p: string) => w.get(`input[placeholder="${p}"]`);
const puts = (path: string) => apiMock.PUT.mock.calls.filter((c) => c[0] === path).map((c) => c[1].body);

beforeEach(() => {
  branding = { product_name: "cerbix", accent_color: "", logo_url: "", footer_text: "", support_url: "", announcement: { enabled: true, text: "", level: "info" } };
  oidc = { configured: true, enabled: false, issuer: "", client_id: "", button_label: "", scopes: ["openid"] };
  mail = { enabled: false, smtp_host: "", smtp_port: 587, smtp_username: "", from: "", public_base_url: "" };
});

describe("API token name bound", () => {
  async function openForm() {
    const w = await mountTab("tokens");
    await button(w, "Issue token").trigger("click");
    return w;
  }

  it("a name of 120 emoji is issued", async () => {
    const w = await openForm();
    await byPlaceholder(w, "e.g. ci-deploy-bot").setValue(EMOJI.repeat(120));
    await flushPromises();
    expect(tid(w, "token-name-bound-error").exists()).toBe(false);
    await tid(w, "token-create").trigger("click");
    await flushPromises();
    expect(apiMock.POST.mock.calls[0][1].body.name).toBe(EMOJI.repeat(120));
  });

  it("121: the server's sentence where the form shows its errors, and nothing is sent", async () => {
    const w = await openForm();
    await byPlaceholder(w, "e.g. ci-deploy-bot").setValue(EMOJI.repeat(121));
    await flushPromises();
    expect(tid(w, "token-name-bound-error").text()).toBe("Name must be at most 120 characters");
    expect(tid(w, "token-create").attributes("disabled")).toBeDefined();
    await tid(w, "token-create").trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });
});

describe("webhook URL bound", () => {
  async function openForm() {
    const w = await mountTab("webhooks");
    await button(w, "Add webhook").trigger("click");
    return w;
  }

  it("a URL of 2,000 characters is created", async () => {
    const w = await openForm();
    await byPlaceholder(w, "https://receiver.example/cerbix").setValue(url(2000));
    await flushPromises();
    expect(tid(w, "webhook-url-bound-error").exists()).toBe(false);
    await button(w, "Create").trigger("click");
    await flushPromises();
    expect(apiMock.POST.mock.calls[0][1].body.url).toBe(url(2000));
  });

  it("2,001: the server's sentence, and nothing is sent", async () => {
    const w = await openForm();
    await byPlaceholder(w, "https://receiver.example/cerbix").setValue(url(2001));
    await flushPromises();
    expect(tid(w, "webhook-url-bound-error").text()).toBe("URL must be at most 2000 characters");
    expect(button(w, "Create").attributes("disabled")).toBeDefined();
    await button(w, "Create").trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });
});

describe("branding bounds (D3: exact comparison with the loaded value)", () => {
  const save = async (w: VueWrapper) => {
    await button(w, "Save branding").trigger("click");
    await flushPromises();
  };
  const product = (w: VueWrapper) => byPlaceholder(w, "cerbix");
  const logo = (w: VueWrapper) => byPlaceholder(w, "https://cdn.example.com/mark.svg");
  const support = (w: VueWrapper) => byPlaceholder(w, "https://…");
  const announcement = (w: VueWrapper) => byPlaceholder(w, "Scheduled maintenance tonight 22:00–23:00 UTC");
  const footer = (w: VueWrapper) => w.get('[data-testid="brand-footer-text"]');

  it("accepts every field at its limit, counted in code points", async () => {
    const w = await mountTab("branding");
    await product(w).setValue(EMOJI.repeat(60));
    await footer(w).setValue(EMOJI.repeat(500));
    await announcement(w).setValue(EMOJI.repeat(500));
    await support(w).setValue(url(2000));
    await logo(w).setValue(url(2000));
    await flushPromises();
    expect(w.findAll('[data-testid$="-bound-error"]')).toHaveLength(0);
    await save(w);
    expect(puts("/api/v1/settings/branding")).toHaveLength(1);
    const body = puts("/api/v1/settings/branding")[0];
    expect(body.product_name).toBe(EMOJI.repeat(60));
    expect(body.footer_text).toBe(EMOJI.repeat(500));
    expect(body.announcement.text).toBe(EMOJI.repeat(500));
  });

  it.each([
    ["product name", "brand-product-name-bound-error", "Product name must be at most 60 characters", (w: VueWrapper) => product(w).setValue(EMOJI.repeat(61))],
    ["footer text", "brand-footer-text-bound-error", "Footer text must be at most 500 characters", (w: VueWrapper) => footer(w).setValue(EMOJI.repeat(501))],
    [
      "announcement text",
      "brand-announcement-text-bound-error",
      "Announcement text must be at most 500 characters",
      (w: VueWrapper) => announcement(w).setValue(EMOJI.repeat(501)),
    ],
    ["support URL", "brand-support-url-bound-error", "Support URL must be at most 2000 characters", (w: VueWrapper) => support(w).setValue(url(2001))],
    ["logo URL", "brand-logo-url-bound-error", "Logo URL must be at most 2000 characters", (w: VueWrapper) => logo(w).setValue(url(2001))],
  ])("refuses a new %s over the limit with the server's sentence; nothing is sent", async (_name, id, sentence, type) => {
    const w = await mountTab("branding");
    await type(w);
    await flushPromises();
    expect(tid(w, id).text()).toBe(sentence);
    expect(button(w, "Save branding").attributes("disabled")).toBeDefined();
    await save(w);
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });

  it("a data: logo may be 100,000 characters, whatever the case of its prefix; 100,001 is refused", async () => {
    const w = await mountTab("branding");
    const data = (n: number) => `DATA:image/png;base64,${"A".repeat(n - 22)}`;
    await logo(w).setValue(data(100000));
    await flushPromises();
    expect(tid(w, "brand-logo-url-bound-error").exists()).toBe(false);
    await logo(w).setValue(data(100001));
    await flushPromises();
    expect(tid(w, "brand-logo-url-bound-error").text()).toBe("Logo URL must be at most 100000 characters");
    await logo(w).setValue(` ${data(3000)}`);
    await flushPromises();
    expect(tid(w, "brand-logo-url-bound-error").text(), "a space before data: is not a data: URI").toBe("Logo URL must be at most 2000 characters");
  });

  it("sends an old over-long product name back byte for byte, with the hint, while another field changes", async () => {
    const old = `  ${"P".repeat(70)} `;
    branding = { ...branding, product_name: old };
    const w = await mountTab("branding");
    expect(tid(w, "brand-product-name-bound-hint").text()).toBe("This product name is longer than 60 characters. Shorten it to change it.");
    expect(tid(w, "brand-product-name-bound-error").exists()).toBe(false);
    await footer(w).setValue("New footer");
    await save(w);
    expect(puts("/api/v1/settings/branding")[0].product_name).toBe(old);
  });

  it("refuses it trimmed, or changed to another over-long value", async () => {
    const old = `  ${"P".repeat(70)} `;
    branding = { ...branding, product_name: old };
    const w = await mountTab("branding");
    await product(w).setValue(old.trim());
    await flushPromises();
    expect(tid(w, "brand-product-name-bound-error").text()).toBe("Product name must be at most 60 characters");
    expect(tid(w, "brand-product-name-bound-hint").exists()).toBe(false);
    await product(w).setValue(`${old}Q`);
    await flushPromises();
    expect(tid(w, "brand-product-name-bound-error").text()).toBe("Product name must be at most 60 characters");
    await save(w);
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });

  it("keeps an old over-long data: logo, footer, announcement and support URL sent back unchanged", async () => {
    const oldLogo = `data:image/svg+xml,${"x".repeat(100100)}`;
    branding = {
      ...branding,
      logo_url: oldLogo,
      footer_text: "f".repeat(600),
      support_url: url(2100),
      announcement: { enabled: true, text: "a".repeat(600), level: "info" },
    };
    const w = await mountTab("branding");
    expect(tid(w, "brand-logo-url-bound-hint").text()).toBe("This logo URL is longer than 100000 characters. Shorten it to change it.");
    expect(tid(w, "brand-footer-text-bound-hint").text()).toBe("This footer text is longer than 500 characters. Shorten it to change it.");
    expect(tid(w, "brand-announcement-text-bound-hint").text()).toBe("This announcement text is longer than 500 characters. Shorten it to change it.");
    expect(tid(w, "brand-support-url-bound-hint").text()).toBe("This support URL is longer than 2000 characters. Shorten it to change it.");
    await save(w);
    const body = puts("/api/v1/settings/branding")[0];
    expect(body.logo_url).toBe(oldLogo);
    expect(body.footer_text).toBe("f".repeat(600));
  });

  it("takes what the save returned as the loaded value", async () => {
    const old = "P".repeat(70);
    branding = { ...branding, product_name: old };
    const w = await mountTab("branding");
    apiMock.PUT.mockImplementation(async (_p: string, init: { body: Record<string, unknown> }) => ({ data: { ...init.body, product_name: "Acme" } }));
    await save(w);
    expect(puts("/api/v1/settings/branding")).toHaveLength(1);
    // The form now holds what the server stored; the old long name is a change from it, so refused.
    expect((product(w).element as HTMLInputElement).value).toBe("Acme");
    expect(tid(w, "brand-product-name-bound-hint").exists()).toBe(false);
    await product(w).setValue(old);
    await flushPromises();
    expect(tid(w, "brand-product-name-bound-error").text()).toBe("Product name must be at most 60 characters");
    await save(w);
    expect(puts("/api/v1/settings/branding")).toHaveLength(1);
  });
});

describe("SSO bounds (D3: exact comparison; the issuer in bytes)", () => {
  const save = async (w: VueWrapper) => {
    await button(w, "Save & apply").trigger("click");
    await flushPromises();
  };
  const label = (w: VueWrapper) => byPlaceholder(w, "Continue with Keycloak");
  const issuer = (w: VueWrapper) => byPlaceholder(w, "https://keycloak.example/realms/team");
  const putBody = () => puts("/api/v1/settings/oidc");

  it("accepts a label of 60 emoji and an issuer of 1,024 bytes", async () => {
    const w = await mountTab("authentication");
    await label(w).setValue(EMOJI.repeat(60));
    const iss = `https://idp.example/${"a".repeat(1024 - 20)}`;
    await issuer(w).setValue(iss);
    await flushPromises();
    expect(tid(w, "oidc-button-label-bound-error").exists()).toBe(false);
    expect(tid(w, "oidc-issuer-bound-error").exists()).toBe(false);
    await save(w);
    expect(putBody()[0].issuer).toBe(iss);
    expect(putBody()[0].button_label).toBe(EMOJI.repeat(60));
  });

  it("refuses a label of 61 and an issuer of 1,025 bytes — 257 emoji are 1,028 — naming the unit", async () => {
    const w = await mountTab("authentication");
    await label(w).setValue(EMOJI.repeat(61));
    await issuer(w).setValue(EMOJI.repeat(257));
    await flushPromises();
    expect(tid(w, "oidc-button-label-bound-error").text()).toBe("Button label must be at most 60 characters");
    expect(tid(w, "oidc-issuer-bound-error").text()).toBe("Issuer URL must be at most 1024 bytes");
    expect(button(w, "Save & apply").attributes("disabled")).toBeDefined();
    await save(w);
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });

  it("sends an old over-long issuer back byte for byte, with the hint in bytes; refuses it changed", async () => {
    const old = `https://idp.example/${"я".repeat(600)}`; // 1,220 bytes, 620 characters
    oidc = { ...oidc, issuer: old };
    const w = await mountTab("authentication");
    expect(tid(w, "oidc-issuer-bound-hint").text()).toBe("This issuer URL is longer than 1024 bytes. Shorten it to change it.");
    await save(w);
    expect(putBody()[0].issuer).toBe(old);
    await issuer(w).setValue(`${old}/`);
    await flushPromises();
    expect(tid(w, "oidc-issuer-bound-error").text()).toBe("Issuer URL must be at most 1024 bytes");
  });

  it("takes what the save returned as the loaded value", async () => {
    const old = "L".repeat(70);
    oidc = { ...oidc, button_label: old };
    const w = await mountTab("authentication");
    expect(tid(w, "oidc-button-label-bound-hint").exists()).toBe(true);
    apiMock.PUT.mockImplementation(async () => ({ data: { ...oidc, button_label: "" } }));
    await save(w);
    expect((label(w).element as HTMLInputElement).value).toBe("");
    await label(w).setValue(old);
    await flushPromises();
    expect(tid(w, "oidc-button-label-bound-error").text()).toBe("Button label must be at most 60 characters");
  });
});

describe("mail public base URL bound (D3: exact comparison)", () => {
  const save = async (w: VueWrapper) => {
    await button(w, "Save email settings").trigger("click");
    await flushPromises();
  };
  const base = (w: VueWrapper) => byPlaceholder(w, "https://cerbix.example");

  it("accepts 2,000 and refuses 2,001 with the server's sentence", async () => {
    const w = await mountTab("email");
    await base(w).setValue(url(2000));
    await flushPromises();
    expect(tid(w, "mail-public-base-url-bound-error").exists()).toBe(false);
    await base(w).setValue(url(2001));
    await flushPromises();
    expect(tid(w, "mail-public-base-url-bound-error").text()).toBe("Public base URL must be at most 2000 characters");
    expect(button(w, "Save email settings").attributes("disabled")).toBeDefined();
    await save(w);
    expect(apiMock.PUT).not.toHaveBeenCalled();
  });

  it("sends an old over-long value back byte for byte, with the hint; takes the saved value as loaded", async () => {
    const old = url(2500);
    mail = { ...mail, public_base_url: old };
    const w = await mountTab("email");
    expect(tid(w, "mail-public-base-url-bound-hint").text()).toBe("This public base URL is longer than 2000 characters. Shorten it to change it.");
    apiMock.PUT.mockImplementation(async (_p: string, init: { body: Record<string, unknown> }) => ({ data: { ...init.body, public_base_url: "https://new.example" } }));
    await save(w);
    expect(puts("/api/v1/settings/mail")[0].public_base_url).toBe(old);
    expect((base(w).element as HTMLInputElement).value).toBe("https://new.example");
    await base(w).setValue(old);
    await flushPromises();
    expect(tid(w, "mail-public-base-url-bound-error").text()).toBe("Public base URL must be at most 2000 characters");
  });
});

// Review P2-1: five of these fields are stored with the white space at their ends removed — the
// branding support URL, the mail public base URL, the SSO button label and issuer (and the telephony
// public base URL, in its own panel). The server measures them TRIMMED, and lets an over-long one
// through only when the value sent is byte for byte what its GET returns now. The form counts them the
// same way, and after a save holds what the server stored, so a field nobody touched never turns into
// an error. The other branding fields are measured as sent.
describe("the trimmed settings fields (P2-1)", () => {
  type Body = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
  // What each PUT sent, copied when it was sent: the branding form object itself is the request body,
  // and the form changes afterwards (as a real request would have been serialised by then).
  let sent: Body[] = [];
  const trimmedEcho = (keys: string[]) =>
    apiMock.PUT.mockImplementation(async (_p: string, init: { body: Body }) => {
      sent.push(JSON.parse(JSON.stringify(init.body)));
      const out: Body = JSON.parse(JSON.stringify(init.body));
      for (const k of keys) if (typeof out[k] === "string") out[k] = out[k].trim();
      return { data: out };
    });
  const saveBranding = async (w: VueWrapper) => {
    await button(w, "Save branding").trigger("click");
    await flushPromises();
  };
  const saveOIDC = async (w: VueWrapper) => {
    await button(w, "Save & apply").trigger("click");
    await flushPromises();
  };
  const saveMail = async (w: VueWrapper) => {
    await button(w, "Save email settings").trigger("click");
    await flushPromises();
  };
  const input = (w: VueWrapper, p: string) => byPlaceholder(w, p).element as HTMLInputElement;
  beforeEach(() => {
    sent = [];
  });

  describe("a new value at the limit with white space at an end is accepted", () => {
    it("branding support URL", async () => {
      const w = await mountTab("branding");
      await byPlaceholder(w, "https://…").setValue(`${url(2000)} `);
      await flushPromises();
      expect(tid(w, "brand-support-url-bound-error").exists()).toBe(false);
      expect(button(w, "Save branding").attributes("disabled")).toBeUndefined();
      await saveBranding(w);
      expect(puts("/api/v1/settings/branding")[0].support_url).toBe(`${url(2000)} `);
    });

    it("but the product name and the footer, which the server does not trim, are measured as sent", async () => {
      const w = await mountTab("branding");
      await byPlaceholder(w, "cerbix").setValue(`${EMOJI.repeat(60)} `);
      await w.get('[data-testid="brand-footer-text"]').setValue(` ${EMOJI.repeat(500)}`);
      await flushPromises();
      expect(tid(w, "brand-product-name-bound-error").text()).toBe("Product name must be at most 60 characters");
      expect(tid(w, "brand-footer-text-bound-error").text()).toBe("Footer text must be at most 500 characters");
    });

    it("SSO button label and issuer", async () => {
      const w = await mountTab("authentication");
      await byPlaceholder(w, "Continue with Keycloak").setValue(` ${EMOJI.repeat(60)} `);
      const iss = `https://idp.example/${"a".repeat(1024 - 20)}`;
      await byPlaceholder(w, "https://keycloak.example/realms/team").setValue(`${iss}\t`);
      await flushPromises();
      expect(tid(w, "oidc-button-label-bound-error").exists()).toBe(false);
      expect(tid(w, "oidc-issuer-bound-error").exists()).toBe(false);
      await saveOIDC(w);
      expect(puts("/api/v1/settings/oidc")[0].issuer).toBe(`${iss}\t`);
    });

    it("mail public base URL", async () => {
      const w = await mountTab("email");
      await byPlaceholder(w, "https://cerbix.example").setValue(` ${url(2000)}`);
      await flushPromises();
      expect(tid(w, "mail-public-base-url-bound-error").exists()).toBe(false);
      await saveMail(w);
      expect(puts("/api/v1/settings/mail")[0].public_base_url).toBe(` ${url(2000)}`);
    });
  });

  describe("an old over-long value with a trailing space, saved untouched, is not an error afterwards", () => {
    it("branding support URL", async () => {
      const old = `${url(2100)} `;
      branding = { ...branding, support_url: old };
      const w = await mountTab("branding");
      expect(tid(w, "brand-support-url-bound-hint").exists()).toBe(true);
      trimmedEcho(["support_url"]);
      await w.get('[data-testid="brand-footer-text"]').setValue("New footer");
      await saveBranding(w);
      expect(sent[0].support_url).toBe(old);
      expect(input(w, "https://…").value).toBe(old.trim());
      expect(tid(w, "brand-support-url-bound-error").exists()).toBe(false);
      expect(tid(w, "brand-support-url-bound-hint").exists()).toBe(true);
      expect(button(w, "Save branding").attributes("disabled")).toBeUndefined();
      await saveBranding(w);
      expect(sent).toHaveLength(2);
      expect(sent[1].support_url).toBe(old.trim());
    });

    it("SSO issuer and button label", async () => {
      const oldIssuer = `https://idp.example/${"я".repeat(600)} `;
      const oldLabel = `${"L".repeat(70)} `;
      oidc = { ...oidc, issuer: oldIssuer, button_label: oldLabel };
      const w = await mountTab("authentication");
      trimmedEcho(["issuer", "button_label"]);
      await saveOIDC(w);
      expect(sent[0]).toMatchObject({ issuer: oldIssuer, button_label: oldLabel });
      expect(input(w, "https://keycloak.example/realms/team").value).toBe(oldIssuer.trim());
      expect(input(w, "Continue with Keycloak").value).toBe(oldLabel.trim());
      expect(tid(w, "oidc-issuer-bound-error").exists()).toBe(false);
      expect(tid(w, "oidc-button-label-bound-error").exists()).toBe(false);
      expect(button(w, "Save & apply").attributes("disabled")).toBeUndefined();
      await saveOIDC(w);
      expect(sent).toHaveLength(2);
      expect(sent[1]).toMatchObject({ issuer: oldIssuer.trim(), button_label: oldLabel.trim() });
    });

    it("mail public base URL; the SMTP password is still not echoed into the form", async () => {
      const old = `${url(2500)} `;
      mail = { ...mail, public_base_url: old, smtp_password_set: true };
      const w = await mountTab("email");
      trimmedEcho(["public_base_url"]);
      await saveMail(w);
      expect(sent[0].public_base_url).toBe(old);
      expect(input(w, "https://cerbix.example").value).toBe(old.trim());
      expect(tid(w, "mail-public-base-url-bound-error").exists()).toBe(false);
      expect(button(w, "Save email settings").attributes("disabled")).toBeUndefined();
      expect(input(w, "•••••••• (unchanged)").value).toBe("");
      await saveMail(w);
      expect(sent).toHaveLength(2);
      expect(sent[1].public_base_url).toBe(old.trim());
      expect(sent[1].smtp_password).toBeUndefined();
    });
  });
});

// Review P3-N3: after a save the form takes the bounded fields from the server's answer
// (takeOIDCBounded, takeBrandBounded, the mail public base URL), so a keystroke made while the request
// is in flight would be overwritten without a word. While it is in flight those inputs are disabled.
describe("the fields a save overwrites are disabled while it is in flight (P3-N3)", () => {
  type Body = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
  /** A PUT that stays pending until `finish()`, answered with what was sent. */
  function pendingPut() {
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    apiMock.PUT.mockImplementation(async (_p: string, init: { body: Body }) => {
      const echo = JSON.parse(JSON.stringify(init.body));
      await gate;
      return { data: echo };
    });
    return {
      finish: async () => {
        release();
        await flushPromises();
      },
    };
  }
  // As a person meets it: a disabled input, or one inside a disabled fieldset.
  const disabled = (w: VueWrapper, p: string) => byPlaceholder(w, p).element.matches(":disabled");

  it("SSO: the issuer and the button label", async () => {
    const w = await mountTab("authentication");
    const fields = ["https://keycloak.example/realms/team", "Continue with Keycloak"];
    for (const p of fields) expect(disabled(w, p), `${p} before the save`).toBe(false);
    const put = pendingPut();
    await button(w, "Save & apply").trigger("click");
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    for (const p of fields) expect(disabled(w, p), `${p} during the save`).toBe(true);
    await put.finish();
    for (const p of fields) expect(disabled(w, p), `${p} after the save`).toBe(false);
  });

  it("branding: the product name, the logo URL, the support URL, the footer text and the announcement text", async () => {
    const w = await mountTab("branding");
    const fields = ["cerbix", "https://cdn.example.com/mark.svg", "https://…", "Scheduled maintenance tonight 22:00–23:00 UTC"];
    const footer = () => w.get('[data-testid="brand-footer-text"]').element.matches(":disabled");
    for (const p of fields) expect(disabled(w, p), `${p} before the save`).toBe(false);
    expect(footer(), "footer before the save").toBe(false);
    const put = pendingPut();
    await button(w, "Save branding").trigger("click");
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    for (const p of fields) expect(disabled(w, p), `${p} during the save`).toBe(true);
    expect(footer(), "footer during the save").toBe(true);
    await put.finish();
    for (const p of fields) expect(disabled(w, p), `${p} after the save`).toBe(false);
    expect(footer(), "footer after the save").toBe(false);
  });

  it("mail: the public base URL", async () => {
    const w = await mountTab("email");
    const p = "https://cerbix.example";
    expect(disabled(w, p)).toBe(false);
    const put = pendingPut();
    await button(w, "Save email settings").trigger("click");
    expect(apiMock.PUT).toHaveBeenCalledTimes(1);
    expect(disabled(w, p), "during the save").toBe(true);
    await put.finish();
    expect(disabled(w, p), "after the save").toBe(false);
  });
});
