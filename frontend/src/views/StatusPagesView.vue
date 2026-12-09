<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from "vue";
import { api } from "@/api/client";
import { refusalText, refused, unread } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import AppShell from "@/components/AppShell.vue";
import { useSession } from "@/stores/session";
import { useWorkspace } from "@/stores/workspace";
import { componentMeta, reasonText, sourceLabel, summaryHeadline } from "@/lib/statuspage";
import { utcDayLabel } from "@/lib/wallclock";
import { COMPONENT_DESCRIPTION_MAX, COMPONENT_GROUP_MAX, NAME_MAX, SLUG_MAX, checkBound } from "@/lib/textBounds";

type StatusPage = components["schemas"]["StatusPage"];
type Component = components["schemas"]["Component"];
type Monitor = components["schemas"]["Monitor"];
type ServiceSummary = components["schemas"]["ServiceSummary"];
type ConversionPreview = components["schemas"]["ConversionPreview"];
type ComponentSource = "monitor" | "service" | "manual";
type Visibility = "public" | "internal" | "unlisted";

const ws = useWorkspace();
const session = useSession();
// Status pages are org-managed.
const canManage = computed(() => session.isOrgAdmin(ws.orgId));
const loading = ref(true);
const error = ref("");
// The selected project's monitors and services could not be read. Its own message, so a project
// switch drops it without dropping a failure of the organization's pages.
const sourcesError = ref("");
const pages = ref<StatusPage[]>([]);
const monitors = ref<Monitor[]>([]);
// The list endpoint answers ServiceSummary — the service WRAPPED with its rollup counts — so the
// identity is nested. This used to be `Service[]` behind an `as` cast, and the cast is what hid the
// bug: every read of `sv.name`/`sv.id` was undefined, which rendered a blank option AND left it
// carrying no value, so a service component could not be created at all.
const services = ref<ServiceSummary[]>([]);

const selected = ref<StatusPage | null>(null);
const componentsList = ref<Component[]>([]);

// ── The tenant a request belongs to (iter-0223) ─────────────────────────────────────────────────
// Status pages, their components and subscribers belong to ONE organization; the monitors and
// services offered as component sources belong to ONE project of it. Every request captures the
// organization or project and an epoch when it is sent; a switch moves the epoch on, and an answer,
// an error or a `finally` of an older one changes nothing. On a switch the previous tenant's state is
// dropped at once, before the new answer arrives (the model is SettingsView.vue's orgScope).
let orgEpoch = 0;
let projectEpoch = 0;
interface OrgScope {
  org: string;
  epoch: number;
}
interface ProjectScope {
  pid: string;
  epoch: number;
}
const orgScope = (): OrgScope => ({ org: ws.orgId, epoch: orgEpoch });
const isCurrentOrg = (s: OrgScope) => s.epoch === orgEpoch && s.org === ws.orgId;
// An organization switch moves the project epoch on too, so a project scope is never current across one.
const projectScope = (): ProjectScope => ({ pid: ws.projectId, epoch: projectEpoch });
const isCurrentProject = (s: ProjectScope) => s.epoch === projectEpoch && s.pid === ws.projectId;

// Services are the third component source (FR-021 §15.0). Loaded from the SELECTED project:
// a service component binds a project, and offering another project's services here would
// build a component the page-scope rule then refuses at write time. With no project, nothing is sent.
// iter-0232 round 3 (rule 3): both reads are judged here — a refusal with or without a body, a 2xx
// without one, a rejection — and answer null then, never an empty picker; a JSON null list is empty.
async function readSources(pid: string): Promise<{ monitors: Monitor[]; services: ServiceSummary[] } | null> {
  if (!pid) return { monitors: [], services: [] };
  const [mon, svc] = await Promise.all([
    api.GET("/api/v1/projects/{projectID}/monitors", { params: { path: { projectID: pid } } }).catch(() => null),
    api.GET("/api/v1/projects/{projectID}/services", { params: { path: { projectID: pid } } }).catch(() => null),
  ]);
  if (mon === null || svc === null || unread(mon) || unread(svc)) return null;
  return { monitors: mon.data ?? [], services: svc.data ?? [] };
}
const SOURCES_FAILED = "Could not load this project's monitors and services.";

async function loadPages() {
  const epoch = orgEpoch;
  loading.value = true;
  error.value = "";
  try {
    await ws.init();
    // The workspace moved to another organization meanwhile: that switch started its own load.
    if (epoch !== orgEpoch) return;
    const org = orgScope();
    const proj = projectScope();
    if (!org.org) {
      pages.value = [];
      return;
    }
    const [pg, sources] = await Promise.all([
      api.GET("/api/v1/organizations/{orgID}/status-pages", { params: { path: { orgID: org.org } } }),
      readSources(proj.pid),
    ]);
    if (!isCurrentOrg(org)) return;
    // A project switch inside the organization reads its own sources; this answer is the old project's.
    if (isCurrentProject(proj)) {
      sourcesError.value = sources ? "" : SOURCES_FAILED;
      monitors.value = sources?.monitors ?? [];
      services.value = sources?.services ?? [];
    }
    if (unread(pg)) {
      pages.value = [];
      error.value = "Could not load status pages.";
      return;
    }
    pages.value = pg.data ?? [];
    if (selected.value) select(pages.value.find((p) => p.id === selected.value?.id) ?? null);
  } catch {
    if (epoch === orgEpoch) error.value = "Could not load status pages.";
  } finally {
    // A previous organization's load never ends the current one's loading.
    if (epoch === orgEpoch) loading.value = false;
  }
}

/** A project switch inside the organization: only the component sources are the project's. */
async function loadSources() {
  const proj = projectScope();
  try {
    const sources = await readSources(proj.pid);
    if (!isCurrentProject(proj)) return;
    sourcesError.value = sources ? "" : SOURCES_FAILED;
    monitors.value = sources?.monitors ?? [];
    services.value = sources?.services ?? [];
  } catch {
    if (isCurrentProject(proj)) sourcesError.value = SOURCES_FAILED;
  }
}

