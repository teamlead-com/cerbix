<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { api } from "@/api/client";
import { refusalText, refused, unread } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import AppShell from "@/components/AppShell.vue";
import IncidentPhonePanel from "@/components/IncidentPhonePanel.vue";
import IncidentSubjectChip from "@/components/IncidentSubjectChip.vue";
import { useSession } from "@/stores/session";
import { useUi } from "@/stores/ui";
import { useWorkspace } from "@/stores/workspace";
import {
  CHIP_ACC,
  CHIP_BASE,
  CHIP_DORM,
  CHIP_PLAIN,
  type ChangePhase,
  type IncidentChange,
  describeChangeFailure,
  failureOf,
  kindClip,
  kindLabel,
  lagText,
  phaseInstantLabel,
  phaseLabel,
  roleLabel,
  shortId,
  terminalOf,
  transportFailure,
} from "@/lib/changesTimeline";
import { utcClockLabel } from "@/lib/wallclock";
import { forwardStatuses, impactBadge, impactBasisForm, impactPhrase, relTime, statusBadge, systemNoteKind } from "@/lib/incident";
import { PM_SECTIONS, emptySections, parsePostmortem, renderSections, serializePostmortem } from "@/lib/postmortem";
import { sealedLabel } from "@/lib/services";
import { BODY_MAX, POSTMORTEM_MAX, checkBound } from "@/lib/textBounds";
import { type IncidentSnooze, type PhoneAction, type PhoneDelivery, snoozeHeaderChip } from "@/lib/phone";

type Incident = components["schemas"]["AuthedIncident"];
type IncidentUpdate = components["schemas"]["IncidentUpdate"];
type Postmortem = components["schemas"]["Postmortem"];
type ImpactLink = components["schemas"]["ServiceImpactLink"];

const route = useRoute();
const ws = useWorkspace();
const session = useSession();
// REACTIVE, for the same reason as the monitor page: read once, the view kept showing and mutating
// the incident it was mounted with while the URL named another. `canWrite` compounded it — it
// compares the WORKSPACE's org against the loaded incident's project, so a stale tenant hid
// acknowledge, resolve and postmortem from a legitimate editor of the incident actually on screen.
const id = computed(() => route.params.id as string);
// FR-041a mock 5a-2: "Switched to <org> / <project> to open this incident." — left by `/i/:ref` when
// it changed the workspace, taken ONCE here, and gone when the page moves to another incident.
const switchNotice = ref(useUi().takeIncidentNotice());
watch(id, () => {
  switchNotice.value = "";
});
// A slower response for the previous incident must not overwrite the current one.
let loadTicket = 0;

const loading = ref(true);
const loadError = ref("");
// iter-0229 (D-0294): a timeline or postmortem read REFUSED by the server is not empty data — it is
// said in the page's error line, the timeline does not say "No updates yet." and the postmortem part
// offers no editor of a new postmortem (whose Publish would replace the one that could not be read).
// A postmortem that does not exist answers 404 and is simply none. `refreshError` is a failed re-read
// after a posted note (`refresh`), which keeps what the page shows.
const updatesUnread = ref(false);
const pmUnread = ref(false);
const refreshError = ref("");
const pageError = computed(() =>
  [
    loadError.value,
    updatesUnread.value ? "Could not load the timeline." : "",
    pmUnread.value ? "Could not load the postmortem." : "",
    refreshError.value,
  ]
    .filter(Boolean)
    .join(" "),
);
const incident = ref<Incident | null>(null);
const canWrite = computed(() => !!incident.value && session.canProjectWrite(ws.orgId, incident.value.project_id ?? ""));
const updates = ref<IncidentUpdate[]>([]);
const postmortem = ref<Postmortem | null>(null);
// The SUBJECT's name for the chip (FR-022). One request, for the ONE anchor this incident has, and
// only when it has one — a project-level incident asks for nothing.
const subjectName = ref("");

const isResolved = computed(() => incident.value?.status === "resolved");
const isAcked = computed(() => !!incident.value?.acknowledged_at);

// FR-021 phase 3 (§14.4): the impact links of the service graph, as CHIPS — the structured
// relation, never parsed prose. Ranking is presentation only: nearest first by path length,
// then slug, exactly as the 🕸 note orders them. `impacts: null` with impacts_unavailable is
// a FAILED read and says so; an empty array is the honest "no links".
const impacts = computed<ImpactLink[]>(() => {
  const list = incident.value?.impacts ?? [];
  return [...list].sort((a, b) => (a.path?.length ?? 0) - (b.path?.length ?? 0) || a.slug.localeCompare(b.slug));
});
const impactsUnavailable = computed(() => !!incident.value?.impacts_unavailable);
const probableRoots = computed(() => impacts.value.filter((l) => l.role === "probable_root"));
// FR-042 / NFR-035 (spec §4.6, mock §3): why the impact is what it is — one of six forms. Only this
// authenticated detail carries the basis (D15), which is why acknowledge() below must carry it over.
const basis = computed(() => impactBasisForm(incident.value?.impact_basis, incident.value?.impact_basis_unavailable));
const affected = computed(() => impacts.value.filter((l) => l.role === "affected"));

// FR-025 D7 (D-0210 item 4, mock screen 4): the changes that PRECEDED this incident — the
// `incident_changes` rows computed at the `opened` delivery, read from the incident side. Only a
// SERVICE incident has them (the correlation runs for service auto-incidents; a monitor or project
// incident asks for nothing). Each row is the phase KNOWN at the open with its copied lag — a
// terminal recorded later rewrites nothing, so the group's phases TODAY are read live beside the
// anchor and shown as such. "Preceded" is the whole claim: never "caused".
const hasService = computed(() => !!incident.value?.service_id);
const preceded = ref<IncidentChange[]>([]);
const precededLoading = ref(false);
const precededError = ref("");
const precededStatus = ref<number | null>(null);
const openedAt = computed(() => incident.value?.started_at || "");

