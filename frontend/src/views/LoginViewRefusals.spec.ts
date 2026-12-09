import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import LoginView from "@/views/LoginView.vue";

// iter-0232 (D-0297) item 12, the sweep of every view for a refusal shown as a lack of rights: the
// login page said "Invalid email or password." for EVERY refused sign-in that was not a two-factor
// prompt — a 429 ("too many login attempts", where retrying the right password only extends the
// lock-out), a 400, a 415, a 500. Only a 401 is about the credentials; any other refusal says the
// server's own sentence, or that the sign-in could not be completed.

vi.mock("vue-router", () => ({
  useRoute: () => ({ query: {} }),
  useRouter: () => ({ push: vi.fn() }),
}));
vi.mock("@/composables/useTheme", () => ({ useTheme: () => ({ toggle: vi.fn() }) }));
vi.mock("@/stores/branding", () => ({ useBranding: () => ({ productName: "cerbix", footerText: "", supportUrl: "" }) }));
vi.mock("@/stores/session", () => ({ useSession: () => ({ fetchMe: vi.fn() }) }));
vi.mock("@/components/BrandMark.vue", () => ({ default: { name: "BrandMark", template: "<span />" } }));

const CONFIG = { local: true, oidc: false, password_reset: false };
let loginAnswer: () => Response;
beforeEach(() => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      if (url === "/auth/config") return new Response(JSON.stringify(CONFIG), { status: 200, headers: { "Content-Type": "application/json" } });
      return loginAnswer();
    }),
  );
});
afterEach(() => {
  vi.unstubAllGlobals();
});

const json = (status: number, body: unknown) => () => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const empty = (status: number) => () => new Response(null, { status });

async function signIn(): Promise<string> {
  const w = mount(LoginView, { global: { stubs: { RouterLink: { template: "<a><slot /></a>" } } } });
  await flushPromises();
  await w.get('input[type="email"], input[autocomplete="username"]').setValue("ada@example.com");
  await w.get('input[type="password"]').setValue("correct horse");
  await w.get("form").trigger("submit");
  await flushPromises();
  return w.text();
}

describe("LoginView: only a 401 says the credentials are wrong (iter-0232 item 12)", () => {
  it("a 401 says invalid email or password", async () => {
    loginAnswer = empty(401);
    expect(await signIn()).toContain("Invalid email or password.");
  });

  const OTHER: { name: string; answer: () => Response; want: string }[] = [
    { name: "a 429 with the server's sentence", answer: json(429, { error: "too many login attempts, try again later" }), want: "too many login attempts, try again later" },
    { name: "a 500 with the server's sentence", answer: json(500, { error: "internal error" }), want: "internal error" },
    { name: "an empty 502", answer: empty(502), want: "Could not sign in." },
    { name: "a 400 with the server's sentence", answer: json(400, { error: "invalid JSON body" }), want: "invalid JSON body" },
  ];
  for (const o of OTHER) {
    it(`${o.name} is said as it is, never as wrong credentials`, async () => {
      loginAnswer = o.answer;
      const text = await signIn();
      expect(text).toContain(o.want);
      expect(text).not.toContain("Invalid email or password.");
    });
  }
});