// The page whose components and subscribers are being read: selecting another page, or switching
// the organization, makes an older read's answer land nowhere.
let selectSeq = 0;
// The selected page's components or subscribers could not be read: no empty state is drawn for them.
const componentsUnread = ref(false);
const subscribersUnread = ref(false);
async function select(page: StatusPage | null) {
  const seq = ++selectSeq;
  const org = orgScope();
  const current = () => seq === selectSeq && isCurrentOrg(org);
  const samePage = !!page && selected.value?.id === page.id;
  selected.value = page;
  componentsList.value = [];
  subscribers.value = [];
  componentsUnread.value = false;
  subscribersUnread.value = false;
  editing.value = false;
  confirmDelete.value = false;
  subsError.value = "";
  pageError.value = "";
  // An add sent for the previous page no longer owns the form's busy flag or its error. Reselecting
  // the page already selected (a click on it, the reselect after a reload of the pages) keeps its add
  // (review round 2): cutting it off lost its refusal and let a second Add go out while it ran.
  if (!samePage) endCompForm();
  if (!page) return;
  // iter-0232 round 3 (rule 3): a refused read of the components or the subscribers — with or without a
  // body, a 2xx without one, a rejection — is said in the page card's line and the subscribers card's
  // line, never "No components yet." or an empty table; both were unhandled when rejected.
  const res = await api.GET("/api/v1/status-pages/{pageID}/components", { params: { path: { pageID: page.id! } } }).catch(() => null);
  if (!current()) return;
  componentsUnread.value = res === null || unread(res);
  if (res === null || unread(res)) pageError.value = "Could not load this page's components.";
  else componentsList.value = res.data ?? [];
  if (canManage.value) {
    const subs = await api.GET("/api/v1/status-pages/{pageID}/subscribers", { params: { path: { pageID: page.id! } } }).catch(() => null);
    if (!current()) return;
    subscribersUnread.value = subs === null || unread(subs);
    if (subs === null || unread(subs)) subsError.value = "Could not load the subscribers.";
    else subscribers.value = subs.data ?? [];
  }
}

// Subscribers (org admin): who receives incident emails for this page.
const subscribers = ref<components["schemas"]["Subscriber"][]>([]);
const confirmRemoveSub = ref("");
const confirmedCount = computed(() => subscribers.value.filter((s) => s.confirmed_at).length);
// iter-0232 round 3, item 8: a removal the server refused — an empty 502 included — or whose request
// was rejected keeps the subscriber listed and says so; it took the row off the list, or said nothing.
const subsError = ref("");
async function removeSubscriber(id: string) {
  if (!selected.value) return;
  const org = orgScope();
  subsError.value = "";
  try {
    const res = await api.DELETE("/api/v1/status-pages/{pageID}/subscribers/{subscriberID}", {
      params: { path: { pageID: selected.value.id!, subscriberID: id } },
    });
    if (!isCurrentOrg(org)) return;
    if (refused(res)) subsError.value = refusalText(res, "Could not remove the subscriber.");
    else subscribers.value = subscribers.value.filter((s) => s.id !== id);
  } catch {
    if (!isCurrentOrg(org)) return;
    subsError.value = "Could not remove the subscriber.";
  }
  confirmRemoveSub.value = "";
}
const fmtSubDate = (ts?: string) => utcDayLabel(ts);

// Create page.
const showCreate = ref(false);
const pageForm = reactive({ slug: "", title: "", visibility: "internal" as Visibility });
const creating = ref(false);
const createError = ref("");
// FR-044 D1: a page's title, as sent (trimmed), in code points.
const createTitleBound = computed(() => checkBound("title", NAME_MAX, pageForm.title.trim()));
// FR-046 D1: the page's slug, as sent (trimmed), in code points. It has no door that edits it.
const createSlugBound = computed(() => checkBound("slug", SLUG_MAX, pageForm.slug.trim()));
const canCreatePage = computed(
  () =>
    !!pageForm.slug.trim() &&
    !!pageForm.title.trim() &&
    createTitleBound.value.state !== "blocked" &&
    createSlugBound.value.state !== "blocked" &&
    !creating.value,
);

async function createPage() {
  if (!canCreatePage.value || !ws.orgId) return;
  const org = orgScope();
  creating.value = true;
  createError.value = "";
  try {
    const res = await api.POST("/api/v1/organizations/{orgID}/status-pages", {
      params: { path: { orgID: org.org } },
      body: { slug: pageForm.slug.trim(), title: pageForm.title.trim(), visibility: pageForm.visibility },
    });
    // A page created for another organization is neither listed nor selected here.
    if (!isCurrentOrg(org)) return;
    if (refused(res) || !res.data) {
      createError.value = (res.error as { error?: string })?.error || "Could not create the page.";
      return;
    }
    pages.value.unshift(res.data);
    showCreate.value = false;
    pageForm.slug = "";
    pageForm.title = "";
    pageForm.visibility = "internal";
    await select(res.data);
  } catch {
    // iter-0232 round 4, item 14: a rejected request escaped as an unhandled rejection and said nothing.
    if (isCurrentOrg(org)) createError.value = "Could not create the page.";
  } finally {
    if (isCurrentOrg(org)) creating.value = false;
  }
}

// Add component.
const compForm = reactive({
  source: "monitor" as ComponentSource,
  name: "",
  monitor_id: "",
  service_id: "",
  manual_status: "",
  group: "",
  description: "",
  position: 0,
});
// Groups already in use on this page — offered as datalist suggestions.
const usedGroups = computed(() => [...new Set(componentsList.value.map((c) => c.group).filter(Boolean))] as string[]);
const addingComp = ref(false);
const compError = ref("");
// FR-044 D1: a component's name, as sent (trimmed), in code points.
const compNameBound = computed(() => checkBound("name", NAME_MAX, compForm.name.trim()));
// FR-046 D1: its description and group, as sent (trimmed), in code points. The SPA has no form that
// edits a component, so there is no stored value to keep.
const compDescriptionBound = computed(() => checkBound("description", COMPONENT_DESCRIPTION_MAX, compForm.description.trim()));
const compGroupBound = computed(() => checkBound("group", COMPONENT_GROUP_MAX, compForm.group.trim()));
// A monitor or service is one of the selected project's: with no project there is none to bind, and
// the form sends no such source (a manual one needs no project; nor does the page itself).
const compNeedsProject = computed(() => (compForm.source === "monitor" || compForm.source === "service") && !ws.projectId);
const canAddComp = computed(
  () =>
    !addingComp.value &&
    !!compForm.name.trim() &&
    compNameBound.value.state !== "blocked" &&
    compDescriptionBound.value.state !== "blocked" &&
    compGroupBound.value.state !== "blocked" &&
    !compNeedsProject.value,
);

// The component form's generation (review 1, finding 3). An add owns the form, its error and its
// busy flag only while the form still shows what it was sent from: a project switch (whose sources
// the form offered) or another page selected moves it on. The created component still lands in the
// list of the page it was added to while that page's components are on screen.
let compSeq = 0;
function endCompForm() {
  compSeq += 1;
  addingComp.value = false;
  compError.value = "";
}

