<script setup lang="ts">
import { computed, nextTick, onMounted, reactive, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { api } from "@/api/client";
import { refused, unread } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import AppShell from "@/components/AppShell.vue";
import AgentTokensPanel from "@/components/settings/AgentTokensPanel.vue";
import DangerZonePanel from "@/components/settings/DangerZonePanel.vue";
import InstanceAuditPanel from "@/components/settings/InstanceAuditPanel.vue";
import MembersPanel from "@/components/settings/MembersPanel.vue";
import ProjectMembersPanel from "@/components/settings/ProjectMembersPanel.vue";
import OrgDangerZonePanel from "@/components/settings/OrgDangerZonePanel.vue";
import ChannelDeliveriesPanel from "@/components/settings/ChannelDeliveriesPanel.vue";
import ChannelRouteChip from "@/components/settings/ChannelRouteChip.vue";
import PhoneChannelForm from "@/components/settings/PhoneChannelForm.vue";
import PhoneOnlyRouteWarning from "@/components/settings/PhoneOnlyRouteWarning.vue";
import PhonePanel from "@/components/settings/PhonePanel.vue";
import ProjectTelephonyPanel from "@/components/settings/ProjectTelephonyPanel.vue";
import SecretsPanel from "@/components/settings/SecretsPanel.vue";
import TelephonyPanel from "@/components/settings/TelephonyPanel.vue";
import ProjectGatePolicy from "@/components/settings/ProjectGatePolicy.vue";
import ProjectIncidentSettings from "@/components/settings/ProjectIncidentSettings.vue";
import UsersPanel from "@/components/settings/UsersPanel.vue";
import {
  TOKEN_ACTIONS_WARNING_LEAD,
  TOKEN_ACTIONS_WARNING_REST,
  type TokenAction,
  actionsFor,
  omitsRead,
  pruneActions,
} from "@/lib/tokenActions";
import { useBranding } from "@/stores/branding";
import { useSession } from "@/stores/session";
import { useWorkspace, workspaceFailure } from "@/stores/workspace";
import { instantLabelShort, localInputZoneHint } from "@/lib/wallclock";
import {
  CHANNEL_TYPE_LABEL,
  canHoldPhoneChannel,
  channelRecipientLabel,
  isPhoneChannel,
  phoneErrorMessage,
  phoneErrorReason,
  routeChip,
} from "@/lib/phone";
import { fallbackChannel, fallbackInUseChannels, fallbackInUseSentence, fallbackLine, fallbackWarning } from "@/lib/phoneFallbackPicker";
import { isoInstant, localDatetimeInputValue } from "@/lib/datekeys";
import {
  BRANDING_TEXT_MAX,
  BUTTON_LABEL_MAX,
  NAME_MAX,
  OIDC_ISSUER_MAX_BYTES,
  PRODUCT_NAME_MAX,
  TOKEN_NAME_MAX,
  URL_MAX,
  type BoundCheck,
  checkBound,
  checkChannelField,
  logoUrlMax,
} from "@/lib/textBounds";

type Channel = components["schemas"]["NotificationChannel"];
type ChannelType = NonNullable<Channel["type"]>;
// The channel types whose fields are a `config` map. `sms` and `voice` are typed fields instead
// (FR-041a §4.3) and are edited by PhoneChannelForm; `isPhoneChannel` narrows one from the other.
type TextChannelType = Exclude<ChannelType, "sms" | "voice">;
type ApiToken = components["schemas"]["ApiToken"];
type Webhook = components["schemas"]["Webhook"];
type Role = components["schemas"]["Role"];

const ws = useWorkspace();
const session = useSession();
// Channels are project-write; API tokens and webhooks are org-manage.
const canWriteChannels = computed(() => session.canProjectWrite(ws.orgId, ws.projectId));
const canManageOrg = computed(() => session.isOrgAdmin(ws.orgId));
// The project Members tab (iter-0206, FR-040): Org Admin, global admin, or a Project Admin of
// the CURRENT project — mirrors the backend's project:manage gate.
const canManageProject = computed(() => !!ws.projectId && session.canProjectAdmin(ws.orgId, ws.projectId));

type Tab =
  | "channels"
  | "projecttelephony"
  | "incoming"
  | "secrets"
  | "gatepolicy"
  | "incidents"
  | "projectmembers"
  | "authentication"
  | "branding"
  | "alerting"
  | "monitordefaults"
  | "email"
  | "telephony"
  | "users"
  | "agenttokens"
  | "instanceaudit"
  | "members"
  | "tokens"
  | "webhooks"
  | "danger"
  | "orgdanger"
  | "security"
  | "phone";
const instanceTabs: { key: Tab; label: string; scope: string }[] = [
  { key: "users", label: "Users", scope: "instance" },
  { key: "authentication", label: "Authentication", scope: "instance" },
  { key: "branding", label: "Branding", scope: "instance" },
  { key: "alerting", label: "Alerting", scope: "instance" },
  { key: "monitordefaults", label: "Monitor defaults", scope: "instance" },
  { key: "email", label: "Email", scope: "instance" },
  // FR-041a §4.1 (mock §1): directly after Email; the panel loads itself.
  { key: "telephony", label: "Telephony", scope: "instance" },
  { key: "agenttokens", label: "Agent tokens", scope: "instance" },
  { key: "instanceaudit", label: "Instance audit", scope: "instance" },
];
const tabs = computed<{ key: Tab; label: string; scope: string }[]>(() => [
  { key: "channels", label: "Notification channels", scope: "project" },
  // FR-041c §6.5 (mock §10): directly after the channels whose phones it decides; shown to every
  // reader of the project — the panel draws what each role may read (10a, 10b).
  { key: "projecttelephony", label: "Telephony", scope: "project" },
  { key: "incoming", label: "Incoming alerts", scope: "project" },
  { key: "secrets", label: "Secrets", scope: "project" },
  { key: "gatepolicy", label: "Release gate", scope: "project" },
  // FR-042 (D19, mock §2 D-8): shown to everyone who sees the project's settings; the panel itself
  // is read-only without project:manage, the way the release-gate tab shows a policy to a reader.
  { key: "incidents", label: "Incidents", scope: "project" },
  ...(canManageProject.value
    ? ([{ key: "projectmembers", label: "Members", scope: "project" }] as { key: Tab; label: string; scope: string }[])
    : []),
  // Deleting a project is an org-manage action, so only org admins see it.
  ...(canManageOrg.value
    ? ([{ key: "danger", label: "Danger zone", scope: "project" }] as { key: Tab; label: string; scope: string }[])
    : []),
  // Instance-wide settings — global-admin only.
  ...(session.isGlobalAdmin ? instanceTabs : []),
  { key: "members", label: "Members", scope: "org" },
  { key: "tokens", label: "API tokens", scope: "org" },
  { key: "webhooks", label: "Webhooks", scope: "org" },
  // Deleting an organization is a global-admin action.
  ...(session.isGlobalAdmin
    ? ([{ key: "orgdanger", label: "Danger zone", scope: "org" }] as { key: Tab; label: string; scope: string }[])
    : []),
  { key: "security", label: "Security", scope: "account" },
  // FR-041a §4.2 (mock §2): right after Security, for every signed-in person — SSO accounts included.
  { key: "phone", label: "Phone", scope: "account" },
]);
const tab = ref<Tab>("channels");

// Deep links: /settings?tab=members. Invalid or forbidden keys fall back to the default.
const route = useRoute();
const queryTab = route.query.tab;
// A deep-linked tab that depends on the workspace (the project Members tab needs the current
// project) is not in the list yet while the workspace loads; it is remembered and selected the
// moment it appears (see the tabs watcher below), instead of being dropped at mount (iter-0206).
let requestedTab = typeof queryTab === "string" ? queryTab : "";
if (requestedTab && tabs.value.some((t) => t.key === requestedTab)) {
  tab.value = requestedTab as Tab;
  requestedTab = "";
}

// Group the nav by scope so the (now ~10) settings don't sprawl across one row.
const scopeLabels: Record<string, string> = {
  project: "Project",
  instance: "Administration",
  org: "Organization",
  account: "Account",
};
const tabGroups = computed(() =>
  ["project", "org", "instance", "account"]
    .map((s) => ({ scope: s, label: scopeLabels[s], items: tabs.value.filter((t) => t.scope === s) }))
    .filter((g) => g.items.length),
);

// Alertmanager receiver URL for the current project (absolute, so it's paste-ready
// into an Alertmanager webhook_config).
const receiverUrl = computed(() =>
  ws.projectId ? `${window.location.origin}/api/v1/projects/${ws.projectId}/alerts/alertmanager` : "",
);

// ── Authentication / OIDC (instance-wide, global-admin only) ──────────────
const oidcRedirectDefault = `${window.location.origin}/auth/callback`;
const oidc = reactive({
  loaded: false,
  configured: false,
  active: false,
  clientSecretSet: false,
  reloadError: "",
  // The read failed: the error line says so and no form is drawn. A failed SAVE shares the error line
  // but keeps the form, with what was typed (iter-0232 item 8).
  loadFailed: false,
  saving: false,
  error: "",
  scopeInput: "",
  adminInput: "",
  machineInput: "",
  form: {
    enabled: false,
    issuer: "",
    client_id: "",
    client_secret: "",
    redirect_url: oidcRedirectDefault,
    scopes: ["openid", "email", "profile"] as string[],
    post_logout_url: "",
    button_label: "",
    bootstrap_admins: [] as string[],
    // Client ids whose client-credentials JWTs the API bearer path accepts (sec-hardening-2 H-1).
    machine_clients: [] as string[],
  },
});

// The server refuses this app's own client id among the machine clients (400); the form says so
// before the round trip. Save stays enabled — the server is the authority.
function isOwnClient(c: string) {
  const own = oidc.form.client_id.trim();
  return own !== "" && c.trim() === own;
}
const ownClientListed = computed(() => oidc.form.machine_clients.some(isOwnClient));

// FR-046 D3: the instance settings are a PUT of the whole object. A bounded field whose value is byte
// for byte what the settings' GET returned (or, after a save, what the save returned) is not measured;
// any other value is — exactly, with nothing trimmed. The issuer is counted in bytes (D1). Each refusal
// and hint names the field by the label the form shows for it (§10 item 6), not by its JSON key.
// The fields the server stores trimmed (the support URL, the mail public base URL, the button label and
// the issuer) are measured trimmed (`trim: true`), as the server measures them; and after a save the
// form takes those fields from the server's answer, so an old value the server stored trimmed is what
// the form then holds and sends — never an error on a field nobody touched. Because a save overwrites
// the bounded fields (SSO, branding, the mail public base URL) with its answer, those inputs are
// disabled while it is in flight, so nothing typed meanwhile is lost (review P3-N3).
const EXACT = { compare: "exact" } as const;
const blockedAny = (checks: BoundCheck[]) => checks.some((c) => c.state === "blocked");
const oidcLoaded = reactive({ issuer: "", button_label: "" });
const oidcLabelBound = computed(() => checkBound("button_label", BUTTON_LABEL_MAX, oidc.form.button_label, oidcLoaded.button_label, { ...EXACT, trim: true, label: "Button label" }));
const oidcIssuerBound = computed(() =>
  checkBound("issuer", OIDC_ISSUER_MAX_BYTES, oidc.form.issuer, oidcLoaded.issuer, { ...EXACT, unit: "bytes", trim: true, label: "Issuer URL" }),
);
const oidcBlocked = computed(() => blockedAny([oidcLabelBound.value, oidcIssuerBound.value]));
/** The bounded fields, form and loaded value alike, from what the GET or a save returned. */
function takeOIDCBounded(d: { issuer?: string; button_label?: string }) {
  oidc.form.issuer = d.issuer || "";
  oidc.form.button_label = d.button_label || "";
  oidcLoaded.issuer = d.issuer ?? "";
  oidcLoaded.button_label = d.button_label ?? "";
}

// iter-0230 (D-0295) E: every read a tab makes on opening it says when it failed, in the error line
// that tab already has, and never draws an empty list or a form of defaults in its place. A read failed
// when the request was rejected (fetch threw), or when the client answers an `error` or a response that
// is not ok — an error answer with an empty body has no `error` (`refused()`, lib/apiResult). Only a
// 403 is about rights.
type ReadAnswer = { error?: unknown; response?: { ok?: boolean; status?: number } };
const forbiddenRead = (r: ReadAnswer) => r.response?.status === 403;
/** iter-0232 item 8: a refused save's sentence — the server's own, or the save's fallback when its
 * answer had none (an empty-bodied refusal, or a 2xx that did not carry what the form takes from it). */
const saveRefusal = (r: ReadAnswer, fallback: string) => (r.error as { error?: string } | undefined)?.error || fallback;

let oidcSeq = 0;
async function loadOIDC() {
  const seq = ++oidcSeq;
  oidc.error = "";
  // iter-0232 round 3, item 14: no form until this read answers — after a failed read the form holds
  // only its defaults, which Save would write over the stored settings.
  oidc.loaded = false;
  oidc.loadFailed = false;
  let res;
  try {
    res = await api.GET("/api/v1/settings/oidc");
  } catch {
    if (seq !== oidcSeq) return;
    oidc.error = "Could not load the authentication settings.";
    oidc.loadFailed = true;
    oidc.loaded = true;
    return;
  }
  if (seq !== oidcSeq) return;
  if (refused(res) || !res.data) {
    oidc.error = forbiddenRead(res) ? "You need global-admin rights to manage authentication." : "Could not load the authentication settings.";
    oidc.loadFailed = true;
    oidc.loaded = true;
    return;
  }
  const d = res.data;
  oidc.configured = !!d.configured;
  oidc.active = !!d.active;
  oidc.clientSecretSet = !!d.client_secret_set;
  oidc.reloadError = d.reload_error || "";
  oidc.form.enabled = !!d.enabled;
  oidc.form.client_id = d.client_id || "";
  oidc.form.client_secret = "";
  oidc.form.redirect_url = d.redirect_url || oidcRedirectDefault;
  oidc.form.scopes = d.scopes?.length ? [...d.scopes] : ["openid", "email", "profile"];
  oidc.form.post_logout_url = d.post_logout_url || "";
  oidc.form.bootstrap_admins = d.bootstrap_admins ? [...d.bootstrap_admins] : [];
  oidc.form.machine_clients = d.machine_clients ? [...d.machine_clients] : [];
  takeOIDCBounded(d);
  oidc.loaded = true;
}

function addChip(list: string[], value: string) {
  const v = value.trim();
  if (v && !list.includes(v)) list.push(v);
}
function removeChip(list: string[], i: number) {
  list.splice(i, 1);
}

async function saveOIDC() {
  if (oidcBlocked.value) return;
  oidc.saving = true;
  oidc.error = "";
  try {
    const body: Record<string, unknown> = {
      enabled: oidc.form.enabled,
      issuer: oidc.form.issuer,
      client_id: oidc.form.client_id,
      redirect_url: oidc.form.redirect_url,
      scopes: oidc.form.scopes,
      post_logout_url: oidc.form.post_logout_url,
      button_label: oidc.form.button_label,
      bootstrap_admins: oidc.form.bootstrap_admins,
      machine_clients: oidc.form.machine_clients,
    };
    // Send the secret only when the admin typed a new one (blank preserves it).
    if (oidc.form.client_secret) body.client_secret = oidc.form.client_secret;
    const res = await api.PUT("/api/v1/settings/oidc", { body: body as never });
    // iter-0232 item 8: a refusal — with an empty body too — and a 2xx without the stored settings are
    // no save; the form keeps what was typed.
    if (refused(res) || !res.data) {
      oidc.error = saveRefusal(res, "Could not save the configuration.");
      return;
    }
    const d = res.data;
    oidc.configured = true;
    oidc.active = !!d.active;
    oidc.clientSecretSet = !!d.client_secret_set;
    oidc.reloadError = d.reload_error || "";
    oidc.form.client_secret = "";
    takeOIDCBounded(d);
  } catch {
    oidc.error = "Could not save the configuration.";
  } finally {
    oidc.saving = false;
  }
}

// ── Instance settings groups (branding / alerting / monitor defaults) ──────
const brand = reactive({
  loaded: false, loadError: "", saving: false, error: "", saved: false,
  form: { product_name: "", accent_color: "", logo_url: "", footer_text: "", support_url: "",
    announcement: { enabled: false, text: "", level: "info" } },
});
// `error` is a failed save (iter-0232 item 8). The tab has no line of its own: like a failed read, it is
// said in the page's error line (`activeError`), and the form stays under it.
const alerting = reactive({ loaded: false, loadError: "", saving: false, error: "", saved: false, enabled: false, until: "" });
// <input type=datetime-local> speaks local time without a zone; the API speaks RFC 3339.
function isoToLocalInput(iso?: string | null): string {
  if (!iso) return "";
  return localDatetimeInputValue(new Date(iso));
}
const monDefaults = reactive({
  loaded: false, loadError: "", saving: false, error: "", saved: false,
  form: { interval_seconds: 60, timeout_seconds: 10, retries: 0, failure_threshold: 1, renotify_seconds: 0, auto_incident: true },
});

// FR-046 D1/D3: branding's bounded fields, compared exactly with what the GET (then each save)
// returned. The logo may be a `data:` URI, which has its own, larger limit. The GET and each save put
// these fields in the form and in `brandLoaded` together (the support URL is stored trimmed).
const brandLoaded = reactive({ product_name: "", logo_url: "", footer_text: "", support_url: "", announcement_text: "" });
function takeBrandBounded(d: { product_name?: string; logo_url?: string; footer_text?: string; support_url?: string; announcement?: { text?: string } }) {
  brand.form.product_name = d.product_name || "";
  brand.form.logo_url = d.logo_url || "";
  brand.form.footer_text = d.footer_text || "";
  brand.form.support_url = d.support_url || "";
  brand.form.announcement.text = d.announcement?.text || "";
  brandLoaded.product_name = d.product_name ?? "";
  brandLoaded.logo_url = d.logo_url ?? "";
  brandLoaded.footer_text = d.footer_text ?? "";
  brandLoaded.support_url = d.support_url ?? "";
  brandLoaded.announcement_text = d.announcement?.text ?? "";
}
const brandBounds = computed(() => ({
  product_name: checkBound("product_name", PRODUCT_NAME_MAX, brand.form.product_name, brandLoaded.product_name, { ...EXACT, label: "Product name" }),
  logo_url: checkBound("logo_url", logoUrlMax(brand.form.logo_url), brand.form.logo_url, brandLoaded.logo_url, { ...EXACT, label: "Logo URL" }),
  support_url: checkBound("support_url", URL_MAX, brand.form.support_url, brandLoaded.support_url, { ...EXACT, trim: true, label: "Support URL" }),
  footer_text: checkBound("footer_text", BRANDING_TEXT_MAX, brand.form.footer_text, brandLoaded.footer_text, { ...EXACT, label: "Footer text" }),
  announcement_text: checkBound("announcement.text", BRANDING_TEXT_MAX, brand.form.announcement.text, brandLoaded.announcement_text, { ...EXACT, label: "Announcement text" }),
}));
const brandBlocked = computed(() => blockedAny(Object.values(brandBounds.value)));

function flash(o: { saved: boolean }) {
  o.saved = true;
  setTimeout(() => (o.saved = false), 1600);
}

// iter-0230 (D-0295) E: an instance group's read. A failed read hides the group's form — a form of
// defaults would be saved over the stored settings — and is said in the page's error line
// (`activeError`); the group has no line of its own before its form. Only the newest read of a group
// is applied, so an older read failing after a newer one answered is dropped. Round 2 (P2-3): a 2xx
// answer without a body is no read either — its form would be the defaults just the same; nor is a JSON
// `null`, which these groups never answer on 200 (each GET writes its settings struct by value; none is
// a 404).
interface SettingsGroup {
  loaded: boolean;
  loadError: string;
}
const groupSeq = new Map<SettingsGroup, number>();
async function readGroup<T>(group: SettingsGroup, failed: string, read: () => Promise<ReadAnswer & { data?: T }>): Promise<T | null> {
  const seq = (groupSeq.get(group) ?? 0) + 1;
  groupSeq.set(group, seq);
  group.loadError = "";
  const fail = () => {
    group.loaded = false;
    group.loadError = failed;
  };
  try {
    const res = await read();
    if (groupSeq.get(group) !== seq) return null;
    if (refused(res) || res.data == null) {
      fail();
      return null;
    }
    return res.data;
  } catch {
    if (groupSeq.get(group) === seq) fail();
    return null;
  }
}

async function loadBranding() {
  const d = await readGroup(brand, "Could not load the branding settings.", () => api.GET("/api/v1/settings/branding"));
  if (d === null) return;
  brand.form.accent_color = d.accent_color || "";
  brand.form.announcement = { enabled: d.announcement?.enabled ?? false, text: d.announcement?.text || "", level: d.announcement?.level || "info" };
  takeBrandBounded(d);
  brand.loaded = true;
}
async function saveBranding() {
  if (brandBlocked.value) return;
  brand.saving = true; brand.error = "";
  try {
    const res = await api.PUT("/api/v1/settings/branding", { body: brand.form as never });
    // iter-0232 item 8: the form takes the stored fields from the answer — no answer is no save.
    if (refused(res) || !res.data) { brand.error = saveRefusal(res, "Could not save."); return; }
    takeBrandBounded(res.data);
    await useBranding().load(); // re-apply live theming
    flash(brand);
  } catch {
    brand.error = "Could not save.";
  } finally { brand.saving = false; }
}

async function loadAlerting() {
  alerting.error = "";
  const d = await readGroup(alerting, "Could not load the alerting settings.", () => api.GET("/api/v1/settings/alerting"));
  if (d === null) return;
  alerting.enabled = d.global_silence?.enabled ?? false;
  alerting.until = isoToLocalInput(d.global_silence?.until);
  alerting.loaded = true;
}
async function saveAlerting(enabled: boolean) {
  alerting.saving = true;
  alerting.error = "";
  try {
    // Round-trip the full object — sending only {enabled} used to wipe `until`.
    const until = alerting.until ? isoInstant(new Date(alerting.until)) : undefined;
    const res = await api.PUT("/api/v1/settings/alerting", { body: { global_silence: { enabled, until } } as never });
    // iter-0232 item 8: a refusal used to change nothing and say nothing. The switch shows what the
    // server stored, so an answer without it is no save either.
    if (refused(res) || !res.data) {
      alerting.error = saveRefusal(res, "Could not save the alerting settings.");
      return;
    }
    alerting.enabled = res.data.global_silence?.enabled ?? enabled;
    alerting.until = isoToLocalInput(res.data.global_silence?.until);
    flash(alerting);
  } catch {
    alerting.error = "Could not save the alerting settings.";
  } finally { alerting.saving = false; }
}

async function loadMonDefaults() {
  const d = await readGroup(monDefaults, "Could not load the monitor defaults.", () => api.GET("/api/v1/settings/monitor-defaults"));
  if (d === null) return;
  monDefaults.form = {
    interval_seconds: d.interval_seconds ?? 60, timeout_seconds: d.timeout_seconds ?? 10,
    retries: d.retries ?? 0, failure_threshold: d.failure_threshold ?? 1,
    renotify_seconds: d.renotify_seconds ?? 0, auto_incident: d.auto_incident ?? true,
  };
  monDefaults.loaded = true;
}
async function saveMonDefaults() {
  monDefaults.saving = true; monDefaults.error = "";
  try {
    const f = monDefaults.form;
    const body = {
      interval_seconds: Number(f.interval_seconds), timeout_seconds: Number(f.timeout_seconds),
      retries: Number(f.retries), failure_threshold: Number(f.failure_threshold),
      renotify_seconds: Number(f.renotify_seconds), auto_incident: f.auto_incident,
    };
    const res = await api.PUT("/api/v1/settings/monitor-defaults", { body: body as never });
    // iter-0232 item 8: an empty-bodied refusal is a refusal. The form takes nothing from the answer.
    if (refused(res)) { monDefaults.error = saveRefusal(res, "Could not save."); return; }
    flash(monDefaults);
  } catch {
    monDefaults.error = "Could not save.";
  } finally { monDefaults.saving = false; }
}

// ── Auth policy (in the Authentication tab) ───────────────────────────────
const authPolicy = reactive({
  loaded: false, loadError: "", saving: false, error: "", saved: false,
  form: { min_password_len: 8, session_ttl_seconds: 86400, require_totp: "none", allowed_email_domains: [] as string[] },
  domainInput: "",
});
async function loadAuthPolicy() {
  const d = await readGroup(authPolicy, "Could not load the login policy.", () => api.GET("/api/v1/settings/auth-policy"));
  if (d === null) return;
  authPolicy.form = {
    min_password_len: d.min_password_len ?? 8, session_ttl_seconds: d.session_ttl_seconds ?? 86400,
    require_totp: d.require_totp || "none", allowed_email_domains: d.allowed_email_domains ? [...d.allowed_email_domains] : [],
  };
  authPolicy.loaded = true;
}
async function saveAuthPolicy() {
  authPolicy.saving = true; authPolicy.error = "";
  try {
    const f = authPolicy.form;
    const body = {
      min_password_len: Number(f.min_password_len), session_ttl_seconds: Number(f.session_ttl_seconds),
      require_totp: f.require_totp, allowed_email_domains: f.allowed_email_domains,
    };
    const res = await api.PUT("/api/v1/settings/auth-policy", { body: body as never });
    // iter-0232 item 8: an empty-bodied refusal is a refusal. The form takes nothing from the answer.
    if (refused(res)) { authPolicy.error = saveRefusal(res, "Could not save."); return; }
    flash(authPolicy);
  } catch {
    authPolicy.error = "Could not save.";
  } finally { authPolicy.saving = false; }
}

// ── Email / SMTP (Email tab) ──────────────────────────────────────────────
const mailS = reactive({
  loaded: false, loadError: "", saving: false, error: "", saved: false, passwordSet: false, deliverable: false,
  form: { enabled: false, smtp_host: "", smtp_port: 587, smtp_username: "", smtp_password: "", from: "", public_base_url: "" },
});
// FR-046 D1/D3: the public base URL, compared exactly with what the GET (then each save) returned.
const mailLoadedBaseURL = ref("");
const mailBaseURLBound = computed(() => checkBound("public_base_url", URL_MAX, mailS.form.public_base_url, mailLoadedBaseURL.value, { ...EXACT, trim: true, label: "Public base URL" }));
async function loadMail() {
  const d = await readGroup(mailS, "Could not load the email settings.", () => api.GET("/api/v1/settings/mail"));
  if (d === null) return;
  mailS.passwordSet = d.smtp_password_set ?? false;
  mailS.deliverable = d.deliverable ?? false;
  mailS.form = {
    enabled: d.enabled ?? false, smtp_host: d.smtp_host || "", smtp_port: d.smtp_port || 587,
    smtp_username: d.smtp_username || "", smtp_password: "", from: d.from || "", public_base_url: d.public_base_url || "",
  };
  mailLoadedBaseURL.value = d.public_base_url ?? "";
  mailS.loaded = true;
}
async function saveMail() {
  if (mailBaseURLBound.value.state === "blocked") return;
  mailS.saving = true; mailS.error = "";
  try {
    const f = mailS.form;
    const body: Record<string, unknown> = {
      enabled: f.enabled, smtp_host: f.smtp_host, smtp_port: Number(f.smtp_port),
      smtp_username: f.smtp_username, from: f.from, public_base_url: f.public_base_url,
    };
    if (f.smtp_password) body.smtp_password = f.smtp_password;
    const res = await api.PUT("/api/v1/settings/mail", { body: body as never });
    // iter-0232 item 8: the form takes the stored settings from the answer — no answer is no save, and
    // the typed password stays for another try.
    if (refused(res) || !res.data) { mailS.error = saveRefusal(res, "Could not save."); return; }
    const d = res.data;
    mailS.passwordSet = d.smtp_password_set ?? mailS.passwordSet;
    mailS.deliverable = d.deliverable ?? false;
    // The server stores the public base URL trimmed: the form holds what it stored (the password is
    // never echoed and stays blank, as after a load).
    mailS.form.public_base_url = d.public_base_url || "";
    mailLoadedBaseURL.value = d.public_base_url ?? "";
    mailS.form.smtp_password = "";
    flash(mailS);
  } catch {
    mailS.error = "Could not save.";
  } finally { mailS.saving = false; }
}

const roles: { key: Role; label: string }[] = [
  { key: "org_admin", label: "Org Admin" },
  { key: "project_admin", label: "Project Admin" },
  { key: "editor", label: "Editor" },
  { key: "viewer", label: "Viewer" },
];
const roleLabel = (r?: Role) => roles.find((x) => x.key === r)?.label ?? r ?? "—";
const projectName = (id?: string | null) =>
  id ? (ws.projects.find((p) => p.id === id)?.name ?? "project") : "org-wide";

// ── Notification channels (project-scoped) ────────────────────────────────
const channels = ref<Channel[]>([]);
const channelsError = ref("");
const textChannelTypes: { key: TextChannelType; label: string }[] = [
  { key: "webhook", label: "Webhook" },
  { key: "slack", label: "Slack" },
  { key: "telegram", label: "Telegram" },
  { key: "email", label: "Email" },
];
// FR-041c (G29, mock c 3r): what the PROJECT can do — `effective` of GET …/telephony, returned to
// project:write — decides which phone types the form offers and whether a code can be spoken by a
// call. Until it is read (or when the read fails) /me's instance flags decide, as in FR-041a.
const projectPhone = ref<{ enabled: boolean; can_call: boolean } | null>(null);
const phoneTypesOn = computed(() => projectPhone.value?.enabled ?? session.telephonyEnabled);
const phoneCanCall = computed(() => projectPhone.value?.can_call ?? session.telephonyCanCall === true);

// Review P2-2: the channel list, its row notes and the project's phone flags belong to ONE project.
// A request captures the project and this epoch when it is sent; a project switch moves the epoch on,
// so an answer, an error or a `finally` of the previous project changes nothing on the current one.
let projectEpoch = 0;
interface ProjectScope {
  pid: string;
  epoch: number;
}
const projectScope = (): ProjectScope => ({ pid: ws.projectId, epoch: projectEpoch });
const isCurrentProject = (s: ProjectScope) => s.epoch === projectEpoch && s.pid === ws.projectId;

let projectPhoneSeq = 0;
// The project the held flags were read for: a re-read of the SAME project (after a channel's `stale`,
// a toggle's refusal) keeps them until its answer, so "Call with the code" does not flicker to /me's
// flag; flags of any other project are dropped at once.
let projectPhoneFor = "";
async function loadProjectPhone() {
  const seq = ++projectPhoneSeq;
  const projectID = ws.projectId;
  // Until this project's answer, /me decides — never the previous project's flags.
  if (projectPhoneFor !== projectID || !projectID || !canWriteChannels.value) {
    projectPhone.value = null;
    projectPhoneFor = "";
  }
  if (!projectID || !canWriteChannels.value) return;
  try {
    const res = await api.GET("/api/v1/projects/{projectID}/telephony", { params: { path: { projectID } } });
    // An unread answer leaves /me deciding, as a rejected one does (rule 3: judged).
    const eff = unread(res) ? undefined : res.data?.effective;
    if (seq !== projectPhoneSeq || projectID !== ws.projectId) return;
    projectPhone.value = eff && typeof eff.enabled === "boolean" && typeof eff.can_call === "boolean" ? { enabled: eff.enabled, can_call: eff.can_call } : null;
    projectPhoneFor = projectPhone.value ? projectID : "";
  } catch {
    if (seq === projectPhoneSeq && projectID === ws.projectId) {
      projectPhone.value = null;
      projectPhoneFor = "";
    }
  }
}
// FR-041a mock 3f: with phone alerts off (FR-041c: for this project), the two phone types stay
// listed, disabled, with the reason in their label; a project that cannot call offers no Voice call.
const channelTypes = computed<{ key: ChannelType; label: string; disabled: boolean }[]>(() => [
  ...textChannelTypes.map((t) => ({ ...t, disabled: false })),
  ...(["sms", "voice"] as const).map((key) => {
    if (!phoneTypesOn.value) return { key, label: `${CHANNEL_TYPE_LABEL[key]} — phone alerts are off`, disabled: true };
    if (key === "voice" && projectPhone.value && !projectPhone.value.can_call) {
      return { key, label: `${CHANNEL_TYPE_LABEL[key]} — the provider in use cannot place calls`, disabled: true };
    }
    return { key, label: CHANNEL_TYPE_LABEL[key], disabled: false };
  }),
]);
// Config fields per channel type (mirrors internal/domain/notification.go Validate).
const channelFields: Record<TextChannelType, { key: string; label: string; placeholder?: string; optional?: boolean }[]> = {
  webhook: [{ key: "url", label: "URL", placeholder: "https://hooks.example/incoming" }],
  slack: [{ key: "url", label: "Slack webhook URL", placeholder: "https://hooks.slack.com/services/…" }],
  telegram: [
    { key: "bot_token", label: "Bot token" },
    { key: "chat_id", label: "Chat ID" },
  ],
  email: [
    { key: "to", label: "To (comma-separated)", placeholder: "oncall@x, team@x" },
    { key: "from", label: "From", placeholder: "cerbix@x" },
    { key: "smtp_host", label: "SMTP host" },
    { key: "smtp_port", label: "SMTP port", placeholder: "587", optional: true },
    { key: "smtp_username", label: "SMTP username", optional: true },
    { key: "smtp_password", label: "SMTP password", optional: true },
  ],
};
// Secret config values are blanked by the API (internal/domain/notification.go
// SecretChannelConfigKeys), so the edit form is never given them and must not send
// them back: a blank secret means "keep the stored one" on the server.
const SECRET_CHANNEL_KEYS = new Set(["url", "bot_token", "smtp_password"]);
const showChannelAdd = ref(false);
// null while creating; the channel's id while editing one. The same form serves both.
const channelEditId = ref<string | null>(null);
const isChannelEdit = computed(() => channelEditId.value !== null);
const channelForm = reactive<{ type: ChannelType; name: string; config: Record<string, string> }>({
  type: "webhook",
  name: "",
  config: {},
});
const channelBusy = ref(false);
// iter-0229 (D-0294): a request of PhoneChannelForm is in flight (its `busy` event). The form's Type,
// Name, Add channel, every row's Edit and Verify each re-open, reset or unmount the form the answer in
// flight belongs to, so they are disabled while either form saves.
const phoneFormBusy = ref(false);
const channelFormBusy = computed(() => channelBusy.value || phoneFormBusy.value);
const channelFormError = ref("");
// A refusal is about the type it was sent as: picking another type drops it, so it is never shown
// above the fields of a type it was not about (iter-0229). An edit cannot change the type.
watch(
  () => channelForm.type,
  () => {
    channelFormError.value = "";
  },
);
// FR-044 D1/D3: a channel's door trims the name first, for the text types and for sms / voice alike,
// so it is counted trimmed. `channelLoadedName` is the stored name an edit opened on (null on create):
// an over-long name left equal to it is kept, with the hint under the Name input; any other over-long
// one is refused — by the text form below, or by PhoneChannelForm, which holds a phone channel's submit.
const channelLoadedName = ref<string | null>(null);
const channelNameBound = computed(() => checkBound("name", NAME_MAX, channelForm.name.trim(), channelLoadedName.value));
// FR-047 §4.2: the non-secret config values an edit opened on, as stored (null on create). A field
// whose text is still exactly its loaded value is sent as loaded — not trimmed — and not judged, so an
// old value with a space at its end is not sent changed; any other text is sent trimmed, as typed.
const channelLoadedConfig = ref<Record<string, string> | null>(null);
function channelSentValue(key: string): string {
  const text = channelForm.config[key] ?? "";
  const loaded = channelLoadedConfig.value?.[key];
  return loaded != null && text === loaded ? loaded : text.trim();
}
// FR-047 D1/D2: each config field judged on the value the form sends; the refusals show beside the
// name's, and Create/Save stays disabled while one is blocked. An untouched loaded value that breaks
// its rule is sent, with the hint under it.
const channelFieldBounds = computed<Record<string, BoundCheck>>(() => {
  const t = channelForm.type;
  if (isPhoneChannel(t)) return {};
  const out: Record<string, BoundCheck> = {};
  for (const f of channelFields[t]) {
    out[f.key] = checkChannelField(t, f.key, channelSentValue(f.key), channelLoadedConfig.value?.[f.key]);
  }
  return out;
});
const channelFieldsBlocked = computed(() => Object.values(channelFieldBounds.value).some((b) => b.state === "blocked"));
// The config fields of the picked type; none for a phone type, whose fields are typed.
const channelTypeFields = computed(() => {
  const t = channelForm.type;
  return isPhoneChannel(t) ? [] : channelFields[t];
});
// FR-041a: the phone channel being edited (3d), and whether a new number channel's verification
// steps (3b-2 / 3b-3) now fill the form in place of Type and Name.
const phoneEditChannel = ref<Channel | null>(null);
const phoneVerifying = ref(false);
// The row's Verify (mock 3e): PhoneChannelForm opens on the 3b-2 steps of that existing channel.
const phoneVerifyStart = ref(false);
// The form above the channel list, which the row's Verify brings into view.
const channelFormEl = ref<HTMLElement | null>(null);
const phoneChannelType = computed(() => {
  const t = channelForm.type;
  return isPhoneChannel(t) ? t : null;
});

// Leaves `type` alone: the create form has always kept the last type picked, and an
// edit sets it explicitly. Only the per-channel state is cleared.
function resetChannelForm() {
  channelEditId.value = null;
  channelLoadedName.value = null;
  channelLoadedConfig.value = null;
  channelForm.name = "";
  channelForm.config = {};
  channelFormError.value = "";
  phoneEditChannel.value = null;
  phoneVerifying.value = false;
  phoneVerifyStart.value = false;
}

function toggleChannelAdd() {
  if (channelFormBusy.value) return;
  if (showChannelAdd.value) {
    showChannelAdd.value = false;
    resetChannelForm();
    return;
  }
  resetChannelForm();
  // A kept phone type that phone alerts no longer allow would open on a disabled option (3f).
  if (isPhoneChannel(channelForm.type) && channelTypes.value.find((t) => t.key === channelForm.type)?.disabled) channelForm.type = "webhook";
  showChannelAdd.value = true;
}

/** Opens the form on an existing channel: name and non-secret config prefilled,
 * secrets left blank because the server never sent them. A phone channel (FR-041a §4.3) has no
 * config: it opens PhoneChannelForm on the channel instead (mock 3d). */
function startEditChannel(c: Channel) {
  const t = c.type;
  if (!c.id || !t || channelFormBusy.value) return;
  resetChannelForm();
  channelEditId.value = c.id;
  channelForm.type = t;
  channelForm.name = c.name ?? "";
  channelLoadedName.value = c.name ?? "";
  if (isPhoneChannel(t)) {
    phoneEditChannel.value = c;
  } else {
    const cfg: Record<string, string> = {};
    const loaded: Record<string, string> = {};
    for (const f of channelFields[t]) {
      cfg[f.key] = SECRET_CHANNEL_KEYS.has(f.key) ? "" : ((c.config?.[f.key] as string) ?? "");
      if (!SECRET_CHANNEL_KEYS.has(f.key)) loaded[f.key] = cfg[f.key];
    }
    channelForm.config = cfg;
    channelLoadedConfig.value = loaded;
  }
  showChannelAdd.value = true;
}

/** The row's Verify (3e): the verification steps of an existing number channel (3b-2), in the form
 * above the table, without Type and Name — as after creating one. */
function startVerifyChannel(c: Channel) {
  if (!c.id || !isPhoneChannel(c.type) || channelFormBusy.value) return;
  resetChannelForm();
  channelEditId.value = c.id;
  channelForm.type = c.type;
  channelForm.name = c.name ?? "";
  channelLoadedName.value = c.name ?? "";
  phoneEditChannel.value = c;
  phoneVerifying.value = true;
  phoneVerifyStart.value = true;
  showChannelAdd.value = true;
  void revealChannelForm();
}

/** Every Verify ends here, also when the same channel's steps are already open and nothing else on
 * the screen would change (the owner's manual check, 2026-11-18): the form is scrolled into view and
 * its first action takes the focus. */
async function revealChannelForm() {
  await nextTick();
  const el = channelFormEl.value;
  if (!el) return;
  el.scrollIntoView?.({ block: "start" });
  el.querySelector<HTMLElement>("button:not(:disabled)")?.focus({ preventScroll: true });
}

// ── FR-041a: PhoneChannelForm's answers ──
function onPhoneCreated(ch: Channel) {
  channels.value.push(ch);
  // A number channel stays open on its verification steps (3b-2), which replace Type and Name; a
  // person channel's form closes (PhoneChannelForm emits `cancel` right after).
  if (ch.recipient === "number") phoneVerifying.value = true;
}

/** D28 on a row: whether this writer may edit, switch or delete the channel. Every text channel; a
 * phone channel only for a project admin, or for the editor it phones (`canHoldPhoneChannel`) —
 * the server refuses the rest with 403. */
function canHoldChannel(c: Channel): boolean {
  if (!canWriteChannels.value) return false;
  return !isPhoneChannel(c.type) || canHoldPhoneChannel(c, { projectAdmin: canManageProject.value, selfUserId: session.user?.id });
}
/** Verify is offered on a number channel whose number is not confirmed, to whoever may send it a
 * code: `POST …/verify/send` is project:manage (D28). */
function canVerify(c: Channel): boolean {
  return canWriteChannels.value && canManageProject.value && isPhoneChannel(c.type) && c.recipient === "number" && c.number_verified === false;
}
/** The tooltip of a phone row's locked switch (`disabled_reason`), or "" when it is not locked. */
function lockTitle(c: Channel): string {
  const chip = routeChip(c, { selfUserId: session.user?.id });
  return chip.kind === "disabled" ? chip.unlock : "";
}
const recipientLabel = (c: Channel) => channelRecipientLabel(c, { selfUserId: session.user?.id });
// FR-041c (mock c 3m): where a phone row's unrung alerts go, looked up in this list by id.
const rowFallbackLine = (c: Channel) => fallbackLine(c, channels.value);
const rowFallbackName = (c: Channel) => fallbackChannel(c, channels.value)?.name ?? null;
const rowFallbackWarning = (c: Channel) => fallbackWarning(c, channels.value);
// 3m‴: a channel some phone channels name as their fallback is not deleted — the refusal under its
// row, built from the answer's `phone_channels`.
const fallbackInUse = ref<Record<string, { lead: string; rest: string; channels: { id: string; name: string }[] }>>({});

// A refused switch or delete on a phone row reads the server's sentence under that row (§14 point 9);
// the list stays.
const rowErrors = ref<Record<string, string>>({});
// iter-0229 round 2 (D-0294) H: the rows whose own delete or switch is in flight — that row's Delete and
// switch are disabled until its answer, so a second click never sends the same change twice.
const rowBusy = ref<Record<string, boolean>>({});
function setRowBusy(id: string, busy: boolean) {
  const { [id]: _was, ...others } = rowBusy.value;
  void _was;
  rowBusy.value = busy ? { ...others, [id]: true } : others;
}
// The channel whose deliveries are open under the table (mock 3g, decision 15).
const deliveriesFor = ref<{ id: string; name: string } | null>(null);
function openDeliveries(c: Channel) {
  if (c.id) deliveriesFor.value = { id: c.id, name: c.name ?? "" };
}

function onPhoneSaved(ch: Channel) {
  channels.value = channels.value.map((x) => (x.id === ch.id ? ch : x));
  // The row changed under its sentence: a refusal it reported no longer describes it (review M-6).
  if (ch.id && rowErrors.value[ch.id]) {
    const { [ch.id]: _stale, ...rest } = rowErrors.value;
    void _stale;
    rowErrors.value = rest;
  }
}

function cancelChannelForm() {
  showChannelAdd.value = false;
  resetChannelForm();
}

let channelsSeq = 0;
/** Reads the project's channels. `keepRowErrors` is a RE-READ of the list on screen, after a row's answer
 * or a phone form's `stale`: it keeps the rows' sentences, and — iter-0230 (D-0295) E — a failed re-read
 * keeps the list shown, as iter-0229 H made a rejected one do: the row or the form already says what
 * happened, and the list's error line would hide the whole section. A failed first read of the tab is
 * said in that line, and never drawn as "No channels yet.". */
async function loadChannels(opts: { keepRowErrors?: boolean } = {}) {
  const seq = ++channelsSeq;
  const scope = projectScope();
  channelsError.value = "";
  if (!opts.keepRowErrors) {
    rowErrors.value = {};
    fallbackInUse.value = {};
  }
  void loadProjectPhone();
  if (!scope.pid) {
    channels.value = [];
    // Round 2 (item 11): with the workspace unread there is no project to choose — the list could not be read.
    channelsError.value = workspaceFailed.value ? "Could not load the notification channels." : "Select a project to manage its notification channels.";
    return;
  }
  let res;
  try {
    res = await api.GET("/api/v1/projects/{projectID}/notification-channels", {
      params: { path: { projectID: scope.pid } },
    });
  } catch {
    // iter-0230 E: a rejected read is said in the tab's error line, under the same rules as a refusal.
    if (seq !== channelsSeq || !isCurrentProject(scope) || opts.keepRowErrors) return;
    channelsError.value = "Could not load the notification channels.";
    channels.value = [];
    return;
  }
  // Another project's list (or its refusal) is never drawn here; nor an older read of this one.
  if (seq !== channelsSeq || !isCurrentProject(scope)) return;
  // Round 2 (P2-3): a 2xx answer without a body is no list — never drawn as "No channels yet.".
  if (refused(res) || res.data === undefined) {
    if (opts.keepRowErrors) return;
    channelsError.value = forbiddenRead(res) ? "You need editor rights on this project to view channels." : "Could not load the notification channels.";
    channels.value = [];
    return;
  }
  // A JSON `null` is the API's empty list (a nil slice); only a body-less answer is no list.
  channels.value = res.data ?? [];
}

async function addChannel() {
  const t = channelForm.type;
  if (!ws.projectId || channelBusy.value || isPhoneChannel(t) || channelNameBound.value.state === "blocked" || channelFieldsBlocked.value) return;
  channelBusy.value = true;
  channelFormError.value = "";
  const config: Record<string, string> = {};
  for (const f of channelFields[t]) {
    const v = channelSentValue(f.key);
    if (v) config[f.key] = v;
  }
  const body: components["schemas"]["CreateNotificationChannel"] = {
    type: t,
    name: channelForm.name.trim(),
    config,
    enabled: true,
  };
  const scope = projectScope();
  try {
    const res = await api.POST("/api/v1/projects/{projectID}/notification-channels", {
      params: { path: { projectID: scope.pid } },
      body,
    });
    if (!isCurrentProject(scope)) return;
    if (refused(res) || !res.data) {
      // Type is disabled while the create is in flight; should it change anyway, the refusal is not
      // shown above the other type's fields.
      if (channelForm.type === t) channelFormError.value = (res.error as { error?: string })?.error || "Could not create the channel.";
      return;
    }
    channels.value.push(res.data);
    showChannelAdd.value = false;
    resetChannelForm();
  } catch {
    // iter-0229 round 2 (D-0294) H: a rejected request (fetch threw) is said in the same line, under the
    // same rules as a refusal — only while the type is the one sent, and never on the project switched to.
    if (isCurrentProject(scope) && channelForm.type === t) channelFormError.value = "Could not create the channel.";
  } finally {
    if (isCurrentProject(scope)) channelBusy.value = false;
  }
}

/** Saves an edit. A secret left blank is OMITTED from the body — the server keeps the
 * stored value — while every non-secret field travels as typed, so an optional one can
 * be cleared; one left exactly as loaded travels as loaded, untrimmed (FR-047 §4.2). The
 * type is not sent: it is not editable. */
async function editChannel() {
  const id = channelEditId.value;
  const t = channelForm.type;
  if (!id || channelBusy.value || isPhoneChannel(t) || channelNameBound.value.state === "blocked" || channelFieldsBlocked.value) return;
  channelBusy.value = true;
  channelFormError.value = "";
  const config: Record<string, string> = {};
  for (const f of channelFields[t]) {
    const v = channelSentValue(f.key);
    if (SECRET_CHANNEL_KEYS.has(f.key) && !v) continue;
    config[f.key] = v;
  }
  const scope = projectScope();
  try {
    const res = await api.PATCH("/api/v1/notification-channels/{channelID}", {
      params: { path: { channelID: id } },
      body: { name: channelForm.name.trim(), config },
    });
    if (!isCurrentProject(scope)) return;
    if (refused(res) || !res.data) {
      channelFormError.value = (res.error as { error?: string })?.error || "Could not save the channel.";
      return;
    }
    const updated = res.data;
    channels.value = channels.value.map((c) => (c.id === id ? updated : c));
    showChannelAdd.value = false;
    resetChannelForm();
  } catch {
    if (isCurrentProject(scope)) channelFormError.value = "Could not save the channel.";
  } finally {
    if (isCurrentProject(scope)) channelBusy.value = false;
  }
}

function submitChannelForm() {
  return isChannelEdit.value ? editChannel() : addChannel();
}

async function deleteChannel(c: Channel) {
  if (!c.id || channelFormBusy.value || rowBusy.value[c.id]) return;
  if (!confirm(`Delete channel "${c.name}"? Monitors linked to it stop notifying here.`)) return;
  const id = c.id;
  const { [id]: _was, ...others } = fallbackInUse.value;
  void _was;
  fallbackInUse.value = others;
  const { [id]: _err, ...rest } = rowErrors.value;
  void _err;
  rowErrors.value = rest;
  const scope = projectScope();
  setRowBusy(id, true);
  try {
    const res = await api.DELETE("/api/v1/notification-channels/{channelID}", {
      params: { path: { channelID: id } },
    });
    // A delete sent on the previous project: its answer and its refusal stay with that project.
    if (!isCurrentProject(scope)) return;
    // iter-0232 round 3, item 8: an empty 502 or 503 is a refusal too — the channel stays listed.
    if (!refused(res)) {
      channels.value = channels.value.filter((x) => x.id !== id);
      if (deliveriesFor.value?.id === id) deliveriesFor.value = null;
      return;
    }
    // FR-041c 3m‴: 409 `fallback_in_use` — a refusal, not a warning to confirm; nothing changed.
    const backs = fallbackInUseChannels(res.error);
    if (backs) {
      const words = fallbackInUseSentence(c.name ?? "", backs, phoneErrorMessage(res.error, "Could not delete the channel."));
      fallbackInUse.value = { ...fallbackInUse.value, [id]: { ...words, channels: backs } };
      return;
    }
    rowErrors.value = { ...rowErrors.value, [id]: phoneErrorMessage(res.error, "Could not delete the channel.") };
  } catch {
    // iter-0229 round 2 H: a rejected delete is said under its row, as a refused one is.
    if (isCurrentProject(scope)) rowErrors.value = { ...rowErrors.value, [id]: "Could not delete the channel." };
  } finally {
    if (isCurrentProject(scope)) setRowBusy(id, false);
  }
}

// iter-0220: API tokens and webhooks belong to ONE organization. A request captures the organization
// and this epoch when it is sent; an organization switch moves the epoch on and drops the previous
// organization's lists, notes and forms at once (`orgChanged`), so an answer, an error or a `finally`
// of a request of the previous organization changes nothing on the current one (the project scope
// above is the model).
let orgEpoch = 0;
interface OrgScope {
  org: string;
  /** The organization's name when the request was sent: a late creation names where it happened. */
  orgName: string;
  epoch: number;
}
const orgScope = (): OrgScope => ({ org: ws.orgId, orgName: ws.orgName, epoch: orgEpoch });
const isCurrentOrg = (s: OrgScope) => s.epoch === orgEpoch && s.org === ws.orgId;

// ── API tokens (org-scoped) ───────────────────────────────────────────────
const tokens = ref<ApiToken[]>([]);
// The tab's error line. iter-0230 round 2 (item 10): it also says a failed revoke — under which the list
// stays shown; only a list that could not be read (`tokensListFailed`) is hidden by it.
const tokensError = ref("");
const tokensListFailed = ref(false);
const showTokenAdd = ref(false);
// FR-025 D12 (D-0210 item 6): `actions` is the optional ALLOW-LIST — empty means the role decides,
// as every token has always meant; a non-empty list is intersected with the role inside authz.Can and
// is immutable after create (a different list is a new token). Only the picked role's grants are
// offered (lib/tokenActions.ts mirrors internal/authz/authz.go); the server validates again
// (`action_unknown`, `action_not_granted`) and its sentence is shown verbatim.
const tokenForm = reactive<{ name: string; role: Role; project_id: string; actions: TokenAction[] }>({ name: "", role: "viewer", project_id: "", actions: [] });
const tokenBusy = ref(false);
const tokenFormError = ref("");
// FR-046 D1: the token's name as sent (trimmed), in code points. A token is never renamed.
const tokenNameBound = computed(() => checkBound("name", TOKEN_NAME_MAX, tokenForm.name.trim()));
const tokenActionsFor = computed(() => actionsFor(tokenForm.role));
const tokenOmitsRead = computed(() => omitsRead(tokenForm.actions));
function toggleTokenAction(a: TokenAction) {
  tokenForm.actions = tokenForm.actions.includes(a)
    ? tokenForm.actions.filter((x) => x !== a)
    : pruneActions([...tokenForm.actions, a], tokenForm.role);
}
// The list can only NARROW the role: a role change drops every chip the new role does not grant.
watch(
  () => tokenForm.role,
  (role) => {
    tokenForm.actions = pruneActions(tokenForm.actions, role);
  },
);
const revealedSecret = ref<{ kind: string; value: string } | null>(null);
// A token or webhook of a previous organization whose creation answered after the switch: it exists
// there, but its one-time secret is never shown on the current organization's page. Instead a note
// names the organization it was created in and asks for it to be replaced. The note is about that
// organization, not this one's data, so a later switch keeps it; Dismiss removes it.
const staleCreationNotice = ref("");
function staleCreation(what: string, secret: string, replace: string, scope: OrgScope) {
  const where = scope.orgName || "the previous organization";
  staleCreationNotice.value = `${what} was created in ${where} after you switched organizations. Its ${secret} cannot be shown again: ${replace} in ${where}.`;
}

// iter-0230 E: only the newest read of the list is applied — an older one failing after it is dropped.
let tokensSeq = 0;
async function loadTokens() {
  const scope = orgScope();
  const seq = ++tokensSeq;
  const current = () => seq === tokensSeq && isCurrentOrg(scope);
  const failed = (sentence = "Could not load the API tokens.") => {
    tokensError.value = sentence;
    tokensListFailed.value = true;
    tokens.value = [];
  };
  tokensError.value = "";
  tokensListFailed.value = false;
  if (!scope.org) {
    // Round 2 (item 11): with the workspace unread there is no organization — the list could not be read.
    if (workspaceFailed.value) failed();
    return;
  }
  let res;
  try {
    res = await api.GET("/api/v1/organizations/{orgID}/tokens", {
      params: { path: { orgID: scope.org } },
    });
  } catch {
    if (current()) failed();
    return;
  }
  if (!current()) return;
  // Round 2 (P2-3): a 2xx answer without a body is no list — never drawn as "No tokens yet.".
  if (refused(res) || res.data === undefined) {
    failed(forbiddenRead(res) ? "You need org-admin rights to manage API tokens." : undefined);
    return;
  }
  // A JSON `null` is the API's empty list (a nil slice); only a body-less answer is no list.
  tokens.value = res.data ?? [];
}

async function addToken() {
  if (!ws.orgId || !tokenForm.name.trim() || tokenNameBound.value.state === "blocked" || tokenBusy.value) return;
  const scope = orgScope();
  tokenBusy.value = true;
  tokenFormError.value = "";
  const body: components["schemas"]["CreateApiToken"] = { name: tokenForm.name.trim(), role: tokenForm.role };
  if (tokenForm.project_id) body.project_id = tokenForm.project_id;
  // `actions` travels ONLY when at least one chip is on; omitted otherwise, so the token means what
  // every token meant before D12 — the role decides (never an empty list, which would allow nothing).
  if (tokenForm.actions.length) body.actions = [...tokenForm.actions];
  try {
    const res = await api.POST("/api/v1/organizations/{orgID}/tokens", {
      params: { path: { orgID: scope.org } },
      body,
    });
    if (!isCurrentOrg(scope)) {
      if (!refused(res) && res.data?.token) staleCreation(`API token "${body.name}"`, "secret", "revoke it and issue a new one", scope);
      return;
    }
    if (refused(res) || !res.data) {
      tokenFormError.value = saveRefusal(res, "Could not create the token.");
      return;
    }
    if (res.data.api_token) tokens.value.unshift(res.data.api_token);
    if (res.data.token) revealedSecret.value = { kind: "API token", value: res.data.token };
    tokenForm.name = "";
    tokenForm.project_id = "";
    tokenForm.role = "viewer";
    tokenForm.actions = [];
    showTokenAdd.value = false;
  } catch {
    // iter-0232 item 8: a rejected request is said in the form, as a refusal is.
    if (isCurrentOrg(scope)) tokenFormError.value = "Could not create the token.";
  } finally {
    if (isCurrentOrg(scope)) tokenBusy.value = false;
  }
}

// iter-0230 round 2 (item 10): a revoke that was rejected, or refused — an empty-bodied refusal included —
// is said in the tab's error line and removes nothing.
async function deleteToken(t: ApiToken) {
  if (!t.id || !confirm(`Revoke token "${t.name}"? Callers using it lose access immediately.`)) return;
  const scope = orgScope();
  const id = t.id;
  tokensError.value = "";
  try {
    const res = await api.DELETE("/api/v1/tokens/{tokenID}", { params: { path: { tokenID: id } } });
    if (!isCurrentOrg(scope)) return;
    if (refused(res)) {
      tokensError.value = (res.error as { error?: string } | undefined)?.error || "Could not revoke the token.";
      return;
    }
    tokens.value = tokens.value.filter((x) => x.id !== id);
  } catch {
    if (isCurrentOrg(scope)) tokensError.value = "Could not revoke the token.";
  }
}

// ── Webhooks (org-scoped) ─────────────────────────────────────────────────
const webhooks = ref<Webhook[]>([]);
// The tab's error line. iter-0230 round 2 (items 9, 10): it also says a failed toggle or delete — under
// which the list stays shown; only a list that could not be read (`webhooksListFailed`) is hidden by it.
const webhooksError = ref("");
const webhooksListFailed = ref(false);
const showWebhookAdd = ref(false);
const webhookForm = reactive<{ url: string; project_id: string }>({ url: "", project_id: "" });
const webhookBusy = ref(false);
const webhookFormError = ref("");
// FR-046 D1: the webhook's URL as sent (trimmed), in code points; the server checks its format after.
const webhookURLBound = computed(() => checkBound("url", URL_MAX, webhookForm.url.trim()));

let webhooksSeq = 0;
/** Reads the organization's webhooks. `reread` is a RE-READ of the list on screen after a toggle's
 * failure (iter-0230 round 2, item 9): it keeps the error line, which says what the toggle met, and a
 * failed re-read keeps the list shown — as the channels' re-read does. */
async function loadWebhooks(opts: { reread?: boolean } = {}) {
  const scope = orgScope();
  const seq = ++webhooksSeq;
  const current = () => seq === webhooksSeq && isCurrentOrg(scope);
  const failed = (sentence = "Could not load the webhooks.") => {
    if (opts.reread) return;
    webhooksError.value = sentence;
    webhooksListFailed.value = true;
    webhooks.value = [];
  };
  if (!opts.reread) {
    webhooksError.value = "";
    webhooksListFailed.value = false;
  }
  if (!scope.org) {
    // Round 2 (item 11): with the workspace unread there is no organization — the list could not be read.
    if (workspaceFailed.value) failed();
    return;
  }
  let res;
  try {
    res = await api.GET("/api/v1/organizations/{orgID}/webhooks", {
      params: { path: { orgID: scope.org } },
    });
  } catch {
    if (current()) failed();
    return;
  }
  if (!current()) return;
  // Round 2 (P2-3): a 2xx answer without a body is no list — never drawn as "No webhooks yet.".
  if (refused(res) || res.data === undefined) {
    failed(forbiddenRead(res) ? "You need org-admin rights to manage webhooks." : undefined);
    return;
  }
  // A JSON `null` is the API's empty list (a nil slice); only a body-less answer is no list.
  webhooks.value = res.data ?? [];
}

async function addWebhook() {
  if (!ws.orgId || !webhookForm.url.trim() || webhookURLBound.value.state === "blocked" || webhookBusy.value) return;
  const scope = orgScope();
  webhookBusy.value = true;
  webhookFormError.value = "";
  const body: components["schemas"]["CreateWebhook"] = { url: webhookForm.url.trim(), enabled: true };
  if (webhookForm.project_id) body.project_id = webhookForm.project_id;
  try {
    const res = await api.POST("/api/v1/organizations/{orgID}/webhooks", {
      params: { path: { orgID: scope.org } },
      body,
    });
    if (!isCurrentOrg(scope)) {
      if (!refused(res) && res.data?.secret) staleCreation("A webhook", "signing secret", "delete it and create a new one", scope);
      return;
    }
    if (refused(res) || !res.data) {
      webhookFormError.value = saveRefusal(res, "Could not create the webhook.");
      return;
    }
    webhooks.value.unshift(res.data);
    if (res.data.secret) revealedSecret.value = { kind: "Webhook signing secret", value: res.data.secret };
    webhookForm.url = "";
    webhookForm.project_id = "";
    showWebhookAdd.value = false;
  } catch {
    // iter-0232 item 8: a rejected request is said in the form, as a refusal is.
    if (isCurrentOrg(scope)) webhookFormError.value = "Could not create the webhook.";
  } finally {
    if (isCurrentOrg(scope)) webhookBusy.value = false;
  }
}

// Toggles pause delivery without losing the secret/config; on failure the
// switch snaps back via a reload. iter-0230 round 2 (item 9): the failure — a rejection, or a refusal
// with or without a body — is said in the tab's error line, and the re-read that follows keeps it.
async function toggleWebhook(h: Webhook) {
  const scope = orgScope();
  webhooksError.value = "";
  let sentence = "";
  try {
    const res = await api.PATCH("/api/v1/webhooks/{webhookID}", {
      params: { path: { webhookID: h.id! } },
      body: { enabled: !h.enabled },
    });
    if (!isCurrentOrg(scope)) return;
    if (refused(res) || !res.data) {
      sentence = (res.error as { error?: string } | undefined)?.error || "Could not update the webhook.";
    } else {
      h.enabled = res.data.enabled;
      return;
    }
  } catch {
    if (!isCurrentOrg(scope)) return;
    sentence = "Could not update the webhook.";
  }
  webhooksError.value = sentence;
  await loadWebhooks({ reread: true });
}

// iter-0229 round 2 (D-0294) H: a text row's switch says a refusal and a rejection under its row, as a
// phone row's switch and every delete do. Its refusal used to go to the list's error, which the re-read
// that followed cleared at once, so it was never seen. The re-read after an answer is best-effort: the
// row already says what happened, and a failed re-read keeps the list shown.
async function toggleChannel(c: Channel) {
  const id = c.id;
  if (!id || channelFormBusy.value || rowBusy.value[id]) return;
  if (isPhoneChannel(c.type)) return togglePhoneChannel(c);
  const { [id]: _cleared, ...rest } = rowErrors.value;
  void _cleared;
  rowErrors.value = rest;
  const scope = projectScope();
  setRowBusy(id, true);
  try {
    const res = await api.PATCH("/api/v1/notification-channels/{channelID}", {
      params: { path: { channelID: id } },
      body: { enabled: !c.enabled },
    });
    if (!isCurrentProject(scope)) return;
    if (refused(res) || !res.data) {
      rowErrors.value = { ...rowErrors.value, [id]: phoneErrorMessage(res.error, "Could not update the channel.") };
      await loadChannels({ keepRowErrors: true }).catch(() => {});
      return;
    }
    c.enabled = res.data.enabled;
    // FR-041c (3k″, 3m): switching a fallback changes its phone channels' `fallback_live` and route
    // state, which only the server computes — re-read the list.
    if (channels.value.some((x) => isPhoneChannel(x.type) && x.fallback_channel_id === id)) await loadChannels({ keepRowErrors: true }).catch(() => {});
  } catch {
    if (isCurrentProject(scope)) rowErrors.value = { ...rowErrors.value, [id]: "Could not update the channel." };
  } finally {
    if (isCurrentProject(scope)) setRowBusy(id, false);
  }
}

/** A phone row's switch (FR-041a): the answer carries the route state, so it replaces the row. A
 * refusal (`telephony_disabled`, `number_unverified`, `voice_unsupported_by_provider`) reads the
 * server's sentence under the row; `telephony_disabled` also re-reads /me and the list, whose
 * route states it changed. */
async function togglePhoneChannel(c: Channel) {
  const id = c.id;
  if (!id) return;
  const { [id]: _cleared, ...rest } = rowErrors.value;
  void _cleared;
  rowErrors.value = rest;
  const scope = projectScope();
  setRowBusy(id, true);
  try {
    const res = await api.PATCH("/api/v1/notification-channels/{channelID}", {
      params: { path: { channelID: id } },
      body: { enabled: !c.enabled },
    });
    if (!isCurrentProject(scope)) return;
    if (refused(res) || !res.data) {
      rowErrors.value = { ...rowErrors.value, [id]: phoneErrorMessage(res.error, "Could not update the channel.") };
      if (phoneErrorReason(res.error) === "telephony_disabled") {
        void session.fetchMe();
        // Best-effort (iter-0229 round 2 H): a failed re-read no longer replaces the server's sentence.
        await loadChannels({ keepRowErrors: true }).catch(() => {});
      }
      return;
    }
    const updated = res.data;
    channels.value = channels.value.map((x) => (x.id === id ? updated : x));
  } catch {
    if (isCurrentProject(scope)) rowErrors.value = { ...rowErrors.value, [id]: "Could not update the channel." };
  } finally {
    if (isCurrentProject(scope)) setRowBusy(id, false);
  }
}

// iter-0230 round 2 (item 10): a delete that was rejected, or refused — an empty-bodied refusal
// included — is said in the tab's error line and removes nothing.
async function deleteWebhook(h: Webhook) {
  if (!h.id || !confirm(`Delete webhook to ${h.url}?`)) return;
  const scope = orgScope();
  const id = h.id;
  webhooksError.value = "";
  try {
    const res = await api.DELETE("/api/v1/webhooks/{webhookID}", { params: { path: { webhookID: id } } });
    if (!isCurrentOrg(scope)) return;
    if (refused(res)) {
      webhooksError.value = (res.error as { error?: string } | undefined)?.error || "Could not delete the webhook.";
      return;
    }
    webhooks.value = webhooks.value.filter((x) => x.id !== id);
  } catch {
    if (isCurrentOrg(scope)) webhooksError.value = "Could not delete the webhook.";
  }
}

// ── Two-factor auth (account-scoped, local users only) ────────────────────
type TOTPStep = "idle" | "enrolling" | "confirming";
const totpStep = ref<TOTPStep>("idle");
const totpSecret = ref("");
const totpUri = ref("");
const totpCode = ref("");
const totpBusy = ref(false);
const totpError = ref("");
const recoveryCodes = ref<string[]>([]);
const disablePassword = ref("");
const showDisable = ref(false);
const isLocalAccount = computed(() => !session.user?.oidc_sub);

// ── Change password (local accounts) ──────────────────────────────────────
const pw = reactive({ current: "", next: "", confirm: "" });
const pwBusy = ref(false);
const pwError = ref("");
const pwDone = ref(false);
async function changePassword() {
  pwError.value = "";
  pwDone.value = false;
  if (pw.next.length < 8) {
    pwError.value = "New password must be at least 8 characters.";
    return;
  }
  if (pw.next !== pw.confirm) {
    pwError.value = "New password and confirmation don't match.";
    return;
  }
  pwBusy.value = true;
  try {
    const res = await api.POST("/api/v1/me/password", {
      body: { current_password: pw.current, new_password: pw.next },
    });
    // iter-0232 round 3, item 8: an empty 502 or 503 is a refusal too, never "Password changed.".
    if (refused(res)) {
      pwError.value = saveRefusal(res, "Could not change the password.");
      return;
    }
    pw.current = pw.next = pw.confirm = "";
    pwDone.value = true;
  } catch {
    pwError.value = "Could not change the password.";
  } finally {
    pwBusy.value = false;
  }
}

// otpauth:// URI encoded as a QR the authenticator app can scan (rendered via a
// data: image built from a tiny inline generator would be heavy; we show the URI
// and the manual secret, which every TOTP app accepts).
// iter-0230 round 2 (item 10): each two-factor action says a rejected request, and a refusal with or
// without a body, in the two-factor block's error line; a refusal never counts as done.
async function startEnroll() {
  totpBusy.value = true;
  totpError.value = "";
  try {
    const res = await api.POST("/api/v1/me/totp/enroll");
    if (refused(res) || !res.data) {
      totpError.value = (res.error as { error?: string } | undefined)?.error || "Could not start enrollment.";
      return;
    }
    totpSecret.value = res.data.secret ?? "";
    totpUri.value = res.data.uri ?? "";
    totpCode.value = "";
    totpStep.value = "confirming";
  } catch {
    totpError.value = "Could not start enrollment.";
  } finally {
    totpBusy.value = false;
  }
}

async function confirmEnable() {
  if (!totpCode.value.trim() || totpBusy.value) return;
  totpBusy.value = true;
  totpError.value = "";
  try {
    const res = await api.POST("/api/v1/me/totp/enable", { body: { code: totpCode.value.trim() } });
    if (refused(res) || !res.data) {
      // Only a refusal of the request (4xx) can be about the code; a server failure, or a success
      // without a body, is not.
      const status = res.response?.status ?? 0;
      const code = status >= 400 && status < 500;
      totpError.value = (res.error as { error?: string } | undefined)?.error || (code ? "That code didn't match." : "Could not enable two-factor.");
      return;
    }
    recoveryCodes.value = res.data.recovery_codes ?? [];
    session.totpEnabled = true;
    totpStep.value = "idle";
    totpSecret.value = "";
    totpUri.value = "";
    totpCode.value = "";
  } catch {
    totpError.value = "Could not enable two-factor.";
  } finally {
    totpBusy.value = false;
  }
}

function cancelEnroll() {
  totpStep.value = "idle";
  totpSecret.value = "";
  totpUri.value = "";
  totpCode.value = "";
  totpError.value = "";
}

async function disableTotp() {
  if (!disablePassword.value || totpBusy.value) return;
  totpBusy.value = true;
  totpError.value = "";
  try {
    const res = await api.POST("/api/v1/me/totp/disable", { body: { password: disablePassword.value } });
    if (refused(res)) {
      totpError.value = (res.error as { error?: string } | undefined)?.error || "Could not disable two-factor.";
      return;
    }
    session.totpEnabled = false;
    showDisable.value = false;
    disablePassword.value = "";
    recoveryCodes.value = [];
  } catch {
    totpError.value = "Could not disable two-factor.";
  } finally {
    totpBusy.value = false;
  }
}

// ── loading ───────────────────────────────────────────────────────────────
const loading = ref(true);
// iter-0230 round 2 (item 11): the workspace read failed. The workspace switcher says why; the tabs that
// need its organization or project say they could not be loaded instead of drawing an empty list, and
// the others read what they do not need it for.
const workspaceFailed = ref(false);

async function loadActive() {
  revealedSecret.value = null;
  if (tab.value === "channels") await loadChannels();
  else if (tab.value === "authentication") await Promise.all([loadOIDC(), loadAuthPolicy()]);
  else if (tab.value === "branding") await loadBranding();
  else if (tab.value === "alerting") await loadAlerting();
  else if (tab.value === "monitordefaults") await loadMonDefaults();
  else if (tab.value === "email") await loadMail();
  else if (tab.value === "tokens") await loadTokens();
  else if (tab.value === "webhooks") await loadWebhooks();
  // "security" reads from the session store; "members" is a self-loading panel.
}

async function load() {
  const epoch = orgEpoch;
  const pEpoch = projectEpoch;
  loading.value = true;
  try {
    try {
      await ws.init();
      workspaceFailed.value = false;
    } catch {
      workspaceFailed.value = true;
    }
    // The organization changed while the workspace was read: `orgChanged` has started its own load,
    // which reads everything again, so this one reads nothing (and, above all, no longer clears
    // what the current organization's page now holds). A project change alone re-reads its
    // project-scoped tab in the project watcher; the other tabs do not depend on the project.
    if (epoch !== orgEpoch) return;
    if (pEpoch !== projectEpoch && tab.value === "channels") return;
    await loadActive();
  } finally {
    // A previous organization's load never ends the current one's loading.
    if (epoch === orgEpoch) loading.value = false;
  }
}

/** iter-0220: everything this view holds of one organization goes at once, before the new answer. */
function orgChanged() {
  orgEpoch += 1;
  selfNotice.value = "";
  revealedSecret.value = null;
  tokens.value = [];
  tokensError.value = "";
  tokensListFailed.value = false;
  showTokenAdd.value = false;
  Object.assign(tokenForm, { name: "", role: "viewer", project_id: "", actions: [] });
  tokenBusy.value = false;
  tokenFormError.value = "";
  webhooks.value = [];
  webhooksError.value = "";
  webhooksListFailed.value = false;
  showWebhookAdd.value = false;
  Object.assign(webhookForm, { url: "", project_id: "" });
  webhookBusy.value = false;
  webhookFormError.value = "";
  void load();
}

// The page's error line. The lists' own errors, and — iter-0230 E — an instance group's failed read: the
// group's form is not shown then, and these tabs have no other line before it (the SSO block has its
// own, `oidc.error`).
const activeError = computed(() => {
  switch (tab.value) {
    case "channels":
      return channelsError.value;
    case "tokens":
      return tokensError.value;
    case "webhooks":
      return webhooksError.value;
    case "authentication":
      return authPolicy.loadError;
    case "branding":
      return brand.loadError;
    case "alerting":
      return alerting.loadError || alerting.error;
    case "monitordefaults":
      return monDefaults.loadError;
    case "email":
      return mailS.loadError;
    case "security":
      // The enroll block's idle step has no error line of its own (its other two states do), so a
      // failed start is said in the tab's line rather than by a new element.
      return !session.totpEnabled && totpStep.value === "idle" ? totpError.value : "";
    default:
      return "";
  }
});

async function copy(v: string) {
  try {
    await navigator.clipboard.writeText(v);
  } catch {
    /* clipboard blocked; the value is shown for manual copy */
  }
}

// After the signed-in user changed or removed their OWN project membership, the session is
// rebuilt; if they no longer manage the project the tab disappears and Settings moves to the
// first tab still visible, with a notice instead of a "forbidden" panel (mock state 4).
const selfNotice = ref("");
const projectMembersKey = ref(0);
async function onProjectMembersSelfChanged() {
  const projectName = ws.projectName || "this project";
  const orgId = ws.orgId;
  const projectId = ws.projectId;
  const epochs = { org: orgEpoch, project: projectEpoch };
  await session.fetchMe();
  // The user moved to another organization or project while /me was read: the change was about the
  // project they left, so nothing here (notice, tab, workspace re-read) concerns the current one.
  if (epochs.org !== orgEpoch || epochs.project !== projectEpoch || ws.orgId !== orgId || ws.projectId !== projectId) return;
  if (canManageProject.value) {
    projectMembersKey.value++;
    return;
  }
  // If no remaining membership reaches the project, the workspace is re-read: the SPA must not
  // stay on a project the user can no longer see (every project tab would answer 404).
  const stillSeesProject =
    session.isGlobalAdmin ||
    session.memberships.some((m) => m.org_id === orgId && (!m.project_id || m.project_id === projectId));
  if (!stillSeesProject) {
    // iter-0232 round 4, item 13: a failed re-read was an unhandled rejection that left the notice
    // unsaid and the tab in place; the notice now says both, in the store's sentence.
    try {
      await ws.init(true);
      selfNotice.value = `You no longer have access to ${projectName}.`;
    } catch (e) {
      workspaceFailed.value = true;
      selfNotice.value = `You no longer have access to ${projectName}. ${workspaceFailure(e)}`;
    }
  } else {
    selfNotice.value = `You no longer manage the members of ${projectName}. Your other access is unchanged.`;
  }
  tab.value = tabs.value[0]?.key ?? "security";
}
// A panel's link to another settings tab (Telephony → Account → Phone): selected when the user has it.
function openTab(key: string) {
  if (tabs.value.some((t) => t.key === key)) tab.value = key as Tab;
}
// A tab can vanish under the user (project switch, role change): fall back to the first one.
watch(tabs, (list) => {
  if (requestedTab && list.some((t) => t.key === requestedTab)) {
    tab.value = requestedTab as Tab;
    requestedTab = "";
    return;
  }
  if (!list.some((t) => t.key === tab.value)) tab.value = list[0]?.key ?? "security";
});
// A tab the user picks by hand supersedes a deep link still waiting for the workspace.
watch(tab, () => {
  if (tab.value !== requestedTab) requestedTab = "";
});

onMounted(load);
watch(() => ws.orgId, orgChanged);
watch(
  () => ws.projectId,
  () => {
    // Review P2-2: the previous project's channels, notes, flags and open form go at once, before
    // the new project's answer; its requests still in flight are dropped when they answer. A notice
    // about one's own access to the previous project goes with them.
    projectEpoch += 1;
    selfNotice.value = "";
    channelsSeq += 1;
    projectPhoneSeq += 1;
    deliveriesFor.value = null;
    channels.value = [];
    channelsError.value = "";
    rowErrors.value = {};
    rowBusy.value = {};
    fallbackInUse.value = {};
    projectPhone.value = null;
    projectPhoneFor = "";
    channelBusy.value = false;
    phoneFormBusy.value = false;
    cancelChannelForm();
    if (tab.value === "channels") void loadChannels();
  },
);
watch(tab, loadActive);
</script>

<template>
  <AppShell active="settings" :crumbs="[{ label: ws.orgName || 'cerbix' }, { label: ws.projectName || '…', to: { name: 'dashboard' } }, { label: 'Settings' }]">
    <div class="mx-auto max-w-[1180px] px-[22px] pb-16 pt-[26px]">
      <div class="mb-5">
        <h1 class="text-[21px] font-semibold tracking-tight">Settings</h1>
        <p class="mt-[3px] text-[13px] text-ink-3">Project, organization and instance configuration.</p>
      </div>

      <div class="grid grid-cols-[210px_1fr] gap-7 max-[820px]:grid-cols-1 max-[820px]:gap-4">
        <!-- grouped settings nav -->
        <nav class="flex flex-col gap-[18px] self-start max-[820px]:sticky max-[820px]:top-0">
          <div v-for="g in tabGroups" :key="g.scope">
            <div class="mb-[5px] px-[10px] text-[10.5px] font-semibold uppercase tracking-[0.07em] text-ink-3">{{ g.label }}</div>
            <div class="flex flex-col gap-[2px]">
              <button
                v-for="t in g.items"
                :key="t.key"
                type="button"
                class="rounded-[6px] px-[10px] py-[7px] text-left text-[13px] transition-colors"
                :class="tab === t.key ? 'bg-accent-weak font-medium text-accent' : 'text-ink-2 hover:bg-surface-2 hover:text-ink'"
                @click="tab = t.key"
              >{{ t.label }}</button>
            </div>
          </div>
        </nav>

        <!-- content column -->
        <div class="min-w-0">

      <!-- once-shown secret banner -->
      <div v-if="revealedSecret" class="mb-4 rounded border border-accent/40 bg-accent-weak p-4">
        <div class="text-[12px] font-semibold text-accent">{{ revealedSecret.kind }} — shown once, copy it now</div>
        <div class="mt-2 flex items-center gap-2">
          <code class="min-w-0 flex-1 truncate rounded-sm border border-border bg-surface px-3 py-2 font-mono text-[12.5px]">{{ revealedSecret.value }}</code>
          <button type="button" class="h-[34px] rounded-sm border border-border px-3 text-[13px] text-ink-2 hover:border-border-strong" @click="copy(revealedSecret.value)">Copy</button>
          <button type="button" class="h-[34px] rounded-sm border border-border px-3 text-[13px] text-ink-2 hover:border-border-strong" @click="revealedSecret = null">Dismiss</button>
        </div>
      </div>

      <div v-if="staleCreationNotice" class="mb-4 flex items-center gap-[10px] rounded border border-border bg-surface px-4 py-[10px] text-[13px] shadow-card" role="alert" data-testid="stale-creation-notice">
        <span class="h-2 w-2 flex-none rounded-full bg-degraded"></span>
        <span class="min-w-0 flex-1">{{ staleCreationNotice }}</span>
        <button type="button" class="text-[12px] text-ink-3 hover:text-ink" @click="staleCreationNotice = ''">Dismiss</button>
      </div>

      <div v-if="selfNotice" class="mb-4 flex items-center gap-[10px] rounded border border-border bg-surface px-4 py-[10px] text-[13px] shadow-card" data-testid="self-notice">
        <span class="h-2 w-2 flex-none rounded-full bg-up"></span>
        <span class="min-w-0 flex-1">{{ selfNotice }}</span>
        <button type="button" class="text-[12px] text-ink-3 hover:text-ink" @click="selfNotice = ''">Dismiss</button>
      </div>
      <div v-if="activeError" class="mb-5 rounded border border-border bg-surface p-4 text-[13px] text-ink-3 shadow-card">{{ activeError }}</div>

      <!-- ── Channels ── -->
      <template v-if="tab === 'channels' && !activeError">
        <div class="mb-3 flex items-center justify-between">
          <div class="text-[13px] text-ink-3">{{ ws.projectName }} · {{ channels.length }} channel(s)</div>
          <button v-if="canWriteChannels" type="button" :disabled="channelFormBusy" class="h-[32px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50 disabled:hover:bg-accent" @click="toggleChannelAdd">Add channel</button>
        </div>
        <div v-if="showChannelAdd && canWriteChannels" ref="channelFormEl" data-testid="channel-form" class="mb-5 flex flex-col gap-3 rounded border border-border bg-surface p-4 shadow-card">
          <PhoneOnlyRouteWarning
            v-if="phoneEditChannel && !phoneVerifyStart && !phoneEditChannel.fallback_live && (phoneEditChannel.only_route_for?.length ?? 0) > 0"
            :services="phoneEditChannel.only_route_for ?? []"
            :total="phoneEditChannel.only_route_for_total"
            :mode="phoneEditChannel.recipient === 'number' ? 'number' : 'user'"
          />
          <div v-if="phoneEditChannel && !phoneVerifyStart" class="text-[12.5px] text-ink-3" data-testid="channel-edit-note">Editing <span class="font-medium text-ink">{{ phoneEditChannel.name }}</span> — the type and who it sends to cannot be changed; another kind of recipient is a new channel.</div>
          <div v-else-if="isChannelEdit && !phoneEditChannel" class="text-[12.5px] text-ink-3" data-testid="channel-edit-note">Editing <span class="font-medium text-ink">{{ channelForm.name || "channel" }}</span> — the type cannot be changed; a channel of another type is a new channel.</div>
          <div v-if="!phoneVerifying" class="grid grid-cols-[200px_1fr] gap-3 max-[720px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]">
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Type</span>
              <select v-model="channelForm.type" :disabled="isChannelEdit || channelFormBusy" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent disabled:opacity-60" data-testid="channel-type">
                <option v-for="ct in channelTypes" :key="ct.key" :value="ct.key" :disabled="ct.disabled">{{ ct.label }}</option>
              </select>
            </label>
            <label class="flex flex-col gap-[6px]">
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Name</span>
              <input v-model="channelForm.name" type="text" :disabled="channelFormBusy" data-testid="channel-name" placeholder="e.g. oncall-slack" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent disabled:opacity-60" />
              <span v-if="channelNameBound.hint" class="text-[11.5px] text-ink-3" data-testid="channel-name-bound-hint">{{ channelNameBound.hint }}</span>
            </label>
          </div>
          <PhoneChannelForm
            v-if="phoneChannelType && ws.projectId"
            :key="`${ws.projectId}:${channelEditId ?? 'new'}${phoneVerifyStart ? ':verify' : ''}`"
            :org-id="ws.orgId"
            :project-id="ws.projectId"
            :type="phoneChannelType"
            :name="channelForm.name"
            :channel="phoneEditChannel"
            :verify="phoneVerifyStart"
            :channels="channels"
            :can-call="projectPhone ? phoneCanCall : null"
            @created="onPhoneCreated"
            @saved="onPhoneSaved"
            @cancel="cancelChannelForm"
            @stale="loadChannels({ keepRowErrors: true })"
            @busy="phoneFormBusy = $event"
          />
          <template v-else>
          <div class="grid grid-cols-2 gap-3 max-[720px]:grid-cols-1">
            <label v-for="f in channelTypeFields" :key="f.key" class="flex flex-col gap-[6px]">
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">{{ f.label }}<span v-if="f.optional" class="ml-1 normal-case text-ink-3/70">(optional)</span></span>
              <input v-model="channelForm.config[f.key]" type="text" :disabled="channelBusy" :data-testid="`channel-field-${f.key}`" :placeholder="isChannelEdit && SECRET_CHANNEL_KEYS.has(f.key) ? 'unchanged — type a new value to replace it' : f.placeholder" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent disabled:opacity-60" />
              <span v-if="channelFieldBounds[f.key]?.hint" class="text-[11.5px] text-ink-3" :data-testid="`channel-field-${f.key}-bound-hint`">{{ channelFieldBounds[f.key].hint }}</span>
            </label>
          </div>
          <div v-if="channelNameBound.error" class="text-[12.5px] text-down" data-testid="channel-name-bound-error">{{ channelNameBound.error }}</div>
          <template v-for="f in channelTypeFields" :key="`bound-${f.key}`">
            <div v-if="channelFieldBounds[f.key]?.error" class="text-[12.5px] text-down" :data-testid="`channel-field-${f.key}-bound-error`">{{ channelFieldBounds[f.key].error }}</div>
          </template>
          <div v-if="channelFormError" class="text-[12.5px] text-down">{{ channelFormError }}</div>
          <div class="flex items-center gap-2">
            <button type="button" :disabled="!channelForm.name.trim() || channelBusy || channelNameBound.state === 'blocked' || channelFieldsBlocked" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="submitChannelForm">{{ channelBusy ? (isChannelEdit ? "Saving…" : "Creating…") : isChannelEdit ? "Save" : "Create" }}</button>
            <!-- Disabled while saving: the answer closes and clears the form, so it must find the form it was sent from. -->
            <button type="button" :disabled="channelBusy" class="h-[34px] rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong disabled:opacity-50" @click="cancelChannelForm">Cancel</button>
          </div>
          </template>
        </div>
        <section class="overflow-hidden rounded border border-border bg-surface shadow-card">
          <table class="w-full text-[13px]">
            <thead>
              <tr class="text-[10.5px] uppercase tracking-[0.06em] text-ink-3">
                <th class="border-b border-border px-4 py-[10px] text-left">Name</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Type</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Status</th>
                <th class="border-b border-border px-4 py-[10px]"></th>
              </tr>
            </thead>
            <tbody>
              <template v-for="c in channels" :key="c.id">
                <tr class="hover:bg-surface-2" :data-name="c.name" data-testid="channel-row">
                  <td class="border-b border-border px-4 py-[11px] align-top">
                    <div class="font-medium">{{ c.name }}</div>
                    <div v-if="recipientLabel(c)" class="mt-[2px] text-[12px] text-ink-3" data-testid="channel-recipient">
                      to
                      <span v-if="recipientLabel(c)!.style === 'mono'" class="font-mono text-[11.5px] text-ink-2">{{ recipientLabel(c)!.text }}</span>
                      <i v-else-if="recipientLabel(c)!.style === 'deleted'">{{ recipientLabel(c)!.text }}</i>
                      <span v-else>{{ recipientLabel(c)!.text }}</span>
                    </div>
                    <div v-if="rowFallbackLine(c)" class="mt-[1px] text-[12px] text-ink-3" data-testid="channel-fallback">{{ rowFallbackLine(c) }}</div>
                    <ChannelRouteChip v-if="isPhoneChannel(c.type)" :channel="c" :self-user-id="session.user?.id" :fallback-name="rowFallbackName(c)" @add-number="openTab('phone')" />
                    <div v-if="rowFallbackWarning(c)" class="mt-[6px] rounded border border-degraded/40 bg-degraded-weak px-3 py-[7px] text-[12px] leading-[1.5] text-ink-2" data-testid="channel-fallback-warning">
                      <b class="font-semibold text-degraded">{{ rowFallbackWarning(c)!.head }}</b> · {{ rowFallbackWarning(c)!.text }}
                    </div>
                    <PhoneOnlyRouteWarning
                      v-if="isPhoneChannel(c.type) && !c.fallback_live && (c.only_route_for?.length ?? 0) > 0"
                      class="mt-[6px]"
                      :services="c.only_route_for ?? []"
                      :total="c.only_route_for_total"
                      :mode="c.recipient === 'number' ? 'number' : 'user'"
                    />
                  </td>
                  <td class="border-b border-border px-4 py-[11px] align-top text-ink-2">{{ c.type }}</td>
                  <td class="border-b border-border px-4 py-[11px] align-top" data-testid="channel-status">
                    <template v-if="canHoldChannel(c)">
                      <!-- A disabled reason locks a phone channel's switch; its tooltip says what unlocks it (3e). -->
                      <button
                        v-if="lockTitle(c)"
                        type="button"
                        disabled
                        class="inline-flex h-[19px] w-[34px] cursor-not-allowed items-center rounded-full opacity-45"
                        :class="c.enabled ? 'bg-up' : 'bg-border-strong'"
                        :title="lockTitle(c)"
                        :aria-label="lockTitle(c)"
                        data-testid="channel-toggle-locked"
                      ><span class="block h-[15px] w-[15px] rounded-full bg-white" :class="c.enabled ? 'translate-x-[17px]' : 'translate-x-[2px]'"></span></button>
                      <button
                        v-else
                        type="button"
                        :disabled="channelFormBusy || !!rowBusy[c.id ?? '']"
                        class="inline-flex h-[19px] w-[34px] items-center rounded-full transition-colors disabled:cursor-not-allowed disabled:opacity-45"
                        :class="c.enabled ? 'bg-up' : 'bg-border-strong'"
                        :title="c.enabled ? 'Click to pause this channel' : 'Paused — click to resume'"
                        :aria-label="c.enabled ? 'Disable channel' : 'Enable channel'"
                        @click="toggleChannel(c)"
                      ><span class="block h-[15px] w-[15px] rounded-full bg-white transition-transform" :class="c.enabled ? 'translate-x-[17px]' : 'translate-x-[2px]'"></span></button>
                    </template>
                    <span v-else class="text-ink-2">{{ c.enabled ? "enabled" : "disabled" }}</span>
                  </td>
                  <td class="whitespace-nowrap border-b border-border px-4 py-[11px] text-right align-top" data-testid="channel-actions">
                    <button v-if="canVerify(c)" type="button" :disabled="channelFormBusy" class="mr-3 text-[12.5px] text-accent hover:underline disabled:opacity-50 disabled:hover:no-underline" data-testid="channel-verify" @click="startVerifyChannel(c)">Verify</button>
                    <button v-if="isPhoneChannel(c.type)" type="button" class="mr-3 text-[12.5px] text-accent hover:underline" data-testid="channel-deliveries-open" @click="openDeliveries(c)">Deliveries</button>
                    <button v-if="canHoldChannel(c)" type="button" :disabled="channelFormBusy" class="mr-3 text-[12.5px] text-ink-2 hover:underline disabled:opacity-50 disabled:hover:no-underline" @click="startEditChannel(c)">Edit</button>
                    <button v-if="canHoldChannel(c)" type="button" :disabled="channelFormBusy || !!rowBusy[c.id ?? '']" class="text-[12.5px] text-down hover:underline disabled:opacity-50 disabled:hover:no-underline" @click="deleteChannel(c)">Delete</button>
                  </td>
                </tr>
                <tr v-if="c.id && rowErrors[c.id]">
                  <td colspan="4" class="border-b border-border px-4 pb-[10px] pt-[2px] text-[12.5px] leading-[1.5] text-down" data-testid="channel-row-error">{{ rowErrors[c.id] }}</td>
                </tr>
                <tr v-if="c.id && fallbackInUse[c.id]">
                  <td colspan="4" class="border-b border-border px-4 pb-[10px] pt-[2px]">
                    <div class="rounded border border-down/40 bg-down-weak px-3 py-[9px] text-[12.5px] leading-[1.55] text-ink-2" data-testid="channel-fallback-in-use">
                      <b class="font-semibold text-down">{{ fallbackInUse[c.id].lead }}</b> {{ fallbackInUse[c.id].rest }}
                      <div v-if="fallbackInUse[c.id].channels.length" class="mt-2 flex flex-wrap gap-[6px]">
                        <span
                          v-for="p in fallbackInUse[c.id].channels"
                          :key="p.id"
                          class="inline-flex items-center gap-[5px] whitespace-nowrap rounded-full border border-border bg-surface px-2 py-px text-[11.5px] text-ink"
                          data-testid="channel-fallback-in-use-channel"
                        ><span class="text-[10px] font-semibold uppercase tracking-[0.05em] text-ink-3">channel</span> <span>{{ p.name }}</span></span>
                      </div>
                    </div>
                  </td>
                </tr>
              </template>
              <tr v-if="!channels.length && !loading"><td colspan="4" class="px-4 py-10 text-center text-[13px] text-ink-3">No channels yet. Link one to a monitor from its detail page.</td></tr>
            </tbody>
          </table>
        </section>
        <ChannelDeliveriesPanel
          v-if="deliveriesFor"
          :key="deliveriesFor.id"
          class="mt-4"
          :channel-id="deliveriesFor.id"
          :channel-name="deliveriesFor.name"
          @close="deliveriesFor = null"
        />
      </template>

      <template v-else-if="tab === 'gatepolicy'">
        <ProjectGatePolicy :project-id="ws.projectId" :can-manage="canManageProject" />
      </template>

      <!-- ── Incidents (FR-042): the impact of this project's monitor auto-incidents ── -->
      <ProjectIncidentSettings
        v-else-if="tab === 'incidents'"
        :project-id="ws.projectId"
        :can-manage="session.canProjectAdmin(ws.orgId, ws.projectId)"
      />

      <!-- ── Project telephony (FR-041c §6.5, self-loading panel; what it shows follows the role) ── -->
      <ProjectTelephonyPanel
        v-else-if="tab === 'projecttelephony'"
        :project-id="ws.projectId"
        :can-write="session.canProjectWrite(ws.orgId, ws.projectId)"
        :can-manage="session.canProjectAdmin(ws.orgId, ws.projectId)"
        @open-tab="openTab"
      />

      <!-- ── Incoming alerts (Alertmanager receiver) ── -->
      <template v-else-if="tab === 'incoming' && !activeError">
        <div class="mb-3 text-[13px] text-ink-3">{{ ws.projectName }} · Alertmanager receiver</div>
        <section class="flex flex-col gap-4 rounded border border-border bg-surface p-[18px] shadow-card">
          <div>
            <h2 class="text-[14px] font-semibold">Prometheus Alertmanager</h2>
            <p class="mt-[3px] text-[13px] leading-[1.5] text-ink-3">
              Point an Alertmanager <code class="rounded-xs bg-inset px-[4px] py-px font-mono text-[12px]">webhook_config</code> at the URL below.
              A <b class="text-ink-2">firing</b> alert opens an incident (idempotent per fingerprint); a <b class="text-ink-2">resolved</b> alert closes it.
            </p>
          </div>

          <div>
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Receiver URL</span>
            <div class="mt-[6px] flex gap-2 max-[560px]:flex-col">
              <input :value="receiverUrl" readonly class="flex-1 rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] text-ink-2 outline-none" @focus="($event.target as HTMLInputElement).select()" />
              <button type="button" class="h-[38px] shrink-0 rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong" @click="copy(receiverUrl)">Copy</button>
            </div>
          </div>

          <div class="rounded border border-border bg-inset/40 p-3">
            <div class="mb-[6px] text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Authentication</div>
            <p class="text-[13px] leading-[1.5] text-ink-3">
              The receiver requires a bearer <b class="text-ink-2">service-account token</b> with Editor rights.
              Issue one under
              <button type="button" class="font-medium text-accent hover:underline" @click="tab = 'tokens'">API tokens</button>,
              then send it in Alertmanager's <code class="rounded-xs bg-inset px-[4px] py-px font-mono text-[12px]">http_config</code>.
            </p>
          </div>

          <div>
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Alertmanager config</span>
            <pre class="mt-[6px] overflow-x-auto rounded-sm border border-border bg-surface-2 p-3 font-mono text-[12px] leading-[1.55] text-ink-2"><code>receivers:
  - name: cerbix
    webhook_configs:
      - url: {{ receiverUrl || 'https://cerbix.example/api/v1/projects/&lt;id&gt;/alerts/alertmanager' }}
        http_config:
          authorization:
            type: Bearer
            credentials: &lt;service-account-token&gt;</code></pre>
          </div>
        </section>
      </template>

      <!-- ── Authentication (instance-wide OIDC) ── -->
      <template v-else-if="tab === 'authentication'">
        <div v-if="oidc.error" class="mb-4 rounded border border-down/40 bg-down-weak p-4 text-[13px] text-down">{{ oidc.error }}</div>
        <section v-if="oidc.loaded && !oidc.loadFailed" class="flex flex-col gap-4 rounded border border-border bg-surface p-[18px] shadow-card">
          <div>
            <h2 class="text-[14px] font-semibold">Single sign-on (OIDC)</h2>
            <p class="mt-[3px] text-[13px] leading-[1.5] text-ink-3">
              Instance-wide. Saving here <b class="text-ink-2">replaces the config file's</b> <code class="rounded-xs bg-inset px-[4px] py-px font-mono text-[12px]">oidc:</code> block. Local login stays available as a fallback.
            </p>
          </div>

          <!-- status banner -->
          <div
            class="flex items-center gap-[10px] rounded-[9px] border border-transparent px-[13px] py-[10px] text-[13px]"
            :class="oidc.active ? 'bg-up-weak text-ink-2' : oidc.form.enabled ? 'bg-degraded-weak text-ink-2' : 'bg-inset text-ink-3'"
          >
            <span
              class="rounded-[5px] border border-border bg-surface px-[8px] py-[2px] font-mono text-[11px] font-semibold"
              :class="oidc.active ? 'text-up' : oidc.form.enabled ? 'text-degraded' : 'text-ink-3'"
            >{{ oidc.active ? "ACTIVE" : oidc.form.enabled ? "PENDING" : "OFF" }}</span>
            <span v-if="oidc.active">Provider is live — the SSO button shows on the login page.</span>
            <span v-else-if="oidc.reloadError">Saved, but the provider could not be built: <span class="font-mono text-[12px] text-down">{{ oidc.reloadError }}</span> — retrying.</span>
            <span v-else-if="oidc.form.enabled">Enabled — save to build the provider.</span>
            <span v-else>SSO is off. {{ oidc.configured ? "" : "Currently using the config-file bootstrap (if any)." }}</span>
          </div>

          <label class="grid grid-cols-[210px_1fr] items-center gap-4 border-b border-border py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="text-[12.5px] font-semibold text-ink">Enable SSO<span class="mt-[3px] block text-[11.5px] font-normal text-ink-3">Show the OIDC button on the login page.</span></span>
            <span class="inline-flex cursor-pointer items-center gap-[10px]">
              <input v-model="oidc.form.enabled" type="checkbox" class="h-[16px] w-[16px] accent-accent" />
              <span class="text-[13px] text-ink-2">{{ oidc.form.enabled ? "Enabled" : "Disabled" }}</span>
            </span>
          </label>

          <label class="grid grid-cols-[210px_1fr] items-start gap-4 border-b border-border py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="pt-[8px] text-[12.5px] font-semibold text-ink">Button label</span>
            <span class="flex flex-col gap-[6px]">
              <input v-model="oidc.form.button_label" type="text" placeholder="Continue with Keycloak" :disabled="oidc.saving" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent disabled:opacity-60" />
              <span v-if="oidcLabelBound.error" class="text-[12px] text-down" data-testid="oidc-button-label-bound-error">{{ oidcLabelBound.error }}</span>
              <span v-if="oidcLabelBound.hint" class="text-[11.5px] text-ink-3" data-testid="oidc-button-label-bound-hint">{{ oidcLabelBound.hint }}</span>
            </span>
          </label>

          <label class="grid grid-cols-[210px_1fr] items-start gap-4 border-b border-border py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="pt-[8px] text-[12.5px] font-semibold text-ink">Issuer URL<span class="mt-[3px] block text-[11.5px] font-normal text-ink-3">Base provider URL (before /.well-known).</span></span>
            <span class="flex flex-col gap-[6px]">
              <input v-model="oidc.form.issuer" type="text" placeholder="https://keycloak.example/realms/team" :disabled="oidc.saving" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent disabled:opacity-60" />
              <span v-if="oidcIssuerBound.error" class="text-[12px] text-down" data-testid="oidc-issuer-bound-error">{{ oidcIssuerBound.error }}</span>
              <span v-if="oidcIssuerBound.hint" class="text-[11.5px] text-ink-3" data-testid="oidc-issuer-bound-hint">{{ oidcIssuerBound.hint }}</span>
            </span>
          </label>

          <label class="grid grid-cols-[210px_1fr] items-start gap-4 border-b border-border py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="pt-[8px] text-[12.5px] font-semibold text-ink">Client ID</span>
            <input v-model="oidc.form.client_id" type="text" placeholder="cerbix" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" />
          </label>

          <label class="grid grid-cols-[210px_1fr] items-start gap-4 border-b border-border py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="pt-[8px] text-[12.5px] font-semibold text-ink">Client secret<span class="mt-[3px] block text-[11.5px] font-normal text-ink-3">Stored encrypted. Leave blank to keep the current one.</span></span>
            <div>
              <input v-model="oidc.form.client_secret" type="password" :placeholder="oidc.clientSecretSet ? '•••••••• (unchanged)' : 'client secret'" autocomplete="new-password" class="w-full rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" />
              <div v-if="oidc.clientSecretSet" class="mt-[6px] text-[12px] text-up">✓ A secret is stored</div>
            </div>
          </label>

          <div class="grid grid-cols-[210px_1fr] items-start gap-4 border-b border-border py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="pt-[8px] text-[12.5px] font-semibold text-ink">Redirect URL<span class="mt-[3px] block text-[11.5px] font-normal text-ink-3">Register this in the provider's client.</span></span>
            <div class="flex gap-2 max-[560px]:flex-col">
              <input v-model="oidc.form.redirect_url" type="text" class="flex-1 rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" />
              <button type="button" class="h-[38px] shrink-0 rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong" @click="copy(oidc.form.redirect_url)">Copy</button>
            </div>
          </div>

          <div class="grid grid-cols-[210px_1fr] items-start gap-4 border-b border-border py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="pt-[8px] text-[12.5px] font-semibold text-ink">Scopes</span>
            <div class="flex flex-wrap items-center gap-[6px]">
              <span v-for="(s, i) in oidc.form.scopes" :key="s" class="inline-flex items-center gap-[6px] rounded-md bg-inset px-[9px] py-[4px] font-mono text-[11.5px] text-ink-2">{{ s }}<button type="button" class="text-ink-3 hover:text-down" @click="removeChip(oidc.form.scopes, i)">×</button></span>
              <input v-model="oidc.scopeInput" type="text" placeholder="+ scope" class="w-[110px] rounded-sm border border-dashed border-border-strong bg-transparent px-[8px] py-[3px] font-mono text-[11.5px] outline-none focus:border-accent" @keydown.enter.prevent="addChip(oidc.form.scopes, oidc.scopeInput); oidc.scopeInput = ''" />
            </div>
          </div>

          <div class="grid grid-cols-[210px_1fr] items-start gap-4 border-b border-border py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="pt-[8px] text-[12.5px] font-semibold text-ink">Bootstrap admin emails<span class="mt-[3px] block text-[11.5px] font-normal text-ink-3">Promoted to global-admin on first login.</span></span>
            <div class="flex flex-wrap items-center gap-[6px]">
              <span v-for="(e, i) in oidc.form.bootstrap_admins" :key="e" class="inline-flex items-center gap-[6px] rounded-md bg-inset px-[9px] py-[4px] font-mono text-[11.5px] text-ink-2">{{ e }}<button type="button" class="text-ink-3 hover:text-down" @click="removeChip(oidc.form.bootstrap_admins, i)">×</button></span>
              <input v-model="oidc.adminInput" type="text" placeholder="+ email" class="w-[150px] rounded-sm border border-dashed border-border-strong bg-transparent px-[8px] py-[3px] font-mono text-[11.5px] outline-none focus:border-accent" @keydown.enter.prevent="addChip(oidc.form.bootstrap_admins, oidc.adminInput); oidc.adminInput = ''" />
            </div>
          </div>

          <div class="grid grid-cols-[210px_1fr] items-start gap-4 border-b border-border py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="pt-[8px] text-[12.5px] font-semibold text-ink">Machine clients</span>
            <div>
              <div class="flex flex-wrap items-center gap-[6px]">
                <span v-for="(c, i) in oidc.form.machine_clients" :key="c" data-testid="machine-client-chip" class="inline-flex items-center gap-[6px] rounded-md px-[9px] py-[4px] font-mono text-[11.5px]" :class="isOwnClient(c) ? 'border border-down bg-down-weak text-down' : 'bg-inset text-ink-2'">{{ c }}<button type="button" class="text-ink-3 hover:text-down" @click="removeChip(oidc.form.machine_clients, i)">×</button></span>
                <input v-model="oidc.machineInput" type="text" placeholder="+ client id" data-testid="machine-client-input" class="w-[150px] rounded-sm border border-dashed border-border-strong bg-transparent px-[8px] py-[3px] font-mono text-[11.5px] outline-none focus:border-accent" @keydown.enter.prevent="addChip(oidc.form.machine_clients, oidc.machineInput); oidc.machineInput = ''" />
              </div>
              <p v-if="ownClientListed" class="mt-[6px] text-[12px] text-down" data-testid="machine-client-error">Machine clients must not contain this app’s Client ID (<span class="font-mono">{{ oidc.form.client_id.trim() }}</span>).</p>
              <p class="mt-[6px] text-[11.5px] text-ink-3">Client IDs whose client-credentials tokens may call the API. Empty turns JWT bearer access off. Each client must be service-account-only at your identity provider. This app’s own Client ID is not allowed.</p>
            </div>
          </div>

          <label class="grid grid-cols-[210px_1fr] items-start gap-4 py-[12px] max-[640px]:grid-cols-1 max-[640px]:gap-2">
            <span class="pt-[8px] text-[12.5px] font-semibold text-ink">Post-logout redirect<span class="mt-[3px] block text-[11.5px] font-normal text-ink-3">Optional.</span></span>
            <input v-model="oidc.form.post_logout_url" type="text" placeholder="https://cerbix.example/login" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" />
          </label>

          <div class="flex items-center gap-3 border-t border-border pt-[16px]">
            <button type="button" :disabled="oidc.saving || oidcBlocked" class="h-[36px] rounded-sm bg-accent px-[16px] text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="saveOIDC">{{ oidc.saving ? "Saving…" : "Save & apply" }}</button>
            <span class="text-[12.5px] text-ink-3">Saving rebuilds the provider immediately.</span>
          </div>
        </section>
        <div v-else-if="!oidc.loaded" class="text-[13px] text-ink-3">Loading…</div>

        <!-- auth policy -->
        <section v-if="authPolicy.loaded" class="mt-5 flex flex-col gap-4 rounded border border-border bg-surface p-[18px] shadow-card">
          <h2 class="text-[14px] font-semibold">Login policy</h2>
          <div class="grid grid-cols-2 gap-4 max-[560px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Min password length</span>
              <input v-model.number="authPolicy.form.min_password_len" type="number" min="6" max="256" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" /></label>
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Session TTL (seconds)</span>
              <input v-model.number="authPolicy.form.session_ttl_seconds" type="number" min="300" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" /></label>
          </div>
          <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Require two-factor</span>
            <select v-model="authPolicy.form.require_totp" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent max-w-[240px]">
              <option value="none">Not required</option><option value="admins">Global admins</option><option value="all">Everyone</option>
            </select>
            <span v-if="authPolicy.form.require_totp !== 'none'" class="text-[11.5px] text-degraded">⚠ Applies to local sign-ins only: users without 2FA set up cannot sign in with a password until they enroll. SSO users are unaffected — multi-factor for them is enforced by your identity provider.</span>
          </label>
          <div class="flex flex-col gap-[6px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Allowed email domains<span class="ml-1 font-normal normal-case text-ink-3">(empty = any)</span></span>
            <div class="flex flex-wrap items-center gap-[6px]">
              <span v-for="(d, i) in authPolicy.form.allowed_email_domains" :key="d" class="inline-flex items-center gap-[6px] rounded-md bg-inset px-[9px] py-[4px] font-mono text-[11.5px] text-ink-2">{{ d }}<button type="button" class="text-ink-3 hover:text-down" @click="removeChip(authPolicy.form.allowed_email_domains, i)">×</button></span>
              <input v-model="authPolicy.domainInput" type="text" placeholder="+ example.com" class="w-[150px] rounded-sm border border-dashed border-border-strong bg-transparent px-[8px] py-[3px] font-mono text-[11.5px] outline-none focus:border-accent" @keydown.enter.prevent="addChip(authPolicy.form.allowed_email_domains, authPolicy.domainInput); authPolicy.domainInput = ''" />
            </div>
          </div>
          <div class="flex items-center gap-3 border-t border-border pt-[14px]">
            <button type="button" :disabled="authPolicy.saving" class="h-[36px] rounded-sm bg-accent px-[16px] text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="saveAuthPolicy">{{ authPolicy.saving ? "Saving…" : "Save policy" }}</button>
            <span v-if="authPolicy.saved" class="text-[12.5px] text-up">✓ Saved</span>
            <span v-if="authPolicy.error" class="text-[12.5px] text-down">{{ authPolicy.error }}</span>
          </div>
        </section>
      </template>

      <!-- ── Branding ── -->
      <template v-else-if="tab === 'branding'">
        <section v-if="brand.loaded" class="flex flex-col gap-4 rounded border border-border bg-surface p-[18px] shadow-card">
          <h2 class="text-[14px] font-semibold">Branding</h2>
          <div class="grid grid-cols-2 gap-4 max-[560px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Product name</span>
              <input v-model="brand.form.product_name" type="text" placeholder="cerbix" :disabled="brand.saving" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent disabled:opacity-60" />
              <span v-if="brandBounds.product_name.error" class="text-[12px] text-down" data-testid="brand-product-name-bound-error">{{ brandBounds.product_name.error }}</span>
              <span v-if="brandBounds.product_name.hint" class="text-[11.5px] font-normal normal-case tracking-normal text-ink-3" data-testid="brand-product-name-bound-hint">{{ brandBounds.product_name.hint }}</span></label>
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Accent color</span>
              <div class="flex items-center gap-2">
                <input v-model="brand.form.accent_color" type="text" placeholder="#3b5bdb" class="w-[120px] rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" />
                <span class="h-[26px] w-[26px] rounded-sm border border-border" :style="{ background: /^#[0-9a-fA-F]{6}$/.test(brand.form.accent_color) ? brand.form.accent_color : 'transparent' }"></span>
              </div></label>
          </div>
          <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Logo URL</span>
            <input v-model="brand.form.logo_url" type="text" placeholder="https://cdn.example.com/mark.svg" :disabled="brand.saving" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent disabled:opacity-60" />
            <span v-if="brandBounds.logo_url.error" class="text-[12px] text-down" data-testid="brand-logo-url-bound-error">{{ brandBounds.logo_url.error }}</span>
            <span v-if="brandBounds.logo_url.hint" class="text-[11.5px] font-normal normal-case tracking-normal text-ink-3" data-testid="brand-logo-url-bound-hint">{{ brandBounds.logo_url.hint }}</span>
            <span class="text-[11.5px] font-normal normal-case tracking-normal text-ink-3">Square image (SVG/PNG) — shown in the sidebar, on the sign-in page and on public status pages. Empty keeps the default mark.</span></label>
          <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Support URL</span>
            <input v-model="brand.form.support_url" type="text" placeholder="https://…" :disabled="brand.saving" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent disabled:opacity-60" />
            <span v-if="brandBounds.support_url.error" class="text-[12px] text-down" data-testid="brand-support-url-bound-error">{{ brandBounds.support_url.error }}</span>
            <span v-if="brandBounds.support_url.hint" class="text-[11.5px] font-normal normal-case tracking-normal text-ink-3" data-testid="brand-support-url-bound-hint">{{ brandBounds.support_url.hint }}</span></label>
          <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Footer text</span>
            <input v-model="brand.form.footer_text" type="text" :disabled="brand.saving" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent disabled:opacity-60" data-testid="brand-footer-text" />
            <span v-if="brandBounds.footer_text.error" class="text-[12px] text-down" data-testid="brand-footer-text-bound-error">{{ brandBounds.footer_text.error }}</span>
            <span v-if="brandBounds.footer_text.hint" class="text-[11.5px] font-normal normal-case tracking-normal text-ink-3" data-testid="brand-footer-text-bound-hint">{{ brandBounds.footer_text.hint }}</span></label>

          <div class="rounded border border-border bg-surface-2 p-3">
            <label class="mb-2 inline-flex cursor-pointer items-center gap-[8px] text-[13px]"><input v-model="brand.form.announcement.enabled" type="checkbox" class="h-[15px] w-[15px] accent-accent" />Show a global announcement banner</label>
            <div v-if="brand.form.announcement.enabled" class="flex flex-col gap-2">
              <input v-model="brand.form.announcement.text" type="text" placeholder="Scheduled maintenance tonight 22:00–23:00 UTC" :disabled="brand.saving" class="rounded-sm border border-border bg-surface px-3 py-2 text-[13px] outline-none focus:border-accent disabled:opacity-60" />
              <select v-model="brand.form.announcement.level" class="w-[160px] rounded-sm border border-border bg-surface px-3 py-2 text-[13px] outline-none focus:border-accent">
                <option value="info">Info</option><option value="warning">Warning</option><option value="critical">Critical</option>
              </select>
            </div>
            <!-- Outside the v-if: an announcement switched off is still sent, and its text still judged. -->
            <div v-if="brandBounds.announcement_text.error || brandBounds.announcement_text.hint" class="mt-2 flex flex-col gap-[6px]">
              <span v-if="brandBounds.announcement_text.error" class="text-[12px] text-down" data-testid="brand-announcement-text-bound-error">{{ brandBounds.announcement_text.error }}</span>
              <span v-if="brandBounds.announcement_text.hint" class="text-[11.5px] font-normal normal-case tracking-normal text-ink-3" data-testid="brand-announcement-text-bound-hint">{{ brandBounds.announcement_text.hint }}</span>
            </div>
          </div>
          <div class="flex items-center gap-3 border-t border-border pt-[14px]">
            <button type="button" :disabled="brand.saving || brandBlocked" class="h-[36px] rounded-sm bg-accent px-[16px] text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="saveBranding">{{ brand.saving ? "Saving…" : "Save branding" }}</button>
            <span v-if="brand.saved" class="text-[12.5px] text-up">✓ Applied</span>
            <span v-if="brand.error" class="text-[12.5px] text-down">{{ brand.error }}</span>
          </div>
        </section>
        <div v-else-if="!activeError" class="text-[13px] text-ink-3">Loading…</div>
      </template>

      <!-- ── Alerting ── -->
      <template v-else-if="tab === 'alerting'">
        <section v-if="alerting.loaded" class="flex flex-col gap-4 rounded border border-border bg-surface p-[18px] shadow-card">
          <h2 class="text-[14px] font-semibold">Alerting</h2>
          <div class="flex items-start justify-between gap-4 rounded border border-border bg-surface-2 p-4">
            <div>
              <div class="text-[13.5px] font-semibold">Global silence</div>
              <p class="mt-[3px] text-[12.5px] leading-[1.5] text-ink-3">Suppress all monitor-down and burn-rate notifications instance-wide. Incidents are still recorded — only the outgoing alerts are held.</p>
            </div>
            <button type="button" :disabled="alerting.saving" class="inline-flex items-center gap-[9px]" @click="saveAlerting(!alerting.enabled)">
              <span class="h-[22px] w-[38px] rounded-full transition-colors" :class="alerting.enabled ? 'bg-down' : 'bg-border-strong'">
                <span class="block h-[18px] w-[18px] translate-y-[2px] rounded-full bg-white transition-transform" :class="alerting.enabled ? 'translate-x-[18px]' : 'translate-x-[2px]'"></span>
              </span>
            </button>
          </div>
          <div v-if="alerting.enabled" class="flex flex-col gap-2 rounded border border-border bg-surface-2 p-4">
            <label class="flex flex-col gap-[6px]">
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Until <span class="font-normal normal-case tracking-normal">— optional, {{ localInputZoneHint(alerting.until) }}</span></span>
              <input v-model="alerting.until" type="datetime-local" class="max-w-[240px] rounded-sm border border-border bg-surface px-3 py-2 text-[12.5px] outline-none focus:border-accent" @change="saveAlerting(true)" />
            </label>
            <span class="text-[12px] text-ink-3">Empty — silenced until switched off manually. With a date, alert delivery resumes automatically (facts keep recording either way).</span>
          </div>
          <div v-if="alerting.enabled" class="rounded bg-down-weak px-3 py-2 text-[12.5px] text-down">
            Alerts are currently silenced instance-wide{{ alerting.until ? " until " + instantLabelShort(alerting.until) : "" }}.
          </div>
          <span v-if="alerting.saved" class="text-[12.5px] text-up">✓ Saved</span>
        </section>
        <div v-else-if="!activeError" class="text-[13px] text-ink-3">Loading…</div>
      </template>

      <!-- ── Monitor defaults ── -->
      <template v-else-if="tab === 'monitordefaults'">
        <section v-if="monDefaults.loaded" class="flex flex-col gap-4 rounded border border-border bg-surface p-[18px] shadow-card">
          <h2 class="text-[14px] font-semibold">Monitor defaults</h2>
          <p class="text-[12.5px] text-ink-3">Applied to newly-created monitors when a field is left unset.</p>
          <div class="grid grid-cols-3 gap-4 max-[560px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Interval (s)</span>
              <input v-model.number="monDefaults.form.interval_seconds" type="number" min="5" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" /></label>
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Timeout (s)</span>
              <input v-model.number="monDefaults.form.timeout_seconds" type="number" min="1" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" /></label>
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Retries</span>
              <input v-model.number="monDefaults.form.retries" type="number" min="0" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" /></label>
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Failure threshold</span>
              <input v-model.number="monDefaults.form.failure_threshold" type="number" min="1" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" /></label>
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Re-notify (s)</span>
              <input v-model.number="monDefaults.form.renotify_seconds" type="number" min="0" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" /></label>
            <label class="flex flex-col justify-end gap-[6px] pb-2"><span class="inline-flex cursor-pointer items-center gap-[8px] text-[13px]"><input v-model="monDefaults.form.auto_incident" type="checkbox" class="h-[15px] w-[15px] accent-accent" />Auto-incidents on</span></label>
          </div>
          <div class="flex items-center gap-3 border-t border-border pt-[14px]">
            <button type="button" :disabled="monDefaults.saving" class="h-[36px] rounded-sm bg-accent px-[16px] text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="saveMonDefaults">{{ monDefaults.saving ? "Saving…" : "Save defaults" }}</button>
            <span v-if="monDefaults.saved" class="text-[12.5px] text-up">✓ Saved</span>
            <span v-if="monDefaults.error" class="text-[12.5px] text-down">{{ monDefaults.error }}</span>
          </div>
        </section>
        <div v-else-if="!activeError" class="text-[13px] text-ink-3">Loading…</div>
      </template>

      <!-- ── Email / SMTP ── -->
      <template v-else-if="tab === 'email'">
        <section v-if="mailS.loaded" class="flex flex-col gap-4 rounded border border-border bg-surface p-[18px] shadow-card">
          <div class="flex items-center justify-between gap-3">
            <h2 class="text-[14px] font-semibold">Email (SMTP)</h2>
            <span class="rounded-full px-[10px] py-[3px] text-[11.5px] font-medium" :class="mailS.deliverable ? 'bg-up-weak text-up' : 'bg-inset text-ink-3'">{{ mailS.deliverable ? "Deliverable" : "Not sending" }}</span>
          </div>
          <p class="text-[12.5px] leading-[1.5] text-ink-3">Used for password-reset links and status-page subscription email. Changes apply immediately — the mailer re-reads these per send.</p>

          <label class="inline-flex cursor-pointer items-center gap-[8px] text-[13px]"><input v-model="mailS.form.enabled" type="checkbox" class="h-[15px] w-[15px] accent-accent" />Enable outgoing email</label>

          <div class="grid grid-cols-[2fr_1fr] gap-4 max-[560px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">SMTP host</span>
              <input v-model="mailS.form.smtp_host" type="text" placeholder="smtp.example.com" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" /></label>
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Port</span>
              <input v-model.number="mailS.form.smtp_port" type="number" min="1" max="65535" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" /></label>
          </div>
          <div class="grid grid-cols-2 gap-4 max-[560px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Username</span>
              <input v-model="mailS.form.smtp_username" type="text" autocomplete="off" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" /></label>
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Password<span v-if="mailS.passwordSet" class="ml-1 font-normal normal-case text-up">✓ stored</span></span>
              <input v-model="mailS.form.smtp_password" type="password" autocomplete="new-password" :placeholder="mailS.passwordSet ? '•••••••• (unchanged)' : 'smtp password'" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" /></label>
          </div>
          <div class="grid grid-cols-2 gap-4 max-[560px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">From address</span>
              <input v-model="mailS.form.from" type="text" placeholder="status@example.com" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent" /></label>
            <label class="flex flex-col gap-[6px]"><span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Public base URL<span class="ml-1 font-normal normal-case text-ink-3">(for links)</span></span>
              <input v-model="mailS.form.public_base_url" type="text" placeholder="https://cerbix.example" :disabled="mailS.saving" class="rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent disabled:opacity-60" />
              <span v-if="mailBaseURLBound.error" class="text-[12px] text-down" data-testid="mail-public-base-url-bound-error">{{ mailBaseURLBound.error }}</span>
              <span v-if="mailBaseURLBound.hint" class="text-[11.5px] font-normal normal-case tracking-normal text-ink-3" data-testid="mail-public-base-url-bound-hint">{{ mailBaseURLBound.hint }}</span></label>
          </div>

          <div class="flex items-center gap-3 border-t border-border pt-[14px]">
            <button type="button" :disabled="mailS.saving || mailBaseURLBound.state === 'blocked'" class="h-[36px] rounded-sm bg-accent px-[16px] text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="saveMail">{{ mailS.saving ? "Saving…" : "Save email settings" }}</button>
            <span v-if="mailS.saved" class="text-[12.5px] text-up">✓ Saved</span>
            <span v-if="mailS.error" class="text-[12.5px] text-down">{{ mailS.error }}</span>
          </div>
        </section>
        <div v-else-if="!activeError" class="text-[13px] text-ink-3">Loading…</div>
      </template>

      <!-- ── Telephony (instance-wide, global admin, self-loading panel; FR-041a §4.1) ── -->
      <TelephonyPanel v-else-if="tab === 'telephony'" @open-tab="openTab" />

      <!-- ── Members (org-scoped, self-loading panel) ── -->
      <MembersPanel v-else-if="tab === 'members'" />

      <!-- ── Project members (project-scoped, project admin, self-loading panel; iter-0206) ── -->
      <ProjectMembersPanel v-else-if="tab === 'projectmembers'" :key="projectMembersKey" @self-changed="onProjectMembersSelfChanged" />

      <!-- ── Users (instance-wide, global admin, self-loading panel) ── -->
      <UsersPanel v-else-if="tab === 'users'" />

      <!-- ── Agent tokens (instance-wide, global admin, self-loading panel) ── -->
      <AgentTokensPanel v-else-if="tab === 'agenttokens'" />

      <!-- ── Instance audit (instance-wide, global admin: the installation's own history) ── -->
      <InstanceAuditPanel v-else-if="tab === 'instanceaudit'" />

      <!-- ── Secrets (project-scoped, self-loading panel) ── -->
      <SecretsPanel v-else-if="tab === 'secrets'" />

      <!-- ── Danger zone (project-scoped, org admin) ── -->
      <DangerZonePanel v-else-if="tab === 'danger'" />

      <!-- ── Danger zone (org-scoped, global admin) ── -->
      <OrgDangerZonePanel v-else-if="tab === 'orgdanger'" />

      <!-- ── Tokens ── -->
      <template v-else-if="tab === 'tokens' && !tokensListFailed">
        <div class="mb-3 flex items-center justify-between">
          <div class="text-[13px] text-ink-3">{{ ws.orgName }} · {{ tokens.length }} token(s)</div>
          <button v-if="canManageOrg" type="button" class="h-[32px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2" @click="showTokenAdd = !showTokenAdd">Issue token</button>
        </div>
        <div v-if="showTokenAdd && canManageOrg" class="mb-5 flex flex-col gap-3 rounded border border-border bg-surface p-4 shadow-card">
          <div class="grid grid-cols-[1fr_180px_180px] gap-3 max-[720px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]">
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Name</span>
              <input v-model="tokenForm.name" type="text" placeholder="e.g. ci-deploy-bot" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" />
            </label>
            <label class="flex flex-col gap-[6px]">
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Scope</span>
              <select v-model="tokenForm.project_id" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
                <option value="">Org-wide</option>
                <option v-for="p in ws.projects" :key="p.id" :value="p.id">{{ p.name || p.slug }}</option>
              </select>
            </label>
            <label class="flex flex-col gap-[6px]">
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Role</span>
              <select v-model="tokenForm.role" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
                <option v-for="r in roles" :key="r.key" :value="r.key">{{ r.label }}</option>
              </select>
              <span class="text-[12px] text-ink-3">the ceiling — the list below can only narrow it</span>
            </label>
          </div>
          <!-- FR-025 D12 (mock screen 6): the optional allow-list. Only the role's grants are offered; an
               action the role lacks is shown dormant with the role it needs — never a chip that can only 400. -->
          <div class="flex flex-col gap-[6px]">
            <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">
              Limit to these actions <span class="font-normal normal-case tracking-normal">(optional — leave empty for the role's full set)</span>
            </span>
            <div class="flex flex-wrap gap-[6px]" role="group" aria-label="Allowed actions" data-testid="token-actions">
              <button
                v-for="a in tokenActionsFor.offered"
                :key="a"
                type="button"
                class="inline-flex items-center gap-[5px] rounded-[5px] border px-[7px] py-[2px] font-mono text-[11px] leading-[1.4]"
                :class="tokenForm.actions.includes(a) ? 'border-accent bg-accent-weak text-accent' : 'border-border bg-surface text-ink-2 hover:border-border-strong'"
                :aria-pressed="tokenForm.actions.includes(a)"
                :data-testid="`token-action-${a}`"
                :data-on="tokenForm.actions.includes(a) ? 'true' : undefined"
                @click="toggleTokenAction(a)"
              >{{ tokenForm.actions.includes(a) ? "✓ " : "" }}{{ a }}</button>
              <span
                v-for="l in tokenActionsFor.lacking"
                :key="l.action"
                class="inline-flex cursor-not-allowed items-center gap-[5px] rounded-[5px] border border-dashed border-border bg-surface px-[7px] py-[2px] font-mono text-[11px] leading-[1.4] text-ink-3"
                :title="l.needs ? `needs ${l.needs}` : 'no role grants this'"
                :data-testid="`token-action-${l.action}`"
                data-lacking="true"
                aria-disabled="true"
              >{{ l.action }}</span>
            </div>
            <span class="text-[12px] text-ink-3" data-testid="token-actions-hint">
              only actions the role grants are offered<template v-if="tokenActionsFor.lacking.length">;
                <template v-for="(l, i) in tokenActionsFor.lacking" :key="l.action"><template v-if="i"> · </template><span class="font-mono">{{ l.action }}</span> needs <span class="font-mono">{{ l.needs || "—" }}</span></template></template>
            </span>
          </div>
          <div
            v-if="tokenOmitsRead"
            class="flex items-start gap-[9px] rounded-sm border border-degraded bg-degraded-weak px-3 py-[9px] text-[13px] text-degraded"
            data-testid="token-actions-warning"
          >
            <span aria-hidden="true">⚠</span>
            <div><b class="font-semibold">{{ TOKEN_ACTIONS_WARNING_LEAD }}</b> {{ TOKEN_ACTIONS_WARNING_REST }}</div>
          </div>
          <div v-if="tokenNameBound.error" class="text-[12.5px] text-down" data-testid="token-name-bound-error">{{ tokenNameBound.error }}</div>
          <div v-if="tokenFormError" class="text-[12.5px] text-down" data-testid="token-error">{{ tokenFormError }}</div>
          <div class="flex items-center gap-2">
            <button type="button" :disabled="!tokenForm.name.trim() || tokenNameBound.state === 'blocked' || tokenBusy" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" data-testid="token-create" @click="addToken">{{ tokenBusy ? "Issuing…" : "Issue" }}</button>
            <button type="button" class="h-[34px] rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong" @click="showTokenAdd = false">Cancel</button>
          </div>
        </div>
        <section class="overflow-hidden rounded border border-border bg-surface shadow-card">
          <table class="w-full text-[13px]">
            <thead>
              <tr class="text-[10.5px] uppercase tracking-[0.06em] text-ink-3">
                <th class="border-b border-border px-4 py-[10px] text-left">Name</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Scope</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Role</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Actions</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Created by</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Last used</th>
                <th class="border-b border-border px-4 py-[10px]"></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="t in tokens" :key="t.id" class="hover:bg-surface-2" data-testid="token-row" :data-name="t.name">
                <td class="border-b border-border px-4 py-[11px] font-medium">{{ t.name }}</td>
                <td class="border-b border-border px-4 py-[11px] text-ink-2">{{ projectName(t.project_id) }}</td>
                <td class="border-b border-border px-4 py-[11px]"><span class="rounded-full border border-border px-[9px] py-[2px] text-[11.5px] font-medium text-ink-2">{{ roleLabel(t.role) }}</span></td>
                <!-- The allow-list, READ-ONLY (D12: immutable after create; a different list is a new token). null = the role decides. -->
                <td class="border-b border-border px-4 py-[11px]" data-testid="token-actions-readonly" :data-mode="t.actions == null ? 'role' : 'list'">
                  <span v-if="t.actions == null" class="text-[12.5px] text-ink-3">role decides</span>
                  <span v-else-if="!t.actions.length" class="text-[12.5px] text-ink-3" title="an empty list allows nothing">none</span>
                  <span v-else class="flex flex-wrap gap-1">
                    <span v-for="a in t.actions" :key="a" class="inline-flex items-center rounded-[5px] border border-accent bg-accent-weak px-[7px] py-[2px] font-mono text-[10.5px] leading-[1.4] text-accent" data-testid="token-action-chip">{{ a }}</span>
                  </span>
                </td>
                <td class="border-b border-border px-4 py-[11px] font-mono text-[12px] text-ink-3">{{ t.created_by_email || "—" }}</td>
                <td class="border-b border-border px-4 py-[11px] text-ink-3">{{ t.last_used_at ? instantLabelShort(t.last_used_at) : "never" }}</td>
                <td class="border-b border-border px-4 py-[11px] text-right"><button v-if="canManageOrg" type="button" class="text-[12.5px] text-down hover:underline" @click="deleteToken(t)">Revoke</button></td>
              </tr>
              <tr v-if="!tokens.length && !loading"><td colspan="7" class="px-4 py-10 text-center text-[13px] text-ink-3">No tokens yet.</td></tr>
            </tbody>
          </table>
        </section>
      </template>

      <!-- ── Webhooks ── -->
      <template v-else-if="tab === 'webhooks' && !webhooksListFailed">
        <div class="mb-3 flex items-center justify-between">
          <div class="text-[13px] text-ink-3">{{ ws.orgName }} · {{ webhooks.length }} webhook(s)</div>
          <button v-if="canManageOrg" type="button" class="h-[32px] rounded-sm bg-accent px-[13px] text-[13px] font-medium text-accent-ink hover:bg-accent-2" @click="showWebhookAdd = !showWebhookAdd">Add webhook</button>
        </div>
        <div v-if="showWebhookAdd && canManageOrg" class="mb-5 flex flex-col gap-3 rounded border border-border bg-surface p-4 shadow-card">
          <div class="grid grid-cols-[1fr_220px] gap-3 max-[720px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]">
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">URL</span>
              <input v-model="webhookForm.url" type="text" placeholder="https://receiver.example/cerbix" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent" />
            </label>
            <label class="flex flex-col gap-[6px]">
              <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Scope</span>
              <select v-model="webhookForm.project_id" class="rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent">
                <option value="">Org-wide</option>
                <option v-for="p in ws.projects" :key="p.id" :value="p.id">{{ p.name || p.slug }}</option>
              </select>
            </label>
          </div>
          <p class="text-[12px] text-ink-3">A signing secret is generated and shown once; deliveries carry an <code class="font-mono">X-Cerbix-Signature</code> HMAC header.</p>
          <div v-if="webhookURLBound.error" class="text-[12.5px] text-down" data-testid="webhook-url-bound-error">{{ webhookURLBound.error }}</div>
          <div v-if="webhookFormError" class="text-[12.5px] text-down">{{ webhookFormError }}</div>
          <div class="flex items-center gap-2">
            <button type="button" :disabled="!webhookForm.url.trim() || webhookURLBound.state === 'blocked' || webhookBusy" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="addWebhook">{{ webhookBusy ? "Creating…" : "Create" }}</button>
            <button type="button" class="h-[34px] rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong" @click="showWebhookAdd = false">Cancel</button>
          </div>
        </div>
        <section class="overflow-hidden rounded border border-border bg-surface shadow-card">
          <table class="w-full text-[13px]">
            <thead>
              <tr class="text-[10.5px] uppercase tracking-[0.06em] text-ink-3">
                <th class="border-b border-border px-4 py-[10px] text-left">URL</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Scope</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Created by</th>
                <th class="border-b border-border px-4 py-[10px] text-left">Status</th>
                <th class="border-b border-border px-4 py-[10px]"></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="h in webhooks" :key="h.id" class="hover:bg-surface-2">
                <td class="border-b border-border px-4 py-[11px] font-mono text-[12px] text-ink-2">{{ h.url }}</td>
                <td class="border-b border-border px-4 py-[11px] text-ink-2">{{ projectName(h.project_id) }}</td>
                <td class="border-b border-border px-4 py-[11px] font-mono text-[12px] text-ink-3">{{ h.created_by_email || "—" }}</td>
                <td class="border-b border-border px-4 py-[11px]">
                  <button
                    v-if="canManageOrg"
                    type="button"
                    class="inline-flex h-[19px] w-[34px] items-center rounded-full transition-colors"
                    :class="h.enabled ? 'bg-up' : 'bg-border-strong'"
                    :title="h.enabled ? 'Click to pause deliveries' : 'Paused — click to resume'"
                    :aria-label="h.enabled ? 'Disable webhook' : 'Enable webhook'"
                    @click="toggleWebhook(h)"
                  ><span class="block h-[15px] w-[15px] rounded-full bg-white transition-transform" :class="h.enabled ? 'translate-x-[17px]' : 'translate-x-[2px]'"></span></button>
                  <span v-else class="text-ink-2">{{ h.enabled ? "enabled" : "disabled" }}</span>
                </td>
                <td class="border-b border-border px-4 py-[11px] text-right"><button v-if="canManageOrg" type="button" class="text-[12.5px] text-down hover:underline" @click="deleteWebhook(h)">Delete</button></td>
              </tr>
              <tr v-if="!webhooks.length && !loading"><td colspan="5" class="px-4 py-10 text-center text-[13px] text-ink-3">No webhooks yet.</td></tr>
            </tbody>
          </table>
        </section>
      </template>

      <!-- ── Phone (FR-041a §4.2) ── -->
      <PhonePanel v-else-if="tab === 'phone'" @open-tab="openTab" />

      <!-- ── Security (2FA) ── -->
      <template v-else-if="tab === 'security'">
        <div class="mb-3 text-[13px] text-ink-3">Password and two-factor authentication for your account.</div>

        <!-- not a local account: password + 2FA are handled by the identity provider -->
        <section v-if="!isLocalAccount" class="rounded border border-border bg-surface p-5 text-[13px] text-ink-3 shadow-card">
          You sign in through your organization's identity provider. Your password and two-factor authentication are managed there, not in cerbix.
        </section>

        <template v-else>
          <!-- change password -->
          <section class="mb-4 rounded border border-border bg-surface p-5 shadow-card">
            <h2 class="text-[13px] font-semibold">Change password</h2>
            <p class="mt-[2px] text-[12px] text-ink-3">At least 8 characters. You'll stay signed in on this device.</p>
            <form class="mt-4 flex max-w-[360px] flex-col gap-3" @submit.prevent="changePassword">
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Current password</span>
                <input v-model="pw.current" type="password" autocomplete="current-password" class="h-10 rounded-sm border border-border bg-surface-2 px-3 text-[13px] outline-none focus:border-accent" />
              </label>
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">New password</span>
                <input v-model="pw.next" type="password" autocomplete="new-password" class="h-10 rounded-sm border border-border bg-surface-2 px-3 text-[13px] outline-none focus:border-accent" />
              </label>
              <label class="flex flex-col gap-[6px]">
                <span class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Confirm new password</span>
                <input v-model="pw.confirm" type="password" autocomplete="new-password" class="h-10 rounded-sm border border-border bg-surface-2 px-3 text-[13px] outline-none focus:border-accent" />
              </label>
              <div v-if="pwError" class="text-[12.5px] text-down">{{ pwError }}</div>
              <div v-if="pwDone" class="text-[12.5px] text-up">Password changed.</div>
              <div>
                <button type="submit" :disabled="!pw.current || !pw.next || pwBusy" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50">{{ pwBusy ? "Saving…" : "Update password" }}</button>
              </div>
            </form>
          </section>

          <!-- recovery codes shown once after enabling -->
          <div v-if="recoveryCodes.length" class="mb-4 rounded border border-accent/40 bg-accent-weak p-4">
            <div class="text-[12px] font-semibold text-accent">Recovery codes — shown once, store them safely</div>
            <p class="mt-1 text-[12px] text-ink-2">Each code works a single time if you lose your authenticator. They won't be shown again.</p>
            <div class="mt-3 grid grid-cols-2 gap-2 max-[520px]:grid-cols-1">
              <code v-for="c in recoveryCodes" :key="c" class="rounded-sm border border-border bg-surface px-3 py-[7px] text-center font-mono text-[13px] tracking-[0.15em]">{{ c }}</code>
            </div>
            <div class="mt-3 flex gap-2">
              <button type="button" class="h-[32px] rounded-sm border border-border px-3 text-[13px] text-ink-2 hover:border-border-strong" @click="copy(recoveryCodes.join('\n'))">Copy all</button>
              <button type="button" class="h-[32px] rounded-sm border border-border px-3 text-[13px] text-ink-2 hover:border-border-strong" @click="recoveryCodes = []">I've saved them</button>
            </div>
          </div>

          <section class="rounded border border-border bg-surface p-5 shadow-card">
            <!-- enabled state -->
            <template v-if="session.totpEnabled">
              <div class="flex items-center gap-2">
                <span class="inline-flex items-center gap-[6px] rounded-full border border-up/40 bg-up/10 px-[9px] py-[2px] text-[11.5px] font-medium text-up">
                  <span class="h-[7px] w-[7px] rounded-full bg-up"></span> Two-factor is on
                </span>
              </div>
              <p class="mt-3 text-[13px] text-ink-3">You'll be asked for a code from your authenticator app each time you sign in.</p>
              <div v-if="!showDisable" class="mt-4">
                <button type="button" class="h-[34px] rounded-sm border border-border px-4 text-[13px] text-down hover:border-down/50" @click="showDisable = true; totpError = ''">Disable two-factor</button>
              </div>
              <div v-else class="mt-4 flex max-w-[360px] flex-col gap-2">
                <label class="text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3">Confirm your password to disable</label>
                <input v-model="disablePassword" type="password" autocomplete="current-password" class="h-10 rounded-sm border border-border bg-surface-2 px-3 text-[13px] outline-none focus:border-accent" @keyup.enter="disableTotp" />
                <div v-if="totpError" class="text-[12.5px] text-down">{{ totpError }}</div>
                <div class="flex gap-2">
                  <button type="button" :disabled="!disablePassword || totpBusy" class="h-[34px] rounded-sm bg-down px-4 text-[13px] font-medium text-white hover:opacity-90 disabled:opacity-50" @click="disableTotp">{{ totpBusy ? "Disabling…" : "Disable" }}</button>
                  <button type="button" class="h-[34px] rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong" @click="showDisable = false; disablePassword = ''">Cancel</button>
                </div>
              </div>
            </template>

            <!-- disabled → enroll flow -->
            <template v-else>
              <div v-if="totpStep === 'idle'">
                <p class="text-[13px] text-ink-3">Add a second step at sign-in using an authenticator app (Google Authenticator, 1Password, Aegis…).</p>
                <button type="button" :disabled="totpBusy" class="mt-4 h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="startEnroll">{{ totpBusy ? "Starting…" : "Enable two-factor" }}</button>
              </div>

              <div v-else-if="totpStep === 'confirming'" class="flex max-w-[420px] flex-col gap-3">
                <div>
                  <div class="text-[12px] font-semibold text-ink-2">1 · Add this secret to your authenticator</div>
                  <p class="mt-1 text-[12px] text-ink-3">Scan the setup link or type the secret manually.</p>
                  <div class="mt-2 flex items-center gap-2">
                    <code class="min-w-0 flex-1 truncate rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[13px] tracking-[0.15em]">{{ totpSecret }}</code>
                    <button type="button" class="h-[34px] rounded-sm border border-border px-3 text-[13px] text-ink-2 hover:border-border-strong" @click="copy(totpSecret)">Copy</button>
                  </div>
                  <a :href="totpUri" class="mt-2 inline-block text-[12px] font-medium text-accent hover:underline">Open in authenticator app</a>
                </div>
                <div>
                  <div class="text-[12px] font-semibold text-ink-2">2 · Enter the current 6-digit code</div>
                  <input v-model="totpCode" inputmode="numeric" placeholder="123456" class="mt-2 h-10 w-[180px] rounded-sm border border-border bg-surface-2 px-3 font-mono text-[15px] tracking-[0.3em] outline-none focus:border-accent" @keyup.enter="confirmEnable" />
                </div>
                <div v-if="totpError" class="text-[12.5px] text-down">{{ totpError }}</div>
                <div class="flex gap-2">
                  <button type="button" :disabled="!totpCode.trim() || totpBusy" class="h-[34px] rounded-sm bg-accent px-4 text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" @click="confirmEnable">{{ totpBusy ? "Verifying…" : "Verify & enable" }}</button>
                  <button type="button" class="h-[34px] rounded-sm border border-border px-4 text-[13px] text-ink-2 hover:border-border-strong" @click="cancelEnroll">Cancel</button>
                </div>
              </div>
            </template>
          </section>
        </template>
      </template>
        </div><!-- /content column -->
      </div><!-- /settings grid -->
    </div>
  </AppShell>
</template>
