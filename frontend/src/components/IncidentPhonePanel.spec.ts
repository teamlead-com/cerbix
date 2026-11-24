import { type VueWrapper, flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import IncidentPhonePanel from "@/components/IncidentPhonePanel.vue";
import { relTime } from "@/lib/incident";
import type { IncidentSnooze, PhoneAction, PhoneDelivery } from "@/lib/phone";
import { instantClockDayLabel } from "@/lib/wallclock";
import IncidentDetailView from "@/views/IncidentDetailView.vue";

// FR-041a §4.5 and §5.5, mock §4 (4a–4g), revision 6 and the §14 tables: the incident page's Phone
// panel. What is pinned here:
//
//   * WHEN it shows (revision 6): with a delivery, OR with telephony on. Telephony off and no
//     delivery → no panel at all (4g-1); a trace is never hidden because the switch is off now
//     (4g-2, P7). A failed read is 4d whatever the switch says, because the deliveries are unknown.
//   * The rows are the API's, in the API's order — OLDEST first (P3-2) — never re-sorted.
//   * Each row: the reason chip in words and hue, the channel, the mask (never a number), SMS / Call,
//     the alert without the subject the page already names (one label for a monitor's recovery,
//     "Service alert · recovered" for a service's), the second line (HTTP status, provider code,
//     attempts — never "timeout", "5 s" or "retrying"; a storm limit named without a number; the
//     recipient's name for a not_deliverable cause), and the notes (`no_incident_ref` with its
//     words; an unknown note as its raw chip alone).
//   * The view's read (`loadPhone`): an answer for an incident the page has left is dropped — it
//     never paints its deliveries on the incident now on screen.

// Only the last describe mounts IncidentDetailView; these mocks are what it needs (as in
// IncidentDetailView.spec.ts), with a route whose id can change under the mounted page.
const apiMock = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("@/api/client", () => ({ api: apiMock }));
const routeRaw = vi.hoisted(() => ({ params: { id: "inc-a" } }));
vi.mock("vue-router", async () => {
  const { reactive } = await import("vue");
  const route = reactive(routeRaw);
  return { useRoute: () => route, RouterLink: { props: ["to"], template: "<a><slot /></a>" } };
});
vi.mock("@/components/AppShell.vue", () => ({
  default: { name: "AppShell", template: "<div><slot name='actions' /><slot /></div>" },
}));
vi.mock("@/stores/session", () => ({ useSession: () => ({ canProjectWrite: () => true, telephonyEnabled: true }) }));
const workspaceRaw = vi.hoisted(() => ({
  init: () => Promise.resolve(),
  orgId: "o1",
  projectId: "p1",
  orgName: "Org A",
  projectName: "Project A",
  transitionPending: false,
  transitionError: "",
  transition: { generation: 0, pendingOrgId: "", error: "", failedOrgId: "" },
}));
vi.mock("@/stores/workspace", async () => {
  const { reactive } = await import("vue");
  const ws = reactive(workspaceRaw);
  return { useWorkspace: () => ws };
});
vi.mock("@/stores/ui", () => ({ useUi: () => ({ takeIncidentNotice: () => "" }) }));

const NOW = "2026-11-18T14:28:00Z";
const AT = (hms: string) => `2026-11-18T${hms}Z`;

function delivery(over: Partial<PhoneDelivery>): PhoneDelivery {
  return {
    id: "d",
    channel_id: "nc",
    channel_name: "SMS — on-call",
    kind: "sms",
    alert_kind: "service_health",
    number_masked: "+1•••••0147",
    reason: "sent",
    notes: [],
    provider_status: 201,
    provider_code: null,
    provider_ref: null,
    segments: 1,
    attempts: 1,
    created_at: AT("14:06:58"),
    updated_at: AT("14:06:59"),
    subject: { kind: "service", name: "checkout" },
    service_state: "down",
    escalation_step: null,
    recipient_display_name: null,
    callback_status: null,
    duration_s: null,
    retry_at: null,
    retry_of: null,
    ack: "none",
    recipient_kind: "user",
    fallback_status: null,
    fallback_channel_name: null,
    ...over,
  };
}

const step = (n: number): Partial<PhoneDelivery> => ({
  alert_kind: "escalation_step",
  escalation_step: n,
  service_state: null,
});

// Mock 4a: a service incident on its second escalation step, every part-(a) outcome that can meet
// one incident — oldest first, as the API returns it.
const MOCK_4A: PhoneDelivery[] = [
  delivery({ id: "a1", provider_ref: "SM3f00000000000000a91c" }),
  delivery({ id: "a2", channel_name: "NOC duty phone", number_masked: "+44•••••0199", provider_ref: "SM8b00000000000000004de", recipient_kind: "number" }),
  delivery({
    id: "a3",
    channel_name: "SMS — Eli",
    number_masked: null,
    reason: "not_deliverable",
    notes: ["recipient_not_eligible"],
    provider_status: null,
    segments: 0,
    attempts: 0,
    recipient_display_name: "Eli Moreau",
    created_at: AT("14:06:59"),
  }),
  delivery({
    id: "a4",
    channel_name: "Call — Ada",
    kind: "voice",
    number_masked: "+90•••••6869",
    reason: "provider_rejected",
    provider_status: 400,
    provider_code: "21215",
    segments: 0,
    created_at: AT("14:14:02"),
    ...step(1),
  }),
  delivery({ id: "a5", reason: "outcome_unknown", provider_status: null, segments: 0, created_at: AT("14:21:05"), ...step(2) }),
  delivery({
    id: "a6",
    channel_name: "Call — Chen",
    kind: "voice",
    reason: "provider_unreachable",
    provider_status: 503,
    segments: 0,
    attempts: 3,
    created_at: AT("14:21:05"),
    ...step(2),
  }),
  delivery({
    id: "a7",
    channel_name: "Call — Dara",
    kind: "voice",
    number_masked: "+49•••••3302",
    reason: "sending",
    provider_status: null,
    segments: 0,
    attempts: 0,
    created_at: AT("14:21:06"),
    ...step(2),
  }),
];

const mounted: VueWrapper[] = [];
function mountPanel(props: {
  state?: "loading" | "ready" | "failed";
  deliveries?: PhoneDelivery[];
  telephonyEnabled?: boolean;
  actions?: PhoneAction[];
  snooze?: IncidentSnooze | null;
  settled?: boolean;
  now?: number;
}) {
  const w = mount(IncidentPhonePanel, {
    props: {
      state: props.state ?? "ready",
      deliveries: props.deliveries ?? [],
      telephonyEnabled: props.telephonyEnabled ?? false,
      ...(props.actions ? { actions: props.actions } : {}),
      ...(props.snooze !== undefined ? { snooze: props.snooze } : {}),
      ...(props.settled !== undefined ? { settled: props.settled } : {}),
      ...(props.now !== undefined ? { now: props.now } : {}),
    },
  });
  mounted.push(w);
  return w;
}

const norm = (s: string) => s.replace(/\s+/g, " ").trim();
const panel = (w: VueWrapper) => w.find('[data-testid="incident-phone-panel"]');
const rows = (w: VueWrapper) => w.findAll('[data-testid="delivery-row"]');
type Row = ReturnType<typeof rows>[number];
const part = (row: Row, id: string) => norm(row.get(`[data-testid="${id}"]`).text());
const detail = (row: Row) =>
  row
    .findAll('[data-testid="delivery-detail"] > *')
    .map((e) => norm(e.text()))
    .join(" ");

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(new Date(NOW));
});
afterEach(() => {
  while (mounted.length) mounted.pop()!.unmount();
  vi.useRealTimers();
});

