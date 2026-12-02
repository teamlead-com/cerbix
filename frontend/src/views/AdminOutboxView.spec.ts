import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import AdminOutboxView from "@/views/AdminOutboxView.vue";

// FR-048 (iter-0228): a replay releases the incident's other dead events too, so the page reads the
// list again; the subtitle says the events were parked as dead, not that they exhausted retries.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("@/components/AppShell.vue", () => ({ default: { template: "<main><slot /></main>" } }));

const ev = (id: string) => ({ id, topic: "incident_event", status: "dead", attempts: 0, last_error: "", payload: {}, delivered_targets: 0 });

describe("AdminOutboxView", () => {
  beforeEach(() => {
    apiMock.GET.mockReset();
    apiMock.POST.mockReset();
  });

  it("reads the list again after a replay, so rows the replay released disappear too", async () => {
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1"), ev("e2"), ev("e3")] }).mockResolvedValueOnce({ data: [ev("e3")] });
    apiMock.POST.mockResolvedValue({});
    const w = mount(AdminOutboxView);
    await flushPromises();
    expect(w.findAll("tbody tr")).toHaveLength(3);

    await w.findAll("button").find((b) => b.text() === "Replay")!.trigger("click");
    await flushPromises();

    expect(apiMock.GET).toHaveBeenCalledTimes(2);
    expect(w.findAll("tbody tr")).toHaveLength(1);
    expect(w.text()).not.toContain("Replay all (3)");
  });

  it("treats a null list as empty after the second read", async () => {
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1")] }).mockResolvedValueOnce({ data: null });
    apiMock.POST.mockResolvedValue({});
    const w = mount(AdminOutboxView);
    await flushPromises();
    await w.findAll("button").find((b) => b.text() === "Replay")!.trigger("click");
    await flushPromises();
    expect(w.text()).toContain("Nothing dead-lettered");
  });

  it("says in its subtitle that the events were parked as dead", async () => {
    apiMock.GET.mockResolvedValue({ data: [] });
    const w = mount(AdminOutboxView);
    await flushPromises();
    expect(w.text()).toContain("parked as dead");
    expect(w.text()).not.toContain("exhausted their retries");
  });
});

