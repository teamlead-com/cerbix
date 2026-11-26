import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { beforeEach, describe, expect, it, vi } from "vitest";

import PhoneChannelForm from "@/components/settings/PhoneChannelForm.vue";

// iter-0223 review round 1, finding 7 (PhoneChannelForm part): a refusal that says phone alerts are
// off makes the form re-read /me. When that refusal answers after the form was unmounted (the
// project or organization was switched, or the dialog closed), the form re-reads nothing: /me is the
// session's, and the request belonged to a form that is gone. While the form is mounted, it still does.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn(), PUT: vi.fn(), PATCH: vi.fn(), DELETE: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const sessionState = vi.hoisted(() => ({ value: null as null | Record<string, any> })); // eslint-disable-line @typescript-eslint/no-explicit-any
vi.mock("@/stores/session", () => ({ useSession: () => sessionState.value }));

const ok = <T>(data: T, status = 200) => ({ data, error: undefined, response: { status, ok: true } });
const fail = (status: number, error: unknown) => ({ data: undefined, error, response: { status, ok: false } });
const OFF = fail(409, { error: "phone alerts are turned off on this instance", reason: "telephony_disabled" });

const RECIPIENTS = [{ user_id: "u-ada", display_name: "Ada Park", email: "ada@example.com", phone_verified: true }];
const CREATED = {
  id: "nc-noc",
  project_id: "p1",
  type: "sms",
  name: "NOC duty phone",
  config: {},
  enabled: false,
  recipient: "number",
  number_masked: "+44•••••0199",
  number_verified: false,
  disabled_reason: "number_unverified",
  deliverable: { route: false, reason: "disabled" },
};

let fetchMe: ReturnType<typeof vi.fn>;
beforeEach(() => {
  for (const f of Object.values(apiMock)) f.mockReset();
  fetchMe = vi.fn(async () => true);
  sessionState.value = reactive({
    user: { id: "u-ada", email: "ada@example.com", display_name: "Ada Park" },
    telephonyEnabled: true,
    telephonyCanCall: false,
    fetchMe,
    canProjectWrite: () => true,
    canProjectAdmin: () => true,
  });
  apiMock.GET.mockResolvedValue(ok(RECIPIENTS));
});

async function mountForm(props: Record<string, unknown> = {}): Promise<VueWrapper> {
  const w = mount(PhoneChannelForm, {
    props: { orgId: "o1", projectId: "p1", type: "sms", name: "SMS — Ada", channel: null, ...props },
  });
  await flushPromises();
  return w;
}
const tid = (w: VueWrapper, id: string) => w.get(`[data-testid="${id}"]`);
async function click(w: VueWrapper, id: string) {
  await tid(w, id).trigger("click");
  await flushPromises();
}
/** The next call of `fn` waits for the returned resolver. */
function holdNext(fn: ReturnType<typeof vi.fn>): (v: unknown) => void {
  let release: (v: unknown) => void = () => undefined;
  fn.mockImplementationOnce(() => new Promise((r) => (release = r)));
  return (v) => release(v);
}
/** A number channel created and left on its verification steps. */
async function onVerifySteps(): Promise<VueWrapper> {
  const w = await mountForm({ name: "NOC duty phone" });
  await tid(w, "phone-send-to-number").setValue(true);
  await tid(w, "phone-number-input").setValue("+44 7700 900199");
  apiMock.POST.mockResolvedValueOnce(ok(CREATED, 201));
  await click(w, "phone-channel-submit");
  expect(w.find('[data-testid="phone-verify-send"]').exists()).toBe(true);
  return w;
}

describe("PhoneChannelForm · review 1 finding 7: no /me re-read after unmount", () => {
  it("a Create refused as telephony_disabled after unmount does not re-read /me", async () => {
    const w = await mountForm();
    const release = holdNext(apiMock.POST);
    await click(w, "phone-channel-submit");
    w.unmount();
    release(OFF);
    await flushPromises();
    expect(fetchMe).not.toHaveBeenCalled();
  });

  it("a code send refused as telephony_disabled after unmount does not re-read /me", async () => {
    const w = await onVerifySteps();
    const release = holdNext(apiMock.POST);
    await click(w, "phone-verify-send");
    w.unmount();
    release(OFF);
    await flushPromises();
    expect(fetchMe).not.toHaveBeenCalled();
  });

  it("a verify refused as telephony_disabled after unmount does not re-read /me", async () => {
    const w = await onVerifySteps();
    apiMock.POST.mockResolvedValueOnce(ok({}));
    await click(w, "phone-verify-send");
    await tid(w, "phone-verify-code").setValue("123456");
    const release = holdNext(apiMock.POST);
    await click(w, "phone-verify-submit");
    w.unmount();
    release(OFF);
    await flushPromises();
    expect(fetchMe).not.toHaveBeenCalled();
  });

  it("an enable refused as telephony_disabled after unmount does not re-read /me", async () => {
    const w = await onVerifySteps();
    apiMock.POST.mockResolvedValueOnce(ok({}));
    await click(w, "phone-verify-send");
    await tid(w, "phone-verify-code").setValue("123456");
    apiMock.POST.mockResolvedValueOnce(ok({ ...CREATED, number_verified: true }));
    await click(w, "phone-verify-submit");
    expect(w.find('[data-testid="phone-enable"]').exists()).toBe(true);
    const release = holdNext(apiMock.PATCH);
    await click(w, "phone-enable");
    w.unmount();
    release(OFF);
    await flushPromises();
    expect(fetchMe).not.toHaveBeenCalled();
  });

  it("while mounted, a Create refused as telephony_disabled still re-reads /me", async () => {
    const w = await mountForm();
    apiMock.POST.mockResolvedValueOnce(OFF);
    await click(w, "phone-channel-submit");
    expect(fetchMe).toHaveBeenCalledTimes(1);
    w.unmount();
  });
});