describe("IncidentPhonePanel — when it shows (revision 6, §5.5)", () => {
  it("4g-1: no delivery and telephony off → no panel at all", async () => {
    const w = mountPanel({ deliveries: [], telephonyEnabled: false });
    await flushPromises();
    expect(panel(w).exists()).toBe(false);
    expect(norm(w.text())).toBe("");
  });

  it("4c: no delivery and telephony on → the panel with its one empty line", async () => {
    const w = mountPanel({ deliveries: [], telephonyEnabled: true });
    expect(panel(w).exists()).toBe(true);
    expect(norm(w.get('[data-testid="incident-phone-title"]').text())).toBe("Phone");
    expect(norm(w.get('[data-testid="incident-phone-empty"]').text())).toBe("No phone alert was sent for this incident.");
    // No count chip on an empty list; the status-page chip stays.
    expect(w.find('[data-testid="incident-phone-count"]').exists()).toBe(false);
    expect(norm(w.get('[data-testid="incident-phone-public"]').text())).toBe("not on the status page");
    expect(rows(w)).toHaveLength(0);
  });

  it("4g-2: deliveries and telephony off → the panel with both rows; the switch-off row reads its sentence", () => {
    const w = mountPanel({
      telephonyEnabled: false,
      deliveries: [
        delivery({
          id: "g1",
          channel_name: "SMS — Ada",
          number_masked: "+90•••••6869",
          alert_kind: "monitor_down",
          subject: { kind: "monitor", name: "checkout-http" },
          service_state: null,
          created_at: "2026-11-18T08:02:11Z",
        }),
        delivery({
          id: "g2",
          channel_name: "SMS — Ada",
          number_masked: null,
          reason: "telephony_disabled",
          alert_kind: "monitor_recovered",
          subject: { kind: "monitor", name: "checkout-http" },
          service_state: null,
          provider_status: null,
          segments: 0,
          attempts: 0,
          created_at: "2026-11-18T09:47:30Z",
        }),
      ],
    });
    expect(panel(w).exists()).toBe(true);
    expect(norm(w.get('[data-testid="incident-phone-count"]').text())).toBe("2 deliveries");
    const [sent, off] = rows(w);
    expect(part(sent, "delivery-alert")).toBe("Monitor down");
    expect(part(off, "delivery-reason")).toBe("Phone alerts off");
    expect(part(off, "delivery-alert")).toBe("Monitor recovery");
    expect(detail(off)).toBe("Phone alerts were switched off for this project.");
    expect(w.find('[data-testid="incident-phone-empty"]').exists()).toBe(false);
  });

  it("4d: a failed read says what it is not, dashed — with telephony off as with it on", () => {
    for (const telephonyEnabled of [false, true]) {
      const w = mountPanel({ state: "failed", telephonyEnabled });
      expect(panel(w).exists(), `telephony ${telephonyEnabled}`).toBe(true);
      const el = w.get('[data-testid="incident-phone-unavailable"]');
      expect(norm(el.text())).toBe("Phone activity could not be read — this is not “nothing was sent”.");
      expect(el.classes()).toContain("border-dashed");
      expect(w.find('[data-testid="incident-phone-empty"]').exists()).toBe(false);
      expect(w.find('[data-testid="incident-phone-count"]').exists()).toBe(false);
    }
  });

  it("renders nothing while the list is being read — the rule reads the list first", () => {
    const w = mountPanel({ state: "loading", telephonyEnabled: true });
    expect(panel(w).exists()).toBe(false);
  });
});

describe("IncidentPhonePanel — mock 4a", () => {
  it("counts the deliveries: “7 deliveries”, “1 delivery”", () => {
    expect(norm(mountPanel({ deliveries: MOCK_4A }).get('[data-testid="incident-phone-count"]').text())).toBe("7 deliveries");
    expect(norm(mountPanel({ deliveries: [MOCK_4A[0]] }).get('[data-testid="incident-phone-count"]').text())).toBe("1 delivery");
  });

  it("keeps the API's order — oldest first — and never re-sorts", () => {
    expect(rows(mountPanel({ deliveries: MOCK_4A })).map((r) => r.attributes("data-id"))).toEqual([
      "a1",
      "a2",
      "a3",
      "a4",
      "a5",
      "a6",
      "a7",
    ]);
    // Rows whose times would sort otherwise stay as given: the server owns the order.
    const given = [MOCK_4A[6], MOCK_4A[0], MOCK_4A[3]];
    expect(rows(mountPanel({ deliveries: given })).map((r) => r.attributes("data-id"))).toEqual(["a7", "a1", "a4"]);
  });

  it("draws every row: reason chip and hue, channel, mask, SMS / Call, alert, second line", () => {
    const w = mountPanel({ deliveries: MOCK_4A });
    const want = [
      { chip: "Sent", tone: "text-up", cn: "SMS — on-call", mask: "+1•••••0147", kind: "SMS", alert: "Service alert · down", l2: "HTTP 201 1 segment 1 attempt ref SM3f…a91c" },
      // A fixed number's SMS says why it has no reply code (4h, owner ruling 2026-11-20).
      {
        chip: "Sent",
        tone: "text-up",
        cn: "NOC duty phone",
        mask: "+44•••••0199",
        kind: "SMS",
        alert: "Service alert · down",
        l2: "HTTP 201 1 segment 1 attempt ref SM8b…04de no reply code: a fixed number names nobody",
      },
      {
        chip: "Not deliverable",
        tone: "text-ink-3",
        cn: "SMS — Eli",
        mask: null,
        kind: "SMS",
        alert: "Service alert · down",
        l2: "recipient_not_eligible Eli Moreau could no longer open this project when it was sent",
      },
      { chip: "Rejected by provider", tone: "text-down", cn: "Call — Ada", mask: "+90•••••6869", kind: "Call", alert: "Escalation step 1", l2: "HTTP 400 · code 21215 1 attempt" },
      { chip: "Outcome unknown", tone: "text-degraded", cn: "SMS — on-call", mask: "+1•••••0147", kind: "SMS", alert: "Escalation step 2", l2: "1 attempt" },
      { chip: "Provider unreachable", tone: "text-degraded", cn: "Call — Chen", mask: "+1•••••0147", kind: "Call", alert: "Escalation step 2", l2: "HTTP 503 3 attempts" },
      { chip: "Sending", tone: "border-dashed", cn: "Call — Dara", mask: "+49•••••3302", kind: "Call", alert: "Escalation step 2", l2: "waiting for the provider's answer" },
    ];
    const r = rows(w);
    expect(r).toHaveLength(7);
    want.forEach((x, i) => {
      const row = r[i];
      expect(part(row, "delivery-reason"), `row ${i + 1} chip`).toBe(x.chip);
      expect(row.get('[data-testid="delivery-reason"]').classes(), `row ${i + 1} tone`).toContain(x.tone);
      expect(part(row, "delivery-channel"), `row ${i + 1} channel`).toBe(x.cn);
      if (x.mask) expect(part(row, "delivery-mask"), `row ${i + 1} mask`).toBe(x.mask);
      else expect(row.find('[data-testid="delivery-mask"]').exists(), `row ${i + 1} has no number`).toBe(false);
      expect(part(row, "delivery-kind"), `row ${i + 1} kind`).toBe(x.kind);
      expect(part(row, "delivery-alert"), `row ${i + 1} alert`).toBe(x.alert);
      expect(detail(row), `row ${i + 1} second line`).toBe(x.l2);
    });
    // The cause of not_deliverable is the small mono chip; outcome_unknown has its sentence.
    expect(r[2].get('[data-testid="delivery-note"]').text()).toBe("recipient_not_eligible");
    expect(part(r[4], "delivery-why")).toBe(
      "The process sending it stopped before the provider's answer was stored. It may have arrived; cerbix did not send it again, so it is not counted as delivered.",
    );
    expect(r[0].find('[data-testid="delivery-why"]').exists()).toBe(false);
  });

  it("heads the panel “Phone”, the count, and “not on the status page”", () => {
    const w = mountPanel({ deliveries: MOCK_4A });
    expect(norm(w.get('[data-testid="incident-phone-title"]').text())).toBe("Phone");
    expect(norm(w.get('[data-testid="incident-phone-public"]').text())).toBe("not on the status page");
  });

  it("puts the clock over “21m ago”, with the offset of the instant", () => {
    const w = mountPanel({ deliveries: MOCK_4A });
    const row = rows(w)[0];
    const at = instantClockDayLabel(MOCK_4A[0].created_at);
    expect(part(row, "delivery-clock")).toBe(at.clock);
    expect(at.clock).toMatch(/^\d\d:\d\d:\d\d$/);
    expect(part(row, "delivery-ago")).toBe("21m ago");
    expect(part(row, "delivery-ago")).toBe(relTime(MOCK_4A[0].created_at));
    expect(part(row, "delivery-offset")).toBe(at.offset);
  });

  it("names the alert without the subject the page already names; one label for a monitor's recovery", () => {
    const w = mountPanel({
      deliveries: [
        delivery({ id: "k1", alert_kind: "monitor_recovered", subject: { kind: "monitor", name: "checkout-http" }, service_state: null }),
        delivery({ id: "k2", alert_kind: "service_recovered", service_state: null }),
        delivery({ id: "k3", alert_kind: "monitor_down", subject: null, service_state: null }),
      ],
    });
    expect(rows(w).map((r) => part(r, "delivery-alert"))).toEqual(["Monitor recovery", "Service alert · recovered", "Monitor down"]);
  });

  it("shows only masked numbers — a full number that reaches the panel anyway is never printed", () => {
    // The API sends no full number; this one is planted where a careless row would pick it up. The
    // channel's name is the operator's own text and is printed as it is, so it is not planted there.
    const FULL = "+905551236869";
    const leaky = MOCK_4A.map((d) => ({ ...d, number: FULL, to: FULL, recipient_number: FULL }) as PhoneDelivery);
    const w = mountPanel({ deliveries: leaky });
    const UNMASKED = /\d{7,}/; // a mask keeps at most 4 digits in a row; no other text here has 7
    expect(FULL, "the pattern catches the planted number").toMatch(UNMASKED);
    expect(rows(w)).toHaveLength(7);
    expect(w.text()).not.toMatch(UNMASKED);
    expect(w.html()).not.toContain("5551236869");
    expect(part(rows(w)[3], "delivery-mask")).toBe("+90•••••6869");
  });

  it("never says “timeout”, “5 s” or “retrying”", () => {
    const w = mountPanel({ deliveries: MOCK_4A });
    expect(norm(w.text())).not.toMatch(/timeout|retrying|5 s\b/i);
  });
});