// FR-041a §5.5, mock §4: the Phone panel's read. `hidden` is a 403 or 404 from it — the panel is not
// for this reader or this incident, and the rest of the page stays. Any other failure is `failed`,
// which the panel says in its own sentence (4d) without touching anything else on the page.
const phoneState = ref<"idle" | "loading" | "ready" | "failed" | "hidden">("idle");
const phoneDeliveries = ref<PhoneDelivery[]>([]);
// FR-041b §5.5, mock 4h–4m: the same answer carries the actions made from a phone and the snooze.
// The header's snooze chip is drawn from it — the incident's JSON does not change (P14) — so no
// request is added. `nowMs` is the page's clock, ticking only while a snooze runs, so the window's
// "left" counts down and a snooze that ends on the page drops its chip; it never feeds a number of
// the 4 h limit, which comes from the answer's `granted_seconds` alone (§5.5 revision 14).
const phoneActions = ref<PhoneAction[]>([]);
const phoneSnooze = ref<IncidentSnooze | null>(null);
const nowMs = ref(Date.now());

function workspaceGeneration() {
  return ws.transition?.generation ?? 0;
}

function isCurrentContext(ticket: number, generation: number, projectID: string) {
  return (
    ticket === loadTicket &&
    workspaceGeneration() === generation &&
    !ws.transitionPending &&
    (!projectID || ws.projectId === projectID)
  );
}

function clearLoadedData() {
  incident.value = null;
  updates.value = [];
  postmortem.value = null;
  updatesUnread.value = false;
  pmUnread.value = false;
  refreshError.value = "";
  subjectName.value = "";
  preceded.value = [];
  precededLoading.value = false;
  precededError.value = "";
  precededStatus.value = null;
  phoneState.value = "idle";
  phoneDeliveries.value = [];
  phoneActions.value = [];
  phoneSnooze.value = null;
  editingPm.value = false;
  ackError.value = "";
}

async function loadPreceded(ticket: number, generation: number, projectID: string) {
  const inc = incident.value;
  preceded.value = [];
  precededError.value = "";
  precededStatus.value = null;
  if (!inc?.service_id || !inc.project_id || !isCurrentContext(ticket, generation, projectID)) return;
  precededLoading.value = true;
  const incidentID = id.value;
  try {
    const res = await api.GET("/api/v1/projects/{projectID}/incidents/{incidentID}/changes", {
      params: { path: { projectID: inc.project_id, incidentID } },
    });
    if (!isCurrentContext(ticket, generation, projectID)) return;
    if (refused(res) || !res.data) {
      const f = failureOf(res);
      precededError.value = describeChangeFailure(f, {
        notFound: "The change links of this incident cannot be read — the incident is not in this project, or it is gone.",
        denied: "You cannot see this incident's changes.",
      });
      precededStatus.value = f.status;
      return;
    }
    preceded.value = res.data.items ?? [];
  } catch (e) {
    if (!isCurrentContext(ticket, generation, projectID)) return;
    precededError.value = transportFailure(e);
    precededStatus.value = 0;
  } finally {
    if (isCurrentContext(ticket, generation, projectID)) precededLoading.value = false;
  }
}

/** `inPlace` (the re-read after a note, iter-0229): the panel keeps what it shows until the answer. */
async function loadPhone(ticket: number, generation: number, projectID: string, inPlace = false) {
  if (!inPlace) {
    phoneDeliveries.value = [];
    phoneActions.value = [];
    phoneSnooze.value = null;
  }
  if (!incident.value || !isCurrentContext(ticket, generation, projectID)) return;
  if (!inPlace) phoneState.value = "loading";
  try {
    const res = await api.GET("/api/v1/incidents/{incidentID}/phone-activity", {
      params: { path: { incidentID: id.value } },
    });
    if (!isCurrentContext(ticket, generation, projectID)) return;
    if (refused(res) || !res.data) {
      const status = failureOf(res).status;
      phoneState.value = status === 403 || status === 404 ? "hidden" : "failed";
      return;
    }
    // The API's order — oldest first (P3-2) — is the panel's order; nothing re-sorts it.
    phoneDeliveries.value = res.data.deliveries ?? [];
    phoneActions.value = res.data.actions ?? [];
    phoneSnooze.value = res.data.snooze ?? null;
    nowMs.value = Date.now();
    phoneState.value = "ready";
  } catch {
    if (isCurrentContext(ticket, generation, projectID)) phoneState.value = "failed";
  }
}

/** Acknowledged or resolved: the ladder has stopped, so no snooze chip and no strip (mock 4m). */
const phoneSettled = computed(() => !!incident.value?.acknowledged_at || incident.value?.status === "resolved");
const snoozeClock = computed(() => ({ now: nowMs.value, settled: phoneSettled.value }));
/** The header chip (4h, 4j): only from an answer that was read, and only while the snooze runs. */
const snoozeChip = computed(() => (phoneState.value === "ready" ? snoozeHeaderChip(phoneSnooze.value, snoozeClock.value) : null));

let snoozeTimer: ReturnType<typeof setInterval> | undefined;
function stopSnoozeClock() {
  if (snoozeTimer !== undefined) clearInterval(snoozeTimer);
  snoozeTimer = undefined;
}
// The clock ticks while there is a running snooze to count down — never on a page without one.
watch(
  () => phoneState.value === "ready" && !!phoneSnooze.value?.active && !phoneSettled.value && nowMs.value < new Date(phoneSnooze.value.snoozed_until).getTime(),
  (running) => {
    if (!running) return stopSnoozeClock();
    if (snoozeTimer === undefined) snoozeTimer = setInterval(() => (nowMs.value = Date.now()), 5_000);
  },
  { immediate: true },
);
onBeforeUnmount(stopSnoozeClock);

/** The upstream service's slug from the impact links this page already holds; the id, shortened, when the graph no longer names it. */
function upstreamSlug(c: IncidentChange): string {
  return impacts.value.find((l) => l.service_id === c.change.service_id)?.slug || shortId(c.change.service_id);
}
/** `started 14:03 → succeeded 14:05` — the group's phases today, in the domain's order. */
function phasesToday(phases: readonly ChangePhase[]): string {
  return phases.map((p, i) => `${phaseLabel(p.phase)} ${phaseInstantLabel(p.occurred_at, i > 0 ? phases[i - 1].occurred_at : undefined)}`).join(" → ");
}
/** The comparison view's address (D-0210 item 3): by identity, under the change's OWN service. */
function compareRoute(c: IncidentChange) {
  return { path: `/services/${c.change.service_id}/changes/compare`, query: { source: c.change.source, external_id: c.change.external_id } };
}

