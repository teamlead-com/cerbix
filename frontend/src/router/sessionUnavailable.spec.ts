import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// iter-0232 round 2, item 6 — the owner's decision on round 1's item 11, drawn in
// docs/design/mock-session-read-failed.html. On the first load of a protected page, a read of
// /api/v1/me that fails (anything but the session or a 401) no longer leaves the page blank: once a
// read has failed the SPA shows "The server is unavailable" with a "Retry now" button, keeps reading
// on round 1's schedule behind it, and opens the page by itself when the server answers. It never
// goes to the login page for it; a 401 still does.
//
// The whole app is mounted — App.vue with the real router — because the card lives where the empty
// <RouterView> was. The session store is a double whose `fetchMe` the test drives.

const session = vi.hoisted(() => ({
  loaded: false,
  isAuthed: false,
  isGlobalAdmin: false,
  fetchMe: vi.fn(),
}));
vi.mock("@/stores/session", () => ({ useSession: () => session }));
vi.mock("@/stores/branding", () => ({
  useBranding: () => ({ productName: "cerbix", logoUrl: "", load: vi.fn() }),
}));
vi.mock("@/views/LoginView.vue", () => ({ default: { name: "LoginView", template: "<div data-testid='login-page' />" } }));
vi.mock("@/views/DashboardView.vue", () => ({ default: { name: "DashboardView", template: "<div />" } }));
vi.mock("@/views/IncidentsView.vue", () => ({
  default: { name: "IncidentsView", template: "<div data-testid='incidents-page'>Incidents</div>" },
}));
vi.mock("@/views/PublicStatusView.vue", () => ({
  default: { name: "PublicStatusView", template: "<div data-testid='public-page'>Status of acme</div>" },
}));
// A route whose chunk cannot be loaded: the import itself fails, as a lazy chunk does when the server
// that should send it is gone.
vi.mock("@/views/ServicesView.vue", () => {
  throw new Error("Failed to fetch dynamically imported module: /assets/ServicesView.js");
});

const HEADING = "The server is unavailable";
const SENTENCE = "Your session could not be read. This page keeps trying and opens as soon as the server answers.";

let wrapper: VueWrapper | null = null;

/** A fresh app on `path` (`/incidents` by default), as on the first load of that page: a new router, a new loop. */
async function firstLoad(path = "/incidents") {
  vi.resetModules();
  window.history.replaceState({}, "", path);
  const { router } = await import("@/router");
  const App = (await import("@/App.vue")).default;
  wrapper = mount(App, { global: { plugins: [router] } });
  return router;
}

/** `fetchMe` whose next answers the test settles one by one. */
function heldReads() {
  const pending: { resolve: (signedIn: boolean | "401") => void }[] = [];
  session.fetchMe.mockImplementation(
    () =>
      new Promise<boolean>((resolve) => {
        pending.push({
          resolve: (answer) => {
            if (answer === true) {
              session.loaded = true;
              session.isAuthed = true;
            } else if (answer === "401") {
              session.loaded = true;
              session.isAuthed = false;
            }
            resolve(answer === true);
          },
        });
      }),
  );
  return pending;
}

const text = () => wrapper!.text();
const button = () => wrapper!.find("button");

beforeEach(() => {
  vi.useFakeTimers();
  session.loaded = false;
  session.isAuthed = false;
  session.fetchMe.mockReset();
});
afterEach(() => {
  wrapper?.unmount();
  wrapper = null;
  vi.useRealTimers();
});

