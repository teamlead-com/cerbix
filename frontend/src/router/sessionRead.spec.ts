import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// iter-0232 (D-0297) item 11: the router's first read of the session. A read of /api/v1/me that
// failed — any answer but the session or a 401, or a rejected request — is not a sign-out: a protected
// page is never bounced to the login page for it. The guard reads the session again, with a growing
// pause, and lets the navigation through once it is known; a public page does not wait for it.
// The session store is a double: `fetchMe` leaves `loaded` false while the read "fails".

const session = vi.hoisted(() => ({
  loaded: false,
  isAuthed: false,
  isGlobalAdmin: false,
  fetchMe: vi.fn(),
}));
vi.mock("@/stores/session", () => ({ useSession: () => session }));
vi.mock("@/views/LoginView.vue", () => ({ default: { name: "LoginView", template: "<div />" } }));
vi.mock("@/views/DashboardView.vue", () => ({ default: { name: "DashboardView", template: "<div />" } }));
vi.mock("@/views/IncidentsView.vue", () => ({ default: { name: "IncidentsView", template: "<div />" } }));

import { router } from "@/router";

beforeEach(() => {
  vi.useFakeTimers();
  session.loaded = false;
  session.isAuthed = false;
  session.fetchMe.mockReset();
});
afterEach(() => {
  vi.useRealTimers();
});

/** `fetchMe` that fails `failures` times (the session stays unknown), then answers signed in. */
function failThenSignIn(failures: number) {
  let n = 0;
  session.fetchMe.mockImplementation(async () => {
    n += 1;
    if (n <= failures) return false;
    session.loaded = true;
    session.isAuthed = true;
    return true;
  });
}

describe("router — a failed session read is not a sign-out (iter-0232 item 11)", () => {
  it("a protected page waits for the session, reads it again, and opens once it is known — never the login page", async () => {
    failThenSignIn(3);
    let settled = false;
    const nav = router.push("/incidents").then(() => (settled = true));
    await vi.advanceTimersByTimeAsync(0);
    expect(session.fetchMe).toHaveBeenCalledTimes(1);
    expect(settled, "no navigation while the session is unknown").toBe(false);
    expect(router.currentRoute.value.name, "not the login page").not.toBe("login");
    await vi.advanceTimersByTimeAsync(10_000);
    await nav;
    expect(session.fetchMe).toHaveBeenCalledTimes(4);
    expect(router.currentRoute.value.name).toBe("incidents");
  });

  it("the pause between reads grows and is bounded", async () => {
    failThenSignIn(1_000_000);
    void router.push("/");
    await vi.advanceTimersByTimeAsync(0);
    expect(session.fetchMe).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(499);
    expect(session.fetchMe, "not before the first pause").toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(session.fetchMe).toHaveBeenCalledTimes(2);
    // 1 s, 2 s, 4 s, then every 5 s.
    await vi.advanceTimersByTimeAsync(1_000 + 2_000 + 4_000);
    expect(session.fetchMe).toHaveBeenCalledTimes(5);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(session.fetchMe).toHaveBeenCalledTimes(6);
    expect(router.currentRoute.value.name, "never the login page").not.toBe("login");
    // End the loop: the next read knows the session.
    session.fetchMe.mockImplementation(async () => {
      session.loaded = true;
      session.isAuthed = true;
      return true;
    });
    await vi.advanceTimersByTimeAsync(5_000);
    expect(router.currentRoute.value.name).toBe("dashboard");
  });

  it("a public page does not wait: one read, and the login page opens", async () => {
    session.fetchMe.mockResolvedValue(false);
    await router.push("/login");
    expect(session.fetchMe).toHaveBeenCalledTimes(1);
    expect(router.currentRoute.value.name).toBe("login");
  });

  it("a 401 (the session known, signed out) still sends a protected page to the login page", async () => {
    session.fetchMe.mockImplementation(async () => {
      session.loaded = true;
      session.isAuthed = false;
      return false;
    });
    await router.push("/services");
    expect(router.currentRoute.value.name).toBe("login");
    expect(router.currentRoute.value.query.redirect).toBe("/services");
  });
});
