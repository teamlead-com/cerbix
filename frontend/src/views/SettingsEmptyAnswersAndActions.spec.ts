import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// iter-0230 (D-0295) round 2.
//
// P2-3: a 2xx answer WITHOUT a body is not a read. Each instance group (branding, alerting, monitor
// defaults, mail, the login policy) drew a form of defaults from it — which Save would then write over
// the stored settings — and each list (channels, API tokens, webhooks) drew its empty state. Now each
// says it could not be loaded, in the error line the tab already has, and shows no form or empty list.
//
// Step 11 (outside defects 9–11): a webhook toggle's refusal is no longer wiped by the re-read that
// follows it, and the list stays shown under it; revoking a token, deleting a webhook, starting
// two-factor enrollment, confirming it and disabling it say a rejected request and a refusal — one with
// an empty body included — in the error line their tab already has, and never act as if they had
// succeeded; a workspace read that fails leaves no unhandled rejection, and a tab that needs the
// organization or the project then says it could not be loaded instead of drawing an empty list.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routeQuery = vi.hoisted(() => ({ tab: "channels" }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ query: routeQuery }),
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
const sessionHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown> }));
vi.mock("@/stores/session", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useSession: () => {
      if (!sessionHolder.value) {
        sessionHolder.value = reactive({
          canProjectWrite: () => true,
          isOrgAdmin: () => true,
          canProjectAdmin: () => false,
          isGlobalAdmin: true,
          totpEnabled: false,
          memberships: [],
          user: { id: "u-admin", email: "admin@example.com" },
          telephonyEnabled: false,
          fetchMe: async () => true,
        });
      }
      return sessionHolder.value;
    },
  };
});
const wsHolder = vi.hoisted(() => ({
  value: null as null | Record<string, unknown>,
  init: null as null | (() => Promise<void>),
  seed: {} as Record<string, unknown>,
}));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        wsHolder.value = reactive({
          init: () => (wsHolder.init ? wsHolder.init() : Promise.resolve()),
          orgId: "oA",
          projectId: "pA",
          orgName: "Acme",
          projectName: "alpha",
          projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
          ...wsHolder.seed,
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
const TOKENS = "/api/v1/organizations/{orgID}/tokens";
const TOKEN = "/api/v1/tokens/{tokenID}";
const WEBHOOKS = "/api/v1/organizations/{orgID}/webhooks";
const WEBHOOK = "/api/v1/webhooks/{webhookID}";
const OIDC = "/api/v1/settings/oidc";
const AUTH_POLICY = "/api/v1/settings/auth-policy";
const BRANDING = "/api/v1/settings/branding";
const ALERTING = "/api/v1/settings/alerting";
const MON_DEFAULTS = "/api/v1/settings/monitor-defaults";
const MAIL = "/api/v1/settings/mail";
const ENROLL = "/api/v1/me/totp/enroll";
const ENABLE = "/api/v1/me/totp/enable";
const DISABLE = "/api/v1/me/totp/disable";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    // The project's phone flags are not what these cases are about.
    if (path === TELEPHONY) return Promise.resolve({ data: undefined, error: { error: "forbidden" }, response: { ok: false, status: 403 } });
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.projectID ?? p.orgID ?? p.tokenID ?? p.webhookID ?? "", resolve, reject });
    });
  };
}
function take(method: string, path: string, key = ""): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
/** A 2xx answer with no body: the client gives neither `data` nor `error`. */
const emptyOk = () => ({ data: undefined, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown = { error: "database unavailable" }) => ({ data: undefined, error, response: { ok: false, status } });
/** A non-2xx answer whose body was empty: the client then answers no `error` at all. */
const emptyFail = (status: number) => ({ data: undefined, error: undefined, response: { ok: false, status } });
const rejected = () => new TypeError("Failed to fetch");

const session = () => sessionHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const button = (w: VueWrapper, text: string) => {
  const b = w.findAll("button").find((x) => norm(x.text()) === text);
  expect(b, `a button "${text}"`).toBeTruthy();
  return b!;
};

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
  wsHolder.init = null;
  wsHolder.seed = {};
  sessionHolder.value = null;
  for (const m of ["GET", "POST", "PUT", "PATCH", "DELETE"] as const) apiMock[m].mockImplementation(deferredCall(m));
  vi.stubGlobal("confirm", () => true);
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
  vi.unstubAllGlobals();
  w?.unmount();
  w = null;
});

async function mountOn(tab: string): Promise<VueWrapper> {
  routeQuery.tab = tab;
  w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}

type Answer = { name: string; answer: (p: Pending) => void };