describe("IncidentPhonePanel — 4b: every part-(a) reason as the panel prints it", () => {
  it("prints the chip and the second line of each of the nine reasons", () => {
    const cases: [Partial<PhoneDelivery>, string, string][] = [
      [{ reason: "sending", provider_status: null, attempts: 0 }, "Sending", "waiting for the provider's answer"],
      [{ reason: "sent" }, "Sent", "HTTP 201 1 segment 1 attempt"],
      [{ reason: "provider_unreachable", provider_status: 429, segments: 0, attempts: 2 }, "Provider unreachable", "HTTP 429 2 attempts"],
      [{ reason: "provider_rejected", provider_status: 302, segments: 0 }, "Rejected by provider", "HTTP 302 · redirect not followed 1 attempt"],
      [{ reason: "outcome_unknown", provider_status: null, segments: 0 }, "Outcome unknown", "1 attempt"],
      [
        { reason: "not_deliverable", notes: ["no_verified_number"], recipient_display_name: "Ada Park", number_masked: null, provider_status: null, attempts: 0 },
        "Not deliverable",
        "no_verified_number Ada Park had no verified number when it was sent",
      ],
      [
        { reason: "voice_unsupported_by_provider", kind: "voice", provider_status: null, attempts: 0 },
        "Calls not supported",
        "The provider in use cannot place calls.",
      ],
      [{ reason: "telephony_disabled", provider_status: null, attempts: 0 }, "Phone alerts off", "Phone alerts were switched off for this project."],
      [
        { reason: "storm_limited", notes: ["storm_per_incident"], provider_status: null, attempts: 0 },
        "Storm limit",
        "too many messages to this number for this incident in the last hour",
      ],
    ];
    const w = mountPanel({ deliveries: cases.map(([over], i) => delivery({ id: `r${i}`, ...over })) });
    const r = rows(w);
    expect(r).toHaveLength(9);
    cases.forEach(([, chip, l2], i) => {
      expect(part(r[i], "delivery-reason"), `reason ${i}`).toBe(chip);
      expect(detail(r[i]), `reason ${i} second line`).toBe(l2);
    });
  });

  it("names a storm limit without a number, for either limit", () => {
    const w = mountPanel({
      deliveries: [
        delivery({ id: "s1", reason: "storm_limited", notes: ["storm_per_incident"], provider_status: null, attempts: 0, segments: 0 }),
        delivery({ id: "s2", reason: "storm_limited", notes: ["storm_per_number"], provider_status: null, attempts: 0, segments: 0 }),
      ],
    });
    for (const row of rows(w)) expect(detail(row)).not.toMatch(/\d/);
    expect(detail(rows(w)[1])).toBe("too many messages to this number in the last hour");
  });

  it("prints the link notes beside any reason with their words", () => {
    const w = mountPanel({ deliveries: [delivery({ id: "n1", notes: ["no_public_url", "link_omitted"] })] });
    const row = rows(w)[0];
    expect(row.findAll('[data-testid="delivery-note"]').map((n) => n.text())).toEqual(["no_public_url", "link_omitted"]);
    expect(row.findAll('[data-testid="delivery-note-label"]').map((n) => norm(n.text()))).toEqual([
      "sent without a link",
      "link dropped to fit the message",
    ]);
  });

  it("shows an unknown note as its raw chip alone, never dropped", () => {
    const w = mountPanel({ deliveries: [delivery({ id: "n2", notes: ["a_future_note"] })] });
    const row = rows(w)[0];
    expect(row.findAll('[data-testid="delivery-note"]').map((n) => n.text())).toEqual(["a_future_note"]);
    expect(row.findAll('[data-testid="delivery-note-label"]')).toHaveLength(0);
  });
});

describe("IncidentPhonePanel — 4e: a monitor's DOWN sent before the incident opened", () => {
  it("reads the no_incident_ref note as “sent before the incident opened — no link”", () => {
    const w = mountPanel({
      deliveries: [
        delivery({
          id: "e1",
          channel_name: "SMS — Ada",
          number_masked: "+90•••••6869",
          alert_kind: "monitor_down",
          subject: { kind: "monitor", name: "checkout-http" },
          service_state: null,
          notes: ["no_incident_ref"],
        }),
      ],
    });
    expect(norm(w.get('[data-testid="incident-phone-count"]').text())).toBe("1 delivery");
    const row = rows(w)[0];
    expect(part(row, "delivery-alert")).toBe("Monitor down");
    expect(part(row, "delivery-note")).toBe("no_incident_ref");
    expect(part(row, "delivery-note-label")).toBe("sent before the incident opened — no link");
    expect(detail(row)).toBe("HTTP 201 1 segment 1 attempt no_incident_ref sent before the incident opened — no link");
  });
});

// ── FR-041b (part b): mock phone-alerts-b §4 (4h–4o) ────────────────────────────────────────────

const clockOf = (iso: string) => instantClockDayLabel(iso).clock;
const offsetOf = (iso: string) => instantClockDayLabel(iso).offset;
const anyRows = (w: VueWrapper) => w.findAll('[data-testid="delivery-row"], [data-testid="action-row"]');
const actionRows = (w: VueWrapper) => w.findAll('[data-testid="action-row"]');
const actionDetail = (row: Row) =>
  row
    .findAll('[data-testid="action-detail"] > *')
    .map((e) => norm(e.text()))
    .join(" ");

function action(over: Partial<PhoneAction> = {}): PhoneAction {
  return {
    id: "act",
    action: "snooze",
    via: "sms",
    minutes: 35,
    created_at: AT("14:08:12"),
    user_display_name: "Chen Li",
    delivery_id: "h1",
    ...over,
  };
}