// A refused or rejected acknowledge, in a line next to its button (iter-0227 M): cleared by the next
// attempt, by a reload of the incident and by another incident or workspace.
const ackError = ref("");

async function acknowledge() {
  if (!incident.value || ws.transitionPending) return;
  const ticket = loadTicket;
  const generation = workspaceGeneration();
  const projectID = incident.value.project_id ?? "";
  if (!isCurrentContext(ticket, generation, projectID)) return;
  const epoch = draftEpoch;
  posting.value = true;
  ackError.value = "";
  try {
    const res = await api.POST("/api/v1/incidents/{incidentID}/acknowledge", {
      params: { path: { incidentID: id.value } },
    });
    if (!isCurrentContext(ticket, generation, projectID)) return;
    // The acknowledge response is the BASE incident — it carries no impacts and no
    // impacts_unavailable ([298] P1-1). Assigning it wholesale would silently erase the
    // enrichment the detail was loaded with, so merge the base fields into what we have
    // and keep the impact state this endpoint knows nothing about. The same holds for the
    // impact BASIS (FR-042 §4.6, D15): the acknowledge response never carries it, so without the
    // carry-over the line under the header would turn into "basis not recorded" after a click.
    // The incident's short `ref` (FR-041a D21) is on the authed detail only, so it is carried too.
    if (refused(res) || !res.data) {
      ackError.value = (res.error as { error?: string } | undefined)?.error || "Could not acknowledge the incident.";
      return;
    }
    if (incident.value) {
      incident.value = {
        ...res.data,
        ref: incident.value.ref,
        impacts: incident.value.impacts,
        impacts_unavailable: incident.value.impacts_unavailable,
        impact_basis: incident.value.impact_basis,
        impact_basis_unavailable: incident.value.impact_basis_unavailable,
      } as Incident;
    }
  } catch {
    // A transport failure; dropped after another incident or workspace, as the answer would be.
    if (!isCurrentContext(ticket, generation, projectID)) return;
    ackError.value = "Could not acknowledge the incident.";
  } finally {
    if (epoch === draftEpoch) posting.value = false;
  }
}

async function load() {
  const ticket = ++loadTicket;
  const incidentID = id.value;
  loading.value = true;
  loadError.value = "";
  clearLoadedData();

  try {
    await ws.init();
    if (ticket !== loadTicket || ws.transitionPending) {
      if (ticket === loadTicket) loading.value = false;
      return;
    }
    const generation = workspaceGeneration();
    const projectID = ws.projectId;
    if (!projectID) {
      loading.value = false;
      return;
    }

    // iter-0229 round 2 (D-0294) I: each read settles on its own. A REJECTED timeline or postmortem
    // read is a failed read of that part, exactly as its refusal: the incident stays and the part's
    // line says it. Only a failure of the incident read itself is "Could not load the incident.".
    const reads = await Promise.allSettled([
      api.GET("/api/v1/incidents/{incidentID}", { params: { path: { incidentID } } }),
      api.GET("/api/v1/incidents/{incidentID}/updates", { params: { path: { incidentID } } }),
      api.GET("/api/v1/incidents/{incidentID}/postmortem", { params: { path: { incidentID } } }),
    ]);
    const [inc, ups, pm] = [settledRead(reads[0]), settledRead(reads[1]), settledRead(reads[2])];
    if (!isCurrentContext(ticket, generation, projectID)) return;
    if (refused(inc) || !inc.data) {
      clearLoadedData();
      loadError.value = (inc.error as { error?: string } | undefined)?.error || "Could not load the incident.";
      loading.value = false;
      return;
    }
    if (inc.data.project_id !== projectID) {
      clearLoadedData();
      loadError.value = "This incident does not belong to the selected project, or you cannot see it.";
      loading.value = false;
      return;
    }
    incident.value = inc.data;
    applyUpdatesRead(ups);
    applyPostmortemRead(pm);
    subjectName.value = "";
    loading.value = false;
    loadSubjectName(ticket, generation, projectID).catch(() => {});
    loadPreceded(ticket, generation, projectID).catch(() => {});
    loadPhone(ticket, generation, projectID).catch(() => {});
  } catch {
    if (ticket !== loadTicket) return;
    clearLoadedData();
    loadError.value = "Could not load the incident.";
    loading.value = false;
  }
}

type ReadAnswer<T> = { data?: T; error?: unknown; response?: { ok?: boolean; status?: number } };
/** A read whose request was rejected (fetch threw), as a failed answer with no status: it is never a 404. */
const REJECTED_READ: ReadAnswer<never> = { data: undefined, error: {}, response: { ok: false, status: 0 } };
function settledRead<R>(r: PromiseSettledResult<R>): R | ReadAnswer<never> {
  return r.status === "fulfilled" ? r.value : REJECTED_READ;
}
/** A postmortem read that failed for another reason than "there is none" (404). */
const pmReadFailed = (r: ReadAnswer<unknown>) => unread(r) && r.response?.status !== 404;
function applyUpdatesRead(res: ReadAnswer<IncidentUpdate[]>) {
  // iter-0232 round 3 (rule 3): a 2xx without a body is no timeline either; a JSON null is an empty one.
  updatesUnread.value = unread(res);
  updates.value = updatesUnread.value ? [] : (res.data ?? []);
}
function applyPostmortemRead(res: ReadAnswer<Postmortem>) {
  pmUnread.value = pmReadFailed(res);
  postmortem.value = unread(res) ? null : (res.data ?? null);
}

