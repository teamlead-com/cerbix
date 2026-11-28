import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { instantClockDayLabel } from "@/lib/wallclock";
import IncidentDetailView from "@/views/IncidentDetailView.vue";

// FR-021 phase 3 ([301] P1-1): the impact enrichment must SURVIVE an acknowledge. The
// acknowledge endpoint answers with the BASE incident — no impacts, no
// impacts_unavailable — so assigning its response wholesale would silently erase the
// chips the detail was loaded with. This is the regression the [298] fix pass claimed and
// did not have.

const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ params: { id: "inc1" } }),
  RouterLink: { props: ["to"], template: "<a><slot /></a>" },
}));
// AppShell drags in the theme/live-SSE machinery (matchMedia) that has no business in this
// test; the module is replaced the way SlaView.spec.ts does it.
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
// FR-041a: the Phone panel reads `telephonyEnabled` from the session (revision 6, §5.5).
const sessionMock = vi.hoisted(() => ({ canProjectWrite: () => true, telephonyEnabled: false }));
vi.mock("@/stores/session", () => ({
  useSession: () => sessionMock,
}));
const workspaceMock = vi.hoisted(() => ({
  init: vi.fn(() => Promise.resolve()),
  orgId: "o1",
  projectId: "p1",
  orgName: "Org A",
  projectName: "Project A",
  transitionPending: false,
  transitionError: "",
  transition: { generation: 0, pendingOrgId: "", error: "", failedOrgId: "" },
}));
const reactiveWorkspace = reactive(workspaceMock);
vi.mock("@/stores/workspace", () => ({ useWorkspace: () => reactiveWorkspace }));
// FR-041a mock 5a-2: `/i/:ref` leaves a read-once "Switched to …" notice in the ui store.
const uiMock = vi.hoisted(() => ({ takeIncidentNotice: vi.fn(() => "") }));
vi.mock("@/stores/ui", () => ({ useUi: () => uiMock }));

const RouterLink = { props: ["to"], template: "<a><slot /></a>" };

const BASE_INCIDENT = {
  id: "inc1",
  project_id: "p1",
  title: "checkout-http is down",
  status: "investigating",
  impact: "major",
  source: "auto",
  started_at: "2026-08-17T10:14:07Z",
  monitor_id: "mon1",
};

const LINK = {
  service_id: "svc-pay",
  slug: "payments",
  name: "Payments",
  role: "probable_root",
  path: ["payments", "checkout"],
  computed_at: "2026-08-17T10:14:12Z",
};

function mountWith(detail: Record<string, unknown>) {
  apiMock.GET.mockReset();
  apiMock.POST.mockReset();
  apiMock.GET.mockImplementation((path: string) => {
    if (path.endsWith("/updates")) return Promise.resolve({ data: [] });
    if (path.endsWith("/postmortem")) return Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } });
    if (path.endsWith("/phone-activity")) return Promise.resolve({ data: { deliveries: [] } });
    return Promise.resolve({ data: detail });
  });
  // The acknowledge response is the BASE incident: this is the wire contract, and the
  // whole point of the regression.
  apiMock.POST.mockImplementation(() =>
    Promise.resolve({ data: { ...BASE_INCIDENT, acknowledged_at: "2026-08-17T10:20:00Z", acknowledged_by: "u1" } }),
  );
  return mount(IncidentDetailView, { global: { stubs: { RouterLink } } });
}