// ── P2-3: a 2xx answer without a body ───────────────────────────────────────────────────────────
const GROUPS = [
  { tab: "branding", path: BRANDING, failed: "Could not load the branding settings.", form: "Product name" },
  { tab: "alerting", path: ALERTING, failed: "Could not load the alerting settings.", form: "Global silence" },
  { tab: "monitordefaults", path: MON_DEFAULTS, failed: "Could not load the monitor defaults.", form: "Applied to newly-created monitors" },
  { tab: "email", path: MAIL, failed: "Could not load the email settings.", form: "Email (SMTP)" },
];

describe("SettingsView: a 2xx answer without a body is a refused read, never a form of defaults (iter-0230 round 2, P2-3)", () => {
  for (const g of GROUPS) {
    it(`${g.tab}: a 200 without a body says it could not be loaded and shows no form`, async () => {
      const v = await mountOn(g.tab);
      take("GET", g.path).resolve(emptyOk());
      await settle();
      expect(vm(v).activeError, "the error line").toBe(g.failed);
      expect(v.text()).toContain(g.failed);
      expect(v.text(), "no form of defaults in place of the error").not.toContain(g.form);
      expect(v.text(), "and no endless Loading…").not.toContain("Loading…");
    });
  }

  it("authentication: a 200 without a body for the login policy says so and shows no policy of defaults", async () => {
    const v = await mountOn("authentication");
    take("GET", OIDC).resolve(ok({ configured: false, enabled: false, scopes: ["openid"] }));
    take("GET", AUTH_POLICY).resolve(emptyOk());
    await settle();
    expect(vm(v).activeError).toBe("Could not load the login policy.");
    expect(v.text(), "no policy of defaults").not.toContain("Login policy");
    expect(v.text(), "SSO is shown").toContain("Single sign-on (OIDC)");
  });
});

const LISTS = [
  { tab: "channels", path: CHANNELS, key: "pA", failed: "Could not load the notification channels.", empty: "No channels yet" },
  { tab: "tokens", path: TOKENS, key: "oA", failed: "Could not load the API tokens.", empty: "No tokens yet." },
  { tab: "webhooks", path: WEBHOOKS, key: "oA", failed: "Could not load the webhooks.", empty: "No webhooks yet." },
];

describe("SettingsView: a 2xx list answer without a body is a refused read, never an empty list (iter-0230 round 2, P2-3)", () => {
  for (const l of LISTS) {
    it(`${l.tab}: a 200 without a body says it could not be loaded and shows no empty list`, async () => {
      const v = await mountOn(l.tab);
      take("GET", l.path, l.key).resolve(emptyOk());
      await settle();
      expect(vm(v).activeError, "the error line").toBe(l.failed);
      expect(v.text()).toContain(l.failed);
      expect(v.text(), "no empty state in place of the error").not.toContain(l.empty);
    });
  }
});

// ── Step 11, item 9: a webhook toggle's refusal survives the re-read ───────────────────────────
const HOOK = { id: "wh1", url: "https://hooks.example/one", enabled: true };
const TOKEN_ROW = { id: "tk1", name: "ci-bot", role: "viewer", actions: null };

describe("SettingsView: a webhook toggle's failure stays said after the list is read again (iter-0230 round 2, item 9)", () => {
  const cases: (Answer & { want: string })[] = [
    { name: "refused with the server's sentence", answer: (p) => p.resolve(fail(409, { error: "webhook is being replaced" })), want: "webhook is being replaced" },
    { name: "refused with an empty 502", answer: (p) => p.resolve(emptyFail(502)), want: "Could not update the webhook." },
    { name: "rejected (fetch threw)", answer: (p) => p.reject(rejected()), want: "Could not update the webhook." },
  ];
  for (const c of cases) {
    it(`the toggle ${c.name}: the error line says so after the re-read, and the list stays`, async () => {
      const v = await mountOn("webhooks");
      take("GET", WEBHOOKS, "oA").resolve(ok([HOOK]));
      await settle();
      await v.get('[aria-label="Disable webhook"]').trigger("click");
      c.answer(take("PATCH", WEBHOOK, "wh1"));
      await settle();
      take("GET", WEBHOOKS, "oA").resolve(ok([HOOK]));
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).activeError, "the refusal is still said").toBe(c.want);
      expect(v.text()).toContain(c.want);
      expect(v.text(), "the list is shown under it").toContain(HOOK.url);
      expect(v.get('[aria-label="Disable webhook"]').exists(), "the switch is back as the server has it").toBe(true);
    });
  }
});

// ── Step 11, item 10: deletes and the two-factor actions ────────────────────────────────────────
const DELETE_FAILURES: Answer[] = [
  { name: "refused with 500", answer: (p) => p.resolve(fail(500)) },
  { name: "refused with an empty 502", answer: (p) => p.resolve(emptyFail(502)) },
  { name: "rejected (fetch threw)", answer: (p) => p.reject(rejected()) },
];
const wantOf = (name: string, fallback: string) => (name === "refused with 500" ? "database unavailable" : fallback);