// Mock 4h: a service incident snoozed twice — by SMS, then by a keypress on the retried call. It is
// 14:56 now.
const NOW_4H = new Date(AT("14:56:00")).getTime();
const MOCK_4H_D: PhoneDelivery[] = [
  delivery({ id: "h1", channel_name: "SMS — Chen", callback_status: "delivered", provider_ref: "SM3f00000000000000a91c", ack: "closed" }),
  delivery({ id: "h2", channel_name: "NOC duty phone", number_masked: "+44•••••0199", callback_status: "delivered", recipient_kind: "number" }),
  delivery({
    id: "h3",
    channel_name: "Call — Ada",
    kind: "voice",
    number_masked: "+90•••••6869",
    segments: 0,
    callback_status: "no-answer",
    provider_ref: "CA3f00000000000000a91c",
    created_at: AT("14:47:58"),
    ...step(1),
  }),
  delivery({
    id: "h4",
    channel_name: "Call — Ada",
    kind: "voice",
    number_masked: "+90•••••6869",
    segments: 0,
    callback_status: "completed",
    duration_s: 41,
    provider_ref: "CA9d000000000000071e0",
    retry_of: "h3",
    created_at: AT("14:50:00"),
    ...step(1),
  }),
];
const MOCK_4H_A: PhoneAction[] = [
  action({ id: "x1" }),
  action({ id: "x2", via: "voice", minutes: 30, created_at: AT("14:50:31"), user_display_name: "Ada Park", delivery_id: "h4" }),
];
const SNOOZE_4H: IncidentSnooze = {
  snoozed_at: AT("14:50:31"),
  snoozed_until: AT("15:20:31"),
  active: true,
  paused_seconds: 35 * 60 + 329,
  granted_seconds: 65 * 60,
  cap_seconds: 14400,
};

describe("IncidentPhonePanel — 4h: one list, oldest first, actions between deliveries", () => {
  const mount4h = () => mountPanel({ deliveries: MOCK_4H_D, actions: MOCK_4H_A, snooze: SNOOZE_4H, now: NOW_4H });

  it("counts both lists: “4 deliveries · 2 actions”, “3 deliveries · 1 action”", () => {
    expect(norm(mount4h().get('[data-testid="incident-phone-count"]').text())).toBe("4 deliveries · 2 actions");
    const w = mountPanel({ deliveries: MOCK_4H_D.slice(0, 3), actions: [MOCK_4H_A[0]], now: NOW_4H });
    expect(norm(w.get('[data-testid="incident-phone-count"]').text())).toBe("3 deliveries · 1 action");
  });

  it("merges deliveries and actions by time, oldest first", () => {
    expect(anyRows(mount4h()).map((r) => r.attributes("data-id"))).toEqual(["h1", "h2", "x1", "h3", "h4", "x2"]);
  });

  it("draws each delivery with the provider's report after the reason, and the reply code's state", () => {
    const r = rows(mount4h());
    expect(part(r[0], "delivery-reason")).toBe("Sent");
    expect(part(r[0], "delivery-callback")).toBe("Delivered");
    expect(r[0].get('[data-testid="delivery-callback"]').classes()).toEqual(expect.arrayContaining(["border-current", "bg-transparent", "text-up"]));
    expect(detail(r[0])).toBe("HTTP 201 1 segment 1 attempt ref SM3f…a91c reply code closed");
    expect(part(r[0], "delivery-ack")).toBe("reply code");
    expect(part(r[1], "delivery-callback")).toBe("Delivered");
    expect(detail(r[1])).toBe("HTTP 201 1 segment 1 attempt no reply code: a fixed number names nobody");
    expect(part(r[1], "delivery-no-code")).toBe("no reply code: a fixed number names nobody");
    expect(r[1].find('[data-testid="delivery-ack"]').exists(), "the phrase is plain text, not the code chip").toBe(false);
    expect(r[0].find('[data-testid="delivery-no-code"]').exists()).toBe(false);
    expect(part(r[2], "delivery-callback")).toBe("No answer");
    expect(r[2].get('[data-testid="delivery-callback"]').classes()).toContain("text-degraded");
    expect(part(r[2], "delivery-alert")).toBe("Escalation step 1");
    expect(detail(r[2])).toBe("HTTP 201 1 attempt ref CA3f…a91c");
  });

  it("a fixed number's SMS that sent nothing draws no phrase; the sent one does (4h)", () => {
    const duty = { channel_name: "NOC duty phone", number_masked: "+44•••••0199", recipient_kind: "number" } as const;
    const w = mountPanel({
      deliveries: [
        delivery({ id: "s1", ...duty }),
        delivery({ id: "n1", ...duty, reason: "storm_limited", notes: ["storm_per_number"], provider_status: null, segments: 0, attempts: 0 }),
        delivery({ id: "n2", ...duty, number_masked: null, reason: "not_deliverable", notes: ["no_verified_number"], provider_status: null, segments: 0, attempts: 0 }),
        delivery({ id: "n3", ...duty, reason: "telephony_disabled", provider_status: null, segments: 0, attempts: 0 }),
      ],
      now: NOW_4H,
    });
    const r = rows(w);
    expect(r).toHaveLength(4);
    expect(part(r[0], "delivery-no-code")).toBe("no reply code: a fixed number names nobody");
    for (const row of r.slice(1)) {
      expect(row.find('[data-testid="delivery-no-code"]').exists(), row.attributes("data-id")).toBe(false);
      expect(norm(row.text()), row.attributes("data-id")).not.toMatch(/reply code|names nobody/);
    }
  });

  it("says nothing about a code on a person's SMS without one, nor on a call — to a person or to a fixed number", () => {
    const w = mountPanel({
      deliveries: [
        delivery({ id: "u1", channel_name: "SMS — Chen", alert_kind: "service_recovered", ack: "none" }),
        delivery({ id: "f1", channel_name: "NOC duty call", kind: "voice", segments: 0, recipient_kind: "number", ...step(1) }),
        delivery({ id: "u2", channel_name: "Call — Ada", kind: "voice", segments: 0, ...step(1) }),
      ],
      now: NOW_4H,
    });
    const r = rows(w);
    expect(r).toHaveLength(3);
    for (const row of r) {
      expect(row.find('[data-testid="delivery-no-code"]').exists(), row.attributes("data-id")).toBe(false);
      expect(row.find('[data-testid="delivery-ack"]').exists(), row.attributes("data-id")).toBe(false);
      expect(norm(row.text())).not.toMatch(/reply code/);
    }
  });

  it("the retry: under its call with the joining rule, “Answered 0:41”, “Called again”, “retry of the … call”", () => {
    const r = rows(mount4h())[3];
    expect(r.attributes("data-child")).toBe("true");
    expect(r.get('[data-testid="delivery-body"]').classes()).toEqual(expect.arrayContaining(["border-l-2", "border-border-strong"]));
    expect(part(r, "delivery-callback")).toBe("Answered 0:41");
    expect(part(r, "delivery-callback-duration")).toBe("0:41");
    expect(part(r, "delivery-channel")).toBe("Call — Ada");
    expect(part(r, "delivery-mask")).toBe("+90•••••6869");
    expect(part(r, "delivery-kind")).toBe("Call");
    expect(part(r, "delivery-alert")).toBe("Called again");
    expect(detail(r)).toBe(`retry of the ${clockOf(AT("14:47:58"))} call HTTP 201 1 attempt ref CA9d…71e0`);
    expect(rows(mount4h())[2].attributes("data-child")).toBeUndefined();
  });

  it("an action row: its chip leads, then the person and how; the second line what it answered and until when", () => {
    vi.setSystemTime(NOW_4H); // "48m ago", as the mock's 14:56
    const [chen, ada] = actionRows(mount4h());
    expect(part(chen, "action-chip")).toBe("Snoozed 35 min");
    expect(chen.get('[data-testid="action-chip"]').classes()).toEqual(expect.arrayContaining(["bg-maint-weak", "text-maint"]));
    expect(part(chen, "action-who")).toBe("Chen Li");
    expect(part(chen, "action-via")).toBe("SMS reply");
    expect(actionDetail(chen)).toBe(`answered the ${clockOf(AT("14:06:58"))} SMS escalation paused until ${clockOf(AT("14:43:12"))}`);
    expect(part(ada, "action-chip")).toBe("Snoozed 30 min");
    expect(part(ada, "action-who")).toBe("Ada Park");
    expect(part(ada, "action-via")).toBe("key 2 on a call");
    expect(actionDetail(ada)).toBe(`answered the ${clockOf(AT("14:50:00"))} call escalation paused until ${clockOf(AT("15:20:31"))}`);
    // The light accent ground of an action row, and the clock as the delivery rows print it.
    expect(chen.classes()).toContain("bg-accent/[0.055]");
    expect(part(chen, "action-clock")).toBe(clockOf(AT("14:08:12")));
    expect(part(chen, "action-ago")).toBe("48m ago");
    expect(part(chen, "action-offset")).toBe(offsetOf(AT("14:08:12")));
  });

  it("4j: the strip at the top of the panel — until, minutes left, by whom, and the 4 h limit as a bar", () => {
    const w = mount4h();
    const strip = w.get('[data-testid="incident-snooze-strip"]');
    expect(w.html().indexOf('data-testid="incident-snooze-strip"')).toBeLessThan(w.html().indexOf('data-testid="delivery-row"'));
    expect(part(strip as unknown as Row, "snooze-chip")).toBe("Escalation snoozed");
    expect(strip.get('[data-testid="snooze-chip"]').classes()).toEqual(expect.arrayContaining(["bg-maint-weak", "text-maint"]));
    expect(norm(strip.get('[data-testid="snooze-text"]').text())).toBe(`until ${clockOf(AT("15:20:31"))} (${offsetOf(AT("15:20:31"))}) · 24 min left`);
    expect(norm(strip.get('[data-testid="snooze-by"]').text())).toBe("by Ada Park, key 2 on a call");
    expect(norm(strip.get('[data-testid="snooze-cap-text"]').text())).toBe("65 min of the 4 h limit granted (35 ended, 30 running) · 2 h 55 min left");
    expect(strip.get('[data-testid="snooze-bar-ended"]').attributes("style")).toContain("width: 14.6%");
    expect(strip.get('[data-testid="snooze-bar-running"]').attributes("style")).toContain("width: 12.5%");
  });

  it("“left” counts down with the page's clock", async () => {
    const w = mount4h();
    await w.setProps({ now: new Date(AT("15:10:00")).getTime() });
    expect(norm(w.get('[data-testid="snooze-text"]').text())).toMatch(/· 10 min left$/);
  });
});