// FR-048 final review: what the page says when a read or a replay fails, and which read it shows.
describe("AdminOutboxView — failed reads and replays", () => {
  const RIGHTS = "You need global-admin rights to view the dead-letter queue.";
  const LOAD_FAILED = "Could not load the dead-letter queue.";
  const refused = (status: number) => ({ error: { error: "boom" }, response: { ok: false, status } });
  const replayButtons = (w: ReturnType<typeof mount>) => w.findAll("button").filter((b) => b.text() === "Replay");
  const rows = (w: ReturnType<typeof mount>) => w.findAll("tbody tr").filter((r) => r.find("button").exists());

  beforeEach(() => {
    apiMock.GET.mockReset();
    apiMock.POST.mockReset();
  });

  it("says rights only for a 401 or 403", async () => {
    for (const status of [401, 403]) {
      apiMock.GET.mockReset();
      apiMock.GET.mockResolvedValueOnce(refused(status));
      const w = mount(AdminOutboxView);
      await flushPromises();
      expect(w.text()).toContain(RIGHTS);
      w.unmount();
    }
  });

  it("says a first read that failed otherwise could not be read, not that rights are missing", async () => {
    for (const answer of [refused(500), { data: undefined, response: { ok: true, status: 200 } }]) {
      apiMock.GET.mockReset();
      apiMock.GET.mockResolvedValueOnce(answer);
      const w = mount(AdminOutboxView);
      await flushPromises();
      expect(w.text()).toContain(LOAD_FAILED);
      expect(w.text()).not.toContain(RIGHTS);
      expect(w.text()).not.toContain("Nothing dead-lettered");
      w.unmount();
    }
  });

  it("says a rejected first read could not be read", async () => {
    apiMock.GET.mockRejectedValueOnce(new TypeError("network"));
    const w = mount(AdminOutboxView);
    await flushPromises();
    expect(w.text()).toContain(LOAD_FAILED);
  });

  it("keeps the rows on screen when the read after a replay fails, and says so", async () => {
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1"), ev("e2")] }).mockResolvedValueOnce(refused(500));
    apiMock.POST.mockResolvedValue({ response: { ok: true, status: 204 } });
    const w = mount(AdminOutboxView);
    await flushPromises();
    await replayButtons(w)[0].trigger("click");
    await flushPromises();
    expect(apiMock.GET).toHaveBeenCalledTimes(2);
    expect(w.text()).toContain(LOAD_FAILED);
    expect(w.text()).not.toContain(RIGHTS);
    expect(rows(w)).toHaveLength(2);
  });

  it("keeps the rows on screen when the read after a replay answers no body", async () => {
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1")] }).mockResolvedValueOnce({ data: undefined, response: { ok: true, status: 200 } });
    apiMock.POST.mockResolvedValue({ response: { ok: true, status: 204 } });
    const w = mount(AdminOutboxView);
    await flushPromises();
    await replayButtons(w)[0].trigger("click");
    await flushPromises();
    expect(w.text()).toContain(LOAD_FAILED);
    expect(rows(w)).toHaveLength(1);
  });

  it("shows only the newest read when two replays race their reads", async () => {
    let answerOlder: (v: unknown) => void = () => {};
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1"), ev("e2"), ev("e3")] })
      .mockImplementationOnce(() => new Promise((r) => (answerOlder = r)))
      .mockResolvedValueOnce({ data: [] });
    apiMock.POST.mockResolvedValue({ response: { ok: true, status: 204 } });
    const w = mount(AdminOutboxView);
    await flushPromises();
    const [b1, b2] = replayButtons(w);
    await b1.trigger("click");
    await flushPromises(); // the first replay's read is in flight
    await b2.trigger("click");
    await flushPromises(); // the second replay's read answered: nothing left
    expect(w.text()).toContain("Nothing dead-lettered");
    answerOlder({ data: [ev("e2"), ev("e3")] }); // the older read answers last
    await flushPromises();
    expect(w.text()).toContain("Nothing dead-lettered");
    expect(rows(w)).toHaveLength(0);
  });

  it("says a failed replay, and keeps the rows", async () => {
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1"), ev("e2")] });
    apiMock.POST.mockResolvedValueOnce(refused(500));
    const w = mount(AdminOutboxView);
    await flushPromises();
    await replayButtons(w)[0].trigger("click");
    await flushPromises();
    expect(w.text()).toContain("Could not replay the event.");
    expect(rows(w)).toHaveLength(2);
  });

  it("says a rejected replay", async () => {
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1")] });
    apiMock.POST.mockRejectedValueOnce(new TypeError("network"));
    const w = mount(AdminOutboxView);
    await flushPromises();
    await replayButtons(w)[0].trigger("click");
    await flushPromises();
    expect(w.text()).toContain("Could not replay the event.");
    expect(rows(w)).toHaveLength(1);
  });

  it("says a replay of an event no longer dead, and reads the list again", async () => {
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1"), ev("e2")] }).mockResolvedValueOnce({ data: [ev("e2")] });
    apiMock.POST.mockResolvedValueOnce(refused(404));
    const w = mount(AdminOutboxView);
    await flushPromises();
    await replayButtons(w)[0].trigger("click");
    await flushPromises();
    expect(apiMock.GET).toHaveBeenCalledTimes(2);
    expect(w.text()).toContain("The event is no longer in the dead-letter queue.");
    expect(rows(w)).toHaveLength(1);
  });

  it("says a failed Replay all, and keeps the rows", async () => {
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1"), ev("e2")] });
    apiMock.POST.mockResolvedValueOnce(refused(500));
    const w = mount(AdminOutboxView);
    await flushPromises();
    await w.findAll("button").find((b) => b.text().startsWith("Replay all"))!.trigger("click");
    await flushPromises();
    expect(w.text()).toContain("Could not replay the dead events.");
    expect(rows(w)).toHaveLength(2);
  });

  // A read that started before a replay failed must not wipe that failure when it answers.
  it("keeps a failed replay's message when an earlier read answers after it", async () => {
    let answerRead: (v: unknown) => void = () => {};
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1"), ev("e2")] }).mockImplementationOnce(() => new Promise((r) => (answerRead = r)));
    apiMock.POST.mockResolvedValueOnce({ response: { ok: true, status: 204 } }).mockResolvedValueOnce(refused(500));
    const w = mount(AdminOutboxView);
    await flushPromises();
    const [b1, b2] = replayButtons(w);
    await b1.trigger("click");
    await flushPromises(); // replay of e1 succeeded; its read is in flight
    await b2.trigger("click");
    await flushPromises(); // replay of e2 failed
    expect(w.text()).toContain("Could not replay the event.");
    answerRead({ data: [ev("e2")] });
    await flushPromises();
    expect(w.text()).toContain("Could not replay the event.");
    expect(rows(w)).toHaveLength(1);
  });

  it("keeps a failed Replay all's message when an earlier read answers after it", async () => {
    let answerRead: (v: unknown) => void = () => {};
    apiMock.GET.mockResolvedValueOnce({ data: [ev("e1"), ev("e2")] }).mockImplementationOnce(() => new Promise((r) => (answerRead = r)));
    apiMock.POST.mockResolvedValueOnce({ response: { ok: true, status: 204 } }).mockResolvedValueOnce(refused(500));
    const w = mount(AdminOutboxView);
    await flushPromises();
    await replayButtons(w)[0].trigger("click");
    await flushPromises(); // the replay's read is in flight
    await w.findAll("button").find((b) => b.text().startsWith("Replay all"))!.trigger("click");
    await flushPromises(); // Replay all failed
    expect(w.text()).toContain("Could not replay the dead events.");
    answerRead({ data: [ev("e2")] });
    await flushPromises();
    expect(w.text()).toContain("Could not replay the dead events.");
    expect(rows(w)).toHaveLength(1);
  });
});
