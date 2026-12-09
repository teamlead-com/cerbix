import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// iter-0232 (D-0297) item 8: every Settings save says its failure in the error output its block
// already has, and leaves no unhandled rejection. A save is failed when its request was rejected
// (fetch threw), when the server refused it — with its sentence, or with an EMPTY body, which the
// client answers with no `error` at all — and, where the form takes what was stored from the answer
// (SSO, branding, alerting, email, a new token or webhook), when a 2xx came back without a body: no
// answer to take is no save the page can show. The login policy and the monitor defaults take
// nothing from the answer, so their 2xx is a save with or without a body.
//
// The harness is SettingsEmptyAnswersAndActions.spec.ts's (iter-0230 round 2).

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

const FAILURES: (Answer & { server?: string })[] = [
  { name: "refused with the server's sentence", answer: (p) => p.resolve(fail(400, { error: "the value is out of range" })), server: "the value is out of range" },
  { name: "refused with an empty 502", answer: (p) => p.resolve(emptyFail(502)) },
  { name: "rejected (fetch threw)", answer: (p) => p.reject(rejected()) },
];
/** The same failures, and a 2xx without a body — for a save whose form takes what was stored from the answer. */
const BODY_FAILURES: (Answer & { server?: string })[] = [...FAILURES, { name: "answered 200 without a body", answer: (p) => p.resolve(emptyOk()) }];

const OIDC_SETTINGS = { configured: true, enabled: true, issuer: "https://idp.example", client_id: "cerbix", scopes: ["openid"], redirect_url: "https://cerbix.example/auth/callback" };
const POLICY = { min_password_len: 8, session_ttl_seconds: 86400, require_totp: "none", allowed_email_domains: [] };
const BRAND = { product_name: "Acme status", accent_color: "", logo_url: "", footer_text: "", support_url: "", announcement: { enabled: false, text: "", level: "info" } };
const DEFAULTS = { interval_seconds: 60, timeout_seconds: 10, retries: 0, failure_threshold: 1, renotify_seconds: 0, auto_incident: true };
const MAIL_SETTINGS = { enabled: true, smtp_host: "smtp.example", smtp_port: 587, smtp_username: "", smtp_password_set: false, from: "cerbix@example.com", public_base_url: "https://cerbix.example", deliverable: true };

async function openAuthentication(): Promise<VueWrapper> {
  const v = await mountOn("authentication");
  take("GET", OIDC).resolve(ok(OIDC_SETTINGS));
  take("GET", AUTH_POLICY).resolve(ok(POLICY));
  await settle();
  return v;
}

describe("SettingsView: a failed SSO save is said in the SSO block's error line (iter-0232 item 8)", () => {
  for (const f of BODY_FAILURES) {
    it(`Save & apply ${f.name}`, async () => {
      const v = await openAuthentication();
      await button(v, "Save & apply").trigger("click");
      f.answer(take("PUT", OIDC));
      await settle();
      const want = f.server ?? "Could not save the configuration.";
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).oidc.error).toBe(want);
      expect(v.text()).toContain(want);
      expect(button(v, "Save & apply").attributes("disabled"), "not saving any more").toBeUndefined();
    });
  }
});

describe("SettingsView: a failed login-policy save is said beside its button (iter-0232 item 8)", () => {
  for (const f of FAILURES) {
    it(`Save policy ${f.name}`, async () => {
      const v = await openAuthentication();
      await button(v, "Save policy").trigger("click");
      f.answer(take("PUT", AUTH_POLICY));
      await settle();
      const want = f.server ?? "Could not save.";
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).authPolicy.error).toBe(want);
      expect(vm(v).authPolicy.saved, "never ✓ Saved").toBe(false);
      expect(v.text()).toContain(want);
    });
  }
});

const SAVES = [
  { tab: "branding", path: BRANDING, data: BRAND, label: "Save branding", group: "brand", failures: BODY_FAILURES },
  { tab: "monitordefaults", path: MON_DEFAULTS, data: DEFAULTS, label: "Save defaults", group: "monDefaults", failures: FAILURES },
  { tab: "email", path: MAIL, data: MAIL_SETTINGS, label: "Save email settings", group: "mailS", failures: BODY_FAILURES },
];