describe("a protected page whose session cannot be read (iter-0232 round 2, item 6)", () => {
  it("pending: nothing is drawn while the first read has not answered", async () => {
    heldReads();
    await firstLoad();
    await vi.advanceTimersByTimeAsync(0);
    expect(session.fetchMe).toHaveBeenCalledTimes(1);
    expect(text()).toBe("");
    expect(button().exists()).toBe(false);
  });

  it("failed: the first failed read shows the message and the button, never the login page", async () => {
    const reads = heldReads();
    const router = await firstLoad();
    await vi.advanceTimersByTimeAsync(0);
    reads[0].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(text()).toContain(HEADING);
    expect(text()).toContain(SENTENCE);
    expect(button().text()).toBe("Retry now");
    expect(button().attributes("disabled")).toBeUndefined();
    expect(wrapper!.find('[role="alert"]').text()).toContain(HEADING);
    expect(router.currentRoute.value.name, "not the login page").not.toBe("login");
    expect(wrapper!.find("[data-testid='login-page']").exists()).toBe(false);
  });

  it("the automatic reads keep running behind the message, and the page opens by itself", async () => {
    const reads = heldReads();
    const router = await firstLoad();
    await vi.advanceTimersByTimeAsync(0);
    reads[0].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    expect(text()).toContain(HEADING);
    await vi.advanceTimersByTimeAsync(500);
    expect(session.fetchMe, "the 0.5 s read, without a press").toHaveBeenCalledTimes(2);
    expect(button().text(), "an automatic read does not busy the button").toBe("Retry now");
    reads[1].resolve(false);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(session.fetchMe).toHaveBeenCalledTimes(3);
    reads[2].resolve(true);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(router.currentRoute.value.name).toBe("incidents");
    expect(text()).not.toContain(HEADING);
    expect(wrapper!.find("[data-testid='incidents-page']").exists()).toBe(true);
  });

  it("Retry now reads at once, is busy until that read answers, and a failure goes back to the message", async () => {
    const reads = heldReads();
    await firstLoad();
    await vi.advanceTimersByTimeAsync(0);
    reads[0].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await button().trigger("click");
    await vi.advanceTimersByTimeAsync(0);
    expect(session.fetchMe, "read at once, not after the 0.5 s pause").toHaveBeenCalledTimes(2);
    expect(button().text()).toBe("Retrying…");
    expect(button().attributes("disabled")).toBeDefined();
    expect(button().attributes("aria-busy")).toBe("true");
    expect(text(), "the message stays while retrying").toContain(HEADING);
    reads[1].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(button().text()).toBe("Retry now");
    expect(button().attributes("disabled")).toBeUndefined();
    // The schedule goes on where it was: the next automatic read follows the 1 s pause, not 0.5 s.
    await vi.advanceTimersByTimeAsync(999);
    expect(session.fetchMe).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(1);
    expect(session.fetchMe).toHaveBeenCalledTimes(3);
  });

  it("Retry now while an automatic read is in flight sends no second request and waits for that one", async () => {
    const reads = heldReads();
    await firstLoad();
    await vi.advanceTimersByTimeAsync(0);
    reads[0].resolve(false);
    await vi.advanceTimersByTimeAsync(500);
    expect(session.fetchMe).toHaveBeenCalledTimes(2);
    await button().trigger("click");
    await vi.advanceTimersByTimeAsync(0);
    expect(session.fetchMe, "no second request").toHaveBeenCalledTimes(2);
    expect(button().text()).toBe("Retrying…");
    reads[1].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(button().text()).toBe("Retry now");
  });

  it("Retry now that finds the session opens the page", async () => {
    const reads = heldReads();
    const router = await firstLoad();
    await vi.advanceTimersByTimeAsync(0);
    reads[0].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await button().trigger("click");
    await vi.advanceTimersByTimeAsync(0);
    reads[1].resolve(true);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(router.currentRoute.value.name).toBe("incidents");
    expect(text()).not.toContain(HEADING);
    expect(wrapper!.find("[data-testid='incidents-page']").exists()).toBe(true);
  });

  it("a 401 behind the message still goes to the login page, and the message goes", async () => {
    const reads = heldReads();
    const router = await firstLoad();
    await vi.advanceTimersByTimeAsync(0);
    reads[0].resolve(false);
    await vi.advanceTimersByTimeAsync(500);
    reads[1].resolve("401");
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(router.currentRoute.value.name).toBe("login");
    expect(router.currentRoute.value.query.redirect).toBe("/incidents");
    expect(text()).not.toContain(HEADING);
    expect(wrapper!.find("[data-testid='login-page']").exists()).toBe(true);
  });
});

