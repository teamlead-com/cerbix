import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import SettingsView from "@/views/SettingsView.vue";

// iter-0220: Settings → API tokens and Webhooks across an organization switch. What is pinned: the
// lists, their notes, their forms and a revealed secret belong to ONE organization — on a switch they
// are dropped at once, before the new organization's answer, and no answer, error or `finally` of a
// request of the previous organization (a read, an issued token, a created webhook, a toggle)
// changes the current one. The answers are promises the test resolves by hand, in reverse order.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routeQuery = vi.hoisted(() => ({ tab: "tokens" }));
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
    isGlobalAdmin: false,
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
          projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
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
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
}
let pending: Pending[] = [];
const TOKENS = "/api/v1/organizations/{orgID}/tokens";
const WEBHOOKS = "/api/v1/organizations/{orgID}/webhooks";
const WEBHOOK = "/api/v1/webhooks/{webhookID}";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    return new Promise((resolve, reject) => {
      pending.push({ method, path, key: p.orgID ?? p.webhookID ?? p.tokenID ?? p.projectID ?? "", resolve, reject });
    });
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { ok: false, status } });

const token = (id: string, name: string) => ({ id, name, role: "viewer", actions: null });
const hook = (id: string, url: string) => ({ id, url, enabled: true });

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const tokenNames = (w: VueWrapper) => w.findAll('[data-testid="token-row"]').map((r) => r.attributes("data-name"));
const button = (w: VueWrapper, text: string) => w.findAll("button").find((b) => norm(b.text()) === text)!;

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  wsHolder.value = null;
  routeQuery.tab = "tokens";
  apiMock.GET.mockImplementation(deferredCall("GET"));
  apiMock.POST.mockImplementation(deferredCall("POST"));
  apiMock.PATCH.mockImplementation(deferredCall("PATCH"));
  apiMock.DELETE.mockImplementation(deferredCall("DELETE"));
});
afterEach(() => {
  w?.unmount();
  w = null;
});