beforeEach(() => {
  uiMock.takeIncidentNotice.mockReset();
  uiMock.takeIncidentNotice.mockReturnValue("");
  sessionMock.telephonyEnabled = false;
  workspaceMock.init.mockReset();
  workspaceMock.init.mockResolvedValue(undefined);
  workspaceMock.orgId = "o1";
  workspaceMock.projectId = "p1";
  workspaceMock.orgName = "Org A";
  workspaceMock.projectName = "Project A";
  workspaceMock.transitionPending = false;
  workspaceMock.transitionError = "";
  workspaceMock.transition = { generation: 0, pendingOrgId: "", error: "", failedOrgId: "" };
});

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe("IncidentDetailView workspace fencing", () => {
  it("does not read or render an incident after cold workspace initialization fails", async () => {
    workspaceMock.init.mockRejectedValueOnce(new Error("project read failed"));
    const wrapper = mountWith(BASE_INCIDENT);

    await flushPromises();

    expect(apiMock.GET.mock.calls.some(([path]) => path === "/api/v1/incidents/{incidentID}")).toBe(false);
    expect(wrapper.text()).not.toContain(BASE_INCIDENT.title);
  });

  it("clears the old incident during a workspace transition and drops every late read", async () => {
    const lateReads: Array<{
      promise: Promise<{ data: Record<string, unknown> }>;
      resolve: (value: { data: Record<string, unknown> }) => void;
    }> = [];
    let incidentReads = 0;
    apiMock.GET.mockReset();
    apiMock.POST.mockReset();
    apiMock.GET.mockImplementation((path: string) => {
      if (path === "/api/v1/incidents/{incidentID}") {
        incidentReads += 1;
        if (incidentReads === 1) return Promise.resolve({ data: BASE_INCIDENT });
        const late = deferred<{ data: Record<string, unknown> }>();
        lateReads.push(late);
        return late.promise;
      }
      if (path.endsWith("/updates")) return Promise.resolve({ data: [] });
      if (path.endsWith("/postmortem")) return Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } });
      if (path.endsWith("/phone-activity")) return Promise.resolve({ data: { deliveries: [] } });
      return Promise.resolve({ data: undefined });
    });

    const wrapper = mount(IncidentDetailView, { global: { stubs: { RouterLink } } });
    await flushPromises();
    expect(wrapper.text()).toContain(BASE_INCIDENT.title);

    reactiveWorkspace.transition = { generation: 1, pendingOrgId: "", error: "", failedOrgId: "" };
    await vi.waitFor(() => expect(incidentReads).toBeGreaterThan(1));
    const readsBeforeTransition = incidentReads;

    reactiveWorkspace.transitionPending = true;
    reactiveWorkspace.projectId = "";
    reactiveWorkspace.transition = { generation: 2, pendingOrgId: "org-b", error: "", failedOrgId: "" };
    await flushPromises();

    expect(wrapper.text()).not.toContain(BASE_INCIDENT.title);
    expect(incidentReads).toBe(readsBeforeTransition);

    for (const late of lateReads) late.resolve({ data: BASE_INCIDENT });
    await flushPromises();
    expect(wrapper.text()).not.toContain(BASE_INCIDENT.title);
  });
});

// FR-022, mock panel 1: the header says what the incident is an incident OF. The name comes from a
// SECOND request, so the interesting cases are the ones where that request has not answered or has
// nothing to answer about.
describe("IncidentDetailView subject chip", () => {
  beforeEach(() => {
    apiMock.GET.mockReset();
    apiMock.POST.mockReset();
  });

  function mountAnchored(anchor: Record<string, unknown>, subject: Record<string, unknown> | null) {
    apiMock.GET.mockImplementation((path: string) => {
      if (path.endsWith("/updates")) return Promise.resolve({ data: [] });
      if (path.endsWith("/postmortem")) return Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } });
      if (path.endsWith("/phone-activity")) return Promise.resolve({ data: { deliveries: [] } });
      if (path.includes("/services/")) return Promise.resolve({ data: subject ? { service: subject } : undefined });
      if (path.includes("/monitors/")) return Promise.resolve({ data: subject ?? undefined });
      return Promise.resolve({ data: { ...BASE_INCIDENT, monitor_id: undefined, ...anchor, impacts: [] } });
    });
    return mount(IncidentDetailView, { global: { stubs: { RouterLink } } });
  }

  it("names the service a service incident belongs to", async () => {
    const w = mountAnchored({ service_id: "svc1" }, { slug: "checkout", name: "Checkout" });
    await flushPromises();
    const chip = w.get('[data-testid="incident-subject"]');
    expect(chip.text()).toContain("service");
    expect(chip.text()).toContain("checkout");
  });

  it("names the monitor for a monitor incident — the anchor changed, the grammar did not", async () => {
    const w = mountAnchored({ monitor_id: "mon1" }, { name: "checkout-http" });
    await flushPromises();
    expect(w.get('[data-testid="incident-subject"]').text()).toContain("checkout-http");
  });

  it("still renders the incident when its subject is GONE, stating the kind alone", async () => {
    const w = mountAnchored({ service_id: "svc-deleted" }, null);
    await flushPromises();
    // A timeline is a record of something that happened; deleting the subject does not unhappen it.
    expect(w.text()).toContain(BASE_INCIDENT.title);
    expect(w.get('[data-testid="incident-subject"]').text()).toContain("service");
  });

  it("shows NO chip on a project-level incident", async () => {
    const w = mountAnchored({}, null);
    await flushPromises();
    expect(w.find('[data-testid="incident-subject"]').exists()).toBe(false);
  });
});