describe("SettingsView: a failed revoke or delete is said and removes nothing (iter-0230 round 2, item 10)", () => {
  for (const f of DELETE_FAILURES) {
    it(`revoking a token ${f.name}: the error line says so and the token stays listed`, async () => {
      const v = await mountOn("tokens");
      take("GET", TOKENS, "oA").resolve(ok([TOKEN_ROW]));
      await settle();
      await button(v, "Revoke").trigger("click");
      f.answer(take("DELETE", TOKEN, "tk1"));
      await settle();
      const want = wantOf(f.name, "Could not revoke the token.");
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).activeError).toBe(want);
      expect(v.text()).toContain(want);
      expect(v.findAll('[data-testid="token-row"]').map((r) => r.attributes("data-name")), "the token is still listed").toEqual(["ci-bot"]);
    });

    it(`deleting a webhook ${f.name}: the error line says so and the webhook stays listed`, async () => {
      const v = await mountOn("webhooks");
      take("GET", WEBHOOKS, "oA").resolve(ok([HOOK]));
      await settle();
      await button(v, "Delete").trigger("click");
      f.answer(take("DELETE", WEBHOOK, "wh1"));
      await settle();
      const want = wantOf(f.name, "Could not delete the webhook.");
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).activeError).toBe(want);
      expect(v.text()).toContain(want);
      expect(v.text(), "the webhook is still listed").toContain(HOOK.url);
    });
  }
});

describe("SettingsView: a failed two-factor action is said in an existing error line (iter-0230 round 2, item 10)", () => {
  for (const f of DELETE_FAILURES) {
    it(`starting enrollment ${f.name}: the tab's error line says so`, async () => {
      const v = await mountOn("security");
      await button(v, "Enable two-factor").trigger("click");
      f.answer(take("POST", ENROLL));
      await settle();
      const want = wantOf(f.name, "Could not start enrollment.");
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(v.text()).toContain(want);
      expect(button(v, "Enable two-factor").attributes("disabled"), "not busy any more").toBeUndefined();
    });
  }

  const SERVER_FAILURES: Answer[] = DELETE_FAILURES.filter((f) => f.name !== "refused with 500");
  for (const f of SERVER_FAILURES) {
    it(`confirming the code ${f.name}: the block says two-factor could not be enabled, not that the code was wrong`, async () => {
      const v = await mountOn("security");
      await button(v, "Enable two-factor").trigger("click");
      take("POST", ENROLL).resolve(ok({ secret: "JBSWY3DP", uri: "otpauth://totp/x" }));
      await settle();
      await v.get('input[placeholder="123456"]').setValue("123456");
      await button(v, "Verify & enable").trigger("click");
      f.answer(take("POST", ENABLE));
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(v.text()).toContain("Could not enable two-factor.");
      expect(v.text()).not.toContain("That code didn't match.");
      expect(session().totpEnabled, "two-factor is not on").toBe(false);
    });

    it(`disabling two-factor ${f.name}: the block says so and two-factor stays on`, async () => {
      const v = await mountOn("security");
      session().totpEnabled = true;
      await flushPromises();
      await button(v, "Disable two-factor").trigger("click");
      // The last current-password field is the disable form's (the first is the password change's).
      await v.findAll('input[autocomplete="current-password"]').at(-1)!.setValue("secret-password");
      await button(v, "Disable").trigger("click");
      f.answer(take("POST", DISABLE));
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(v.text()).toContain("Could not disable two-factor.");
      expect(session().totpEnabled, "two-factor is still on").toBe(true);
    });
  }
});

// ── Step 11, item 11: the workspace read failing ────────────────────────────────────────────────
describe("SettingsView: a failed workspace read leaves no unhandled rejection (iter-0230 round 2, item 11)", () => {
  for (const l of LISTS) {
    it(`${l.tab}: the tab says it could not be loaded instead of an empty list`, async () => {
      wsHolder.init = () => Promise.reject(new Error("Could not load organizations."));
      // The workspace was never read: no organization, no project.
      wsHolder.seed = { orgId: "", projectId: "", orgName: "", projectName: "", projects: [] };
      await mountOn(l.tab);
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(w!).loading, "loading ended").toBe(false);
      expect(vm(w!).activeError).toBe(l.failed);
      expect(w!.text(), "no empty state").not.toContain(l.empty);
    });
  }

  it("an instance tab still reads what does not depend on the workspace", async () => {
    wsHolder.init = () => Promise.reject(new Error("Could not load organizations."));
    const v = await mountOn("branding");
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    take("GET", BRANDING).resolve(ok({ product_name: "Acme status" }));
    await settle();
    expect(v.text()).toContain("Product name");
  });
});