// iter-0229 (D-0294), iter-0227 round 1 item 4: the re-read after a posted note or a Resolve. `load()`
// cleared the whole page and moved `loadTicket`, so the header, the timeline and the affected monitor
// blanked while it re-read, the postmortem editor closed with its draft, and another action's answer in
// flight (a publish) was dropped. This re-reads the incident, its timeline, its postmortem and the Phone
// panel IN PLACE: nothing is cleared, `loadTicket` stays — so an answer in flight is still applied — and
// its own answers are dropped, as every other, once another incident or workspace is open. A failed
// re-read keeps what the page shows and says so; a postmortem saved while it was in flight is not
// replaced by its older read (`pmSaves`).
const REFRESH_FAILED = "The update was posted, but the incident could not be reloaded.";
let pmSaves = 0;
async function refresh() {
  const ticket = loadTicket;
  const generation = workspaceGeneration();
  const projectID = incident.value?.project_id ?? "";
  if (!incident.value || !isCurrentContext(ticket, generation, projectID)) return;
  const incidentID = id.value;
  const saves = pmSaves;
  refreshError.value = "";
  try {
    // Each part settles on its own (iter-0229 round 2 I): a rejected part keeps what the page shows of
    // it, as a refused one does, and the parts that were read are applied.
    const reads = await Promise.allSettled([
      api.GET("/api/v1/incidents/{incidentID}", { params: { path: { incidentID } } }),
      api.GET("/api/v1/incidents/{incidentID}/updates", { params: { path: { incidentID } } }),
      api.GET("/api/v1/incidents/{incidentID}/postmortem", { params: { path: { incidentID } } }),
    ]);
    const [inc, ups, pm] = [settledRead(reads[0]), settledRead(reads[1]), settledRead(reads[2])];
    if (!isCurrentContext(ticket, generation, projectID)) return;
    let failed = false;
    if (refused(inc) || !inc.data) failed = true;
    else if (inc.data.project_id !== projectID) {
      // Never another tenant's incident on this page: as `load()` does it.
      clearLoadedData();
      loadError.value = "This incident does not belong to the selected project, or you cannot see it.";
      return;
    } else incident.value = inc.data;
    // iter-0232 round 4, item 14: a 2xx without a body is a failed re-read too — it emptied the
    // timeline on screen and said nothing; a failed re-read keeps what the page shows.
    if (unread(ups)) failed = true;
    else applyUpdatesRead(ups);
    if (saves === pmSaves) {
      if (pmReadFailed(pm)) failed = true;
      else applyPostmortemRead(pm);
    }
    if (failed) refreshError.value = REFRESH_FAILED;
    loadPhone(ticket, generation, projectID, true).catch(() => {});
  } catch {
    if (!isCurrentContext(ticket, generation, projectID)) return;
    refreshError.value = REFRESH_FAILED;
  }
}

// Best-effort by design: without the name the chip still states the KIND, and an incident whose
// subject was DELETED must keep rendering — its timeline is a record of something that happened,
// and the anchor being gone does not unhappen it.
async function loadSubjectName(ticket: number, generation: number, projectID: string) {
  const inc = incident.value;
  if (!inc || !projectID || !isCurrentContext(ticket, generation, projectID)) return;
  if (inc.service_id) {
    const res = await api.GET("/api/v1/projects/{projectID}/services/{serviceID}", {
      params: { path: { projectID, serviceID: inc.service_id } },
    });
    // Best-effort (the chip still states the kind): a refused read names nothing (rule 3: judged).
    if (isCurrentContext(ticket, generation, projectID) && !unread(res)) {
      subjectName.value = res.data?.service?.slug || res.data?.service?.name || "";
    }
  } else if (inc.monitor_id) {
    const res = await api.GET("/api/v1/monitors/{monitorID}", {
      params: { path: { monitorID: inc.monitor_id } },
    });
    if (isCurrentContext(ticket, generation, projectID) && !unread(res)) subjectName.value = res.data?.name || "";
  }
}

// Add-update composer.
const composer = reactive({ status: "" as string, body: "" });
const posting = ref(false);
const updateError = ref("");
// Selected target status (defaults to the incident's current one), and whether
// posting will actually change it — drives the segmented picker + button label.
const nextStatus = computed(() => composer.status || incident.value?.status || "investigating");
const willChangeStatus = computed(() => !!composer.status && composer.status !== incident.value?.status);
// FR-044 D1: the update's body as sent, in code points. Resolve sends the same body, so it is held too.
const bodyBound = computed(() => checkBound("body", BODY_MAX, composer.body));
const bodyBlocked = computed(() => bodyBound.value.state === "blocked");

async function addUpdate(forceResolve = false) {
  if (!incident.value || ws.transitionPending || bodyBlocked.value) return;
  const ticket = loadTicket;
  const generation = workspaceGeneration();
  const projectID = incident.value.project_id ?? "";
  if (!isCurrentContext(ticket, generation, projectID)) return;
  const epoch = draftEpoch;
  posting.value = true;
  updateError.value = "";
  // A plain comment sends NO status. Echoing the status this screen last loaded is how a comment
  // written while somebody else moved the incident forward used to revert it; the server resolves
  // "keep whatever it is" against the row it locks, and a screen minutes out of date can no longer
  // publish a stale opinion about the lifecycle.
  const status = forceResolve ? "resolved" : composer.status;
  const body = forceResolve ? (composer.body || "Resolved.") : composer.body;
  try {
    const res = await api.POST("/api/v1/incidents/{incidentID}/updates", {
      params: { path: { incidentID: id.value } },
      body: { ...(status ? { status: status as IncidentUpdate["status"] } : {}), body },
    });
    if (!isCurrentContext(ticket, generation, projectID)) return;
    // iter-0232 round 3, item 8: an empty 502 or 503 is a refusal too — the note stays in the composer.
    if (refused(res)) {
      updateError.value = refusalText(res, "Could not post the update.");
      return;
    }
    composer.body = "";
    composer.status = "";
    await refresh();
  } catch {
    // The POST was rejected (`refresh()` catches its own failures); dropped after a switch.
    if (!isCurrentContext(ticket, generation, projectID)) return;
    updateError.value = "Could not post the update.";
  } finally {
    if (epoch === draftEpoch) posting.value = false;
  }
}

// Structured postmortem composer (serialized to the single markdown body).
const pm = reactive(emptySections());
const editingPm = ref(false);
const pmPosting = ref(false);
const pmError = ref("");
const pmSections = computed(() => PM_SECTIONS);
const publishedSections = computed(() => renderSections(postmortem.value?.body ?? ""));
const pmHasContent = computed(() => PM_SECTIONS.some((s) => pm[s.key].trim()));
// FR-046 D1/D3: the postmortem's length is that of the text the form sends — its sections joined
// under their headings. A stored postmortem over the limit is saved only when that text equals the
// stored body after trimming both (the server then keeps the stored bytes), with the hint; any other
// over-long text is refused with the ordinary sentence. The refusal names the card, "Postmortem"
// (§10 item 6): the limit is that of the four sections together, and no field here is called a body.
const pmBound = computed(() =>
  checkBound("body", POSTMORTEM_MAX, serializePostmortem(pm), postmortem.value?.body ?? null, {
    noun: "postmortem",
    label: "Postmortem",
  }),
);
const pmBlocked = computed(() => pmBound.value.state === "blocked");