describe("IncidentDetailView impact enrichment", () => {
  beforeEach(() => {
    apiMock.GET.mockReset();
    apiMock.POST.mockReset();
  });

  it("keeps populated impact chips across an acknowledge", async () => {
    const wrapper = mountWith({ ...BASE_INCIDENT, impacts: [LINK] });
    await flushPromises();

    expect(wrapper.findAll('[data-testid="impact-root"]')).toHaveLength(1);
    expect(wrapper.get('[data-testid="impact-root"]').text()).toContain("payments");

    const ack = wrapper.findAll("button").find((b) => b.text() === "Acknowledge");
    expect(ack, "the acknowledge button must be present for an unacknowledged incident").toBeTruthy();
    await ack!.trigger("click");
    await flushPromises();

    // The acknowledge landed…
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(wrapper.text()).toContain("acknowledged");
    // …and the enrichment the base response knows nothing about survived it.
    expect(wrapper.findAll('[data-testid="impact-root"]')).toHaveLength(1);
    expect(wrapper.get('[data-testid="impact-root"]').text()).toContain("payments");
  });

  it("keeps the impacts-unavailable state across an acknowledge", async () => {
    const wrapper = mountWith({ ...BASE_INCIDENT, impacts: null, impacts_unavailable: true });
    await flushPromises();
    expect(wrapper.find('[data-testid="impact-unavailable"]').exists()).toBe(true);

    const ack = wrapper.findAll("button").find((b) => b.text() === "Acknowledge");
    await ack!.trigger("click");
    await flushPromises();

    // A degraded read stays degraded — it must not silently become "no impact".
    expect(wrapper.find('[data-testid="impact-unavailable"]').exists()).toBe(true);
    expect(wrapper.findAll('[data-testid="impact-root"]')).toHaveLength(0);
  });

  it("renders no impact block at all when the incident honestly has no links", async () => {
    const wrapper = mountWith({ ...BASE_INCIDENT, impacts: [] });
    await flushPromises();
    expect(wrapper.find('[data-testid="incident-impacts"]').exists()).toBe(false);
  });

  it("ranks probable roots nearest-first, exactly as the 🕸 note orders them", async () => {
    const far = { ...LINK, service_id: "svc-db", slug: "billing-db", path: ["billing-db", "payments", "checkout"] };
    const wrapper = mountWith({ ...BASE_INCIDENT, impacts: [far, LINK] });
    await flushPromises();
    const chips = wrapper.findAll('[data-testid="impact-root"]');
    expect(chips).toHaveLength(2);
    expect(chips[0].text()).toContain("payments");
    expect(chips[1].text()).toContain("billing-db");
    // The stored path renders verbatim, root first.
    expect(chips[1].text()).toContain("billing-db → payments → checkout");
  });
});

// The API contract has always said "omit to keep the current status (a plain comment)". This screen
// echoed the status it had last loaded instead, so a comment written while somebody else moved the
// incident forward carried a stale opinion about the lifecycle — and the server, which used to take
// that opinion at face value, reverted the transition.
describe("IncidentDetailView plain comment", () => {
  it("sends no status at all when the composer only carries a body", async () => {
    const wrapper = mountWith({ ...BASE_INCIDENT, status: "identified" });
    await flushPromises();

    const box = wrapper.find('[data-testid="update-body"]');
    await box.setValue("adding a note");
    await wrapper.find('[data-testid="update-post"]').trigger("click");
    await flushPromises();

    const call = apiMock.POST.mock.calls.find(
      (c) => String(c[0]).endsWith("/updates"),
    ) as [string, { body: Record<string, unknown> }] | undefined;
    if (!call) throw new Error("the update was never posted");
    expect(call[1].body).toEqual({ body: "adding a note" });
    expect("status" in call[1].body).toBe(false);
  });

  it("still sends the status when the operator picked one", async () => {
    const wrapper = mountWith({ ...BASE_INCIDENT, status: "investigating" });
    await flushPromises();

    await wrapper.find('[data-testid="update-body"]').setValue("cause found");
    const picker = wrapper.find('[data-testid="update-status-identified"]');
    await picker.trigger("click");
    await wrapper.find('[data-testid="update-post"]').trigger("click");
    await flushPromises();

    const call = apiMock.POST.mock.calls.find(
      (c) => String(c[0]).endsWith("/updates"),
    ) as [string, { body: Record<string, unknown> }] | undefined;
    if (!call) throw new Error("the update was never posted");
    expect(call[1].body).toEqual({ status: "identified", body: "cause found" });
  });
});

// The server refuses a backward transition, so a button offering one can only fail. Both screens now
// offer the current status and the ones after it, and resolving stays its own action.
describe("IncidentDetailView status picker", () => {
  it("offers no step the server would refuse", async () => {
    const wrapper = mountWith({ ...BASE_INCIDENT, status: "monitoring" });
    await flushPromises();

    expect(wrapper.find('[data-testid="update-status-monitoring"]').exists()).toBe(true);
    for (const backward of ["investigating", "identified"]) {
      expect(wrapper.find(`[data-testid="update-status-${backward}"]`).exists()).toBe(false);
    }
    // Resolving is its own action, not a rung on this picker.
    expect(wrapper.find('[data-testid="update-status-resolved"]').exists()).toBe(false);
  });
});