describe("IncidentPhonePanel — 4i: acknowledged by phone, and the retry then closed incident_settled", () => {
  const D = [
    delivery({ id: "i1", channel_name: "SMS — Chen", created_at: AT("13:01:12"), callback_status: "delivered", ack: "closed", alert_kind: "monitor_down", subject: { kind: "monitor", name: "payments-api" }, service_state: null }),
    delivery({ id: "i2", channel_name: "Call — Ada", kind: "voice", number_masked: "+90•••••6869", segments: 0, created_at: AT("13:02:40"), callback_status: "no-answer", provider_ref: "CA5100000000000000b2e", ...step(1) }),
    delivery({
      id: "i3",
      channel_name: "Call — Ada",
      kind: "voice",
      number_masked: "+90•••••6869",
      reason: "incident_settled",
      provider_status: null,
      segments: 0,
      attempts: 0,
      retry_of: "i2",
      created_at: AT("13:04:41"),
      ...step(1),
    }),
  ];
  const A = [action({ id: "ack", action: "ack", minutes: null, created_at: AT("13:03:55"), delivery_id: "i1" })];
  const mount4i = () =>
    mountPanel({ deliveries: D, actions: A, snooze: null, settled: true, now: new Date(AT("13:15:00")).getTime() });

  it("puts the acknowledgement between the call and its retry — by time", () => {
    const w = mount4i();
    expect(anyRows(w).map((r) => r.attributes("data-id"))).toEqual(["i1", "i2", "ack", "i3"]);
    expect(norm(w.get('[data-testid="incident-phone-count"]').text())).toBe("3 deliveries · 1 action");
  });

  it("the acknowledgement: the accent chip, the person, “SMS reply”, the SMS it answered", () => {
    const a = actionRows(mount4i())[0];
    expect(part(a, "action-chip")).toBe("Acknowledged");
    expect(a.get('[data-testid="action-chip"]').classes()).toEqual(expect.arrayContaining(["bg-accent-weak", "text-accent"]));
    expect(part(a, "action-who")).toBe("Chen Li");
    expect(part(a, "action-via")).toBe("SMS reply");
    expect(actionDetail(a)).toBe(`answered the ${clockOf(AT("13:01:12"))} SMS`);
  });

  it("the settled retry: “Incident settled”, no number, “Not called again”, the call it repeats and why", () => {
    const r = rows(mount4i())[2];
    expect(r.attributes("data-child")).toBe("true");
    expect(part(r, "delivery-reason")).toBe("Incident settled");
    expect(r.get('[data-testid="delivery-reason"]').classes()).toContain("text-ink-3");
    expect(part(r, "delivery-channel")).toBe("Call — Ada");
    expect(r.find('[data-testid="delivery-mask"]').exists(), "a call not placed shows no number").toBe(false);
    expect(part(r, "delivery-kind")).toBe("Call");
    expect(part(r, "delivery-alert")).toBe("Not called again");
    expect(detail(r)).toBe(`retry of the ${clockOf(AT("13:02:40"))} call`);
    expect(part(r, "delivery-why")).toBe("The incident was acknowledged or resolved before the call was due again.");
  });

  it("an acknowledged incident shows no snooze strip (the ladder has stopped)", () => {
    const w = mountPanel({ deliveries: MOCK_4H_D, actions: MOCK_4H_A, snooze: SNOOZE_4H, settled: true, now: NOW_4H });
    expect(w.find('[data-testid="incident-snooze-strip"]').exists()).toBe(false);
    expect(actionRows(w)).toHaveLength(2);
  });
});

