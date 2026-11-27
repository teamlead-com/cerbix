import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

import AgentTokensPanel from "@/components/settings/AgentTokensPanel.vue";

// FR-046 I10 (func-field-bounds.md §3 D1/D2, §4.3): a new agent token's name, 120 code points of the
// value sent (trimmed), and its region by the server's own pattern with its one sentence. A token has
// no door that edits either, so there is no old value.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));

const EMOJI = "🙂";
const REGION_SENTENCE = "Region must be 1 to 40 lower-case letters, digits or hyphens";

async function mountPanel() {
  const w = mount(AgentTokensPanel);
  await flushPromises();
  return w;
}
const name = (w: VueWrapper) => w.get('input[placeholder="geo2-dc"]');
const region = (w: VueWrapper) => w.get('input[placeholder="geo2"]');
const issue = (w: VueWrapper) => w.findAll("button").find((b) => b.text().trim() === "Issue token")!;
const tid = (w: VueWrapper, id: string) => w.find(`[data-testid="${id}"]`);

beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  apiMock.GET.mockResolvedValue({ data: [] });
  apiMock.POST.mockImplementation(async (_p: string, init: { body: Record<string, unknown> }) => ({ data: { ...init.body, token: "secret" } }));
});

describe("AgentTokensPanel name and region", () => {
  it("issues a token named with 120 emoji in a region of 40 characters", async () => {
    const w = await mountPanel();
    await name(w).setValue(EMOJI.repeat(120));
    await region(w).setValue("abcdefghijklmnopqrstuvwxyz0123456789-abc");
    await flushPromises();
    expect(tid(w, "agent-token-name-bound-error").exists()).toBe(false);
    expect(tid(w, "agent-token-region-error").exists()).toBe(false);
    await issue(w).trigger("click");
    await flushPromises();
    expect(apiMock.POST.mock.calls[0][1].body).toEqual({ name: EMOJI.repeat(120), region: "abcdefghijklmnopqrstuvwxyz0123456789-abc" });
  });

  it("refuses a name of 121 with the server's sentence; nothing is sent", async () => {
    const w = await mountPanel();
    await name(w).setValue(EMOJI.repeat(121));
    await region(w).setValue("geo2");
    await flushPromises();
    expect(tid(w, "agent-token-name-bound-error").text()).toBe("Name must be at most 120 characters");
    expect(issue(w).attributes("disabled")).toBeDefined();
    await issue(w).trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });

  it.each(["abcdefghijklmnopqrstuvwxyz0123456789-abcd", "EU", "eu_west", "eu west", "é"])("refuses the region %j with the one sentence; nothing is sent", async (value) => {
    const w = await mountPanel();
    await name(w).setValue("geo2-dc");
    await region(w).setValue(value);
    await flushPromises();
    expect(tid(w, "agent-token-region-error").text()).toBe(REGION_SENTENCE);
    expect(issue(w).attributes("disabled")).toBeDefined();
    await issue(w).trigger("click");
    await flushPromises();
    expect(apiMock.POST).not.toHaveBeenCalled();
  });

  it("judges the region it sends: white space at the ends is not sent, so not judged", async () => {
    const w = await mountPanel();
    await name(w).setValue("geo2-dc");
    await region(w).setValue("  geo2 ");
    await flushPromises();
    expect(tid(w, "agent-token-region-error").exists()).toBe(false);
    await issue(w).trigger("click");
    await flushPromises();
    expect(apiMock.POST.mock.calls[0][1].body.region).toBe("geo2");
  });

  it("says nothing about an empty region: Issue stays disabled as before", async () => {
    const w = await mountPanel();
    await name(w).setValue("geo2-dc");
    await flushPromises();
    expect(tid(w, "agent-token-region-error").exists()).toBe(false);
    expect(issue(w).attributes("disabled")).toBeDefined();
  });
});
