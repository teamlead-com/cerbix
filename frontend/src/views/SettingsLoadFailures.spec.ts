import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// iter-0230 (D-0295) E, iter-0229 item 18: every read a Settings tab of this view makes on opening it —
// the notification channels, the API tokens, the webhooks, the SSO configuration, the login policy, the
// branding, the alerting, the monitor defaults and the mail settings. A REJECTED read (fetch threw) was
// unhandled, and a read REFUSED by the server either became an empty list or a form of defaults, or said
// "you need … rights" for a server failure. Now each failure is said in the error line the tab already
// has — the page's error line (`activeError`) for the lists and the instance groups, the SSO block's own
// line for the SSO configuration — and the empty state, or a form of defaults, is never shown in its
// place. A 403 keeps its rights sentence. A failure of a read made for the project or organization just
// left, or of an older read of the same tab, is dropped as its answer would be.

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
vi.mock("@/stores/session", () => ({
  useSession: () => ({
    canProjectWrite: () => true,
    isOrgAdmin: () => true,
    canProjectAdmin: () => false,
    isGlobalAdmin: true,
    totpEnabled: false,
    memberships: [],
    user: { id: "u-admin", email: "admin@example.com" },
    telephonyEnabled: false,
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
          orgId: "oA",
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
const TOKENS = "/api/v1/organizations/{orgID}/tokens";
const WEBHOOKS = "/api/v1/organizations/{orgID}/webhooks";
const OIDC = "/api/v1/settings/oidc";
const AUTH_POLICY = "/api/v1/settings/auth-policy";
const BRANDING = "/api/v1/settings/branding";
const ALERTING = "/api/v1/settings/alerting";
const MON_DEFAULTS = "/api/v1/settings/monitor-defaults";
const MAIL = "/api/v1/settings/mail";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    // The project's phone flags are not what these cases are about.
    if (path === TELEPHONY) return Promise.resolve({ data: undefined, error: { error: "forbidden" }, response: { ok: false, status: 403 } });
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.projectID ?? p.orgID ?? "", resolve, reject });
    });
  };
}
function take(method: string, path: string, key = ""): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown = { error: "database unavailable" }) => ({ data: undefined, error, response: { ok: false, status } });
/** A non-2xx answer whose body was empty: the client then answers no `error` at all. */
const emptyFail = (status: number) => ({ data: undefined, error: undefined, response: { ok: false, status } });
const rejected = () => new TypeError("Failed to fetch");

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;