async function addComponent() {
  if (!selected.value || !canAddComp.value) return;
  const seq = ++compSeq;
  addingComp.value = true;
  compError.value = "";
  const body: components["schemas"]["CreateComponent"] = { name: compForm.name.trim() };
  // Exactly the binding the chosen source needs. The server DERIVES `source` from what it
  // receives, so sending a leftover id from another source would describe a different component
  // than the form shows.
  if (compForm.source === "monitor" && compForm.monitor_id) body.monitor_id = compForm.monitor_id;
  if (compForm.source === "service" && compForm.service_id) body.service_id = compForm.service_id;
  if (compForm.source === "manual" && compForm.manual_status) {
    body.manual_status = compForm.manual_status as Component["manual_status"];
  }
  if (compForm.group.trim()) body.group = compForm.group.trim();
  if (compForm.description.trim()) body.description = compForm.description.trim();
  if (compForm.position) body.position = compForm.position;
  const org = orgScope();
  const pageId = selected.value.id;
  try {
    const res = await api.POST("/api/v1/status-pages/{pageID}/components", {
      params: { path: { pageID: pageId! } },
      body,
    });
    // Added to a page no longer on screen (another organization, or another page selected meanwhile).
    if (!isCurrentOrg(org) || selected.value?.id !== pageId) return;
    if (seq !== compSeq) {
      // The form has moved on (a project switch, or a later add): the component exists on this page,
      // so its row shows; the form, its error and its busy flag are the current one's.
      const created = res.data;
      if (created && !componentsList.value.some((c) => c.id === created.id)) componentsList.value.push(created);
      return;
    }
    if (refused(res) || !res.data) {
      compError.value = (res.error as { error?: string })?.error || "Could not add the component.";
      return;
    }
    componentsList.value.push(res.data);
    compForm.name = "";
    compForm.monitor_id = "";
    compForm.service_id = "";
    compForm.manual_status = "";
    compForm.group = "";
    compForm.description = "";
    compForm.position = 0;
  } catch {
    // iter-0232 round 4, item 14: a rejected request is said in the form it was sent from, while that
    // form is still the current one — it escaped as an unhandled rejection before.
    if (seq === compSeq && isCurrentOrg(org) && selected.value?.id === pageId) compError.value = "Could not add the component.";
  } finally {
    if (seq === compSeq && isCurrentOrg(org)) addingComp.value = false;
  }
}

// iter-0232 round 3, item 8: a refusal — an empty one included — or a rejected request keeps the
// component listed and is said in the components card's error line.
async function deleteComponent(id: string) {
  const org = orgScope();
  compError.value = "";
  try {
    const res = await api.DELETE("/api/v1/components/{componentID}", { params: { path: { componentID: id } } });
    if (!isCurrentOrg(org)) return;
    if (refused(res)) {
      compError.value = refusalText(res, "Could not delete the component.");
      return;
    }
    componentsList.value = componentsList.value.filter((c) => c.id !== id);
  } catch {
    if (isCurrentOrg(org)) compError.value = "Could not delete the component.";
  }
}

// Edit page (title + visibility; slug/org immutable).
const editing = ref(false);
const editForm = reactive({ title: "", visibility: "internal" as Visibility });
const savingEdit = ref(false);
const editError = ref("");
// FR-044 D3: the title as the page was loaded into the edit form decides whether an over-long title is
// an old one left as it is (kept, with the hint under the row) or a change (refused).
const editLoadedTitle = ref("");
const editTitleBound = computed(() => checkBound("title", NAME_MAX, editForm.title.trim(), editLoadedTitle.value));

function startEdit() {
  if (!selected.value) return;
  editForm.title = selected.value.title ?? "";
  editLoadedTitle.value = selected.value.title ?? "";
  editForm.visibility = (selected.value.visibility as Visibility) ?? "internal";
  editError.value = "";
  editing.value = true;
}

async function saveEdit() {
  if (!selected.value || !editForm.title.trim() || editTitleBound.value.state === "blocked") return;
  const org = orgScope();
  const pageId = selected.value.id;
  savingEdit.value = true;
  editError.value = "";
  try {
    const res = await api.PATCH("/api/v1/status-pages/{pageID}", {
      params: { path: { pageID: pageId! } },
      body: { title: editForm.title.trim(), visibility: editForm.visibility },
    });
    if (!isCurrentOrg(org)) return;
    // Another page was selected meanwhile: the list takes the saved page, the screen stays where it is.
    const stillSelected = selected.value?.id === pageId;
    if (refused(res) || !res.data) {
      if (stillSelected) editError.value = (res.error as { error?: string })?.error || "Could not save the page.";
      return;
    }
    const idx = pages.value.findIndex((p) => p.id === res.data!.id);
    if (idx >= 0) pages.value[idx] = res.data;
    if (!stillSelected) return;
    selected.value = res.data;
    editing.value = false;
  } catch {
    // iter-0232 round 4, item 14: a rejected request keeps the edit form open and says so.
    if (isCurrentOrg(org) && selected.value?.id === pageId) editError.value = "Could not save the page.";
  } finally {
    if (isCurrentOrg(org)) savingEdit.value = false;
  }
}

// Delete page (components cascade server-side).
const confirmDelete = ref(false);
const deleting = ref(false);

const pageError = ref("");
async function removePage() {
  if (!selected.value) return;
  const org = orgScope();
  deleting.value = true;
  pageError.value = "";
  try {
    const id = selected.value.id!;
    const res = await api.DELETE("/api/v1/status-pages/{pageID}", { params: { path: { pageID: id } } });
    if (!isCurrentOrg(org)) return;
    // iter-0232 round 3, item 8: an empty 502 or 503 is a refusal too — the page stays, and it is said.
    if (refused(res)) {
      pageError.value = refusalText(res, "Could not delete the page.");
    } else {
      pages.value = pages.value.filter((p) => p.id !== id);
      if (selected.value?.id === id) {
        selectSeq += 1;
        selected.value = null;
        componentsList.value = [];
        subscribers.value = [];
        editing.value = false;
      }
    }
  } catch {
    if (isCurrentOrg(org)) pageError.value = "Could not delete the page.";
  } finally {
    // The previous organization's delete neither ends nor closes the current one's confirmation.
    if (isCurrentOrg(org)) {
      deleting.value = false;
      confirmDelete.value = false;
    }
  }
}

// sec-hardening-2 H-3 fix 4: the unlisted token reaches org admins only. A member who reads the
// page without it (has_unlisted_token, no token) opens it the way an internal page opens — the
// authed preview and the authed feed — or every link would 404.
function opensThroughPreview(p: StatusPage): boolean {
  return p.visibility === "internal" || (p.visibility === "unlisted" && !p.unlisted_token);
}

