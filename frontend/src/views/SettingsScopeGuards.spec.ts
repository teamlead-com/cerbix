import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import ProjectGatePolicy from "@/components/settings/ProjectGatePolicy.vue";
import SettingsView from "@/views/SettingsView.vue";

// iter-0220 review: what the organization switch of SettingsView still let through. What is pinned:
// the release-gate panel is never managed without a project; a load whose workspace read answers
// after an organization switch reads nothing more and clears nothing the current organization holds;
// a self-change of one's project membership whose /me answers after a switch of organization or
// project changes nothing, and its notice goes at a switch; a token or webhook of the previous
// organization created after the switch shows no secret, but a note naming where it was created.
// Answers are promises the test resolves by hand, in reverse order (the model is
// SettingsOrgSwitch.spec.ts).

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
const sessionState = vi.hoisted(() => ({
  projectAdmin: false,
  fetchMe: null as null | ((...a: unknown[]) => unknown),
}));
vi.mock("@/stores/session", () => ({
  useSession: () => ({
    canProjectWrite: () => true,
    isOrgAdmin: () => true,
    canProjectAdmin: () => sessionState.projectAdmin,
    isGlobalAdmin: false,
    totpEnabled: false,
    memberships: [],
    user: { id: "u-admin", email: "admin@example.com" },
    telephonyEnabled: false,
    fetchMe: (...a: unknown[]) => sessionState.fetchMe!(...a),
  }),
}));
const wsHolder = vi.hoisted(() => ({ value: null as null | Record<string, unknown>, init: null as null | ((...a: unknown[]) => unknown) }));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  return {
    useWorkspace: () => {
      if (!wsHolder.value) {
        wsHolder.value = reactive({
          init: (...a: unknown[]) => wsHolder.init!(...a),
          orgId: "oA",
          projectId: "pA",
          orgName: "Acme",
          projectName: "alpha",
          projects: [
            { id: "pA", name: "alpha", slug: "alpha" },
            { id: "pA2", name: "alpha-two", slug: "alpha-two" },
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
}
let pending: Pending[] = [];
const TOKENS = "/api/v1/organizations/{orgID}/tokens";
const WEBHOOKS = "/api/v1/organizations/{orgID}/webhooks";
function deferredCall(method: string) {
  return (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
    const p = opts?.params?.path ?? {};
    return new Promise((resolve) => {
      pending.push({ method, path, key: p.orgID ?? p.webhookID ?? p.tokenID ?? p.projectID ?? "", resolve });
    });
  };
}
function take(method: string, path: string, key: string): Pending {
  const i = pending.findIndex((p) => p.method === method && p.path === path && p.key === key);
  expect(i, `a pending ${method} ${path} for ${key}`).toBeGreaterThanOrEqual(0);
  return pending.splice(i, 1)[0];
}
function deferred<T = void>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}
const ok = (data: unknown) => ({ data, error: undefined, response: { ok: true, status: 200 } });
const token = (id: string, name: string) => ({ id, name, role: "viewer", actions: null });
const hook = (id: string, url: string) => ({ id, url, enabled: true });

const ws = () => wsHolder.value as Obj;
const vm = (w: VueWrapper) => w.vm as unknown as Obj;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const button = (w: VueWrapper, text: string) => w.findAll("button").find((b) => norm(b.text()) === text)!;
const notice = (w: VueWrapper) => w.find('[data-testid="stale-creation-notice"]');

let w: VueWrapper | null = null;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  pending = [];
  wsHolder.value = null;
  wsHolder.init = () => Promise.resolve();
  sessionState.projectAdmin = false;
  sessionState.fetchMe = async () => true;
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
async function switchToB() {
  Object.assign(ws(), { orgId: "oB", projectId: "pB", orgName: "Bravo", projectName: "beta", projects: [{ id: "pB", name: "beta", slug: "beta" }] });
  await flushPromises();
}

describe("SettingsView · Release gate without a project (iter-0220 review)", () => {
  it("the gate panel is not managed when the workspace has no project, whatever the session says", async () => {
    routeQuery.tab = "gatepolicy";
    sessionState.projectAdmin = true;
    wsHolder.init = () => {
      Object.assign(ws(), { projectId: "", projects: [] });
      return Promise.resolve();
    };
    const v = await mountView();
    expect(vm(v).tab).toBe("gatepolicy");
    const panel = v.findComponent(ProjectGatePolicy);
    expect(panel.exists()).toBe(true);
    expect(panel.props("canManage"), "no project, nothing to manage").toBe(false);
    expect(pending.filter((p) => p.path.includes("/gate/") && p.key === ""), "no gate read for an empty project id").toEqual([]);
    expect(panel.find('[data-testid="project-gate-no-project"]').exists()).toBe(true);
  });
});

describe("SettingsView · a load whose workspace read answers after a switch (iter-0220 review)", () => {
  it("A's load resumed after B's has run reads nothing and does not drop B's revealed secret", async () => {
    const initA = deferred();
    let calls = 0;
    wsHolder.init = () => (++calls === 1 ? initA.promise : Promise.resolve());
    const v = await mountView();
    expect(pending, "A's load is still reading the workspace").toEqual([]);

    await switchToB();
    take("GET", TOKENS, "oB").resolve(ok([token("t-b", "beta-bot")]));
    await flushPromises();
    expect(vm(v).loading).toBe(false);
    // B's token was just issued; its one-time secret is on screen.
    vm(v).revealedSecret = { kind: "API token", value: "cbx_secret_of_B" };
    await flushPromises();

    initA.resolve();
    await flushPromises();
    expect(vm(v).revealedSecret, "B's secret is still shown").toEqual({ kind: "API token", value: "cbx_secret_of_B" });
    expect(v.text()).toContain("cbx_secret_of_B");
    expect(pending.filter((p) => p.path === TOKENS), "A's resumed load reads nothing").toEqual([]);
    expect(vm(v).loading).toBe(false);
  });
});

describe("SettingsView · a self-change of project membership across a switch (iter-0220 review)", () => {
  function deferFetchMe() {
    const me = deferred<boolean>();
    const fetchMe = vi.fn(() => me.promise);
    sessionState.fetchMe = fetchMe;
    const init = vi.fn(() => Promise.resolve());
    wsHolder.init = init;
    return { me, init };
  }

  it("/me answering after an organization switch changes nothing: no notice, no workspace re-read, the tab stays", async () => {
    const v = await mountView();
    take("GET", TOKENS, "oA").resolve(ok([]));
    await flushPromises();
    const { me, init } = deferFetchMe();
    const done = vm(v).onProjectMembersSelfChanged();

    await switchToB();
    take("GET", TOKENS, "oB").resolve(ok([]));
    await flushPromises();
    init.mockClear();
    // After the change, nothing reaches A's project any more (memberships are empty).
    me.resolve(true);
    await done;
    await flushPromises();
    expect(vm(v).selfNotice, "no notice about A's project on B").toBe("");
    expect(init, "B's workspace is not re-read for A's change").not.toHaveBeenCalled();
    expect(vm(v).tab).toBe("tokens");
  });

  it("/me answering after a project switch in the same organization changes nothing", async () => {
    const v = await mountView();
    take("GET", TOKENS, "oA").resolve(ok([]));
    await flushPromises();
    const { me, init } = deferFetchMe();
    const done = vm(v).onProjectMembersSelfChanged();

    ws().projectId = "pA2";
    ws().projectName = "alpha-two";
    await flushPromises();
    me.resolve(true);
    await done;
    await flushPromises();
    expect(vm(v).selfNotice).toBe("");
    expect(init).not.toHaveBeenCalled();
    expect(vm(v).tab).toBe("tokens");
  });

  it("the notice about one's own access goes at an organization switch and at a project switch", async () => {
    const v = await mountView();
    take("GET", TOKENS, "oA").resolve(ok([]));
    await flushPromises();
    vm(v).selfNotice = "You no longer manage the members of alpha. Your other access is unchanged.";
    await flushPromises();
    expect(v.find('[data-testid="self-notice"]').exists()).toBe(true);

    ws().projectId = "pA2";
    await flushPromises();
    expect(vm(v).selfNotice, "gone at a project switch").toBe("");

    vm(v).selfNotice = "You no longer have access to alpha-two.";
    await flushPromises();
    await switchToB();
    expect(vm(v).selfNotice, "gone at an organization switch").toBe("");
    expect(v.find('[data-testid="self-notice"]').exists()).toBe(false);
  });
});

describe("SettingsView · a token or webhook of A created after the switch (iter-0220 review)", () => {
  it("a token issued for A that answers after the switch shows no secret but names Acme and asks to revoke and reissue", async () => {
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
    issueA.resolve(ok({ api_token: token("t-a", "alpha-bot"), token: "cbx_secret_of_A" }));
    await flushPromises();

    expect(v.text()).not.toContain("cbx_secret_of_A");
    expect(vm(v).revealedSecret).toBeNull();
    expect(notice(v).exists(), "a note says what happened").toBe(true);
    const text = norm(notice(v).text());
    expect(text).toContain('API token "alpha-bot" was created in Acme');
    expect(text).toContain("revoke it and issue a new one in Acme");
    expect(text).not.toContain("cbx_secret_of_A");
    await notice(v).get("button").trigger("click");
    expect(notice(v).exists(), "Dismiss removes it").toBe(false);
  });

  it("a webhook created for A that answers after the switch shows no signing secret but names Acme and asks to recreate it", async () => {
    routeQuery.tab = "webhooks";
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
    take("GET", WEBHOOKS, "oB").resolve(ok([hook("h-b", "https://b.example/hook")]));
    await flushPromises();
    createA.resolve(ok({ ...hook("h-a2", "https://a.example/new"), secret: "whsec_of_A" }));
    await flushPromises();

    expect(v.text()).not.toContain("whsec_of_A");
    expect(notice(v).exists()).toBe(true);
    const text = norm(notice(v).text());
    expect(text).toContain("A webhook was created in Acme");
    expect(text).toContain("delete it and create a new one in Acme");
  });
});