// FR-042 / NFR-035, mock §3 and spec §4.6: the basis line, in its six forms, under the meta row.
describe("IncidentDetailView impact basis", () => {
  // A link stub that SAYS where it goes, so "a link only while service_id is set" is checkable.
  const LinkStub = {
    props: ["to"],
    template: `<a data-testid="link" :data-to="JSON.stringify(to)"><slot /></a>`,
  };
  const MAPPING = { degraded: "minor", down: "major", unknown: "none" };

  function mountDetail(detail: Record<string, unknown>, updates: unknown[] = []) {
    apiMock.GET.mockReset();
    apiMock.POST.mockReset();
    apiMock.GET.mockImplementation((path: string) => {
      if (path.endsWith("/updates")) return Promise.resolve({ data: updates });
      if (path.endsWith("/postmortem")) return Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } });
      if (path.endsWith("/phone-activity")) return Promise.resolve({ data: { deliveries: [] } });
      if (path.includes("/services/") || path.includes("/monitors/")) return Promise.resolve({ data: undefined });
      return Promise.resolve({ data: detail });
    });
    // The acknowledge response is the BASE incident: no basis, no unavailable flag (D15, I11).
    apiMock.POST.mockImplementation(() =>
      Promise.resolve({ data: { ...BASE_INCIDENT, ...pickBase(detail), acknowledged_at: "2026-08-17T10:20:00Z" } }),
    );
    return mount(IncidentDetailView, { global: { stubs: { RouterLink: LinkStub } } });
  }
  function pickBase(detail: Record<string, unknown>) {
    const { impact_basis: _b, impact_basis_unavailable: _u, impacts: _i, impacts_unavailable: _iu, ...base } = detail;
    return base;
  }
  const basis = (w: ReturnType<typeof mountDetail>) => w.get('[data-testid="incident-impact-basis"]');

  it("service_mapping, service exists: the name links to the service, the state and frozen mapping follow", async () => {
    const w = mountDetail({
      ...BASE_INCIDENT,
      monitor_id: undefined,
      service_id: "svc1",
      impact_basis: { source: "service_mapping", mapping: MAPPING, state: "down", service: { name: "Checkout", slug: "checkout" } },
    });
    await flushPromises();
    const line = basis(w);
    // The mapping is its own block line under the sentence (D-11); the sentence is what precedes it.
    expect(line.text()).toMatch(/^Major impact — declared by service Checkout for state down/);
    // The mapping is a block line visually, but copy/paste and screen readers read textContent:
    // the state and the mapping must not run together as "downmapping".
    expect(line.element.textContent).toMatch(/for state down\s+mapping frozen at open:/);
    const link = line.get('[data-testid="link"]');
    expect(link.text()).toBe("Checkout");
    expect(JSON.parse(link.attributes("data-to")!)).toEqual({ name: "service", params: { id: "svc1" } });
    expect(line.get('[data-testid="incident-impact-basis-mapping"]').text()).toBe(
      "mapping frozen at open: down → major · degraded → minor · unknown → not specified",
    );
  });

  it("service_mapping, service deleted: the snapshot name as text, then a muted (deleted)", async () => {
    const w = mountDetail({
      ...BASE_INCIDENT,
      impact: "minor",
      monitor_id: undefined,
      service_id: undefined,
      impact_basis: {
        source: "service_mapping",
        mapping: { degraded: "minor", down: "critical", unknown: "none" },
        state: "degraded",
        service: { name: "Legacy search", slug: "legacy-search" },
      },
    });
    await flushPromises();
    const line = basis(w);
    expect(line.find('[data-testid="link"]').exists()).toBe(false);
    expect(line.text()).toContain("Minor impact — declared by service Legacy search (deleted) for state degraded");
    expect(line.get('[data-testid="incident-impact-basis-deleted"]').text()).toBe("(deleted)");
  });

  it("service_mapping with impact none starts with the phrase, never a bare None", async () => {
    const w = mountDetail({
      ...BASE_INCIDENT,
      impact: "none",
      service_id: "svc1",
      impact_basis: { source: "service_mapping", mapping: MAPPING, state: "unknown", service: { name: "Checkout", slug: "checkout" } },
    });
    await flushPromises();
    expect(basis(w).text()).toMatch(/^Impact not specified — declared by service Checkout for state unknown/);
  });

  it("project_default links 'project default' to Settings → Incidents", async () => {
    const w = mountDetail({ ...BASE_INCIDENT, impact_basis: { source: "project_default" } });
    await flushPromises();
    expect(basis(w).text()).toBe("Major impact — project default for monitor incidents");
    const link = basis(w).get('[data-testid="link"]');
    expect(link.text()).toBe("project default");
    expect(JSON.parse(link.attributes("data-to")!)).toEqual({ name: "settings", query: { tab: "incidents" } });
  });

  it("manual and alertmanager name their source", async () => {
    let w = mountDetail({ ...BASE_INCIDENT, impact: "minor", source: "manual", impact_basis: { source: "manual" } });
    await flushPromises();
    expect(basis(w).text()).toBe("Minor impact — set by the author when the incident was created");
    w.unmount();

    w = mountDetail({ ...BASE_INCIDENT, impact: "critical", source: "api", impact_basis: { source: "alertmanager" } });
    await flushPromises();
    expect(basis(w).text()).toBe("Critical impact — from the alert's severity label");
  });

  it("null says the basis was never recorded", async () => {
    const w = mountDetail({ ...BASE_INCIDENT, impact_basis: null });
    await flushPromises();
    expect(basis(w).text()).toBe("Major impact — basis not recorded (opened before impact classification)");
    expect(basis(w).classes()).not.toContain("border-dashed");
  });

  it("null with impact_basis_unavailable says the read failed, in a dashed outline", async () => {
    const w = mountDetail({ ...BASE_INCIDENT, impact_basis: null, impact_basis_unavailable: true });
    await flushPromises();
    expect(basis(w).text()).toBe("Major impact — basis unavailable");
    expect(basis(w).classes()).toContain("border-dashed");
  });

  it("sits under the meta row, above the impact-link chips", async () => {
    const w = mountDetail({ ...BASE_INCIDENT, impact_basis: { source: "project_default" }, impacts: [LINK] });
    await flushPromises();
    const html = w.html();
    expect(html.indexOf("started")).toBeLessThan(html.indexOf('data-testid="incident-impact-basis"'));
    expect(html.indexOf('data-testid="incident-impact-basis"')).toBeLessThan(html.indexOf('data-testid="incident-impacts"'));
  });

  it("acknowledge() keeps impact_basis — the line does not change after a click (§4.6)", async () => {
    const w = mountDetail({
      ...BASE_INCIDENT,
      service_id: "svc1",
      impact_basis: { source: "service_mapping", mapping: MAPPING, state: "down", service: { name: "Checkout", slug: "checkout" } },
    });
    await flushPromises();
    const before = basis(w).text();
    await w.findAll("button").find((b) => b.text() === "Acknowledge")!.trigger("click");
    await flushPromises();
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(w.text()).toContain("acknowledged");
    expect(basis(w).text()).toBe(before);
  });

  it("acknowledge() keeps impact_basis_unavailable", async () => {
    const w = mountDetail({ ...BASE_INCIDENT, impact_basis: null, impact_basis_unavailable: true });
    await flushPromises();
    await w.findAll("button").find((b) => b.text() === "Acknowledge")!.trigger("click");
    await flushPromises();
    expect(basis(w).text()).toBe("Major impact — basis unavailable");
  });

  it("prints impact none as 'Not specified' on the badge", async () => {
    const w = mountDetail({ ...BASE_INCIDENT, impact: "none", impact_basis: null });
    await flushPromises();
    const badge = w.get('[data-testid="incident-impact-badge"]');
    expect(badge.text()).toBe("Not specified");
    expect(w.text()).not.toMatch(/\bNone\b/);
  });

  it("renders an Impact raised note like the other system notes", async () => {
    const w = mountDetail({ ...BASE_INCIDENT, impact_basis: null }, [
      {
        id: "u1",
        status: "investigating",
        body: "⬆ Impact raised: none → minor — the service is degraded.",
        created_at: "2026-08-17T10:30:00Z",
      },
    ]);
    await flushPromises();
    const note = w.get('[data-testid="incident-update-system-note"]');
    expect(note.attributes("data-note")).toBe("impact_raised");
    expect(note.find("p.font-mono").text()).toBe("⬆ Impact raised: none → minor — the service is degraded.");
  });
});