describe("IncidentPhonePanel — 4k–4m: the snooze over its life", () => {
  it("4k: the snooze that reached the limit says so, and the bar is full", () => {
    const at = new Date(AT("17:43:09")).getTime();
    const w = mountPanel({
      deliveries: [delivery({ id: "k0", created_at: AT("17:39:50") })],
      actions: [action({ id: "k1", minutes: 12, created_at: AT("17:41:09"), delivery_id: "k0" })],
      snooze: { snoozed_at: AT("17:41:09"), snoozed_until: AT("17:53:09"), active: true, paused_seconds: 228 * 60 + 120, granted_seconds: 240 * 60, cap_seconds: 14400 },
      now: at,
    });
    expect(actionDetail(actionRows(w)[0])).toBe(`answered the ${clockOf(AT("17:39:50"))} SMS the 4 h limit is now reached`);
    expect(norm(w.get('[data-testid="snooze-cap-text"]').text())).toBe("4 h of the 4 h limit granted (3 h 48 min ended, 12 min running) · none left");
    expect(w.get('[data-testid="snooze-bar-ended"]').attributes("style")).toContain("width: 95%");
    expect(w.get('[data-testid="snooze-bar-running"]').attributes("style")).toContain("width: 5%");
  });

  it("4l: ended — “Snooze ended”, when, and what of the limit was used", () => {
    const at = new Date(AT("15:30:00")).getTime();
    const w = mountPanel({ deliveries: MOCK_4H_D, actions: MOCK_4H_A, snooze: { ...SNOOZE_4H, active: false, paused_seconds: 65 * 60, granted_seconds: 65 * 60 }, now: at });
    expect(norm(w.get('[data-testid="snooze-chip"]').text())).toBe("Snooze ended");
    expect(w.get('[data-testid="snooze-chip"]').classes()).toContain("text-ink-3");
    expect(w.get('[data-testid="incident-snooze-strip"]').classes(), "4l alone has no ground").toContain("bg-transparent");
    expect(norm(w.get('[data-testid="snooze-text"]').text())).toBe(
      `at ${clockOf(AT("15:20:31"))} (${offsetOf(AT("15:20:31"))}) · escalation resumed with its steps shifted by the pause`,
    );
    expect(norm(w.get('[data-testid="snooze-cap-text"]').text())).toBe("65 min of the 4 h limit used · 2 h 55 min left");
    expect(w.get('[data-testid="snooze-bar-ended"]').attributes("style")).toContain("width: 27.1%");
    expect(w.find('[data-testid="snooze-bar-running"]').exists()).toBe(false);
    expect(w.find('[data-testid="snooze-by"]').exists()).toBe(false);
  });

  it("a running snooze whose end passes on the page becomes 4l", async () => {
    const w = mountPanel({ deliveries: MOCK_4H_D, actions: MOCK_4H_A, snooze: SNOOZE_4H, now: NOW_4H });
    await w.setProps({ now: new Date(AT("15:21:00")).getTime() });
    expect(norm(w.get('[data-testid="snooze-chip"]').text())).toBe("Snooze ended");
  });

  it("4m: no snooze left after the end", () => {
    const at = new Date(AT("19:00:00")).getTime();
    const w = mountPanel({
      deliveries: MOCK_4H_D,
      actions: MOCK_4H_A,
      snooze: { ...SNOOZE_4H, snoozed_until: AT("17:53:09"), active: false, paused_seconds: 14400, granted_seconds: 14400 },
      now: at,
    });
    expect(norm(w.get('[data-testid="snooze-chip"]').text())).toBe("Snooze limit used");
    expect(w.get('[data-testid="incident-snooze-strip"]').classes(), "4m keeps the strip's ground").toContain("bg-surface-2");
    expect(norm(w.get('[data-testid="snooze-text"]').text())).toBe("4 h of 4 h · replies asking for more are refused");
    expect(w.find('[data-testid="snooze-cap-text"]').exists()).toBe(false);
  });

  it("never snoozed — no strip; nothing about snooze is drawn", () => {
    const w = mountPanel({ deliveries: MOCK_4H_D.slice(0, 2), actions: [], snooze: null, now: NOW_4H });
    expect(w.find('[data-testid="incident-snooze-strip"]').exists()).toBe(false);
    expect(norm(w.text())).not.toMatch(/snooze/i);
  });

  it("a failed read draws no strip", () => {
    const w = mountPanel({ state: "failed", snooze: SNOOZE_4H, now: NOW_4H });
    expect(w.find('[data-testid="incident-snooze-strip"]').exists()).toBe(false);
  });
});

// §5.5 (revision 14), the external review of the SPA (P2): what the strip and the last snooze's line
// say about the 4 h limit comes from granted_seconds, cap_seconds and the two instants alone. The
// reader's clock differs from the server's; the panel is mounted at the moment the answer is read on
// that clock (`now`), behind or ahead of the server's by 200 ms, 3 s and 5 min — and every number of
// the limit is the same.
const SKEWS: Array<[string, number]> = [
  ["200 ms behind", -200],
  ["200 ms ahead", 200],
  ["3 s behind", -3000],
  ["3 s ahead", 3000],
  ["5 min behind", -300_000],
  ["5 min ahead", 300_000],
];
const serverAt = (hms: string) => new Date(AT(hms)).getTime();

describe("IncidentPhonePanel — the limit from the server's numbers, never the reader's clock (§5.5, P2)", () => {
  // (a) A first 30-minute snooze, read the instant it was taken.
  const SNOOZE_A: IncidentSnooze = {
    snoozed_at: AT("14:50:31"),
    snoozed_until: AT("15:20:31"),
    active: true,
    paused_seconds: 0,
    granted_seconds: 30 * 60,
    cap_seconds: 14400,
  };
  const ACTIONS_A = [action({ id: "a1", via: "voice", minutes: 30, created_at: AT("14:50:31"), delivery_id: null })];

  it.each(SKEWS)("(a) a first 30-minute snooze, the browser %s: 30 min granted, 3 h 30 min left", (_, skew) => {
    const w = mountPanel({ actions: ACTIONS_A, snooze: SNOOZE_A, now: serverAt("14:50:31") + skew });
    expect(norm(w.get('[data-testid="snooze-chip"]').text())).toBe("Escalation snoozed");
    expect(norm(w.get('[data-testid="snooze-cap-text"]').text())).toBe("30 min of the 4 h limit granted · 3 h 30 min left");
    expect(w.get('[data-testid="snooze-bar-ended"]').attributes("style")).toContain("width: 0%");
    expect(w.get('[data-testid="snooze-bar-running"]').attributes("style")).toContain("width: 12.5%");
    expect(actionDetail(actionRows(w)[0])).toBe(`escalation paused until ${clockOf(AT("15:20:31"))}`);
  });

  // (b) 239 minutes granted: 209 settled by two snoozes that ran out, and a 30-minute one running.
  const SNOOZE_B: IncidentSnooze = {
    snoozed_at: AT("17:41:09"),
    snoozed_until: AT("18:11:09"),
    active: true,
    paused_seconds: 209 * 60,
    granted_seconds: 239 * 60,
    cap_seconds: 14400,
  };
  const ACTIONS_B = [
    action({ id: "b1", minutes: 120, created_at: AT("13:12:09"), delivery_id: null }),
    action({ id: "b2", minutes: 89, created_at: AT("15:12:09"), delivery_id: null }),
    action({ id: "b3", via: "voice", minutes: 30, created_at: AT("17:41:09"), delivery_id: null }),
  ];

  it.each(SKEWS)("(b) 239 minutes granted, the browser %s: one minute is left, and the limit is not reached", (_, skew) => {
    const w = mountPanel({ actions: ACTIONS_B, snooze: SNOOZE_B, now: serverAt("17:41:09") + skew });
    expect(norm(w.get('[data-testid="snooze-cap-text"]').text())).toBe(
      "3 h 59 min of the 4 h limit granted (3 h 29 min ended, 30 min running) · 1 min left",
    );
    expect(w.get('[data-testid="snooze-bar-ended"]').attributes("style")).toContain("width: 87.1%");
    expect(w.get('[data-testid="snooze-bar-running"]').attributes("style")).toContain("width: 12.5%");
    const lines = actionRows(w).map(actionDetail);
    expect(lines[2]).toBe(`escalation paused until ${clockOf(AT("18:11:09"))}`);
    expect(lines.join(" | ")).not.toContain("limit is now reached");
  });

  // (c) The snooze has ended (active: false); the answer was read a second after its end.
  const SNOOZE_C: IncidentSnooze = { ...SNOOZE_A, active: false, paused_seconds: 30 * 60, granted_seconds: 30 * 60 };

  it.each(SKEWS)("(c) an ended snooze, the browser %s: the window is not added again — 30 min used", (_, skew) => {
    const w = mountPanel({ actions: ACTIONS_A, snooze: SNOOZE_C, now: serverAt("15:20:32") + skew });
    expect(norm(w.get('[data-testid="snooze-chip"]').text())).toBe("Snooze ended");
    expect(norm(w.get('[data-testid="snooze-cap-text"]').text())).toBe("30 min of the 4 h limit used · 3 h 30 min left");
    expect(w.get('[data-testid="snooze-bar-ended"]').attributes("style")).toContain("width: 12.5%");
    expect(w.find('[data-testid="snooze-bar-running"]').exists()).toBe(false);
    expect(actionDetail(actionRows(w)[0])).toBe(`escalation paused until ${clockOf(AT("15:20:31"))}`);
  });

  it.each(SKEWS)("running → ended on the page, the browser %s: the label changes, the numbers do not", async (_, skew) => {
    // 35 settled and a 30-minute snooze, read at 15:10:00 on the server's clock.
    const w = mountPanel({ actions: MOCK_4H_A, snooze: { ...SNOOZE_4H, paused_seconds: 35 * 60 + 19 * 60 + 29 }, now: serverAt("15:10:00") + skew });
    await w.setProps({ now: serverAt("15:20:30") });
    expect(norm(w.get('[data-testid="snooze-chip"]').text())).toBe("Escalation snoozed");
    expect(norm(w.get('[data-testid="snooze-cap-text"]').text())).toBe("65 min of the 4 h limit granted (35 ended, 30 running) · 2 h 55 min left");
    expect(w.get('[data-testid="snooze-bar-ended"]').attributes("style")).toContain("width: 14.6%");
    expect(w.get('[data-testid="snooze-bar-running"]').attributes("style")).toContain("width: 12.5%");
    await w.setProps({ now: serverAt("15:20:32") });
    expect(norm(w.get('[data-testid="snooze-chip"]').text())).toBe("Snooze ended");
    expect(norm(w.get('[data-testid="snooze-cap-text"]').text())).toBe("65 min of the 4 h limit used · 2 h 55 min left");
    expect(w.get('[data-testid="snooze-bar-ended"]').attributes("style")).toContain("width: 27.1%");
  });
});

