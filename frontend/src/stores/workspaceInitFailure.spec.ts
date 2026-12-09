import { createPinia, setActivePinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { useWorkspace } from "@/stores/workspace";

// iter-0232 round 4, item 13: a rejected request of the workspace's read — the organizations or the
// projects — was kept as the workspace's error in the browser's words ("Failed to fetch") and thrown as
// it was, so the Dashboard, the switcher and every page that showed it repeated them. The store keeps
// and throws its own sentence.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const BROWSER = "Failed to fetch";

beforeEach(() => {
  setActivePinia(createPinia());
  localStorage.clear();
  apiMock.GET.mockReset();
});

async function failure(run: () => Promise<unknown>): Promise<Error> {
  try {
    await run();
  } catch (e) {
    return e as Error;
  }
  throw new Error("init() did not reject");
}

describe("a rejected workspace read is said in the store's words (iter-0232 round 4, item 13)", () => {
  it("the organizations read", async () => {
    apiMock.GET.mockRejectedValue(new TypeError(BROWSER));
    const ws = useWorkspace();
    const e = await failure(() => ws.init());
    expect(ws.transitionError).toBe("Could not load organizations.");
    expect(e.message).toBe("Could not load organizations.");
    expect(e.name, "a sentence for the person").toBe("UserFacingError");
    expect(ws.loaded).toBe(false);
    // The standing error is thrown again to the next caller, in the same words.
    const again = await failure(() => ws.init());
    expect(again.message).toBe("Could not load organizations.");
  });

  it("the projects read of the organization it picked", async () => {
    apiMock.GET.mockImplementation((path: string) =>
      path === "/api/v1/organizations"
        ? Promise.resolve({ data: [{ id: "o1", name: "Acme" }], response: { ok: true, status: 200 } })
        : Promise.reject(new TypeError(BROWSER)),
    );
    const ws = useWorkspace();
    const e = await failure(() => ws.init());
    expect(ws.transitionError).toBe("Could not load projects for the selected organization.");
    expect(e.message).not.toContain(BROWSER);
    expect(e.name).toBe("UserFacingError");
  });

  it("a forced re-read over a committed workspace keeps it and says the failure in the store's words", async () => {
    apiMock.GET.mockImplementation((path: string) =>
      Promise.resolve(
        path === "/api/v1/organizations"
          ? { data: [{ id: "o1", name: "Acme" }], response: { ok: true, status: 200 } }
          : { data: [{ id: "p1", name: "API" }], response: { ok: true, status: 200 } },
      ),
    );
    const ws = useWorkspace();
    await ws.init();
    apiMock.GET.mockRejectedValue(new TypeError(BROWSER));
    const e = await failure(() => ws.init(true));
    expect(e.message).toBe("Could not load organizations.");
    expect(ws.transitionError).toBe("Could not load organizations.");
    expect(ws.orgId, "the committed workspace stays").toBe("o1");
    expect(ws.projectId).toBe("p1");
  });
});