// ── iter-0232 round 3, item 8: an empty 502 or 503 is not a success ─────────────────────────────
// openapi-fetch leaves `error` undefined for a refusal with `Content-Length: 0`, and "" for an empty
// text body. Changing the password and deleting a channel judged the answer by `res.error` alone, so
// both took either for success: "Password changed." for a password left as it was, a channel gone
// from the list that the server still has.
const PASSWORD = "/api/v1/me/password";
const CHANNEL = "/api/v1/notification-channels/{channelID}";
const ACTION_FAILURES: (Answer & { want?: string })[] = [
  { name: "refused with 500 and the server's sentence", answer: (p) => p.resolve(fail(500)), want: "database unavailable" },
  { name: "refused with an empty 502", answer: (p) => p.resolve(emptyFail(502)) },
  { name: "refused with an empty-text 503", answer: (p) => p.resolve(fail(503, "")) },
  { name: "rejected (fetch threw)", answer: (p) => p.reject(rejected()) },
];
const CHANNEL_ROW = { id: "ch1", name: "ops-mail", type: "email", enabled: true, config: { to: "ops@example.com" } };

describe("SettingsView: an action refused without a body is a failure (iter-0232 round 3, item 8)", () => {
  for (const f of ACTION_FAILURES) {
    it(`changing the password ${f.name}: the form says it failed, never "Password changed."`, async () => {
      const v = await mountOn("security");
      const inputs = v.findAll('input[type="password"]');
      await inputs[0].setValue("old-password");
      await inputs[1].setValue("new-password-1");
      await inputs[2].setValue("new-password-1");
      await v.get("form").trigger("submit");
      f.answer(take("POST", PASSWORD));
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      const want = f.want ?? "Could not change the password.";
      expect(vm(v).pwDone, "not done").toBe(false);
      expect(v.text()).not.toContain("Password changed.");
      expect(vm(v).pwError).toBe(want);
      expect(v.text()).toContain(want);
      expect(v.text(), "never the browser's words").not.toContain("Failed to fetch");
    });

    it(`deleting a channel ${f.name}: the row says it failed and the channel stays listed`, async () => {
      const v = await mountOn("channels");
      take("GET", CHANNELS, "pA").resolve(ok([CHANNEL_ROW]));
      await settle();
      await button(v, "Delete").trigger("click");
      f.answer(take("DELETE", CHANNEL));
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      const want = f.want ?? "Could not delete the channel.";
      expect(v.findAll('[data-testid="channel-row"]').map((r) => r.attributes("data-name")), "the channel is still listed").toEqual(["ops-mail"]);
      expect(v.get('[data-testid="channel-row-error"]').text()).toBe(want);
      expect(v.text(), "never the browser's words").not.toContain("Failed to fetch");
    });
  }

  it("changing the password answered 204: done", async () => {
    const v = await mountOn("security");
    const inputs = v.findAll('input[type="password"]');
    await inputs[0].setValue("old-password");
    await inputs[1].setValue("new-password-1");
    await inputs[2].setValue("new-password-1");
    await v.get("form").trigger("submit");
    take("POST", PASSWORD).resolve({ data: undefined, error: undefined, response: { ok: true, status: 204 } });
    await settle();
    expect(vm(v).pwDone).toBe(true);
    expect(v.text()).toContain("Password changed.");
  });
});

// ── iter-0232 round 3, item 14: the SSO form while its read is made again ───────────────────────
// After a failed read of the OIDC settings, opening the tab again reset `loadFailed` at once while
// `loaded` stayed true: the form was drawn with its defaults (SSO off, no client id, the default
// scopes) for as long as the new read had not answered — a form Save would write over the stored one.
describe("SettingsView: the SSO form is not drawn before its read answers again (iter-0232 round 3, item 14)", () => {
  for (const f of ACTION_FAILURES) {
    it(`after a read ${f.name}, the tab opened again shows no form until the new read answers`, async () => {
      const v = await mountOn("authentication");
      f.answer(take("GET", OIDC));
      take("GET", AUTH_POLICY).resolve(ok({ local_login: true }));
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(v.text(), "the failed read shows no form").not.toContain("Single sign-on (OIDC)");

      vm(v).tab = "branding";
      await settle();
      take("GET", BRANDING).resolve(ok({ product_name: "Acme status" }));
      vm(v).tab = "authentication";
      await settle();
      const again = take("GET", OIDC);
      take("GET", AUTH_POLICY).resolve(ok({ local_login: true }));
      await settle();
      expect(v.text(), "no form of defaults while the new read is open").not.toContain("Single sign-on (OIDC)");
      expect(v.text()).toContain("Loading…");

      again.resolve(ok({ configured: true, enabled: true, client_id: "cerbix-web", scopes: ["openid"] }));
      await settle();
      expect(v.text()).toContain("Single sign-on (OIDC)");
      expect(vm(v).oidc.form.client_id).toBe("cerbix-web");
    });
  }
});