// iter-0232 round 3, item 6 (D-0297): moves between protected and public routes. A public route never
// shows the card; leaving a waiting protected navigation for a public route stops the reads made for
// it; a loop that ends with nobody left waiting, and a route whose chunk fails to load, leave no card
// behind; and "Retry now" is never a press that does nothing.
describe("moves between protected and public routes (iter-0232 round 3, item 6)", () => {
  const card = () => wrapper!.find("[data-testid='session-unavailable']");
  const publicPage = () => wrapper!.find("[data-testid='public-page']");

  /** First load of `/incidents` whose first read fails: the card is up. */
  async function cardOnFirstLoad() {
    const reads = heldReads();
    const router = await firstLoad();
    await vi.advanceTimersByTimeAsync(0);
    reads[0].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(text()).toContain(HEADING);
    return { reads, router };
  }

  it("protected → public: the public page opens without the card, and the reads for the protected page stop", async () => {
    const { reads, router } = await cardOnFirstLoad();
    void router.push("/status/acme");
    await vi.advanceTimersByTimeAsync(0);
    expect(session.fetchMe, "the public page reads the session once").toHaveBeenCalledTimes(2);
    expect(card().exists(), "no card while the public page reads").toBe(false);
    reads[1].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(router.currentRoute.value.name).toBe("public-status");
    expect(card().exists(), "a public route never shows the card").toBe(false);
    expect(publicPage().exists()).toBe(true);
    await vi.advanceTimersByTimeAsync(60_000);
    await flushPromises();
    expect(session.fetchMe, "nobody waits for the protected page: its reads stop").toHaveBeenCalledTimes(2);
    expect(card().exists()).toBe(false);
  });

  it("public → protected: the card stands in for the public page while the session cannot be read (D-8), and the page opens when it can", async () => {
    const reads = heldReads();
    const router = await firstLoad("/status/acme");
    await vi.advanceTimersByTimeAsync(0);
    reads[0].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(router.currentRoute.value.name).toBe("public-status");
    expect(publicPage().exists()).toBe(true);
    expect(card().exists(), "a failed read on a public page shows no card").toBe(false);

    void router.push("/incidents");
    await vi.advanceTimersByTimeAsync(0);
    expect(session.fetchMe).toHaveBeenCalledTimes(2);
    reads[1].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(text()).toContain(HEADING);
    expect(publicPage().exists(), "the card replaces the public page").toBe(false);
    await vi.advanceTimersByTimeAsync(500);
    expect(session.fetchMe).toHaveBeenCalledTimes(3);
    reads[2].resolve(true);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(router.currentRoute.value.name).toBe("incidents");
    expect(card().exists()).toBe(false);
    expect(wrapper!.find("[data-testid='incidents-page']").exists()).toBe(true);
  });

  it("protected → public → protected: no card on the public page; the protected page reads at once, shows the card on a failure, and Retry now reads", async () => {
    const { reads, router } = await cardOnFirstLoad();
    void router.push("/status/acme");
    await vi.advanceTimersByTimeAsync(0);
    reads[1].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(card().exists()).toBe(false);
    expect(publicPage().exists()).toBe(true);

    void router.push("/incidents");
    await vi.advanceTimersByTimeAsync(0);
    expect(session.fetchMe, "the protected page reads at once, not on an old loop's schedule").toHaveBeenCalledTimes(3);
    expect(card().exists(), "no card before this page's own read has failed").toBe(false);
    reads[2].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(text()).toContain(HEADING);
    await button().trigger("click");
    await vi.advanceTimersByTimeAsync(0);
    expect(session.fetchMe, "Retry now is a read").toHaveBeenCalledTimes(4);
    expect(button().text()).toBe("Retrying…");
    reads[3].resolve(true);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(router.currentRoute.value.name).toBe("incidents");
    expect(card().exists()).toBe(false);
    expect(wrapper!.find("[data-testid='incidents-page']").exists()).toBe(true);
  });

  it("a loop that nobody waits for any more ends with no card: the wait replaced by a move back to the public page shown", async () => {
    const reads = heldReads();
    const router = await firstLoad("/status/acme");
    await vi.advanceTimersByTimeAsync(0);
    reads[0].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    void router.push("/incidents");
    await vi.advanceTimersByTimeAsync(0);
    reads[1].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(text()).toContain(HEADING);
    await vi.advanceTimersByTimeAsync(500);
    expect(session.fetchMe, "a read of the loop is in flight").toHaveBeenCalledTimes(3);

    // Back to the page on screen: the protected navigation is replaced and nobody waits for the loop.
    void router.push("/status/acme");
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(card().exists(), "the public page shown, without the card").toBe(false);
    expect(publicPage().exists()).toBe(true);
    // The read in flight answers after that: it opens nothing and brings no card back.
    reads[2].resolve(true);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    expect(router.currentRoute.value.name).toBe("public-status");
    expect(card().exists()).toBe(false);
    expect(publicPage().exists()).toBe(true);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(session.fetchMe, "no read after the loop ended").toHaveBeenCalledTimes(3);
  });

  it("a route whose chunk fails to load once the session is read leaves no card behind", async () => {
    const errors = vi.spyOn(console, "error").mockImplementation(() => {});
    const warns = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      const reads = heldReads();
      const router = await firstLoad("/services");
      await vi.advanceTimersByTimeAsync(0);
      reads[0].resolve(false);
      await vi.advanceTimersByTimeAsync(0);
      await flushPromises();
      expect(text()).toContain(HEADING);
      await vi.advanceTimersByTimeAsync(500);
      reads[1].resolve(true);
      await vi.advanceTimersByTimeAsync(0);
      await flushPromises();
      expect(router.currentRoute.value.name, "the page did not open").not.toBe("services");
      expect(card().exists(), "no card for a session that is known").toBe(false);
      expect(button().exists(), "no Retry now that would read a session already known").toBe(false);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(session.fetchMe).toHaveBeenCalledTimes(2);
    } finally {
      errors.mockRestore();
      warns.mockRestore();
    }
  });

  it("Retry now is a read every time the card shows: after a failed press, after an automatic failure, and on a card shown again", async () => {
    const { reads, router } = await cardOnFirstLoad();
    let calls = 1;
    const press = async () => {
      expect(button().text()).toBe("Retry now");
      await button().trigger("click");
      await vi.advanceTimersByTimeAsync(0);
      calls += 1;
      expect(session.fetchMe, "the press read at once").toHaveBeenCalledTimes(calls);
      reads[calls - 1].resolve(false);
      await vi.advanceTimersByTimeAsync(0);
      await flushPromises();
      expect(text()).toContain(HEADING);
    };
    await press();
    await press();
    await vi.advanceTimersByTimeAsync(2_000); // the schedule's next automatic read (after 0.5, 1 s), failing
    calls += 1;
    expect(session.fetchMe).toHaveBeenCalledTimes(calls);
    reads[calls - 1].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    await press();
    // Away to a public page and back: the card of the new wait reads on a press too.
    void router.push("/status/acme");
    await vi.advanceTimersByTimeAsync(0);
    calls += 1;
    reads[calls - 1].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    void router.push("/incidents");
    await vi.advanceTimersByTimeAsync(0);
    calls += 1;
    reads[calls - 1].resolve(false);
    await vi.advanceTimersByTimeAsync(0);
    await flushPromises();
    await press();
  });
});
