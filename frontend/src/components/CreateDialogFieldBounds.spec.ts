import { flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, describe, expect, it, vi } from "vitest";

import CreateDialog from "@/components/CreateDialog.vue";
import { useUi } from "@/stores/ui";
import { useWorkspace } from "@/stores/workspace";

// FR-046 I10 (func-field-bounds.md §3 D1/D2, §4.3): an organisation's and a project's slug, 63 code
// points of the value sent (trimmed). Neither has a door that edits it, so there is no old value.

vi.mock("vue-router", () => ({ useRouter: () => ({ push: vi.fn() }) }));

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
const slugInput = (w: ReturnType<typeof mount>, kind: "project" | "org") => w.get('input[placeholder="' + (kind === "org" ? "acme" : "api") + '"]');

describe.each([
  ["project", "createProject"],
  ["org", "createOrg"],
] as const)("CreateDialog %s slug bound", (kind, method) => {
  it("creates with a slug of exactly 63", async () => {
    const ctx = setup(kind);
    await flushPromises();
    await ctx.wrapper.get("#create-dialog-name").setValue("Acme");
    await slugInput(ctx.wrapper, kind).setValue("s".repeat(63));
    await flushPromises();
    expect(ctx.wrapper.find('[data-testid="create-dialog-slug-bound-error"]').exists()).toBe(false);
    await submitButton(ctx.wrapper).trigger("click");
    await flushPromises();
    expect(ctx[method]).toHaveBeenCalledWith("Acme", "s".repeat(63));
  });

  it("blocks 64 with the server's sentence and does not submit", async () => {
    const ctx = setup(kind);
    await flushPromises();
    await ctx.wrapper.get("#create-dialog-name").setValue("Acme");
    await slugInput(ctx.wrapper, kind).setValue("s".repeat(64));
    await flushPromises();
    expect(ctx.wrapper.get('[data-testid="create-dialog-slug-bound-error"]').text()).toBe("Slug must be at most 63 characters");
    expect(submitButton(ctx.wrapper).attributes("disabled")).toBeDefined();
    await slugInput(ctx.wrapper, kind).trigger("keydown", { key: "Enter" });
    await flushPromises();
    expect(ctx[method]).not.toHaveBeenCalled();
  });

  it("judges a slug derived from a long name the same way", async () => {
    const ctx = setup(kind);
    await flushPromises();
    await ctx.wrapper.get("#create-dialog-name").setValue("n".repeat(64));
    await flushPromises();
    expect(ctx.wrapper.get('[data-testid="create-dialog-slug-bound-error"]').text()).toBe("Slug must be at most 63 characters");
  });
});