// Unhandled rejections are collected here as well as reported by vitest, so the case that causes one
// names it. A rejection is reported after the microtask queue drains, hence the macrotask wait.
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
  apiMock.PUT.mockImplementation(deferredCall("PUT"));
  unhandled.length = 0;
  process.on("unhandledRejection", onUnhandled);
});
afterEach(() => {
  process.off("unhandledRejection", onUnhandled);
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
const SERVER_FAILURES: Answer[] = [
  { name: "rejected (fetch threw)", answer: (p) => p.reject(rejected()) },
  { name: "refused with 500", answer: (p) => p.resolve(fail(500)) },
  { name: "refused with an empty 502", answer: (p) => p.resolve(emptyFail(502)) },
];

// ── The lists: channels (project), API tokens and webhooks (organization) ───────────────────────
const LISTS = [
  {
    tab: "channels",
    path: CHANNELS,
    key: "pA",
    failed: "Could not load the notification channels.",
    rights: "You need editor rights on this project to view channels.",
    empty: "No channels yet",
  },
  { tab: "tokens", path: TOKENS, key: "oA", failed: "Could not load the API tokens.", rights: "You need org-admin rights to manage API tokens.", empty: "No tokens yet." },
  { tab: "webhooks", path: WEBHOOKS, key: "oA", failed: "Could not load the webhooks.", rights: "You need org-admin rights to manage webhooks.", empty: "No webhooks yet." },
];

describe("SettingsView: a failed list read is an error, never an empty list (iter-0230 E)", () => {
  for (const l of LISTS) {
    for (const f of SERVER_FAILURES) {
      it(`${l.tab}: the read ${f.name} says it could not be loaded and shows no empty list`, async () => {
        const v = await mountOn(l.tab);
        f.answer(take("GET", l.path, l.key));
        await settle();
        expect(unhandled, "no unhandled rejection").toEqual([]);
        expect(vm(v).activeError, "the error line").toBe(l.failed);
        expect(v.text()).toContain(l.failed);
        expect(v.text(), "no empty state in place of the error").not.toContain(l.empty);
      });
    }
    it(`${l.tab}: a 403 still says which rights are missing`, async () => {
      const v = await mountOn(l.tab);
      take("GET", l.path, l.key).resolve(fail(403, { error: "forbidden" }));
      await settle();
      expect(v.text()).toContain(l.rights);
      expect(v.text()).not.toContain(l.empty);
    });
    it(`${l.tab}: opening the tab again after a failure reads it again and clears the error`, async () => {
      const v = await mountOn(l.tab);
      take("GET", l.path, l.key).reject(rejected());
      await settle();
      expect(vm(v).activeError).toBe(l.failed);
      vm(v).tab = "security";
      await flushPromises();
      vm(v).tab = l.tab;
      await flushPromises();
      expect(vm(v).activeError, "cleared while it reads again").toBe("");
      take("GET", l.path, l.key).resolve(ok([]));
      await settle();
      expect(vm(v).activeError).toBe("");
      expect(v.text(), "an empty answer is an empty list").toContain(l.empty);
    });
  }
});

describe("SettingsView: a failed read for the project or organization just left is not shown (iter-0230 E)", () => {
  it("A's channel read rejected after the switch to project B shows nothing on B", async () => {
    const v = await mountOn("channels");
    const readA = take("GET", CHANNELS, "pA");
    Object.assign(ws(), { projectId: "pB", projectName: "beta" });
    await flushPromises();
    take("GET", CHANNELS, "pB").resolve(ok([{ id: "nc-b", project_id: "pB", type: "slack", name: "beta-slack", config: {}, enabled: true }]));
    await flushPromises();
    readA.reject(rejected());
    await settle();
    expect(unhandled, "no unhandled rejection").toEqual([]);
    expect(vm(v).activeError, "A's failure is not shown on B").toBe("");
    expect(v.text()).toContain("beta-slack");
  });

  it("A's channel read refused after the switch to project B shows nothing on B", async () => {
    const v = await mountOn("channels");
    const readA = take("GET", CHANNELS, "pA");
    Object.assign(ws(), { projectId: "pB", projectName: "beta" });
    await flushPromises();
    take("GET", CHANNELS, "pB").resolve(ok([]));
    await flushPromises();
    readA.resolve(fail(500));
    await settle();
    expect(vm(v).activeError).toBe("");
  });

  for (const l of LISTS.filter((x) => x.tab !== "channels")) {
    it(`A's ${l.tab} read rejected after the switch to organization B shows nothing on B`, async () => {
      const v = await mountOn(l.tab);
      const readA = take("GET", l.path, "oA");
      Object.assign(ws(), { orgId: "oB", projectId: "pB", orgName: "Bravo", projectName: "beta" });
      await flushPromises();
      take("GET", l.path, "oB").resolve(ok([]));
      await flushPromises();
      readA.reject(rejected());
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).activeError, "A's failure is not shown on B").toBe("");
      expect(v.text()).toContain(l.empty);
    });

    it(`an older ${l.tab} read of the same organization failing after a newer one answered is dropped`, async () => {
      const v = await mountOn(l.tab);
      const older = take("GET", l.path, "oA");
      vm(v).tab = "security";
      await flushPromises();
      vm(v).tab = l.tab;
      await flushPromises();
      take("GET", l.path, "oA").resolve(ok([]));
      await flushPromises();
      older.reject(rejected());
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).activeError, "the older failure is not shown over the newer answer").toBe("");
      expect(v.text()).toContain(l.empty);
    });
  }
});

