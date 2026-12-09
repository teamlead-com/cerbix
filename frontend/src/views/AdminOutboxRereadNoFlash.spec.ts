import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import AdminOutboxView from "@/views/AdminOutboxView.vue";

// iter-0232 (D-0297) item 13, a minor parked by the FR-048 review (iter-0228 Task 3a): "a possible flash
// of the list on the re-read after a replay". Pinned here: while the read that follows a replay (or
// "Replay all") is out, the rows on screen stay exactly as they were — no row is removed from the DOM,
// the list is not emptied, no "Loading…" and no empty state ("Nothing dead-lettered") takes their
// place, no error is shown — and the rows change once, when the answer lands. A MutationObserver on the
// table records every row the DOM loses between the click and the answer.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({ default: { template: "<main><slot /></main>" } }));

const ev = (id: string) => ({ id, topic: "incident_event", status: "dead", attempts: 0, last_error: `failed ${id}`, payload: {}, delivered_targets: 0 });

let release: ((v: unknown) => void) | null = null;
beforeEach(() => {
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  release = null;
});
afterEach(() => {
  release = null;
});

const dataRows = (w: ReturnType<typeof mount>) => w.findAll("tbody tr").filter((r) => r.find("button").exists());
const removedRows = (records: MutationRecord[]) =>
  records.flatMap((r) => Array.from(r.removedNodes)).filter((n) => n.nodeType === 1 && (n as Element).tagName === "TR").length;

async function mountWithThree() {
  apiMock.GET.mockResolvedValueOnce({ data: [ev("e1"), ev("e2"), ev("e3")], response: { ok: true, status: 200 } });
  const w = mount(AdminOutboxView, { attachTo: document.body });
  await flushPromises();
  expect(dataRows(w)).toHaveLength(3);
  // The re-read is held until the test releases it.
  apiMock.GET.mockImplementationOnce(() => new Promise((r) => (release = r)));
  return w;
}

function assertNoFlash(w: ReturnType<typeof mount>, observed: MutationRecord[]) {
  expect(release, "the re-read is out").not.toBeNull();
  expect(removedRows(observed), "no row left the DOM before the re-read answered").toBe(0);
  expect(dataRows(w).map((r) => r.text()).join("|"), "the same three rows").toMatch(/failed e1.*\|.*failed e2.*\|.*failed e3/);
  expect(w.text()).not.toContain("Nothing dead-lettered");
  expect(w.text()).not.toContain("Loading");
  expect(w.text()).not.toContain("Could not");
}

describe("AdminOutboxView — the re-read after a replay does not flash the list (iter-0232 item 13)", () => {
  it("Replay: the rows stay as they were while the re-read is out, then change once", async () => {
    const w = await mountWithThree();
    const observed: MutationRecord[] = [];
    const mo = new MutationObserver((rs) => observed.push(...rs));
    mo.observe(w.get("tbody").element, { childList: true, subtree: true });
    apiMock.POST.mockResolvedValueOnce({ data: undefined, response: { ok: true, status: 204 } });
    await w.findAll("button").find((b) => b.text() === "Replay")!.trigger("click");
    await flushPromises();
    observed.push(...mo.takeRecords());
    assertNoFlash(w, observed);

    release!({ data: [ev("e3")], response: { ok: true, status: 200 } });
    await flushPromises();
    mo.disconnect();
    expect(dataRows(w)).toHaveLength(1);
    w.unmount();
  });

  it("Replay all: the rows stay as they were while the re-read is out, then change once", async () => {
    const w = await mountWithThree();
    const observed: MutationRecord[] = [];
    const mo = new MutationObserver((rs) => observed.push(...rs));
    mo.observe(w.get("tbody").element, { childList: true, subtree: true });
    apiMock.POST.mockResolvedValueOnce({ data: { replayed: 3 }, response: { ok: true, status: 200 } });
    await w.findAll("button").find((b) => b.text().startsWith("Replay all"))!.trigger("click");
    await flushPromises();
    observed.push(...mo.takeRecords());
    assertNoFlash(w, observed);

    release!({ data: [], response: { ok: true, status: 200 } });
    await flushPromises();
    mo.disconnect();
    expect(dataRows(w)).toHaveLength(0);
    expect(w.text()).toContain("Nothing dead-lettered");
    w.unmount();
  });
});