// FR-041a §5.5, mock §4: the Phone panel on the incident page. The view reads
// GET /incidents/{id}/phone-activity beside the incident, places the panel directly under the
// Timeline and above "Post an update", shows it under revision 6's rule, and keeps a failed read
// from hiding anything else. A 403 or 404 from that read hides the panel.
describe("IncidentDetailView Phone panel", () => {
  const SENT = {
    id: "pd1",
    channel_id: "nc1",
    channel_name: "SMS — Ada",
    kind: "sms",
    alert_kind: "monitor_down",
    number_masked: "+90•••••6869",
    reason: "sent",
    notes: [],
    provider_status: 201,
    provider_code: null,
    provider_ref: null,
    segments: 1,
    attempts: 1,
    created_at: "2026-08-17T10:14:09Z",
    updated_at: "2026-08-17T10:14:10Z",
    subject: { kind: "monitor", name: "checkout-http" },
    service_state: null,
    escalation_step: null,
    recipient_display_name: "Ada Park",
    callback_status: null,
    duration_s: null,
    retry_at: null,
    retry_of: null,
    ack: "none",
    recipient_kind: "user",
  };
  type Answer = { data?: unknown; error?: unknown; response?: { status: number } } | Error;

  function mountPhone(phone: Answer, detail: Record<string, unknown> = { ...BASE_INCIDENT, impacts: [] }) {
    apiMock.GET.mockReset();
    apiMock.POST.mockReset();
    apiMock.GET.mockImplementation((path: string) => {
      if (path.endsWith("/updates")) return Promise.resolve({ data: [] });
      if (path.endsWith("/postmortem")) return Promise.resolve({ error: { error: "not found" }, response: { ok: false, status: 404 } });
      if (path.endsWith("/phone-activity")) return phone instanceof Error ? Promise.reject(phone) : Promise.resolve(phone);
      if (path.includes("/monitors/")) return Promise.resolve({ data: undefined });
      return Promise.resolve({ data: detail });
    });
    apiMock.POST.mockImplementation(() =>
      Promise.resolve({ data: { ...BASE_INCIDENT, acknowledged_at: "2026-08-17T10:20:00Z", acknowledged_by: "u1" } }),
    );
    return mount(IncidentDetailView, { global: { stubs: { RouterLink } } });
  }
  const has = (w: ReturnType<typeof mountPhone>) => w.find('[data-testid="incident-phone-panel"]').exists();

  it("reads the incident's phone activity from its own endpoint", async () => {
    mountPhone({ data: { deliveries: [] } });
    await flushPromises();
    expect(apiMock.GET).toHaveBeenCalledWith("/api/v1/incidents/{incidentID}/phone-activity", {
      params: { path: { incidentID: "inc1" } },
    });
  });

  it("4g-1: telephony off and no delivery — the view places no panel; the next block is Post an update", async () => {
    sessionMock.telephonyEnabled = false;
    const w = mountPhone({ data: { deliveries: [] } });
    await flushPromises();
    expect(has(w)).toBe(false);
    expect(w.text()).not.toContain("No phone alert was sent for this incident.");
    expect(w.text()).toContain("Post an update");
  });

  it("4c: telephony on and no delivery — the panel with its empty line", async () => {
    sessionMock.telephonyEnabled = true;
    const w = mountPhone({ data: { deliveries: [] } });
    await flushPromises();
    expect(has(w)).toBe(true);
    expect(w.text()).toContain("No phone alert was sent for this incident.");
  });

  it("4g-2: telephony off with a delivery — the panel is shown", async () => {
    sessionMock.telephonyEnabled = false;
    const w = mountPhone({ data: { deliveries: [SENT] } });
    await flushPromises();
    expect(has(w)).toBe(true);
    expect(w.findAll('[data-testid="delivery-row"]')).toHaveLength(1);
  });

  it("sits directly under the Timeline and above Post an update", async () => {
    sessionMock.telephonyEnabled = true;
    const w = mountPhone({ data: { deliveries: [SENT] } });
    await flushPromises();
    // The section headings as rendered elements, not their mentions in template comments.
    const html = w.html();
    const timeline = html.indexOf(">Timeline</div>");
    const phone = html.indexOf('data-testid="incident-phone-panel"');
    const post = html.indexOf(">Post an update</div>");
    expect(timeline).toBeGreaterThan(-1);
    expect(post).toBeGreaterThan(-1);
    expect(timeline).toBeLessThan(phone);
    expect(phone).toBeLessThan(post);
  });

  it("4d: a failed read gets its own sentence and hides nothing else on the page", async () => {
    for (const answer of [{ error: { error: "boom" }, response: { status: 500 } }, new Error("network")] as Answer[]) {
      sessionMock.telephonyEnabled = false;
      const w = mountPhone(answer);
      await flushPromises();
      expect(w.get('[data-testid="incident-phone-unavailable"]').text()).toBe(
        "Phone activity could not be read — this is not “nothing was sent”.",
      );
      expect(w.find('[data-testid="incident-load-error"]').exists()).toBe(false);
      expect(w.text()).toContain(BASE_INCIDENT.title);
      expect(w.text()).toContain("Timeline");
      expect(w.text()).toContain("Post an update");
      w.unmount();
    }
  });

  it("a 403 or 404 from the phone read hides the panel, and only the panel", async () => {
    for (const status of [403, 404]) {
      sessionMock.telephonyEnabled = true;
      const w = mountPhone({ error: { error: "forbidden" }, response: { status } });
      await flushPromises();
      expect(has(w), `status ${status}`).toBe(false);
      expect(w.find('[data-testid="incident-load-error"]').exists()).toBe(false);
      expect(w.text()).toContain(BASE_INCIDENT.title);
      expect(w.text()).toContain("Post an update");
      w.unmount();
    }
  });

  // FR-041b mock 4h, 4j–4m: the snooze chip in the header, next to the escalation chip. It is drawn
  // only from the phone-activity answer this page already reads (the incident's JSON does not change,
  // P14), only while the snooze runs and the incident is open and unacknowledged.
  describe("the snooze (part b)", () => {
    const AT = (hms: string) => `2026-08-17T${hms}Z`;
    const ESCALATED = { ...BASE_INCIDENT, impacts: [], escalation_step: 1, last_escalated_at: AT("10:48:00") };
    const SNOOZE = {
      snoozed_at: AT("10:50:31"),
      snoozed_until: AT("11:20:31"),
      active: true,
      paused_seconds: 35 * 60 + 329,
      granted_seconds: 65 * 60,
      cap_seconds: 14400,
    };
    const ACTIONS = [
      { id: "x1", action: "snooze", via: "sms", minutes: 35, created_at: AT("10:08:12"), user_display_name: "Chen Li", delivery_id: "pd1" },
      { id: "x2", action: "snooze", via: "voice", minutes: 30, created_at: AT("10:50:31"), user_display_name: "Ada Park", delivery_id: null },
    ];
    const chip = (w: ReturnType<typeof mountPhone>) => w.find('[data-testid="incident-snooze-chip"]');
    const until = instantClockDayLabel(AT("11:20:31")).clock.slice(0, 5);

    beforeEach(() => {
      vi.useFakeTimers({ toFake: ["Date", "setInterval", "clearInterval"] });
      vi.setSystemTime(new Date(AT("10:56:00")));
    });
    afterEach(() => {
      vi.useRealTimers();
    });

    it("4h, 4j: “⏸ escalation snoozed until HH:MM · 24m left”, in the pause hue, right after the escalation chip", async () => {
      sessionMock.telephonyEnabled = true;
      const w = mountPhone({ data: { deliveries: [SENT], actions: ACTIONS, snooze: SNOOZE } }, ESCALATED);
      await flushPromises();
      expect(chip(w).text()).toBe(`⏸ escalation snoozed until ${until} · 24m left`);
      expect(chip(w).classes()).toEqual(expect.arrayContaining(["bg-maint-weak", "text-maint"]));
      const html = w.html();
      expect(html.indexOf("escalated to step 1")).toBeGreaterThan(-1);
      expect(html.indexOf("escalated to step 1")).toBeLessThan(html.indexOf('data-testid="incident-snooze-chip"'));
      expect(html.indexOf('data-testid="incident-snooze-chip"')).toBeLessThan(html.indexOf("started"));
      // The panel draws the strip and the two actions from the same answer.
      expect(w.get('[data-testid="incident-snooze-strip"]').attributes("data-state")).toBe("running");
      expect(w.findAll('[data-testid="action-row"]')).toHaveLength(2);
      w.unmount();
    });

    it("counts down with the page's clock, and goes when the snooze ends — the strip then reads 4l", async () => {
      const w = mountPhone({ data: { deliveries: [SENT], actions: ACTIONS, snooze: SNOOZE } }, ESCALATED);
      await flushPromises();
      vi.advanceTimersByTime(60_000);
      await flushPromises();
      expect(chip(w).text()).toMatch(/· 23m left$/);
      vi.advanceTimersByTime(24 * 60_000);
      await flushPromises();
      expect(chip(w).exists()).toBe(false);
      expect(w.get('[data-testid="incident-snooze-strip"]').attributes("data-state")).toBe("ended");
      w.unmount();
    });

    // §5.5 revision 14 (the external review's P2): the page's clock at the read is not the server's.
    // A first 30-minute snooze read with the browser 200 ms behind used to say "31 min … (1 ended, 30
    // running) · 3 h 29 min left"; the limit now comes from the answer's granted_seconds alone.
    it("a first snooze read on a browser clock 200 ms behind: 30 min granted, 3 h 30 min left", async () => {
      vi.setSystemTime(new Date(new Date(AT("10:50:31")).getTime() - 200));
      const first = { ...SNOOZE, paused_seconds: 0, granted_seconds: 30 * 60 };
      const w = mountPhone({ data: { deliveries: [SENT], actions: [ACTIONS[1]], snooze: first } }, ESCALATED);
      await flushPromises();
      expect(w.get('[data-testid="snooze-cap-text"]').text().replace(/\s+/g, " ").trim()).toBe(
        "30 min of the 4 h limit granted · 3 h 30 min left",
      );
      expect(chip(w).text()).toBe(`⏸ escalation snoozed until ${until} · 30m left`);
      w.unmount();
    });

    it("4l: an ended snooze has no chip", async () => {
      const w = mountPhone({ data: { deliveries: [SENT], actions: ACTIONS, snooze: { ...SNOOZE, active: false, snoozed_until: AT("10:55:00") } } }, ESCALATED);
      await flushPromises();
      expect(chip(w).exists()).toBe(false);
      w.unmount();
    });

    it("4m: acknowledged or resolved — no chip and no strip; the action rows stay", async () => {
      for (const detail of [
        { ...ESCALATED, acknowledged_at: AT("10:55:00"), acknowledged_by: "u1" },
        { ...ESCALATED, status: "resolved", resolved_at: AT("10:55:00") },
      ]) {
        const w = mountPhone({ data: { deliveries: [SENT], actions: ACTIONS, snooze: SNOOZE } }, detail);
        await flushPromises();
        expect(chip(w).exists()).toBe(false);
        expect(w.find('[data-testid="incident-snooze-strip"]').exists()).toBe(false);
        expect(w.findAll('[data-testid="action-row"]')).toHaveLength(2);
        w.unmount();
      }
    });

    it("acknowledging on the page takes the chip and the strip away", async () => {
      const w = mountPhone({ data: { deliveries: [SENT], actions: ACTIONS, snooze: SNOOZE } }, ESCALATED);
      await flushPromises();
      expect(chip(w).exists()).toBe(true);
      await w.findAll("button").find((b) => b.text() === "Acknowledge")!.trigger("click");
      await flushPromises();
      expect(chip(w).exists()).toBe(false);
      expect(w.find('[data-testid="incident-snooze-strip"]').exists()).toBe(false);
      w.unmount();
    });

    it("a failed read shows no chip rather than a guessed one", async () => {
      const w = mountPhone({ error: { error: "boom" }, response: { status: 500 } }, ESCALATED);
      await flushPromises();
      expect(chip(w).exists()).toBe(false);
      expect(w.find('[data-testid="incident-phone-unavailable"]').exists()).toBe(true);
      w.unmount();
    });

    it("P14: telephony off and nothing by phone — no panel, no chip, no clock, and no request the page did not make before", async () => {
      sessionMock.telephonyEnabled = false;
      for (const answer of [{ data: { deliveries: [], actions: [], snooze: null } }, { data: { deliveries: [] } }]) {
        const w = mountPhone(answer, ESCALATED);
        await flushPromises();
        expect(w.find('[data-testid="incident-phone-panel"]').exists()).toBe(false);
        expect(chip(w).exists()).toBe(false);
        expect(w.text()).not.toMatch(/snooze/i);
        expect(vi.getTimerCount(), "no ticking clock for a page with no snooze").toBe(0);
        const paths = apiMock.GET.mock.calls.map(([path]) => path as string);
        expect(paths.filter((p) => p.includes("phone"))).toEqual(["/api/v1/incidents/{incidentID}/phone-activity"]);
        expect(paths.filter((p) => /snooze|action/i.test(p))).toEqual([]);
        w.unmount();
      }
    });
  });

  it("acknowledge() carries the incident's ref over — the base response lacks it (D21)", async () => {
    const w = mountPhone({ data: { deliveries: [] } }, { ...BASE_INCIDENT, impacts: [], ref: "X7K2P9QM" });
    await flushPromises();
    const vm = w.vm as unknown as { incident: { ref?: string; acknowledged_at?: string } | null };
    expect(vm.incident?.ref).toBe("X7K2P9QM");
    await w.findAll("button").find((b) => b.text() === "Acknowledge")!.trigger("click");
    await flushPromises();
    expect(apiMock.POST).toHaveBeenCalledTimes(1);
    expect(vm.incident?.acknowledged_at).toBe("2026-08-17T10:20:00Z");
    expect(vm.incident?.ref).toBe("X7K2P9QM");
  });
});