describe("SettingsView: a failed instance-group save is said beside its button (iter-0232 item 8)", () => {
  for (const s of SAVES) {
    for (const f of s.failures) {
      it(`${s.tab}: ${s.label} ${f.name}`, async () => {
        const v = await mountOn(s.tab);
        take("GET", s.path).resolve(ok(s.data));
        await settle();
        await button(v, s.label).trigger("click");
        f.answer(take("PUT", s.path));
        await settle();
        const want = f.server ?? "Could not save.";
        expect(unhandled, "no unhandled rejection").toEqual([]);
        expect(vm(v)[s.group].error).toBe(want);
        expect(vm(v)[s.group].saved, "never ✓ Saved").toBe(false);
        expect(vm(v)[s.group].saving, "not saving any more").toBe(false);
        expect(v.text()).toContain(want);
      });
    }
  }

  it("the monitor defaults: a 2xx without a body is a save (the form takes nothing from the answer)", async () => {
    const v = await mountOn("monitordefaults");
    take("GET", MON_DEFAULTS).resolve(ok(DEFAULTS));
    await settle();
    await button(v, "Save defaults").trigger("click");
    take("PUT", MON_DEFAULTS).resolve(emptyOk());
    await settle();
    expect(vm(v).monDefaults.error).toBe("");
    expect(vm(v).monDefaults.saved).toBe(true);
  });
});

describe("SettingsView: a failed global-silence save is said in the page's error line (iter-0232 item 8)", () => {
  const silenceSwitch = (v: VueWrapper) => {
    const b = v.findAll("button").find((x) => x.html().includes("rounded-full"));
    expect(b, "the global-silence switch").toBeTruthy();
    return b!;
  };
  for (const f of BODY_FAILURES) {
    it(`switching it on ${f.name}: the page's error line says so, the switch stays off and the form stays`, async () => {
      const v = await mountOn("alerting");
      take("GET", ALERTING).resolve(ok({ global_silence: { enabled: false } }));
      await settle();
      await silenceSwitch(v).trigger("click");
      f.answer(take("PUT", ALERTING));
      await settle();
      const want = f.server ?? "Could not save the alerting settings.";
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).activeError).toBe(want);
      expect(v.text()).toContain(want);
      expect(vm(v).alerting.enabled, "the switch is as the server has it").toBe(false);
      expect(vm(v).alerting.saved, "never ✓ Saved").toBe(false);
      expect(v.text(), "the form stays under the error").toContain("Global silence");
    });
  }

  it("a save that succeeds clears the earlier failure", async () => {
    const v = await mountOn("alerting");
    take("GET", ALERTING).resolve(ok({ global_silence: { enabled: false } }));
    await settle();
    await silenceSwitch(v).trigger("click");
    take("PUT", ALERTING).resolve(emptyFail(500));
    await settle();
    expect(vm(v).activeError).toBe("Could not save the alerting settings.");
    await silenceSwitch(v).trigger("click");
    take("PUT", ALERTING).resolve(ok({ global_silence: { enabled: true } }));
    await settle();
    expect(vm(v).activeError).toBe("");
    expect(vm(v).alerting.enabled).toBe(true);
  });
});

describe("SettingsView: a failed token or webhook creation is said in its form (iter-0232 item 8)", () => {
  for (const f of BODY_FAILURES) {
    it(`issuing a token ${f.name}: the form says so and nothing is added`, async () => {
      const v = await mountOn("tokens");
      take("GET", TOKENS, "oA").resolve(ok([]));
      await settle();
      await button(v, "Issue token").trigger("click");
      await v.get('input[placeholder="e.g. ci-deploy-bot"]').setValue("ci-bot");
      await v.get('[data-testid="token-create"]').trigger("click");
      f.answer(take("POST", TOKENS, "oA"));
      await settle();
      const want = f.server ?? "Could not create the token.";
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(v.get('[data-testid="token-error"]').text()).toBe(want);
      expect(vm(v).tokens, "no token added").toEqual([]);
      expect(vm(v).tokenBusy, "not busy any more").toBe(false);
    });

    it(`creating a webhook ${f.name}: the form says so and nothing is added`, async () => {
      const v = await mountOn("webhooks");
      take("GET", WEBHOOKS, "oA").resolve(ok([]));
      await settle();
      await button(v, "Add webhook").trigger("click");
      await v.get('input[placeholder="https://receiver.example/cerbix"]').setValue("https://hooks.example/new");
      await button(v, "Create").trigger("click");
      f.answer(take("POST", WEBHOOKS, "oA"));
      await settle();
      const want = f.server ?? "Could not create the webhook.";
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).webhookFormError).toBe(want);
      expect(v.text()).toContain(want);
      expect(vm(v).webhooks, "no webhook added").toEqual([]);
      expect(vm(v).webhookBusy, "not busy any more").toBe(false);
    });
  }
});
