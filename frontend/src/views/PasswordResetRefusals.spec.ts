import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import ForgotPasswordView from "@/views/ForgotPasswordView.vue";
import ResetPasswordView from "@/views/ResetPasswordView.vue";

// iter-0232 round 2 (defects 3 and 4 of round 1's outside list): each refusal of the two password-reset
// pages is said in its own words.
//
// - The request page (POST /auth/local/reset/request) said "Could not reach the server. Try again." for
//   every refusal, a 429 included — although the server answered.
// - The confirm page (POST /auth/local/reset/confirm) said "This reset link is invalid or has expired."
//   for any refusal without a body (a 500, an empty 502), and the server's raw "invalid or expired reset
//   link" for the one case that sentence is about.
//
// The server (internal/auth/handlers_reset.go) answers a 429 "too many requests, try again later" on both
// paths, a 400 "invalid or expired reset link" for a token it does not know or that has expired, a 400
// for a bad body or a password the policy refuses, a 500 "internal error", and 204 / 200 on success.

const push = vi.fn();
vi.mock("vue-router", () => ({
  useRoute: () => ({ query: { token: "tok-1" } }),
  useRouter: () => ({ push }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
vi.mock("@/composables/useTheme", () => ({ useTheme: () => ({ toggle: vi.fn() }) }));
vi.mock("@/components/BrandMark.vue", () => ({ default: { name: "BrandMark", template: "<span />" } }));

let answer: () => Promise<Response>;
beforeEach(() => {
  push.mockReset();
  vi.stubGlobal("fetch", vi.fn(() => answer()));
});
afterEach(() => {
  vi.unstubAllGlobals();
});

const json = (status: number, body: unknown) => () =>
  Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }));
const empty = (status: number) => () => Promise.resolve(new Response(null, { status }));
const rejected = () => () => Promise.reject(new TypeError("Failed to fetch"));

const UNREACHABLE = "Could not reach the server. Try again.";
const TOO_MANY = "Too many attempts. Try again later.";
const LINK_DEAD = "This reset link is invalid or has expired.";

async function request(): Promise<string> {
  const w = mount(ForgotPasswordView);
  await w.get('input[type="email"]').setValue("ada@example.com");
  await w.get("form").trigger("submit");
  await flushPromises();
  return w.text();
}

async function confirm(): Promise<string> {
  const w = mount(ResetPasswordView);
  await w.get("#np").setValue("correct horse battery");
  await w.get("#cp").setValue("correct horse battery");
  await w.get("form").trigger("submit");
  await flushPromises();
  return w.text();
}

type Case = { name: string; answer: () => () => Promise<Response>; want: string; not?: string[] };

describe("ForgotPasswordView: each refusal in its own words", () => {
  const CASES: Case[] = [
    { name: "a 429 with the server's sentence", answer: () => json(429, { error: "too many requests, try again later" }), want: "too many requests, try again later" },
    { name: "a 429 without a body", answer: () => empty(429), want: TOO_MANY },
    { name: "a 500 with the server's sentence", answer: () => json(500, { error: "internal error" }), want: "Could not send the reset link. Try again." },
    { name: "an empty 502", answer: () => empty(502), want: "Could not send the reset link. Try again." },
    { name: "an empty 400", answer: () => empty(400), want: "Could not send the reset link. Try again." },
    { name: "a 400 with the server's sentence", answer: () => json(400, { error: "invalid JSON body" }), want: "invalid JSON body" },
    { name: "a rejected request", answer: rejected, want: UNREACHABLE },
  ];
  for (const c of CASES) {
    it(c.name, async () => {
      answer = c.answer();
      const text = await request();
      expect(text).toContain(c.want);
      if (c.want !== UNREACHABLE) expect(text, "the server answered").not.toContain(UNREACHABLE);
      expect(text, "no confirmation").not.toContain("a reset link is on its way");
    });
  }

  it("a 200 shows the confirmation, as before", async () => {
    answer = json(200, { ok: true });
    const text = await request();
    expect(text).toContain("a reset link is on its way");
    expect(text).not.toContain(UNREACHABLE);
    expect(text).not.toContain(TOO_MANY);
  });
});

describe("ResetPasswordView: \"invalid or has expired\" only for the server's answer about the link", () => {
  const CASES: Case[] = [
    { name: "the server's 400 about the link", answer: () => json(400, { error: "invalid or expired reset link" }), want: LINK_DEAD },
    { name: "a 429 with the server's sentence", answer: () => json(429, { error: "too many requests, try again later" }), want: "too many requests, try again later" },
    { name: "a 429 without a body", answer: () => empty(429), want: TOO_MANY },
    { name: "a 500 with the server's sentence", answer: () => json(500, { error: "internal error" }), want: "Could not set the new password. Try again." },
    { name: "an empty 500", answer: () => empty(500), want: "Could not set the new password. Try again." },
    { name: "an empty 502", answer: () => empty(502), want: "Could not set the new password. Try again." },
    { name: "an empty 400", answer: () => empty(400), want: "Could not set the new password. Try again." },
    { name: "a 400 about the password", answer: () => json(400, { error: "new password too short" }), want: "new password too short" },
    { name: "a rejected request", answer: rejected, want: UNREACHABLE },
  ];
  for (const c of CASES) {
    it(c.name, async () => {
      answer = c.answer();
      const text = await confirm();
      expect(text).toContain(c.want);
      if (c.want !== LINK_DEAD) expect(text, "not about the link").not.toContain(LINK_DEAD);
      expect(text, "no raw server code").not.toContain("invalid or expired reset link");
      expect(push).not.toHaveBeenCalled();
    });
  }

  it("a 204 goes to the sign-in page, as before", async () => {
    answer = empty(204);
    await confirm();
    expect(push).toHaveBeenCalledWith({ name: "login", query: { reset: "1" } });
  });
});