// Feed link that actually opens, mirroring publicPath: unlisted carries its
// token, internal (and unlisted without the token) uses the authed feed endpoint.
function feedHref(fmt: string): string {
  const p = selected.value;
  if (!p) return "";
  if (opensThroughPreview(p)) return `/api/v1/status-pages/${p.id}/feed?format=${fmt}`;
  const tok = p.visibility === "unlisted" && p.unlisted_token ? `&token=${p.unlisted_token}` : "";
  return `/api/v1/public/status-pages/${p.slug}/feed?format=${fmt}${tok}`;
}

// Preview path that actually opens: unlisted carries its token, internal (and
// unlisted without the token) falls back to the authed render via ?preview=<pageID>.
const publicPath = computed(() => {
  const p = selected.value;
  if (!p) return "";
  const base = `/status/${p.slug}`;
  if (p.visibility === "unlisted" && p.unlisted_token) return `${base}?token=${p.unlisted_token}`;
  if (opensThroughPreview(p)) return `${base}?preview=${p.id}`;
  return base;
});
const monitorName = (id?: string) => monitors.value.find((m) => m.id === id)?.name ?? "—";
const serviceName = (id?: string) => services.value.find((sv) => sv.service.id === id)?.service.name ?? "—";

// What the line REPORTS, from the active source only. The dormant binding is shown separately
// below it, never mixed in: a component that renders a service while still holding a monitor id is
// the normal state after a conversion, and conflating the two is how an operator ends up reading
// the wrong fact.
function activeBinding(c: Component): string {
  switch (c.source) {
    case "monitor":
      return "monitor: " + monitorName(c.monitor_id);
    case "service":
      return "service: " + serviceName(c.service_id);
    default:
      return c.manual_status ? "manual: " + componentMeta(c.manual_status).label : "manual: no status set";
  }
}

// The binding a revert would restore without the operator choosing it again.
function dormantBinding(c: Component): string {
  if (c.source !== "monitor" && c.monitor_id) return "monitor: " + monitorName(c.monitor_id);
  if (c.source !== "service" && c.service_id) return "service: " + serviceName(c.service_id);
  if (c.source !== "manual" && c.manual_status) return "manual: " + componentMeta(c.manual_status).label;
  return "";
}

// ── Conversion (FR-021 §15.0): preview, consent, confirm ──────────────────────────────────
//
// The two CAS tokens live INSIDE the preview object, never in separate refs: they are only
// meaningful as the pair the server issued, and a stale token that survives a re-preview in a
// stray ref is exactly the bug the fence exists to catch.
const convertFor = ref<Component | null>(null);
const convertTarget = reactive({ source: "service" as ComponentSource, service_id: "", monitor_id: "", manual_status: "" });
const convertPreview = ref<ConversionPreview | null>(null);
const convertBusy = ref(false);
const convertError = ref("");
// The dialog a preview or confirmation was sent from: opening another one, cancelling, or a switch of
// organization or project (whose monitors and services the dialog offered) makes its answer land nowhere.
let convertSeq = 0;

function startConvert(c: Component) {
  convertSeq += 1;
  convertBusy.value = false;
  convertFor.value = c;
  convertPreview.value = null;
  convertError.value = "";
  // Default to a source the component is NOT already on, so the dialog opens on a real choice.
  convertTarget.source = c.source === "service" ? "manual" : "service";
  convertTarget.service_id = c.service_id ?? "";
  convertTarget.monitor_id = c.monitor_id ?? "";
  convertTarget.manual_status = (c.manual_status as string) ?? "";
}

function cancelConvert() {
  convertSeq += 1;
  convertBusy.value = false;
  convertFor.value = null;
  convertPreview.value = null;
  convertError.value = "";
}

// The conversion dialog offers the selected project's monitors and services. With no project, a
// monitor or service target is offered only as the binding the component already holds (a revert,
// whose omitted id the server reads as that binding); there is nothing else to choose from. So the
// "— keep … —" option (value "") is a real choice whenever the component holds a binding of that
// kind, and only "— choose —" on a component without one needs a project (review round 2, finding 3).
const convertNeedsProject = computed(() => {
  if (ws.projectId) return false;
  const held = convertFor.value;
  if (convertTarget.source === "service") return !convertTarget.service_id && !held?.service_id;
  if (convertTarget.source === "monitor") return !convertTarget.monitor_id && !held?.monitor_id;
  return false;
});

function convertBody() {
  const body: Record<string, unknown> = { source: convertTarget.source };
  // An empty id is sent as OMITTED, not as "": the server reads an absent id as "the dormant
  // binding is the target", which is what makes a revert a single click.
  if (convertTarget.source === "service" && convertTarget.service_id) body.service_id = convertTarget.service_id;
  if (convertTarget.source === "monitor" && convertTarget.monitor_id) body.monitor_id = convertTarget.monitor_id;
  if (convertTarget.source === "manual" && convertTarget.manual_status) body.manual_status = convertTarget.manual_status;
  return body;
}

// A refused preview or confirmation in words. The server names a page that changed under the
// preview `page_configuration_stale: …` (FR-021 invariant 70) on BOTH routes; the preview and the
// confirmation say the same sentence for it (iter-0232 round 2, defect 7). Any other refusal says
// the server's sentence, or the caller's fallback when it sent none.
function conversionRefusal(error: unknown, fallback: string): string {
  const msg = (error as { error?: string } | undefined)?.error ?? "";
  if (msg.includes("page_configuration_stale"))
    return "This page changed while you were looking at the preview. Preview again to see the current state.";
  return msg || fallback;
}

async function runPreview() {
  if (!convertFor.value || convertNeedsProject.value) return;
  const seq = convertSeq;
  convertBusy.value = true;
  convertError.value = "";
  convertPreview.value = null;
  try {
    const res = await api.POST("/api/v1/components/{componentID}/conversion/preview", {
      params: { path: { componentID: convertFor.value.id! } },
      body: convertBody() as never,
    });
    if (seq !== convertSeq) return;
    if (refused(res) || !res.data) {
      convertError.value = conversionRefusal(res.error, "Could not preview the change.");
      return;
    }
    convertPreview.value = res.data;
  } catch {
    // iter-0232 round 3, item 14: a rejected preview is said, never an unhandled rejection.
    if (seq === convertSeq) convertError.value = "Could not preview the change.";
  } finally {
    if (seq === convertSeq) convertBusy.value = false;
  }
}

