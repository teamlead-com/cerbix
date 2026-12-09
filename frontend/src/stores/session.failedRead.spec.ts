import { createPinia, setActivePinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { api } from "@/api/client";
import { useSession } from "@/stores/session";

vi.mock("@/api/client", () => ({ api: { GET: vi.fn() } }));

// iter-0232 (D-0297) item 11: GET /api/v1/me answered 200 WITHOUT a body was taken for "signed out" —
// and so was every other answer that carried no session (a 500, an empty 502) — clearing the person,
// their memberships and their phone state. Only a 401 says the session is gone. Any other answer that
// is not the session, and a rejected request, is a failed read: what is known stays, the call never
// throws, and with nothing known yet `loaded` stays false, so the router reads it again instead of
// treating the visitor as signed out.

const ME = {
  user: { id: "u1", email: "u@example.com" },
  memberships: [{ org_id: "o1", project_id: null, role: "org_admin" }],
  totp_enabled: true,
  phone: { number_masked: "+90•••••6869", verified: true, language: "tr-TR" },
  telephony_enabled: true,
  telephony_can_call: true,
  telephony_voice_language: "en-GB",
};

function answer(status: number, data: unknown) {
  vi.mocked(api.GET).mockResolvedValueOnce({ data, response: new Response(null, { status }) } as never);
}

const FAILED_READS: { name: string; arrange: () => void }[] = [
  { name: "a 200 without a body", arrange: () => answer(200, undefined) },
  { name: "a 500", arrange: () => vi.mocked(api.GET).mockResolvedValueOnce({ error: { error: "internal error" }, response: new Response(null, { status: 500 }) } as never) },
  { name: "an empty 502", arrange: () => answer(502, undefined) },
  { name: "an empty 403", arrange: () => answer(403, undefined) },
  // iter-0232 round 3, item 14: a 200 whose body carries no person is not the session either.
  { name: "a 200 whose body has no user", arrange: () => answer(200, { memberships: [] }) },
  { name: "a 200 whose user is null", arrange: () => answer(200, { user: null, memberships: [] }) },
  // iter-0232 round 4, item 19: a person is someone with an id — a non-empty string. A user whose id is
  // empty, not a string, or absent names no one, so it is a failed read too, never a sign-in.
  { name: "a 200 whose user's id is empty", arrange: () => answer(200, { user: { id: "", email: "u@example.com" }, memberships: [] }) },
  { name: "a 200 whose user's id is a number", arrange: () => answer(200, { user: { id: 42, email: "u@example.com" }, memberships: [] }) },
  { name: "a 200 whose user has no id", arrange: () => answer(200, { user: { email: "u@example.com" }, memberships: [] }) },
  { name: "a 200 whose user is not an object", arrange: () => answer(200, { user: "u1", memberships: [] }) },
  { name: "a 502 whose body is empty text", arrange: () => vi.mocked(api.GET).mockResolvedValueOnce({ error: "", response: new Response(null, { status: 502 }) } as never) },
  { name: "a rejected request", arrange: () => vi.mocked(api.GET).mockRejectedValueOnce(new TypeError("Failed to fetch")) },
];

describe("session.fetchMe — a failed read is not a sign-out (iter-0232 item 11)", () => {
  beforeEach(() => {
    setActivePinia(createPinia());
    vi.mocked(api.GET).mockReset();
  });

  for (const f of FAILED_READS) {
    it(`signed in, then ${f.name}: still signed in, with everything it knew`, async () => {
      const s = useSession();
      answer(200, ME);
      expect(await s.fetchMe()).toBe(true);
      f.arrange();
      expect(await s.fetchMe(), "still signed in").toBe(true);
      expect(s.loaded).toBe(true);
      expect(s.user?.id).toBe("u1");
      expect(s.memberships).toHaveLength(1);
      expect(s.totpEnabled).toBe(true);
      expect(s.phone?.number_masked).toBe("+90•••••6869");
      expect(s.telephonyEnabled).toBe(true);
      expect(s.telephonyCanCall).toBe(true);
      expect(s.telephonyVoiceLanguage).toBe("en-GB");
    });

    it(`nothing known yet, then ${f.name}: the session stays unknown (loaded false), never "signed out"`, async () => {
      const s = useSession();
      f.arrange();
      expect(await s.fetchMe()).toBe(false);
      expect(s.loaded, "the session is not known").toBe(false);
      expect(s.user).toBeNull();
    });
  }

  it("a 401 still signs out", async () => {
    const s = useSession();
    answer(200, ME);
    await s.fetchMe();
    answer(401, undefined);
    expect(await s.fetchMe()).toBe(false);
    expect(s.loaded).toBe(true);
    expect(s.user).toBeNull();
    expect(s.memberships).toEqual([]);
    expect(s.phone).toBeNull();
  });
});

// iter-0232 round 4, item 19: two reads of the session can overlap (the router's read and a re-read after
// a telephony save, a sign-in's read and a guard's). Only the newest call's answer is the session: an
// older call answered after a newer one was SENT changes nothing, whichever order the answers come in.
describe("session.fetchMe — only the newest read is applied (iter-0232 round 4, item 19)", () => {
  beforeEach(() => {
    setActivePinia(createPinia());
    vi.mocked(api.GET).mockReset();
  });

  function hold(): { resolve: (status: number, data: unknown) => void } {
    let release!: (v: unknown) => void;
    vi.mocked(api.GET).mockImplementationOnce(() => new Promise((r) => (release = r)) as never);
    return { resolve: (status, data) => release({ data, response: new Response(null, { status }) }) };
  }
  const OTHER = { ...ME, user: { id: "u2", email: "other@example.com" }, memberships: [], totp_enabled: false };

  it("an older read answered last does not replace the newer one's person", async () => {
    const s = useSession();
    const older = hold();
    const newer = hold();
    const first = s.fetchMe();
    const second = s.fetchMe();
    newer.resolve(200, OTHER);
    expect(await second).toBe(true);
    older.resolve(200, ME);
    expect(await first, "the stale call answers what the store knows").toBe(true);
    expect(s.user?.id).toBe("u2");
    expect(s.memberships).toEqual([]);
    expect(s.totpEnabled).toBe(false);
  });

  it("an older 401 answered last does not sign out the person the newer read found", async () => {
    const s = useSession();
    const older = hold();
    const newer = hold();
    const first = s.fetchMe();
    const second = s.fetchMe();
    newer.resolve(200, ME);
    await second;
    older.resolve(401, undefined);
    expect(await first).toBe(true);
    expect(s.user?.id).toBe("u1");
    expect(s.loaded).toBe(true);
  });

  it("an older person answered last does not sign in again after the newer read's 401", async () => {
    const s = useSession();
    answer(200, ME);
    await s.fetchMe();
    const older = hold();
    const newer = hold();
    const first = s.fetchMe();
    const second = s.fetchMe();
    newer.resolve(401, undefined);
    expect(await second).toBe(false);
    older.resolve(200, ME);
    expect(await first).toBe(false);
    expect(s.user).toBeNull();
    expect(s.loaded).toBe(true);
  });

  it("answers in order: the newer one is applied", async () => {
    const s = useSession();
    const older = hold();
    const newer = hold();
    const first = s.fetchMe();
    const second = s.fetchMe();
    older.resolve(200, ME);
    await first;
    newer.resolve(200, OTHER);
    await second;
    expect(s.user?.id).toBe("u2");
  });
});