// ── The instance groups: a form of defaults is never shown in place of an error ──────────────────
const GROUPS = [
  { tab: "branding", path: BRANDING, failed: "Could not load the branding settings.", form: "Product name", answer: { product_name: "Acme status" } },
  { tab: "alerting", path: ALERTING, failed: "Could not load the alerting settings.", form: "Global silence", answer: { global_silence: { enabled: false } } },
  { tab: "monitordefaults", path: MON_DEFAULTS, failed: "Could not load the monitor defaults.", form: "Applied to newly-created monitors", answer: { interval_seconds: 30 } },
  { tab: "email", path: MAIL, failed: "Could not load the email settings.", form: "Email (SMTP)", answer: { enabled: false } },
];

describe("SettingsView: a failed read of an instance group is an error, never a form of defaults (iter-0230 E)", () => {
  for (const g of GROUPS) {
    for (const f of SERVER_FAILURES) {
      it(`${g.tab}: the read ${f.name} says it could not be loaded and shows no form`, async () => {
        const v = await mountOn(g.tab);
        f.answer(take("GET", g.path));
        await settle();
        expect(unhandled, "no unhandled rejection").toEqual([]);
        expect(vm(v).activeError, "the error line").toBe(g.failed);
        expect(v.text()).toContain(g.failed);
        expect(v.text(), "no form of defaults in place of the error").not.toContain(g.form);
        expect(v.text(), "and no endless Loading…").not.toContain("Loading…");
      });
    }
    it(`${g.tab}: an older read failing after a newer one answered is dropped`, async () => {
      const v = await mountOn(g.tab);
      const older = take("GET", g.path);
      vm(v).tab = "security";
      await flushPromises();
      vm(v).tab = g.tab;
      await flushPromises();
      take("GET", g.path).resolve(ok(g.answer));
      await flushPromises();
      older.reject(rejected());
      await settle();
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).activeError).toBe("");
      expect(v.text(), "the newer answer's form").toContain(g.form);
    });
  }

  it("authentication: the login policy's read failing says so and shows no policy of defaults; SSO is unaffected", async () => {
    for (const f of SERVER_FAILURES) {
      const v = await mountOn("authentication");
      take("GET", OIDC).resolve(ok({ configured: false, enabled: false, scopes: ["openid"] }));
      f.answer(take("GET", AUTH_POLICY));
      await settle();
      expect(unhandled, `${f.name}: no unhandled rejection`).toEqual([]);
      expect(vm(v).activeError, f.name).toBe("Could not load the login policy.");
      expect(v.text(), `${f.name}: no policy of defaults`).not.toContain("Login policy");
      expect(v.text(), `${f.name}: SSO is shown`).toContain("Single sign-on (OIDC)");
      v.unmount();
      w = null;
      pending = [];
    }
  });

  it("authentication: the SSO configuration's read failing is said in the SSO block's line", async () => {
    for (const f of SERVER_FAILURES) {
      const v = await mountOn("authentication");
      take("GET", AUTH_POLICY).resolve(ok({ min_password_len: 12 }));
      f.answer(take("GET", OIDC));
      await settle();
      expect(unhandled, `${f.name}: no unhandled rejection`).toEqual([]);
      expect(vm(v).oidc.error, f.name).toBe("Could not load the authentication settings.");
      expect(v.text()).toContain("Could not load the authentication settings.");
      expect(v.text(), `${f.name}: no SSO form`).not.toContain("Single sign-on (OIDC)");
      expect(v.text(), `${f.name}: the policy is shown`).toContain("Login policy");
      v.unmount();
      w = null;
      pending = [];
    }
  });

  it("authentication: a 403 on the SSO configuration still says global-admin rights are needed", async () => {
    const v = await mountOn("authentication");
    take("GET", AUTH_POLICY).resolve(ok({ min_password_len: 12 }));
    take("GET", OIDC).resolve(fail(403, { error: "forbidden" }));
    await settle();
    expect(v.text()).toContain("You need global-admin rights to manage authentication.");
  });
});