function startEditPm() {
  Object.assign(pm, postmortem.value ? parsePostmortem(postmortem.value.body) : emptySections());
  pmError.value = "";
  editingPm.value = true;
}
function cancelEditPm() {
  editingPm.value = false;
  pmError.value = "";
}

async function publishPostmortem() {
  if (!pmHasContent.value || pmBlocked.value || !incident.value || ws.transitionPending) return;
  const ticket = loadTicket;
  const generation = workspaceGeneration();
  const projectID = incident.value.project_id ?? "";
  if (!isCurrentContext(ticket, generation, projectID)) return;
  const epoch = draftEpoch;
  // The error names what the button said when it was clicked (iter-0229): "Save postmortem" over a
  // stored postmortem, "Publish postmortem" over none.
  const failed = postmortem.value ? "Could not save the postmortem." : "Could not publish the postmortem.";
  pmPosting.value = true;
  pmError.value = "";
  try {
    const res = await api.PUT("/api/v1/incidents/{incidentID}/postmortem", {
      params: { path: { incidentID: id.value } },
      body: { body: serializePostmortem(pm) },
    });
    if (!isCurrentContext(ticket, generation, projectID)) return;
    if (refused(res) || !res.data) {
      pmError.value = (res.error as { error?: string })?.error || failed;
      return;
    }
    pmSaves += 1;
    postmortem.value = res.data;
    pmUnread.value = false;
    editingPm.value = false;
  } catch {
    if (!isCurrentContext(ticket, generation, projectID)) return;
    pmError.value = failed;
  } finally {
    if (epoch === draftEpoch) pmPosting.value = false;
  }
}

// ── What the person typed or started, for one incident in one workspace (iter-0223) ──────────────
// The update and postmortem drafts, their errors, the "Switched to …" notice and the posting flags
// are dropped at once when another incident is opened on this page (a search hit in another
// organization keeps the route mounted) or the workspace moves to another project or organization:
// a draft written for A is never offered for posting on B. `draftEpoch` names the owner of a posting
// flag, so a post sent before the change never ends one sent after it (its own reload, by contrast,
// keeps the epoch and the flag).
let draftEpoch = 0;
function resetDrafts() {
  draftEpoch += 1;
  composer.body = "";
  composer.status = "";
  updateError.value = "";
  posting.value = false;
  Object.assign(pm, emptySections());
  pmError.value = "";
  pmPosting.value = false;
  ackError.value = "";
  switchNotice.value = "";
}

onMounted(() => {
  void load();
});

// The route identity and the workspace, including transition generation and pending/error state.
watch(
  () => [id.value, ws.projectId, ws.transitionPending, ws.transitionError, workspaceGeneration()] as const,
  (next, prev) => {
    if (next[0] !== prev[0] || next[1] !== prev[1] || next[4] !== prev[4]) resetDrafts();
    void load();
  },
);
</script>

