import { flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, describe, expect, it, vi } from "vitest";

import CreateDialog from "@/components/CreateDialog.vue";
import { useUi } from "@/stores/ui";
import { useWorkspace } from "@/stores/workspace";

// FR-044 I10 (func-alert-text-bounds.md §8): a project's and an organisation's name, 120 code points.
// Neither has a door that edits its name (§4.1), so there is no old value to keep.

vi.mock("vue-router", () => ({ useRouter: () => ({ push: vi.fn() }) }));

const EMOJI = "🙂";
const mounted: Array<{ unmount: () => void }> = [];
afterEach(() => {
  mounted.splice(0).forEach((w) => w.unmount());
  document.body.innerHTML = "";
});

function setup(kind: "project" | "org") {
  const pinia = createPinia();
  setActivePinia(pinia);
  const ui = useUi();
  const ws = useWorkspace();
  ws.$patch({ orgs: [{ id: "org-1", name: "Acme" }], orgId: "org-1" });
  const createProject = vi.spyOn(ws, "createProject").mockResolvedValue("");
  const createOrg = vi.spyOn(ws, "createOrg").mockResolvedValue("");
  ui.openCreate(kind);
  const wrapper = mount(CreateDialog, { attachTo: document.body, global: { plugins: [pinia] } });
  mounted.push(wrapper);
  return { wrapper, createProject, createOrg };
}

const submitButton = (w: ReturnType<typeof mount>) => w.findAll("button").find((b) => /^Create (project|organization)$/.test(b.text()))!;

describe.each([
  ["project", "createProject"],
  ["org", "createOrg"],
] as const)("CreateDialog %s name bound", (kind, method) => {
  it("counts code points: an emoji name of 120 is created", async () => {
    const ctx = setup(kind);
    await flushPromises();
    await ctx.wrapper.get("#create-dialog-name").setValue(EMOJI.repeat(120));
    await ctx.wrapper.get('input[placeholder="' + (kind === "org" ? "acme" : "api") + '"]').setValue("x");
    await flushPromises();
    expect(ctx.wrapper.find('[data-testid="create-dialog-name-bound-error"]').exists()).toBe(false);
    await submitButton(ctx.wrapper).trigger("click");
    await flushPromises();
    expect(ctx[method]).toHaveBeenCalledWith(EMOJI.repeat(120), "x");
  });

  it("blocks 121 code points with the sentence and does not submit", async () => {
    const ctx = setup(kind);
    await flushPromises();
    await ctx.wrapper.get("#create-dialog-name").setValue(EMOJI.repeat(121));
    await ctx.wrapper.get('input[placeholder="' + (kind === "org" ? "acme" : "api") + '"]').setValue("x");
    await flushPromises();
    expect(ctx.wrapper.get('[data-testid="create-dialog-name-bound-error"]').text()).toBe("Name must be at most 120 characters");
    expect(submitButton(ctx.wrapper).attributes("disabled")).toBeDefined();
    await ctx.wrapper.get("#create-dialog-name").trigger("keydown", { key: "Enter" });
    await flushPromises();
    expect(ctx[method]).not.toHaveBeenCalled();
  });

  it("counts the value it sends: white space at the ends is not counted", async () => {
    const ctx = setup(kind);
    await flushPromises();
    await ctx.wrapper.get("#create-dialog-name").setValue(`  ${"n".repeat(120)}  `);
    await flushPromises();
    expect(ctx.wrapper.find('[data-testid="create-dialog-name-bound-error"]').exists()).toBe(false);
  });
});