async function mountView(): Promise<VueWrapper> {
  w = mount(SettingsView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  return w;
}
/** The workspace commits organization B with its own project, as `selectOrg` does in one patch. */
async function switchToB() {
  Object.assign(ws(), { orgId: "oB", projectId: "pB", orgName: "Bravo", projectName: "beta", projects: [{ id: "pB", name: "beta", slug: "beta" }] });
  await flushPromises();
}

describe("SettingsView · API tokens across an organization switch (iter-0220)", () => {
  it("switching drops A's tokens, note, form and revealed secret at once, before B answers", async () => {
    const v = await mountView();
    take("GET", TOKENS, "oA").resolve(ok([token("t-a", "alpha-bot")]));
    await flushPromises();
    expect(tokenNames(v)).toEqual(["alpha-bot"]);
    await button(v, "Issue token").trigger("click");
    vm(v).tokenForm.name = "half-typed";
    vm(v).tokenForm.project_id = "pA";
    vm(v).tokenFormError = "refused for A";
    vm(v).revealedSecret = { kind: "API token", value: "cbx_secret_of_A" };
    await flushPromises();

    await switchToB();
    expect(tokenNames(v), "no token of A").toEqual([]);
    expect(v.text()).not.toContain("cbx_secret_of_A");
    expect(vm(v).showTokenAdd).toBe(false);
    expect(vm(v).tokenForm.name).toBe("");
    expect(vm(v).tokenForm.project_id).toBe("");
    expect(vm(v).tokenFormError).toBe("");
    take("GET", TOKENS, "oB").resolve(ok([token("t-b", "beta-bot")]));
    await flushPromises();
    expect(tokenNames(v)).toEqual(["beta-bot"]);
  });

  it("A → B with answers in reverse order (B, then A): A's late list or refusal never lands on B", async () => {
    const v = await mountView();
    const readA = take("GET", TOKENS, "oA");
    await switchToB();
    take("GET", TOKENS, "oB").resolve(ok([token("t-b", "beta-bot")]));
    await flushPromises();
    expect(tokenNames(v)).toEqual(["beta-bot"]);

    readA.resolve(fail(403, { error: "forbidden" }));
    await flushPromises();
    expect(vm(v).tokensError, "no refusal of A on B").toBe("");
    expect(v.text()).not.toContain("You need org-admin rights to manage API tokens.");
    expect(tokenNames(v)).toEqual(["beta-bot"]);
  });

  it("A's late list does not replace B's", async () => {
    const v = await mountView();
    const readA = take("GET", TOKENS, "oA");
    await switchToB();
    take("GET", TOKENS, "oB").resolve(ok([token("t-b", "beta-bot")]));
    await flushPromises();
    readA.resolve(ok([token("t-a", "alpha-bot")]));
    await flushPromises();
    expect(tokenNames(v)).toEqual(["beta-bot"]);
  });

  it("a previous organization's load that ends first does not end the current one's loading", async () => {
    const v = await mountView();
    const readA = take("GET", TOKENS, "oA");
    await switchToB();
    readA.resolve(ok([]));
    await flushPromises();
    expect(vm(v).loading, "B is still loading").toBe(true);
    expect(v.text()).not.toContain("No tokens yet.");
    take("GET", TOKENS, "oB").resolve(ok([]));
    await flushPromises();
    expect(vm(v).loading).toBe(false);
  });

  it("a token issued for A that answers after the switch is not listed, revealed or allowed to end B's Issuing…", async () => {
    const v = await mountView();
    take("GET", TOKENS, "oA").resolve(ok([]));
    await flushPromises();
    await button(v, "Issue token").trigger("click");
    vm(v).tokenForm.name = "alpha-bot";
    await flushPromises();
    await v.get('[data-testid="token-create"]').trigger("click");
    await flushPromises();
    const issueA = take("POST", TOKENS, "oA");

    await switchToB();
    take("GET", TOKENS, "oB").resolve(ok([token("t-b", "beta-bot")]));
    await flushPromises();
    // B's own token is being issued when A's answer lands.
    await button(v, "Issue token").trigger("click");
    vm(v).tokenForm.name = "beta-new";
    await flushPromises();
    await v.get('[data-testid="token-create"]').trigger("click");
    await flushPromises();
    const issueB = take("POST", TOKENS, "oB");

    issueA.resolve(ok({ api_token: token("t-a", "alpha-bot"), token: "cbx_secret_of_A" }));
    await flushPromises();
    expect(tokenNames(v)).toEqual(["beta-bot"]);
    expect(v.text()).not.toContain("cbx_secret_of_A");
    expect(vm(v).revealedSecret).toBeNull();
    expect(vm(v).tokenBusy, "B's token is still being issued").toBe(true);
    expect(vm(v).tokenForm.name, "B's form stays").toBe("beta-new");

    issueB.resolve(fail(400, { error: "refused for B" }));
    await flushPromises();
    expect(vm(v).tokenBusy).toBe(false);
    expect(vm(v).tokenFormError).toBe("refused for B");
  });
});

describe("SettingsView · webhooks across an organization switch (iter-0220)", () => {
  beforeEach(() => {
    routeQuery.tab = "webhooks";
  });

  it("A → B with answers in reverse order: A's late webhooks never replace B's, and the switch empties the list at once", async () => {
    const v = await mountView();
    take("GET", WEBHOOKS, "oA").resolve(ok([hook("h-a", "https://a.example/hook")]));
    await flushPromises();
    expect(v.text()).toContain("https://a.example/hook");
    // A second read of A (a refused toggle's reload) is out when the user moves on.
    void vm(v).loadWebhooks();
    const readA = take("GET", WEBHOOKS, "oA");

    await switchToB();
    expect(vm(v).webhooks, "no webhook of A").toEqual([]);
    expect(v.text()).not.toContain("https://a.example/hook");
    take("GET", WEBHOOKS, "oB").resolve(ok([hook("h-b", "https://b.example/hook")]));
    await flushPromises();
    readA.resolve(ok([hook("h-a", "https://a.example/hook")]));
    await flushPromises();
    expect(v.text()).toContain("https://b.example/hook");
    expect(v.text()).not.toContain("https://a.example/hook");
  });

  it("a toggle of A's webhook refused after the switch leaves no note on B and reads nothing again", async () => {
    const v = await mountView();
    take("GET", WEBHOOKS, "oA").resolve(ok([hook("h-a", "https://a.example/hook")]));
    await flushPromises();
    await v.get('[aria-label="Disable webhook"]').trigger("click");
    const toggleA = take("PATCH", WEBHOOK, "h-a");

    await switchToB();
    take("GET", WEBHOOKS, "oB").resolve(ok([hook("h-b", "https://b.example/hook")]));
    await flushPromises();
    toggleA.resolve(fail(403, { error: "refused for A" }));
    await flushPromises();
    expect(vm(v).webhooksError, "no note of A on B").toBe("");
    expect(pending.filter((p) => p.path === WEBHOOKS), "no re-read triggered by A's answer").toEqual([]);
    expect(v.text()).toContain("https://b.example/hook");
  });

  it("a webhook created for A that answers after the switch is not listed and reveals no secret", async () => {
    const v = await mountView();
    take("GET", WEBHOOKS, "oA").resolve(ok([]));
    await flushPromises();
    await button(v, "Add webhook").trigger("click");
    vm(v).webhookForm.url = "https://a.example/new";
    await flushPromises();
    await button(v, "Create").trigger("click");
    await flushPromises();
    const createA = take("POST", WEBHOOKS, "oA");

    await switchToB();
    expect(vm(v).webhookBusy).toBe(false);
    expect(vm(v).webhookForm.url).toBe("");
    take("GET", WEBHOOKS, "oB").resolve(ok([hook("h-b", "https://b.example/hook")]));
    await flushPromises();
    createA.resolve(ok({ ...hook("h-a2", "https://a.example/new"), secret: "whsec_of_A" }));
    await flushPromises();
    expect(v.text()).not.toContain("https://a.example/new");
    expect(v.text()).not.toContain("whsec_of_A");
    expect((vm(v).webhooks as Obj[]).map((h) => h.id)).toEqual(["h-b"]);
  });
});