async function confirmConvert() {
  const preview = convertPreview.value;
  const target = convertFor.value;
  // No preview, no confirmation: the button is disabled too, but the guard is here as well
  // because a confirmation without the issued tokens is an unpreviewed conversion.
  if (!preview || !target) return;
  const seq = convertSeq;
  const org = orgScope();
  convertBusy.value = true;
  convertError.value = "";
  try {
    const res = await api.POST("/api/v1/components/{componentID}/conversion", {
      params: { path: { componentID: target.id! } },
      body: { ...convertBody(), revision: preview.revision, page_generation: preview.page_generation } as never,
    });
    if (!isCurrentOrg(org)) return;
    if (seq !== convertSeq) {
      // The dialog is gone (cancelled, or the project's sources were dropped), but the component is
      // still this organization's: its row shows what the server now holds.
      if (!refused(res) && res.data) {
        const j = componentsList.value.findIndex((c) => c.id === res.data!.id);
        if (j >= 0) componentsList.value[j] = res.data;
      }
      return;
    }
    if (refused(res) || !res.data) {
      convertError.value = conversionRefusal(res.error, "Could not apply the change.");
      // A stale preview is DISCARDED rather than kept for a retry: re-confirming with the same
      // tokens would fail identically, and leaving them on screen invites exactly that.
      convertPreview.value = null;
      return;
    }
    const i = componentsList.value.findIndex((c) => c.id === res.data!.id);
    if (i >= 0) componentsList.value[i] = res.data;
    cancelConvert();
  } catch {
    // iter-0232 round 3, item 14: a rejected confirmation is said; whether it was applied is unknown,
    // so the preview's tokens go, as after a refusal.
    if (!isCurrentOrg(org) || seq !== convertSeq) return;
    convertError.value = "Could not apply the change.";
    convertPreview.value = null;
  } finally {
    if (seq === convertSeq) convertBusy.value = false;
  }
}

function resetCompForm() {
  compForm.source = "monitor";
  compForm.name = "";
  compForm.monitor_id = "";
  compForm.service_id = "";
  compForm.manual_status = "";
  compForm.group = "";
  compForm.description = "";
  compForm.position = 0;
}

/** Everything the view holds of one organization goes at once, before the new organization answers. */
function orgChanged() {
  orgEpoch += 1;
  projectEpoch += 1;
  selectSeq += 1;
  error.value = "";
  sourcesError.value = "";
  pages.value = [];
  monitors.value = [];
  services.value = [];
  selected.value = null;
  componentsList.value = [];
  subscribers.value = [];
  confirmRemoveSub.value = "";
  showCreate.value = false;
  pageForm.slug = "";
  pageForm.title = "";
  pageForm.visibility = "internal";
  creating.value = false;
  createError.value = "";
  resetCompForm();
  endCompForm();
  editing.value = false;
  editForm.title = "";
  editForm.visibility = "internal";
  editLoadedTitle.value = "";
  savingEdit.value = false;
  editError.value = "";
  confirmDelete.value = false;
  deleting.value = false;
  pageError.value = "";
  subsError.value = "";
  cancelConvert();
  void loadPages();
}

/** A project switch inside the organization: the pages stay (they are the organization's); the
 * previous project's monitors and services go at once, with the bindings and the conversion dialog
 * that offered them. */
function projectChanged() {
  projectEpoch += 1;
  monitors.value = [];
  services.value = [];
  sourcesError.value = "";
  compForm.monitor_id = "";
  compForm.service_id = "";
  endCompForm();
  cancelConvert();
  void loadSources();
}

onMounted(loadPages);
watch(
  () => [ws.orgId, ws.projectId] as const,
  ([org, pid], [prevOrg, prevPid]) => {
    if (org !== prevOrg) orgChanged();
    else if (pid !== prevPid) projectChanged();
  },
);
</script>

