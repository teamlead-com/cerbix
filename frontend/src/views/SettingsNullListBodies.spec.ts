import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { api } from "@/api/client";
import SettingsView from "@/views/SettingsView.vue";

// iter-0230 (D-0295) round 2, the coordinator's regression. The Go API writes an EMPTY list as JSON
// `null` (a nil slice), which the client answers as `data === null`; only a 2xx with no body at all
// (Content-Length 0, or 204) is `data === undefined`. A `null` list is the empty list — the tab's
// empty state, no error line, the add control — while a body-less 2xx stays a refused read. These
// cases go through the real client (openapi-fetch) with real `Response`s, so the two answers are told
// apart exactly as in the browser.

const fetchHolder = vi.hoisted(() => ({ route: null as null | ((url: URL, req: Request) => Response) }));
vi.mock("@/api/client", async () => {
  const createClient = (await vi.importActual<typeof import("openapi-fetch")>("openapi-fetch")).default;
  return {
    api: createClient({
      baseUrl: "http://cerbix.test",
      fetch: async (req: Request) => fetchHolder.route!(new URL(req.url), req),
    }),
  };
});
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
    fetchMe: async () => true,
  }),
}));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await vi.importActual<typeof import("vue")>("vue");
  const ws = reactive({
    init: () => Promise.resolve(),
    orgId: "oA",
    projectId: "pA",
    orgName: "Acme",
    projectName: "alpha",
    projects: [{ id: "pA", name: "alpha", slug: "alpha" }],
  });
  return { useWorkspace: () => ws };
});
vi.mock("@/stores/branding", () => ({ useBranding: () => ({ load: () => Promise.resolve() }) }));

type Obj = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

const JSON_HEADERS = { "Content-Type": "application/json" };
/** What the Go API writes for an empty list: the JSON literal `null`. */
const jsonNull = () => new Response("null", { status: 200, headers: JSON_HEADERS });
/** A 2xx with no body at all. */
const bodiless = () => new Response(null, { status: 200, headers: { "Content-Length": "0" } });
const forbidden = () => new Response(JSON.stringify({ error: "forbidden" }), { status: 403, headers: JSON_HEADERS });

const CHANNELS = /^\/api\/v1\/projects\/pA\/notification-channels$/;
const TOKENS = /^\/api\/v1\/organizations\/oA\/tokens$/;
const WEBHOOKS = /^\/api\/v1\/organizations\/oA\/webhooks$/;
/** `list` answers the list under test; the project's phone flags are refused (not what this is about). */
function serve(list: RegExp, answer: () => Response) {
  fetchHolder.route = (url) => {
    if (list.test(url.pathname)) return answer();
    return forbidden();
  };
}

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => void unhandled.push(e);
async function settle() {
  await flushPromises();
  await new Promise((r) => setTimeout(r, 0));
  await flushPromises();
}

let w: VueWrapper | null = null;
beforeEach(() => {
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
  await settle();
  return w;
}
const vm = (v: VueWrapper) => v.vm as unknown as Obj;
const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const hasButton = (v: VueWrapper, text: string) => v.findAll("button").some((b) => norm(b.text()) === text);

describe("the mock is the client's: `null` and no body are two different answers", () => {
  it("a JSON null body is `data === null`; a body-less 2xx is `data === undefined`", async () => {
    serve(TOKENS, jsonNull);
    const a = await api.GET("/api/v1/organizations/{orgID}/tokens", { params: { path: { orgID: "oA" } } });
    expect(a.data).toBeNull();
    expect(a.error).toBeUndefined();
    serve(TOKENS, bodiless);
    const b = await api.GET("/api/v1/organizations/{orgID}/tokens", { params: { path: { orgID: "oA" } } });
    expect(b.data).toBeUndefined();
    expect(b.error).toBeUndefined();
    expect(b.response.ok).toBe(true);
  });
});

const LISTS = [
  { tab: "channels", path: CHANNELS, failed: "Could not load the notification channels.", empty: "No channels yet", add: "Add channel" },
  { tab: "tokens", path: TOKENS, failed: "Could not load the API tokens.", empty: "No tokens yet.", add: "Issue token" },
  { tab: "webhooks", path: WEBHOOKS, failed: "Could not load the webhooks.", empty: "No webhooks yet.", add: "Add webhook" },
];

describe("SettingsView: a list answered with JSON null is the empty list (iter-0230 round 2)", () => {
  for (const l of LISTS) {
    it(`${l.tab}: a 200 with a null body shows the empty state, no error line, and the add control`, async () => {
      serve(l.path, jsonNull);
      const v = await mountOn(l.tab);
      expect(unhandled, "no unhandled rejection").toEqual([]);
      expect(vm(v).activeError, "no error line").toBe("");
      expect(v.text()).toContain(l.empty);
      expect(hasButton(v, l.add), `the "${l.add}" control`).toBe(true);
    });

    it(`${l.tab}: a 200 with no body at all is still a refused read`, async () => {
      serve(l.path, bodiless);
      const v = await mountOn(l.tab);
      expect(vm(v).activeError).toBe(l.failed);
      expect(v.text()).not.toContain(l.empty);
    });
  }
});

// The other side of the same rule, for the actions of item 10: a DELETE answers 204 with no body, and
// that is its success — the row goes, and nothing is said.
const noContent = () => new Response(null, { status: 204 });
const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200, headers: JSON_HEADERS });
describe("SettingsView: a delete answered 204 without a body succeeded (iter-0230 round 2, item 10)", () => {
  it("revoking a token answered 204 removes it and says nothing", async () => {
    fetchHolder.route = (url, req) => {
      if (TOKENS.test(url.pathname)) return json([{ id: "tk1", name: "ci-bot", role: "viewer", actions: null }]);
      if (req.method === "DELETE" && url.pathname === "/api/v1/tokens/tk1") return noContent();
      return forbidden();
    };
    const v = await mountOn("tokens");
    expect(v.findAll('[data-testid="token-row"]')).toHaveLength(1);
    await v.findAll("button").find((b) => norm(b.text()) === "Revoke")!.trigger("click");
    await settle();
    expect(vm(v).activeError).toBe("");
    expect(v.findAll('[data-testid="token-row"]')).toHaveLength(0);
  });

  it("deleting a webhook answered 204 removes it and says nothing", async () => {
    fetchHolder.route = (url, req) => {
      if (WEBHOOKS.test(url.pathname)) return json([{ id: "wh1", url: "https://hooks.example/one", enabled: true }]);
      if (req.method === "DELETE" && url.pathname === "/api/v1/webhooks/wh1") return noContent();
      return forbidden();
    };
    const v = await mountOn("webhooks");
    expect(v.text()).toContain("https://hooks.example/one");
    await v.findAll("button").find((b) => norm(b.text()) === "Delete")!.trigger("click");
    await settle();
    expect(vm(v).activeError).toBe("");
    expect(v.text()).not.toContain("https://hooks.example/one");
  });
});