<template>
  <AppShell active="incidents" :crumbs="[{ label: ws.orgName || 'cerbix' }, { label: ws.projectName || '…', to: { name: 'dashboard' } }, { label: 'Incidents', to: { name: 'incidents' } }, { label: incident?.title || '…' }]">
    <template #actions>
      <p v-if="ackError" role="alert" class="text-[12.5px] text-down" data-testid="incident-ack-error">{{ ackError }}</p>
      <button
        v-if="incident && !isResolved && !isAcked && canWrite"
        type="button"
        class="h-[34px] rounded-sm border border-border px-[13px] text-[13px] text-ink-2 hover:border-accent/60 hover:text-accent disabled:opacity-50"
        :disabled="posting"
        title="Stop on-call escalation for this incident"
        @click="acknowledge"
      >
        Acknowledge
      </button>
      <button
        v-if="incident && !isResolved && canWrite"
        type="button"
        class="h-[34px] rounded-sm border border-border px-[13px] text-[13px] text-ink-2 hover:border-up/60 hover:text-up disabled:opacity-50"
        :disabled="posting || bodyBlocked"
        @click="addUpdate(true)"
      >
        Resolve
      </button>
    </template>

    <div class="mx-auto max-w-[900px] px-[22px] pb-16 pt-6">
      <div v-if="switchNotice" class="mb-4 flex items-center gap-[10px] rounded border border-border bg-surface px-4 py-[10px] text-[13px] shadow-card" data-testid="incident-notice">
        <span class="h-2 w-2 flex-none rounded-full bg-up"></span>
        <span class="min-w-0 flex-1">{{ switchNotice }}</span>
        <button type="button" class="text-[12px] text-ink-3 hover:text-ink" @click="switchNotice = ''">Dismiss</button>
      </div>
      <div
        v-if="pageError"
        role="alert"
        data-testid="incident-load-error"
        class="mb-5 rounded border border-down/40 bg-down-weak px-4 py-3 text-[13px] text-down"
      >
        {{ pageError }}
      </div>

      <div v-if="incident" class="mb-5">
        <div class="flex flex-wrap items-center gap-[10px]">
          <h1 class="text-[22px] font-semibold tracking-tight">{{ incident.title }}</h1>
          <span class="rounded-full px-[9px] py-[2px] text-[11.5px] font-medium" :class="statusBadge(incident.status).cls">{{ statusBadge(incident.status).label }}</span>
          <span class="rounded-full px-[9px] py-[2px] text-[11.5px] font-medium" :class="impactBadge(incident.impact).cls" data-testid="incident-impact-badge">{{ impactBadge(incident.impact).label }}</span>
          <span class="rounded-xs border border-border px-[6px] py-px font-mono text-[10.5px] uppercase tracking-[0.04em] text-ink-3">{{ incident.source }}</span>
          <IncidentSubjectChip
            :service-id="incident.service_id"
            :service-slug="subjectName"
            :monitor-id="incident.monitor_id"
            :monitor-name="subjectName"
          />
          <span
            v-if="(incident.escalation_step ?? 0) > 0 && !incident.acknowledged_at && incident.status !== 'resolved'"
            class="rounded-full bg-degraded-weak px-[9px] py-[2px] text-[11.5px] font-medium text-degraded"
            :title="'The escalation engine has notified ' + incident.escalation_step + ' step(s) of the policy'"
          >⛑ escalated to step {{ incident.escalation_step }}<template v-if="incident.last_escalated_at"> · {{ relTime(incident.last_escalated_at) }}</template></span>
          <!-- FR-041b mock 4h, 4j: the snooze, in the pause hue, next to the escalation chip. -->
          <span
            v-if="snoozeChip"
            class="rounded-full bg-maint-weak px-[9px] py-[2px] text-[11.5px] font-medium text-maint"
            data-testid="incident-snooze-chip"
          >{{ snoozeChip }}</span>
        </div>
        <div class="mt-[7px] flex flex-wrap gap-x-4 gap-y-1 text-[13px] text-ink-3">
          <span>started <span class="font-mono text-ink-2">{{ relTime(incident.started_at) }}</span></span>
          <span v-if="incident.acknowledged_at">acknowledged
            <template v-if="incident.acknowledged_by_name">by <b class="font-medium text-ink-2">{{ incident.acknowledged_by_name }}</b> ·</template>
            <span class="font-mono text-ink-2">{{ relTime(incident.acknowledged_at) }}</span></span>
          <span v-if="incident.resolved_at">resolved <span class="font-mono text-ink-2">{{ relTime(incident.resolved_at) }}</span></span>
          <span v-if="incident.external_key" class="rounded-xs border border-border bg-inset px-[6px] py-px font-mono text-[11px]" :title="'External correlation key'">{{ incident.external_key }}</span>
        </div>
        <!-- The impact basis (FR-042 §4.6, mock §3 D-10): its own row under the meta row, above the
             impact-link chips, starting with the impact PHRASE so it reads as a sentence and never
             prints a bare "None". "basis unavailable" wears the dashed outline of the "impact links
             unavailable" chip, so a failed read does not look like one more fact (D-14). -->
        <p
          class="mt-1.5 text-[12.5px] leading-normal text-ink-3"
          :class="basis.kind === 'unavailable' ? 'inline-block rounded-sm border border-dashed border-border-strong px-2 py-0.5' : ''"
          data-testid="incident-impact-basis"
        >
          <!-- A link only while the service still exists (§4.6); otherwise the snapshot name, and
               "(deleted)" says why the one name that is not a link is not one (D-12). -->
          <span class="font-medium text-ink-2">{{ impactPhrase(incident.impact) }}</span> —
          <template v-if="basis.kind === 'service_mapping'">declared by service
            <RouterLink v-if="incident.service_id" :to="{ name: 'service', params: { id: incident.service_id } }" class="text-accent hover:underline">{{ basis.serviceName }}</RouterLink>
            <template v-else>{{ basis.serviceName }} <span class="text-ink-3" data-testid="incident-impact-basis-deleted">(deleted)</span></template>
            for state <span class="font-mono text-[12px] text-ink-2">{{ basis.state }}</span>{{ " " }}
            <!-- D7's condition: the frozen mapping is visible on the incident page (D-11). The space above
                 is explicit because the compiler strips whitespace before a comment, and the block span is
                 only a line break VISUALLY: copy/paste and screen readers would read "downmapping". -->
            <span class="mt-0.5 block font-mono text-[11.5px] text-ink-3" data-testid="incident-impact-basis-mapping">{{ basis.mapping }}</span>
          </template>
          <template v-else-if="basis.kind === 'project_default'">
            <RouterLink :to="{ name: 'settings', query: { tab: 'incidents' } }" class="text-accent hover:underline">project default</RouterLink> for monitor incidents
          </template>
          <template v-else-if="basis.kind === 'manual'">set by the author when the incident was created</template>
          <template v-else-if="basis.kind === 'alertmanager'">from the alert's severity label</template>
          <template v-else-if="basis.kind === 'not_recorded'">basis not recorded (opened before impact classification)</template>
          <template v-else>basis unavailable</template>
        </p>
      </div>

      <!-- Impact chips (FR-021 §14.4): every impacted upstream service is a candidate —
           the relation never elects one culprit; the "via" path is the stored array. -->
      <div v-if="impacts.length || impactsUnavailable" class="mb-5 flex flex-wrap gap-2" data-testid="incident-impacts">
        <RouterLink
          v-for="l in probableRoots"
          :key="'r-' + l.service_id"
          :to="{ name: 'service', params: { id: l.service_id } }"
          class="inline-flex items-center gap-[7px] rounded-sm border border-border bg-surface-2 px-[9px] py-[4px] text-[12.5px] hover:border-border-strong"
          :title="'via ' + (l.path ?? []).join(' → ')"
          data-testid="impact-root"
        >
          <span class="text-[10.5px] font-semibold uppercase tracking-[0.06em] text-down">🕸 probable root</span>
          <span class="font-medium">{{ l.slug }}</span>
          <span class="font-mono text-[11px] text-ink-3">via {{ (l.path ?? []).join(" → ") }}</span>
        </RouterLink>
        <RouterLink
          v-for="l in affected"
          :key="'a-' + l.service_id"
          :to="{ name: 'service', params: { id: l.service_id } }"
          class="inline-flex items-center gap-[7px] rounded-sm border border-border bg-surface-2 px-[9px] py-[4px] text-[12.5px] hover:border-border-strong"
          :title="'via ' + (l.path ?? []).join(' → ')"
          data-testid="impact-affected"
        >
          <span class="text-[10.5px] font-semibold uppercase tracking-[0.06em] text-degraded">affected</span>
          <span class="font-medium">{{ l.slug }}</span>
        </RouterLink>
        <span
          v-if="impactsUnavailable"
          class="inline-flex items-center gap-[6px] rounded-sm border border-dashed border-border-strong px-[9px] py-[4px] text-[12.5px] text-ink-3"
          data-testid="impact-unavailable"
        >
          🕸 impact links unavailable — the read failed, so this is not “no impact”
        </span>
      </div>

      <!-- Preceded by (FR-025 D7, mock screen 4): the changes linked at the open, own service and
           probable-root upstreams; the anchored phase and its lag never move, the phases today are live. -->
      <section v-if="hasService && incident" class="mb-5 rounded border border-border bg-surface shadow-card" data-testid="incident-preceded">
        <header class="flex flex-wrap items-center gap-[10px] border-b border-border px-4 py-[13px]">
          <h2 class="text-[13px] font-semibold">Preceded by</h2>
          <span v-if="openedAt" :class="[CHIP_BASE, CHIP_PLAIN, 'font-mono text-[10.5px]']" :title="openedAt">opened {{ sealedLabel(openedAt) }}</span>
          <span v-if="!precededLoading && !precededError" :class="[CHIP_BASE, CHIP_PLAIN, 'ml-auto']" data-testid="incident-preceded-count">{{ preceded.length }} change{{ preceded.length === 1 ? "" : "s" }}</span>
        </header>

        <p v-if="precededError" class="px-4 py-[10px] text-[13px] text-down" data-testid="incident-preceded-error" :data-status="precededStatus ?? undefined">{{ precededError }}</p>
        <p v-else-if="precededLoading" class="px-4 py-6 text-center text-[13px] text-ink-3">Loading…</p>
        <template v-else>
          <div v-if="preceded.length" class="border-b border-border">
            <div
              v-for="c in preceded"
              :key="c.change.id"
              class="flex flex-wrap items-center gap-[9px] border-b border-border px-4 py-[11px] last:border-b-0"
              data-testid="incident-preceded-row"
              :data-role="c.role"
              :data-source="c.change.source"
              :data-external-id="c.change.external_id"
              :data-kind="c.change.kind"
            >
              <span :class="[CHIP_BASE, CHIP_PLAIN, 'font-mono text-[10.5px]']" data-testid="incident-preceded-role">{{ roleLabel(c.role) }}</span>
              <span class="inline-flex items-center gap-[6px] text-[12.5px] font-medium text-ink" data-testid="incident-preceded-kind">
                <i class="inline-block h-[10px] w-[10px] flex-none bg-accent" :style="{ clipPath: kindClip(c.change.kind) }" aria-hidden="true"></i>{{ kindLabel(c.change.kind) }}
              </span>
              <span class="font-mono text-[13.5px] font-medium" :class="c.change.ref ? '' : 'text-ink-3'" data-testid="incident-preceded-ref">{{ c.change.ref || c.change.external_id }}</span>
              <span :class="[CHIP_BASE, CHIP_PLAIN, 'font-mono text-[10.5px]']" :title="c.occurred_at" data-testid="incident-preceded-anchor">{{ phaseLabel(c.change.phase) }} {{ utcClockLabel(c.occurred_at) }}</span>
              <span :class="[CHIP_BASE, CHIP_ACC, 'font-mono text-[10.5px]']" :title="`${c.lag_seconds} s before the open`" data-testid="incident-preceded-lag">{{ lagText(c.lag_seconds) }}</span>
              <span class="flex-1"></span>
              <span :class="[CHIP_BASE, CHIP_PLAIN, 'font-mono text-[10.5px]']" data-testid="incident-preceded-source">{{ c.change.source }} · {{ c.change.external_id }}</span>
              <RouterLink
                v-if="terminalOf(c)"
                :to="compareRoute(c)"
                class="font-mono text-[11.5px] text-accent hover:underline"
                data-testid="incident-preceded-compare"
              >before/after →</RouterLink>
              <span v-else :class="[CHIP_BASE, CHIP_DORM]" data-testid="incident-preceded-no-terminal">before/after unavailable until a terminal phase</span>
              <span class="w-full text-[12.5px] text-ink-3" data-testid="incident-preceded-sub">
                <template v-if="c.role === 'upstream'">
                  on <RouterLink :to="{ name: 'service', params: { id: c.change.service_id } }" class="text-accent hover:underline">{{ upstreamSlug(c) }}</RouterLink>, which the impact graph marks as a probable root of this incident ·
                </template>
                anchored at the <span class="font-mono">{{ phaseLabel(c.change.phase) }}</span> phase known at {{ openedAt ? utcClockLabel(openedAt) : "the open" }}; the group's phases today: <span class="font-mono">{{ phasesToday(c.phases) }}</span>
              </span>
            </div>
          </div>
          <p v-else class="px-4 py-6 text-[13px] text-ink-3" data-testid="incident-preceded-empty">
            No change was recorded on this service or its probable-root upstreams before the open.
          </p>
          <p class="px-4 py-[10px] text-[12px] text-ink-3" data-testid="incident-preceded-hint">
            Changes recorded after {{ openedAt ? sealedLabel(openedAt) : "the open" }} are not linked back — the window is fixed at open, and a later <span class="font-mono">resolved</span> does not recompute. "Preceded" is the whole claim.
          </p>
        </template>
      </section>

      <!-- timeline -->
      <section v-if="incident" class="mb-5 rounded border border-border bg-surface shadow-card">
        <div class="border-b border-border px-4 py-[13px] text-[13px] font-semibold">Timeline</div>
        <ol class="flex flex-col">
          <!-- A system-authored note (⚡ Context:, ⏸ Suppressed:, 🕸 Impact:, 🚀 Changes:, ⬆ Impact raised:) is detected by
               its PREFIX — the marker that is also the server's idempotency guard — and every one renders
               the same way: the body in mono; the changes note carries the change glyph in the gutter. -->
          <li
            v-for="(u, i) in updates"
            :key="i"
            class="flex gap-3 border-b border-border px-4 py-[13px] last:border-b-0"
            :data-testid="systemNoteKind(u.body) ? 'incident-update-system-note' : undefined"
            :data-note="systemNoteKind(u.body) ?? undefined"
          >
            <span v-if="systemNoteKind(u.body) === 'changes'" class="mt-[3px] h-[9px] w-[9px] shrink-0 bg-accent" :style="{ clipPath: kindClip('deploy') }" aria-hidden="true"></span>
            <span v-else class="mt-[3px] h-[9px] w-[9px] shrink-0 rounded-full" :class="statusBadge(u.status).cls"></span>
            <div class="min-w-0">
              <div class="flex items-center gap-2">
                <span class="text-[12.5px] font-medium">{{ statusBadge(u.status).label }}</span>
                <span class="font-mono text-[11px] text-ink-3">{{ relTime(u.created_at) }}</span>
                <span v-if="u.author" class="font-mono text-[11px] text-ink-3">· {{ u.author }}</span>
              </div>
              <p v-if="u.body" class="mt-1 whitespace-pre-wrap text-ink-2" :class="systemNoteKind(u.body) ? 'font-mono text-[12.5px]' : 'text-[13px]'">{{ u.body }}</p>
            </div>
          </li>
          <li v-if="!updates.length && !loading && !updatesUnread" class="px-4 py-6 text-center text-[13px] text-ink-3">No updates yet.</li>
        </ol>
      </section>

      <!-- Phone (FR-041a §5.5, mock §4): directly under the Timeline, above "Post an update". The panel
           itself decides whether it shows (revision 6); a 403 or 404 from its read hides it. -->
      <IncidentPhonePanel
        v-if="incident && (phoneState === 'ready' || phoneState === 'failed')"
        :state="phoneState"
        :deliveries="phoneDeliveries"
        :telephony-enabled="!!session.telephonyEnabled"
        :actions="phoneActions"
        :snooze="phoneSnooze"
        :settled="phoneSettled"
        :now="nowMs"
      />

      <!-- add update -->
      <section v-if="incident && !isResolved && canWrite" class="mb-5 flex flex-col gap-3 rounded border border-border bg-surface p-4 shadow-card">
        <div class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Post an update</div>
        <!-- status as a one-click segmented picker (current is highlighted) -->
        <div class="flex flex-wrap items-center gap-[6px]">
          <span class="mr-1 text-[12px] text-ink-3">Status</span>
          <button
            v-for="s in forwardStatuses(incident?.status)"
            :key="s"
            type="button"
            class="rounded-sm border px-[11px] py-[6px] text-[12.5px] font-medium transition-colors"
            :class="nextStatus === s ? 'border-accent bg-accent-weak text-accent' : 'border-border text-ink-2 hover:border-border-strong hover:text-ink'"
            :data-testid="`update-status-${s}`"
            @click="composer.status = s"
          >{{ statusBadge(s).label }}</button>
        </div>
        <textarea v-model="composer.body" rows="3" data-testid="update-body" placeholder="What changed (optional, markdown)." class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13.5px] outline-none focus:border-accent"></textarea>
        <div v-if="bodyBound.error" class="text-[12.5px] text-down" data-testid="update-body-bound-error">{{ bodyBound.error }}</div>
        <div v-if="updateError" class="text-[12.5px] text-down" data-testid="update-error">{{ updateError }}</div>
        <div>
          <button type="button" :disabled="posting || bodyBlocked" data-testid="update-post" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="addUpdate(false)">
            {{ posting ? "Posting…" : willChangeStatus ? `Change to ${statusBadge(composer.status).label}` : "Post update" }}
          </button>
        </div>
      </section>

      <!-- postmortem -->
      <section v-if="incident" class="rounded border border-border bg-surface p-4 shadow-card">
        <div class="mb-3 flex items-center gap-[10px]">
          <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Postmortem</span>
          <button
            v-if="postmortem && !editingPm && canWrite"
            type="button"
            class="ml-auto inline-flex h-[28px] items-center gap-[6px] rounded-sm border border-border px-[10px] text-[12.5px] text-ink-2 hover:border-border-strong"
            @click="startEditPm"
          >
            <svg viewBox="0 0 24 24" class="h-[13px] w-[13px]" fill="none" stroke="currentColor" stroke-width="2"><path d="M4 20h4L18.5 9.5a2.1 2.1 0 0 0-3-3L5 17v3z" /></svg>
            Edit
          </button>
        </div>

        <!-- published view (structured sections) -->
        <div v-if="postmortem && !editingPm">
          <div class="mb-3 font-mono text-[11px] text-ink-3">published {{ relTime(postmortem.published_at) }} · {{ postmortem.author }}</div>
          <div class="flex flex-col gap-3">
            <div v-for="sec in publishedSections" :key="sec.heading">
              <h4 class="mb-1 text-[12px] font-semibold uppercase tracking-[0.05em] text-ink-3">{{ sec.heading }}</h4>
              <p class="whitespace-pre-wrap text-[13.5px] leading-relaxed text-ink-2">{{ sec.content }}</p>
            </div>
            <p v-if="!publishedSections.length" class="text-[13px] text-ink-3">No content.</p>
          </div>
        </div>

        <!-- structured editor (new, or editing an existing one) -->
        <div v-else-if="canWrite && (editingPm || (isResolved && !pmUnread))" class="flex flex-col gap-4">
          <label v-for="sec in pmSections" :key="sec.key" class="flex flex-col gap-[6px]">
            <span class="text-[12px] font-semibold text-ink-2">{{ sec.heading }}</span>
            <textarea v-model="pm[sec.key]" rows="3" :placeholder="sec.placeholder" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13.5px] outline-none focus:border-accent"></textarea>
          </label>
          <p v-if="pmBound.hint" class="text-[11.5px] text-ink-3" data-testid="postmortem-bound-hint">{{ pmBound.hint }}</p>
          <div v-if="pmBound.error" class="text-[12.5px] text-down" data-testid="postmortem-bound-error">{{ pmBound.error }}</div>
          <div v-if="pmError" class="text-[12.5px] text-down" data-testid="postmortem-error">{{ pmError }}</div>
          <div class="flex items-center gap-2">
            <button type="button" :disabled="pmPosting || !pmHasContent || pmBlocked" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="publishPostmortem">
              {{ pmPosting ? "Saving…" : postmortem ? "Save postmortem" : "Publish postmortem" }}
            </button>
            <button v-if="editingPm && postmortem" type="button" class="h-[34px] rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong" @click="cancelEditPm">Cancel</button>
          </div>
        </div>

        <!-- An unread postmortem (its read failed; the page's error line says so) offers nothing. A reader
             without write rights on a resolved incident is told there is none yet (iter-0229 round 2 I):
             "can be published once the incident is resolved" is about neither this incident nor this reader. -->
        <p v-else-if="!pmUnread" class="text-[13px] text-ink-3">{{ isResolved ? "No postmortem yet." : "A postmortem can be published once the incident is resolved." }}</p>
      </section>
    </div>
  </AppShell>
</template>