describe("IncidentDetailView — the /i/:ref workspace notice (mock 5a-2)", () => {
  it("shows the notice /i/:ref left, once, above the title, and Dismiss removes it", async () => {
    uiMock.takeIncidentNotice.mockReturnValue("Switched to Acme / prod to open this incident.");
    const w = mountWith(BASE_INCIDENT);
    await flushPromises();
    expect(uiMock.takeIncidentNotice).toHaveBeenCalledTimes(1);
    const notice = w.find('[data-testid="incident-notice"]');
    expect(notice.exists()).toBe(true);
    expect(notice.text()).toContain("Switched to Acme / prod to open this incident.");
    // Above the title, as drawn: the notice sits between the breadcrumb and the heading.
    const html = w.html();
    expect(html.indexOf('data-testid="incident-notice"')).toBeLessThan(html.indexOf(BASE_INCIDENT.title));
    const dismiss = notice.findAll("button").find((b) => b.text() === "Dismiss");
    expect(dismiss).toBeTruthy();
    await dismiss!.trigger("click");
    expect(w.find('[data-testid="incident-notice"]').exists()).toBe(false);
  });

  it("no notice when the workspace did not change (nothing was left)", async () => {
    const w = mountWith(BASE_INCIDENT);
    await flushPromises();
    expect(w.find('[data-testid="incident-notice"]').exists()).toBe(false);
  });
});