describe("IncidentPhonePanel — 4n: the voice retry waiting", () => {
  it("“calling again at …” on the first call's row while the retry is due", () => {
    const w = mountPanel({
      deliveries: [delivery({ id: "n1", kind: "voice", segments: 0, callback_status: "no-answer", retry_at: AT("14:50:00"), created_at: AT("14:47:58") })],
      now: NOW_4H,
    });
    const r = rows(w)[0];
    expect(part(r, "delivery-retry-at")).toBe(`calling again at ${clockOf(AT("14:50:00"))}`);
    expect(norm(w.text())).not.toMatch(/retrying|timeout/i);
  });

  it("a placed retry still being called reads “Sending” and “Called again”", () => {
    const w = mountPanel({
      deliveries: [
        delivery({ id: "p", kind: "voice", segments: 0, callback_status: "busy", created_at: AT("14:47:58") }),
        delivery({ id: "c", kind: "voice", segments: 0, reason: "sending", provider_status: null, attempts: 0, retry_of: "p", created_at: AT("14:50:00") }),
      ],
      now: NOW_4H,
    });
    const [p, c] = rows(w);
    expect(part(p, "delivery-callback")).toBe("Busy");
    expect(part(c, "delivery-reason")).toBe("Sending");
    expect(part(c, "delivery-alert")).toBe("Called again");
  });
});

describe("IncidentPhonePanel — part (b) presence and privacy (§5.5, P14, P3)", () => {
  it("telephony off, no delivery and no action — still no panel at all", () => {
    const w = mountPanel({ deliveries: [], actions: [], snooze: null, telephonyEnabled: false });
    expect(panel(w).exists()).toBe(false);
    expect(norm(w.text())).toBe("");
  });

  it("an action alone keeps the panel, with telephony off", () => {
    const w = mountPanel({ deliveries: [], actions: [action({ delivery_id: null })], telephonyEnabled: false, now: NOW_4H });
    expect(panel(w).exists()).toBe(true);
    expect(norm(w.get('[data-testid="incident-phone-count"]').text())).toBe("1 action");
    expect(w.find('[data-testid="incident-phone-empty"]').exists()).toBe(false);
    expect(actionDetail(actionRows(w)[0])).toBe(`escalation paused until ${clockOf(AT("14:43:12"))}`);
  });

  it("a nameless person: nothing is drawn for who, the rest stays", () => {
    const w = mountPanel({ deliveries: MOCK_4H_D, actions: [action({ user_display_name: null })], now: NOW_4H });
    const a = actionRows(w)[0];
    expect(a.find('[data-testid="action-who"]').exists()).toBe(false);
    expect(part(a, "action-via")).toBe("SMS reply");
  });

  it("an open reply code reads “reply code open”; no code is drawn for a delivery that has none", () => {
    const w = mountPanel({ deliveries: [delivery({ id: "o1", ack: "open" }), delivery({ id: "o2", ack: "none" })], now: NOW_4H });
    const [open, none] = rows(w);
    expect(part(open, "delivery-ack")).toBe("reply code");
    expect(part(open, "delivery-ack-state")).toBe("open");
    expect(none.find('[data-testid="delivery-ack"]').exists()).toBe(false);
  });

  it("no reply code and no full number anywhere, even when one reaches the panel", () => {
    const FULL = "+905551236869";
    const CODE = "482193";
    const leakyD = MOCK_4H_D.map((d) => ({ ...d, code: CODE, ack_code: CODE, number: FULL }) as PhoneDelivery);
    const leakyA = MOCK_4H_A.map((a) => ({ ...a, code: CODE, number: FULL }) as PhoneAction);
    const w = mountPanel({ deliveries: leakyD, actions: leakyA, snooze: { ...SNOOZE_4H, code: CODE } as IncidentSnooze, now: NOW_4H });
    expect(anyRows(w)).toHaveLength(6);
    expect(w.html()).not.toContain(CODE);
    expect(w.html()).not.toContain("5551236869");
    expect(w.text()).not.toMatch(/\d{6,}/);
    expect(w.text()).not.toMatch(/\bACK\b|\bSNOOZE\b/);
  });
});