<template>
  <AppShell active="status" :crumbs="[{ label: ws.orgName || 'cerbix' }, { label: 'Status pages' }]">
    <template #actions>
      <button v-if="canManage" type="button" class="flex h-[34px] items-center gap-[7px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2" @click="showCreate = !showCreate">
        <svg viewBox="0 0 24 24" class="h-[15px] w-[15px]" fill="none" stroke="currentColor" stroke-width="2.2"><path d="M12 5v14M5 12h14" /></svg>
        New page
      </button>
    </template>

    <div class="mx-auto max-w-[1180px] px-[22px] pb-16 pt-[26px]">
      <div class="mb-[22px]">
        <h1 class="text-[21px] font-semibold tracking-tight">Status pages</h1>
        <p class="mt-[3px] text-[13px] text-ink-3">{{ ws.orgName }} · {{ pages.length }} pages</p>
      </div>

      <div v-if="error" class="rounded border border-down/40 bg-down-weak p-4 text-[13px] text-down">{{ error }}</div>
      <div v-if="sourcesError" class="rounded border border-down/40 bg-down-weak p-4 text-[13px] text-down" data-testid="sources-error">{{ sourcesError }}</div>

      <!-- create -->
      <div v-if="showCreate && canManage" class="mb-5 flex flex-col gap-3 rounded border border-border bg-surface p-4 shadow-card">
        <div class="grid grid-cols-3 gap-3 max-[720px]:grid-cols-1">
          <label class="flex flex-col gap-[6px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Slug</span>
            <input v-model="pageForm.slug" type="text" placeholder="acme-status" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[13px] outline-none focus:border-accent" />
          </label>
          <label class="flex flex-col gap-[6px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Title</span>
            <input v-model="pageForm.title" type="text" placeholder="Acme Status" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" />
          </label>
          <label class="flex flex-col gap-[6px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Visibility</span>
            <select v-model="pageForm.visibility" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
              <option value="internal">Internal (members only)</option>
              <option value="public">Public</option>
              <option value="unlisted">Unlisted (secret link)</option>
            </select>
          </label>
        </div>
        <div v-if="createSlugBound.error" class="text-[12.5px] text-down" data-testid="page-create-slug-bound-error">{{ createSlugBound.error }}</div>
        <div v-if="createTitleBound.error" class="text-[12.5px] text-down" data-testid="page-create-title-bound-error">{{ createTitleBound.error }}</div>
        <div v-if="createError" class="text-[12.5px] text-down">{{ createError }}</div>
        <div>
          <button type="button" :disabled="!canCreatePage" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="createPage">
            {{ creating ? "Creating…" : "Create" }}
          </button>
        </div>
      </div>

      <div class="grid grid-cols-[280px_1fr] gap-5 max-[900px]:grid-cols-1">
        <!-- page list -->
        <section class="h-fit overflow-hidden rounded border border-border bg-surface shadow-card">
          <div class="border-b border-border px-4 py-[11px] text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Pages</div>
          <button
            v-for="p in pages"
            :key="p.id"
            type="button"
            class="flex w-full flex-col gap-[2px] border-b border-border px-4 py-[11px] text-left last:border-b-0 hover:bg-surface-2"
            :class="selected?.id === p.id ? 'bg-accent-weak' : ''"
            data-testid="page-row"
            :data-slug="p.slug"
            @click="select(p)"
          >
            <span class="text-[13px] font-medium">{{ p.title }}</span>
            <span class="font-mono text-[11px] text-ink-3">/{{ p.slug }} · {{ p.visibility }}</span>
          </button>
          <p v-if="!pages.length && !loading && !error" class="px-4 py-6 text-center text-[13px] text-ink-3">No status pages yet.</p>
        </section>

        <!-- selected page -->
        <section v-if="selected" class="flex flex-col gap-4">
          <div class="rounded border border-border bg-surface p-4 shadow-card">
            <div class="flex flex-wrap items-center gap-2">
              <h2 class="text-[16px] font-semibold">{{ selected.title }}</h2>
              <span class="rounded-full border border-border px-[8px] py-px text-[11px] text-ink-2">{{ selected.visibility }}</span>
              <div v-if="canManage && !confirmDelete" class="ml-auto flex items-center gap-2">
                <button type="button" class="inline-flex h-[30px] items-center gap-[6px] rounded-sm border border-border px-[10px] text-[12.5px] text-ink-2 hover:border-border-strong" @click="editing ? (editing = false) : startEdit()">
                  <svg viewBox="0 0 24 24" class="h-[14px] w-[14px]" fill="none" stroke="currentColor" stroke-width="2"><path d="M4 20h4L18.5 9.5a2.1 2.1 0 0 0-3-3L5 17v3z" /></svg>
                  {{ editing ? "Close" : "Edit" }}
                </button>
                <button type="button" class="inline-flex h-[30px] items-center rounded-sm border border-border px-[10px] text-[12.5px] text-ink-2 hover:border-down/60 hover:text-down" @click="confirmDelete = true">Delete</button>
              </div>
              <div v-else-if="canManage && confirmDelete" class="ml-auto flex items-center gap-2">
                <span class="text-[12px] text-ink-3">Delete this page?</span>
                <button type="button" class="h-[30px] rounded-sm bg-down px-[11px] text-[12.5px] font-medium text-white hover:opacity-90 disabled:opacity-50" :disabled="deleting" @click="removePage">{{ deleting ? "Deleting…" : "Confirm" }}</button>
                <button type="button" class="h-[30px] rounded-sm border border-border px-[11px] text-[12.5px] text-ink-2 hover:border-border-strong" @click="confirmDelete = false">Cancel</button>
              </div>
            </div>
            <p v-if="pageError" class="mt-2 text-[12.5px] text-down" data-testid="page-delete-error">{{ pageError }}</p>

            <!-- edit form -->
            <div v-if="editing && canManage" class="mt-3 flex flex-wrap items-end gap-3 rounded-sm border border-border bg-surface-2 p-3">
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Title</span>
                <input v-model="editForm.title" type="text" class="w-[200px] rounded-sm border border-border bg-surface px-3 py-2 text-[13px] outline-none focus:border-accent" />
              </label>
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Visibility</span>
                <select v-model="editForm.visibility" class="w-[210px] rounded-sm border border-border bg-surface px-3 py-2 text-[13px] outline-none focus:border-accent">
                  <option value="internal">Internal (members only)</option>
                  <option value="public">Public</option>
                  <option value="unlisted">Unlisted (secret link)</option>
                </select>
              </label>
              <button type="button" :disabled="savingEdit || !editForm.title.trim() || editTitleBound.state === 'blocked'" class="h-[38px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="saveEdit">{{ savingEdit ? "Saving…" : "Save" }}</button>
              <span v-if="editTitleBound.error" class="self-center text-[12.5px] text-down" data-testid="page-edit-title-bound-error">{{ editTitleBound.error }}</span>
              <span v-if="editError" class="self-center text-[12.5px] text-down">{{ editError }}</span>
              <p v-if="editTitleBound.hint" class="w-full text-[11.5px] text-ink-3" data-testid="page-edit-title-bound-hint">{{ editTitleBound.hint }}</p>
              <p class="w-full text-[11.5px] text-ink-3">The slug (public URL) can't be changed.</p>
            </div>

            <div class="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-[12.5px]">
              <RouterLink :to="publicPath" class="text-accent hover:underline">View public page ↗</RouterLink>
              <a :href="feedHref('rss')" class="font-mono text-ink-3 hover:text-accent">rss</a>
              <a :href="feedHref('atom')" class="font-mono text-ink-3 hover:text-accent">atom</a>
              <a :href="feedHref('json')" class="font-mono text-ink-3 hover:text-accent">json</a>
            </div>
            <p v-if="selected.unlisted_token" class="mt-2 font-mono text-[11.5px] text-ink-3">unlisted token: {{ selected.unlisted_token }}</p>
            <p v-else-if="selected.has_unlisted_token" class="mt-2 text-[11.5px] text-ink-3" data-testid="secret-link-note">Secret link · only organization admins see the token</p>
          </div>

          <!-- components -->
          <div class="rounded border border-border bg-surface shadow-card">
            <div class="border-b border-border px-4 py-[11px] text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Components</div>
            <ul>
              <li v-for="c in componentsList" :key="c.id" class="flex items-center gap-3 border-b border-border px-4 py-[11px] last:border-b-0" data-testid="component-row">
                <div class="min-w-0">
                  <div class="flex items-center gap-2 text-[13px] font-medium">
                    {{ c.name }}
                    <span class="rounded-full border border-border px-[7px] py-[1px] font-mono text-[10px] uppercase tracking-[0.06em] text-ink-3" data-testid="component-source">{{ sourceLabel(c.source) }}</span>
                  </div>
                  <div class="font-mono text-[11px] text-ink-3" data-testid="component-binding">{{ activeBinding(c) }}</div>
                  <!-- The dormant binding, stated as dormant. It is what a revert restores, and
                       leaving it unlabelled would read as a second live source. -->
                  <div v-if="dormantBinding(c)" class="font-mono text-[11px] text-ink-3" data-testid="component-dormant">
                    kept for revert · {{ dormantBinding(c) }}
                  </div>
                </div>
                <div v-if="canManage" class="ml-auto flex items-center gap-3">
                  <button type="button" class="text-[12px] text-ink-3 hover:text-accent" data-testid="convert-component" @click="startConvert(c)">Change source</button>
                  <button type="button" class="text-ink-3 hover:text-down" aria-label="Delete component" @click="deleteComponent(c.id!)">
                    <svg viewBox="0 0 24 24" class="h-[15px] w-[15px]" fill="none" stroke="currentColor" stroke-width="2"><path d="M6 6l12 12M18 6L6 18" /></svg>
                  </button>
                </div>
              </li>
              <li v-if="!componentsList.length && !componentsUnread" class="px-4 py-5 text-center text-[13px] text-ink-3">No components yet.</li>
            </ul>

            <!-- Conversion (FR-021 §15.0): the operator consents to the page as it WILL read,
                 not to a form. The confirm button stays disabled until a preview exists, because
                 the two CAS tokens come from the preview and nothing else. -->
            <div v-if="convertFor" class="border-t border-border bg-surface-2 p-4" data-testid="conversion-dialog">
              <div class="mb-3 text-[13px] font-medium">Change what “{{ convertFor.name }}” reports</div>
              <div class="flex flex-wrap items-end gap-3">
                <label class="flex flex-col gap-[6px]">
                  <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">New source</span>
                  <select v-model="convertTarget.source" class="w-[130px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" data-testid="conversion-source" @change="convertPreview = null">
                    <option value="monitor">Monitor</option>
                    <option value="service">Service</option>
                    <option value="manual">Manual</option>
                  </select>
                </label>
                <label v-if="convertTarget.source === 'service'" class="flex flex-col gap-[6px]">
                  <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Service</span>
                  <select v-model="convertTarget.service_id" class="w-[190px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" @change="convertPreview = null">
                    <option value="">{{ convertFor.service_id ? "— keep " + serviceName(convertFor.service_id) + " —" : "— choose —" }}</option>
                    <option v-for="sv in services" :key="sv.service.id" :value="sv.service.id">{{ sv.service.name }}</option>
                  </select>
                </label>
                <label v-else-if="convertTarget.source === 'monitor'" class="flex flex-col gap-[6px]">
                  <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Monitor</span>
                  <select v-model="convertTarget.monitor_id" class="w-[190px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" @change="convertPreview = null">
                    <option value="">{{ convertFor.monitor_id ? "— keep " + monitorName(convertFor.monitor_id) + " —" : "— choose —" }}</option>
                    <option v-for="m in monitors" :key="m.id" :value="m.id">{{ m.name }}</option>
                  </select>
                </label>
                <label v-else class="flex flex-col gap-[6px]">
                  <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Manual status</span>
                  <select v-model="convertTarget.manual_status" class="w-[170px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" @change="convertPreview = null">
                    <option value="">{{ convertFor.manual_status ? "— keep " + componentMeta(convertFor.manual_status).label + " —" : "— not set —" }}</option>
                    <option value="operational">{{ componentMeta("operational").label }}</option>
                    <option value="degraded">{{ componentMeta("degraded").label }}</option>
                    <option value="partial_outage">{{ componentMeta("partial_outage").label }}</option>
                    <option value="major_outage">{{ componentMeta("major_outage").label }}</option>
                    <option value="maintenance">{{ componentMeta("maintenance").label }}</option>
                  </select>
                </label>
                <button type="button" :disabled="convertBusy || convertNeedsProject" class="h-[38px] rounded-sm border border-border px-4 text-[13px] hover:border-accent hover:text-accent disabled:opacity-50" data-testid="conversion-preview" @click="runPreview">Preview</button>
                <button type="button" class="h-[38px] px-2 text-[13px] text-ink-3 hover:text-ink" @click="cancelConvert">Cancel</button>
              </div>

              <p v-if="convertNeedsProject" class="mt-3 text-[12.5px] text-ink-3" data-testid="conversion-no-project">No project is selected.</p>
              <p v-if="convertError" class="mt-3 text-[12.5px] text-down" data-testid="conversion-error">{{ convertError }}</p>

              <div v-if="convertPreview" class="mt-4 rounded border border-border bg-surface p-4" data-testid="conversion-result">
                <div class="grid gap-4 sm:grid-cols-2">
                  <div>
                    <div class="mb-1 text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Now</div>
                    <div class="flex items-center gap-2 text-[13px]">
                      <span class="h-[8px] w-[8px] rounded-full" :class="componentMeta(convertPreview.component?.status).dot"></span>
                      <span :class="componentMeta(convertPreview.component?.status).text">{{ componentMeta(convertPreview.component?.status).label }}</span>
                      <span class="font-mono text-[11px] text-ink-3">{{ sourceLabel(convertPreview.component?.source) }}</span>
                    </div>
                    <div v-if="reasonText(convertPreview.component?.reason)" class="mt-1 text-[11.5px] text-ink-3">{{ reasonText(convertPreview.component?.reason) }}</div>
                    <div class="mt-2 text-[12px] text-ink-2" data-testid="summary-before">
                      Page: {{ summaryHeadline(convertPreview.summary?.summary, convertPreview.summary?.summary_state, convertPreview.summary?.unmeasured_count) }}
                    </div>
                  </div>
                  <div>
                    <div class="mb-1 text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">After this change</div>
                    <div class="flex items-center gap-2 text-[13px]">
                      <span class="h-[8px] w-[8px] rounded-full" :class="componentMeta(convertPreview.proposed?.status).dot"></span>
                      <span :class="componentMeta(convertPreview.proposed?.status).text" data-testid="proposed-status">{{ componentMeta(convertPreview.proposed?.status).label }}</span>
                      <span class="font-mono text-[11px] text-ink-3">{{ sourceLabel(convertPreview.proposed?.source) }}</span>
                    </div>
                    <div v-if="reasonText(convertPreview.proposed?.reason)" class="mt-1 text-[11.5px] text-ink-3">{{ reasonText(convertPreview.proposed?.reason) }}</div>
                    <div class="mt-2 text-[12px] text-ink-2" data-testid="summary-after">
                      Page: {{ summaryHeadline(convertPreview.proposed_summary?.summary, convertPreview.proposed_summary?.summary_state, convertPreview.proposed_summary?.unmeasured_count) }}
                    </div>
                  </div>
                </div>
                <ul v-if="convertPreview.notes?.length" class="mt-3 flex flex-col gap-1 pl-4 text-[12.5px] text-ink-2">
                  <li v-for="(n, i) in convertPreview.notes" :key="i" class="list-disc">{{ n }}</li>
                </ul>
                <div class="mt-4 flex items-center gap-3">
                  <button type="button" :disabled="convertBusy || convertPreview.no_op" class="h-[36px] rounded-sm border border-accent px-4 text-[13px] text-accent hover:bg-accent-weak disabled:opacity-50" data-testid="conversion-confirm" @click="confirmConvert">Apply this change</button>
                  <span class="font-mono text-[11px] text-ink-3">rev {{ convertPreview.revision }} · page {{ convertPreview.page_generation }}</span>
                </div>
              </div>
            </div>
            <div v-if="canManage" class="flex flex-wrap items-end gap-3 border-t border-border p-4">
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Name</span>
                <input v-model="compForm.name" type="text" placeholder="API" class="w-[160px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" />
              </label>
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Source</span>
                <select v-model="compForm.source" class="w-[130px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" data-testid="new-component-source">
                  <option value="monitor">Monitor</option>
                  <option value="service">Service</option>
                  <option value="manual">Manual</option>
                </select>
              </label>
              <label v-if="compForm.source === 'monitor'" class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Monitor</span>
                <select v-model="compForm.monitor_id" class="w-[180px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
                  <option value="">— choose —</option>
                  <option v-for="m in monitors" :key="m.id" :value="m.id">{{ m.name }}</option>
                </select>
              </label>
              <label v-else-if="compForm.source === 'service'" class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Service</span>
                <select v-model="compForm.service_id" class="w-[180px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" data-testid="new-component-service">
                  <option value="">— choose —</option>
                  <option v-for="sv in services" :key="sv.service.id" :value="sv.service.id">{{ sv.service.name }}</option>
                </select>
                <span v-if="!services.length" class="text-[11px] text-ink-3">No services in this project yet.</span>
              </label>
              <label v-else class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Manual status</span>
                <select v-model="compForm.manual_status" class="w-[170px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
                  <!-- No "no data" option: it is COMPUTED when measurement is absent, and an
                       operator choosing it would be typing an unknown as if it were a statement. -->
                  <option value="">— not set yet —</option>
                  <option value="operational">{{ componentMeta("operational").label }}</option>
                  <option value="degraded">{{ componentMeta("degraded").label }}</option>
                  <option value="partial_outage">{{ componentMeta("partial_outage").label }}</option>
                  <option value="major_outage">{{ componentMeta("major_outage").label }}</option>
                  <option value="maintenance">{{ componentMeta("maintenance").label }}</option>
                </select>
              </label>
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Group <span class="font-normal normal-case tracking-normal">— optional</span></span>
                <input v-model="compForm.group" type="text" placeholder="Services" list="comp-groups" class="w-[150px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" />
                <datalist id="comp-groups"><option v-for="g in usedGroups" :key="g" :value="g" /></datalist>
              </label>
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Description <span class="font-normal normal-case tracking-normal">— optional</span></span>
                <input v-model="compForm.description" type="text" placeholder="Public REST API" class="w-[190px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" />
              </label>
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Position</span>
                <input v-model.number="compForm.position" type="number" min="0" class="w-[80px] rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" />
              </label>
              <button type="button" :disabled="!canAddComp" class="h-[38px] rounded-sm border border-border px-4 text-[13px] hover:border-accent hover:text-accent disabled:opacity-50" @click="addComponent">Add</button>
            </div>
            <div v-if="compNeedsProject" class="px-4 pb-3 text-[12.5px] text-ink-3" data-testid="component-no-project">No project is selected.</div>
            <div v-if="compNameBound.error" class="px-4 pb-3 text-[12.5px] text-down" data-testid="component-name-bound-error">{{ compNameBound.error }}</div>
            <div v-if="compGroupBound.error" class="px-4 pb-3 text-[12.5px] text-down" data-testid="component-group-bound-error">{{ compGroupBound.error }}</div>
            <div v-if="compDescriptionBound.error" class="px-4 pb-3 text-[12.5px] text-down" data-testid="component-description-bound-error">{{ compDescriptionBound.error }}</div>
            <div v-if="compError" class="px-4 pb-3 text-[12.5px] text-down">{{ compError }}</div>
          </div>

          <!-- subscribers (org admin) -->
          <div v-if="canManage" class="mt-4 rounded border border-border bg-surface shadow-card">
            <div class="flex items-center gap-2 border-b border-border px-4 py-[13px]">
              <h3 class="text-[13px] font-semibold">Subscribers</h3>
              <span class="font-mono text-[12px] text-ink-3">{{ subscribers.length }} · {{ confirmedCount }} confirmed</span>
            </div>
            <p v-if="subsError" class="px-4 pt-3 text-[12.5px] text-down" data-testid="subscriber-remove-error">{{ subsError }}</p>
            <table class="w-full text-[13px]">
              <thead>
                <tr class="text-[10.5px] uppercase tracking-[0.06em] text-ink-3">
                  <th class="border-b border-border px-4 py-[9px] text-left">Email</th>
                  <th class="border-b border-border px-4 py-[9px] text-left">Status</th>
                  <th class="border-b border-border px-4 py-[9px] text-left">Subscribed</th>
                  <th class="border-b border-border px-4 py-[9px]"></th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="s in subscribers" :key="s.id" class="hover:bg-surface-2">
                  <td class="border-b border-border px-4 py-[10px] font-mono text-[12.5px]">{{ s.email }}</td>
                  <td class="border-b border-border px-4 py-[10px]">
                    <span v-if="s.confirmed_at" class="rounded-full bg-up-weak px-[9px] py-[2px] text-[11px] font-semibold text-up">confirmed</span>
                    <span v-else class="rounded-full bg-degraded-weak px-[9px] py-[2px] text-[11px] font-semibold text-degraded" title="The confirmation email was sent but its link has not been clicked">pending confirm</span>
                  </td>
                  <td class="border-b border-border px-4 py-[10px] font-mono text-[12px] text-ink-3">{{ fmtSubDate(s.created_at) }}</td>
                  <td class="border-b border-border px-4 py-[10px] text-right">
                    <template v-if="confirmRemoveSub === s.id">
                      <span class="mr-2 text-[12px] text-ink-3">Remove?</span>
                      <button type="button" class="mr-1 h-[26px] rounded-sm bg-down px-[9px] text-[12px] font-medium text-white hover:opacity-90" @click="removeSubscriber(s.id!)">Confirm</button>
                      <button type="button" class="h-[26px] rounded-sm border border-border px-[9px] text-[12px] text-ink-2 hover:border-border-strong" @click="confirmRemoveSub = ''">Cancel</button>
                    </template>
                    <button v-else type="button" class="text-[12.5px] text-down hover:underline" @click="confirmRemoveSub = s.id ?? ''">Remove</button>
                  </td>
                </tr>
                <tr v-if="!subscribers.length && !subscribersUnread"><td colspan="4" class="px-4 py-6 text-center text-[13px] text-ink-3">No subscribers yet — the subscribe form lives on the public page.</td></tr>
              </tbody>
            </table>
          </div>
        </section>

        <section v-else class="grid place-items-center rounded border border-border bg-surface p-10 text-[13px] text-ink-3 shadow-card">
          Select a page to manage its components.
        </section>
      </div>
    </div>
  </AppShell>
</template>