// FR-041c (spec revision 15 §4.5, §6.1, §6.3, §6.4), mock phone-alerts-c 4q–4v: the panel draws the
// part-(c) rows through the shared row; nothing else on the panel changes (no header chip, no count
// word). The row's own states are pinned in PhoneDeliveryRow.spec.ts.
describe("IncidentPhonePanel — part (c): quotas, quiet hours and the fallback (mock c 4q–4v)", () => {
  const MONITOR = { alert_kind: "monitor_down", subject: { kind: "monitor" as const, name: "payments-api" }, service_state: null };
  const NIGHT: PhoneDelivery[] = [
    delivery({ id: "q1", ...MONITOR, reason: "quiet_hours_deferred", provider_status: null, segments: 0, attempts: 0, fallback_status: "delivered", fallback_channel_name: "oncall-slack", channel_name: "SMS — Ada", number_masked: "+90•••••6869", created_at: AT("02:19:07") }),
    delivery({ id: "q2", ...MONITOR, kind: "voice", reason: "quiet_hours_deferred", provider_status: null, segments: 0, attempts: 0, fallback_status: "delivered", fallback_channel_name: "oncall-slack", channel_name: "Call — Ada", number_masked: "+90•••••6869", created_at: AT("02:19:07") }),
    delivery({ id: "q3", ...MONITOR, channel_name: "NOC duty phone", number_masked: "+44•••••0199", recipient_kind: "number", callback_status: "delivered", created_at: AT("02:19:08") }),
    delivery({ id: "q4", ...MONITOR, kind: "voice", reason: "quota_exceeded", notes: ["quota_instance"], provider_status: null, segments: 0, attempts: 0, fallback_status: "none", channel_name: "Call — Chen", number_masked: "+1•••••0147", created_at: AT("02:19:08") }),
    delivery({ id: "q5", channel_name: "SMS — Ada", number_masked: "+90•••••6869", ack: "closed", notes: ["quiet_hours_broken:escalation_step"], created_at: AT("02:24:07"), ...step(1) }),
  ];

  it("4q: the night incident's rows as composed — reason, mark, second line, why", () => {
    const w = mountPanel({ deliveries: NIGHT, telephonyEnabled: true });
    const [ada, adaCall, noc, chen, step1] = rows(w);

    expect(part(ada, "delivery-reason")).toBe("Quiet hours");
    expect(part(ada, "delivery-fallback")).toBe("Fallback · delivered · oncall-slack");
    expect(part(ada, "delivery-kind")).toBe("SMS");
    expect(detail(ada)).toBe("Not phoned: the recipient's quiet hours.");
    expect(ada.find('[data-testid="delivery-why"]').exists()).toBe(false);

    expect(part(adaCall, "delivery-reason")).toBe("Quiet hours");
    expect(part(adaCall, "delivery-fallback")).toBe("Fallback · delivered · oncall-slack");
    expect(part(adaCall, "delivery-kind")).toBe("Call");

    // A phoned row carries no mark (4u-1).
    expect(part(noc, "delivery-reason")).toBe("Sent");
    expect(noc.find('[data-testid="delivery-fallback"]').exists()).toBe(false);

    expect(part(chen, "delivery-reason")).toBe("Quota spent");
    expect(part(chen, "delivery-fallback")).toBe("Fallback · none");
    expect(detail(chen)).toBe("Not phoned: the instance's monthly call-minute quota is spent.");
    expect(part(chen, "delivery-why")).toBe("The channel names no fallback. Recorded, and nothing else.");

    // §6.4 wins over the mock's "call only": an SMS that rang through says by which rule.
    expect(part(step1, "delivery-reason")).toBe("Sent");
    expect(part(step1, "delivery-kind")).toBe("SMS");
    expect(detail(step1)).toContain("Rang through quiet hours: an escalation step.");
    expect(step1.find('[data-testid="delivery-fallback"]').exists()).toBe(false);
  });

  it("4q: nothing else new on the panel — the count and the header are part (a)'s", () => {
    const w = mountPanel({ deliveries: NIGHT, telephonyEnabled: true });
    expect(norm(w.get('[data-testid="incident-phone-count"]').text())).toBe("5 deliveries");
    expect(w.get("header").findAll("h2, span").map((e) => norm(e.text()))).toEqual(["Phone", "5 deliveries", "not on the status page"]);
    expect(w.text()).not.toMatch(/§/);
  });

  it("4u-2: a refusal and an unknown outcome with the mark; the unknown's why says the fallback accepted it", () => {
    const w = mountPanel({
      deliveries: [
        delivery({ id: "u1", kind: "voice", channel_name: "Call — Ada", reason: "provider_rejected", provider_status: 400, provider_code: "21215", segments: 0, fallback_status: "delivered", fallback_channel_name: "oncall-slack", ...step(1) }),
        delivery({ id: "u2", reason: "outcome_unknown", provider_status: null, segments: 0, fallback_status: "delivered", fallback_channel_name: "oncall-slack", created_at: AT("14:21:05"), ...step(2) }),
      ],
    });
    const [rej, unk] = rows(w);
    expect(part(rej, "delivery-fallback")).toBe("Fallback · delivered · oncall-slack");
    expect(rej.find('[data-testid="delivery-why"]').exists()).toBe(false);
    expect(part(unk, "delivery-fallback")).toBe("Fallback · delivered · oncall-slack");
    expect(part(unk, "delivery-why")).toBe(
      "The process sending it stopped before the provider's answer was stored. It may have arrived; cerbix did not send it again. It was handed to the fallback, which accepted it.",
    );
  });

  it("4v-2: a retry closed by the quota — joined, “Not called again”, no mask, the mark and its final why", () => {
    const w = mountPanel({
      deliveries: [
        delivery({ id: "v1", kind: "voice", channel_name: "Call — Chen", number_masked: "+1•••••0147", segments: 0, callback_status: "busy", created_at: AT("14:47:58"), ...step(2) }),
        delivery({ id: "v2", kind: "voice", channel_name: "Call — Chen", number_masked: "+1•••••0147", reason: "quota_exceeded", notes: ["quota_instance"], provider_status: null, segments: 0, attempts: 0, retry_of: "v1", fallback_status: "failed", created_at: AT("14:50:00"), ...step(2) }),
      ],
    });
    const [first, retry] = rows(w);
    expect(first.find('[data-testid="delivery-fallback"]').exists()).toBe(false);
    expect(retry.attributes("data-child")).toBe("true");
    expect(part(retry, "delivery-alert")).toBe("Not called again");
    expect(retry.find('[data-testid="delivery-mask"]').exists()).toBe(false);
    expect(part(retry, "delivery-fallback")).toBe("Fallback · failed");
    expect(detail(retry)).toBe(`retry of the ${clockOf(AT("14:47:58"))} call Not phoned: the instance's monthly call-minute quota is spent.`);
    expect(part(retry, "delivery-why")).toBe(
      "The fallback's own delivery failed, and that is final: a retry is not an outbox event, so nothing tries its fallback again.",
    );
  });

  it("4t: phone alerts off / calls not supported / storm limit carry the mark, with no mask where none was taken", () => {
    const w = mountPanel({
      deliveries: [
        delivery({ id: "t1", reason: "storm_limited", notes: ["storm_per_incident"], provider_status: null, segments: 0, attempts: 0, fallback_status: "delivered", fallback_channel_name: "oncall-slack", created_at: AT("10:58:00") }),
        delivery({ id: "t2", kind: "voice", number_masked: null, reason: "voice_unsupported_by_provider", provider_status: null, segments: 0, attempts: 0, fallback_status: "delivered", fallback_channel_name: "oncall-slack", created_at: AT("11:03:00") }),
        delivery({ id: "t3", number_masked: null, reason: "telephony_disabled", provider_status: null, segments: 0, attempts: 0, fallback_status: "delivered", fallback_channel_name: "oncall-slack", created_at: AT("11:15:00") }),
      ],
    });
    const [storm, calls, off] = rows(w);
    for (const r of [storm, calls, off]) expect(part(r, "delivery-fallback")).toBe("Fallback · delivered · oncall-slack");
    expect(detail(calls)).toBe("The provider in use cannot place calls.");
    expect(detail(off)).toBe("Phone alerts were switched off for this project.");
    expect(calls.find('[data-testid="delivery-mask"]').exists()).toBe(false);
    expect(off.find('[data-testid="delivery-mask"]').exists()).toBe(false);
  });
});

// Task 6 review M-1: `loadPhone` checks, after its await, that the page is still on the incident it
// read for. Without that check, a slow answer for incident A that lands after the page moved to B
// paints A's deliveries on B's page.
describe("IncidentDetailView — the Phone panel's read drops an answer for an incident the page has left", () => {
  function deferred<T>() {
    let resolve!: (value: T) => void;
    const promise = new Promise<T>((res) => {
      resolve = res;
    });
    return { promise, resolve };
  }
  const incident = (id: string) => ({
    id,
    project_id: "p1",
    title: `incident ${id}`,
    status: "investigating",
    impact: "major",
    source: "manual",
    started_at: "2026-11-18T14:00:00Z",
    impacts: [],
  });

  beforeEach(() => {
    routeRaw.params.id = "inc-a";
    apiMock.GET.mockReset();
    apiMock.POST.mockReset();
  });

  it("A's late answer, arriving on B's page, paints nothing", async () => {
    const phoneA = deferred<{ data: { deliveries: PhoneDelivery[] } }>();
    apiMock.GET.mockImplementation((path: string, init?: { params?: { path?: { incidentID?: string } } }) => {
      const incidentID = init?.params?.path?.incidentID ?? "";
      if (path.endsWith("/updates")) return Promise.resolve({ data: [] });
      if (path.endsWith("/postmortem")) return Promise.resolve({ error: { error: "not found" } });
      if (path.endsWith("/phone-activity")) {
        return incidentID === "inc-a" ? phoneA.promise : Promise.resolve({ data: { deliveries: [] } });
      }
      return Promise.resolve({ data: incident(incidentID) });
    });
    const w = mount(IncidentDetailView, { global: { stubs: { RouterLink: { props: ["to"], template: "<a><slot /></a>" } } } });
    mounted.push(w);
    await flushPromises();
    expect(apiMock.GET).toHaveBeenCalledWith("/api/v1/incidents/{incidentID}/phone-activity", { params: { path: { incidentID: "inc-a" } } });
    expect(panel(w).exists(), "A's read is still out").toBe(false);

    const { reactive } = await import("vue");
    reactive(routeRaw).params.id = "inc-b";
    await flushPromises();
    expect(w.text()).toContain("incident inc-b");
    expect(norm(w.get('[data-testid="incident-phone-empty"]').text())).toBe("No phone alert was sent for this incident.");

    phoneA.resolve({ data: { deliveries: [delivery({ id: "late-a", channel_name: "SMS — for A only" })] } });
    await flushPromises();
    expect(rows(w), "A's delivery is not drawn on B's page").toHaveLength(0);
    expect(w.text()).not.toContain("SMS — for A only");
    expect(norm(w.get('[data-testid="incident-phone-empty"]').text())).toBe("No phone alert was sent for this incident.");
  });
});
