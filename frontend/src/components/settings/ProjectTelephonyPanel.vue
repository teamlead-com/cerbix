<script setup lang="ts">
// FR-041c §6.5 — Settings → Project → Telephony (mock §10: 10a–10k). One tab, two shapes: without a
// block of its own the project's phone alerts go through the instance's provider and the tab says so
// from `effective` (10a, 10a-2, 10a-3) with the project's usage; with one — or while its admin fills
// the first one in (10c) — it is the instance card's grammar minus Public base URL, with the
// project's own storm limits, monthly limits, inbound addresses, removal and test SMS (10c–10i).
//
// Who sees what (§6.5, §9, O5): `project:manage` reads `own` and gets the form; `project:write`
// reads `effective` only — a pill and a status line, no form, no provider, no figure (10b); a
// reader without `project:write` sees the usage alone (the read answers 403 and is not asked). Every
// state is the server's: `effective` and `own` of the read, the instance's switch from `/me` where
// `effective` cannot tell whose switch is off, and the usage read. Refusals are the server's
// sentence under the action that failed (rulings 8 and 9) — except a storm or monthly limit that is
// not one, which the browser refuses before anything is sent (a 400 on a limit carries no `reason`).
// A storm limit left empty is the instance's, read at delivery, and is sent as 0 (§6.5).
//
// The form duplicates the instance card's (TelephonyPanel.vue) on purpose: that card is edited by
// another part of this feature, and the shared logic lives in lib/phone.ts, lib/phoneQuota.ts and
// lib/projectTelephony.ts.
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { api } from "@/api/client";
import { refused, unread } from "@/lib/apiResult";
import type { components } from "@/api/schema";
import PhoneQuotaLimitsFields from "@/components/settings/PhoneQuotaLimitsFields.vue";
import PhoneQuotaUsage from "@/components/settings/PhoneQuotaUsage.vue";
import TelephonyInboundCard from "@/components/settings/TelephonyInboundCard.vue";
import {
  type TelephonyTestSMSResult,
  type TestSmsMessage,
  parseHeaderLines,
  phoneErrorMessage,
  phoneErrorReason,
  testSmsMessage,
} from "@/lib/phone";
import {
  type PhoneQuotaUsage as Usage,
  QUOTA_LIMIT_NOT_SAVED,
  parseQuotaLimit,
  quotaLimitText,
  quotaMinutesHint,
} from "@/lib/phoneQuota";
import {
  PROJECT_TEST_NOTE,
  STORM_LIMIT_NOT_SAVED,
  type ProjectTelephonyRead,
  type ProjectTelephonyView,
  type SaveCause,
  type ServiceWithoutRoute,
  adminPill,
  editorPill,
  effectiveStatusLine,
  groupServices,
  instanceOn as instanceOnOf,
  instanceProviderText,
  isMessagingService,
  parseStormLimit,
  projectTestState,
  removalUsedText,
  saveCause,
  stormFromView,
  stormLimitError,
  unroutableWords,
  warningsSuffix,
} from "@/lib/projectTelephony";
import { useSession } from "@/stores/session";

type SetBody = components["schemas"]["SetProjectTelephony"];
type Inbound = components["schemas"]["TelephonyInbound"];
type Provider = "twilio" | "generic_http";
type Method = "POST" | "PUT";
type ContentType = "application/json" | "application/x-www-form-urlencoded";
type Encoding = "transliterate" | "unicode";

const props = defineProps<{
  projectId: string;
  /** project:write — reads `effective` (10b). */
  canWrite: boolean;
  /** project:manage — reads `own`, edits the block (10a, 10c–10i). */
  canManage: boolean;
}>();
const emit = defineEmits<{ (e: "open-tab", key: string): void }>();

const session = useSession();

// ── Words more than one place uses ──────────────────────────────────────────────────────────────
// 10h: the project admin may be neither a global admin nor able to set the key, so the sentence
// names the server's administrator, not Administration → Telephony.
const KEY_MISSING_LEAD = "A provider account needs an encryption key, and this server has none.";
const KEY_MISSING_REST =
  "cerbix keeps provider credentials only encrypted. The server's administrator sets security.encryption_key and restarts; this form opens once the key is there.";
const TEMPLATE_NOTE = "Not saved: the body template has a placeholder outside a value.";
const HEADERS_CONFLICT_NOTE =
  "Not saved: remove the stored headers or type new ones, not both. To replace them, type the new headers and leave “Remove stored headers” off.";

// ── The form ────────────────────────────────────────────────────────────────────────────────────
interface Form {
  enabled: boolean;
  provider: Provider;
  twilio: { account_sid: string; auth_token: string; from: string };
  generic: {
    method: Method;
    url: string;
    content_type: ContentType;
    headers: string;
    headers_clear: boolean;
    body_template: string;
    from: string;
    response_code_field: string;
  };
  voice_language: string;
  sms_encoding: Encoding;
  sms_max_segments: number;
  /** The block's storm limits as typed: "" is the instance's limit, sent as 0 (§6.5). */
  storm: { per_incident_per_hour: string; per_number_per_hour: string };
  /** The block's monthly limits as typed: "" is no limit (§4.1). */
  quota: { sms: string; minutes: string };
}

/** The form a block opens as; a first block (10c) starts switched off with §4.1's defaults. */
function formFromOwn(v: ProjectTelephonyView | null): Form {
  const tw = v?.twilio ?? {};
  const g = v?.generic_http ?? {};
  return {
    enabled: v?.enabled === true,
    provider: v?.provider === "generic_http" ? "generic_http" : "twilio",
    twilio: { account_sid: tw.account_sid ?? "", auth_token: "", from: tw.from ?? "" },
    generic: {
      method: g.method === "PUT" ? "PUT" : "POST",
      url: g.url ?? "",
      content_type: g.content_type === "application/x-www-form-urlencoded" ? g.content_type : "application/json",
      headers: "",
      headers_clear: false,
      body_template: g.body_template ?? "",
      from: g.from ?? "",
      response_code_field: g.response_code_field ?? "",
    },
    voice_language: v?.voice_language || "en-US",
    sms_encoding: v?.sms_encoding === "unicode" ? "unicode" : "transliterate",
    sms_max_segments: v?.sms_max_segments && v.sms_max_segments >= 1 && v.sms_max_segments <= 4 ? v.sms_max_segments : 2,
    storm: stormFromView(v?.storm),
    quota: { sms: quotaLimitText(v?.quota_sms_segments), minutes: quotaLimitText(v?.quota_call_minutes) },
  };
}

// ── State ───────────────────────────────────────────────────────────────────────────────────────
const loading = ref(true);
const loadError = ref("");
const reading = ref(false);
const read = ref<ProjectTelephonyRead | null>(null);
const form = reactive<Form>(formFromOwn(null));
const baseline = ref(JSON.stringify(formFromOwn(null)));
/** 10c: the admin opened the form for a first block; nothing is stored until Save. */
const formOpen = ref(false);

const saving = ref(false);
const saved = ref(false);
const saveNote = ref("");
const saveNoteIsKey = ref(false);
const templateError = ref("");
const headersError = ref("");

interface Unroutable {
  mode: "save" | "remove";
  services: ServiceWithoutRoute[];
  total: number;
  cause: SaveCause;
  /** The refused body of a save, resent confirmed; null for a removal. */
  body: SetBody | null;
  formKey: string;
  serverSentence: string;
}
const unroutable = ref<Unroutable | null>(null);

const confirmingRemove = ref(false);
const removing = ref(false);
const removeError = ref("");

const testing = ref(false);
const testResult = ref<TestSmsMessage | null>(null);
const testError = ref("");
// A 409 of the test that a pre-state has words for: shown as that state even before the read or the
// session caught up.
const testRefusal = ref<"" | "off" | "no_number">("");

const usage = ref<Usage | null>(null);
const usageLoading = ref(false);
const usageFailed = ref(false);

// ── Derived ─────────────────────────────────────────────────────────────────────────────────────
const own = computed(() => read.value?.own ?? null);
/** "admin": the form and everything of the block; "editor": `effective` only; "reader": usage only. */
const shape = computed<"admin" | "editor" | "reader" | "failed">(() => {
  // A read that failed (not a 403) says so and offers Try again; it is never drawn as a reader's
  // page, which would tell an admin that the settings are "managed by its admins".
  if (props.canWrite && loadError.value) return "failed";
  if (!props.canWrite || !read.value) return "reader";
  // A block the read does not hand over (removed between two reads, or not ours to manage) is drawn
  // as an editor sees it: never as "the instance's provider".
  if (!props.canManage || (read.value.effective.own_block && !own.value)) return "editor";
  return "admin";
});
const showBlock = computed(() => shape.value === "admin" && (!!own.value || formOpen.value));
const keyMissing = computed(() => read.value?.effective.encryption_key_configured === false);
const instanceOn = computed(() => (read.value ? instanceOnOf(read.value, session.telephonyEnabled) : session.telephonyEnabled));
const pill = computed(() =>
  read.value ? adminPill(read.value, { formOpen: formOpen.value, meTelephonyEnabled: session.telephonyEnabled }) : null,
);
const readerPill = computed(() => (read.value ? editorPill(read.value.effective) : null));
const statusLine = computed(() => (read.value ? effectiveStatusLine(read.value.effective) : ""));
const providerText = computed(() => (read.value ? instanceProviderText(read.value.effective) : null));

const headersStored = computed(() => own.value?.generic_http?.headers_set === true);
const tokenStored = computed(() => own.value?.twilio?.auth_token_set === true);
const tokenUnreadable = computed(() => own.value?.twilio?.auth_token_unreadable === true);
const headersUnreadable = computed(() => own.value?.generic_http?.headers_unreadable === true);
const UNREADABLE_LABEL = "stored · cannot be read";
const UNREADABLE_PLACEHOLDER = "stored, but unreadable — type it again";
const tokenPlaceholder = computed(() =>
  tokenUnreadable.value ? UNREADABLE_PLACEHOLDER : tokenStored.value ? "•••••••• (unchanged)" : "auth token",
);
const headersPlaceholder = computed(() =>
  form.generic.headers_clear
    ? "Headers will be removed"
    : headersUnreadable.value
      ? UNREADABLE_PLACEHOLDER
      : headersStored.value
        ? "•••••••• (unchanged)"
        : "Authorization: Bearer …",
);
const dirty = computed(() => JSON.stringify(form) !== baseline.value);
/** A storm-limit field the browser refuses (§6.5): shown under it; Save then sends nothing. */
const stormIncidentError = computed(() => stormLimitError(form.storm.per_incident_per_hour));
const stormNumberError = computed(() => stormLimitError(form.storm.per_number_per_hour));
const formDisabled = computed(() => keyMissing.value || saving.value || removing.value);

const masked = computed(() => session.phone?.number_masked ?? "");
const testState = computed(() =>
  projectTestState({
    sending: testing.value,
    verified: session.phone?.verified === true && testRefusal.value !== "no_number",
    instanceOn: instanceOn.value && !(testRefusal.value === "off" && !session.telephonyEnabled),
    dirty: dirty.value,
    ownEnabled: own.value?.enabled === true && !(testRefusal.value === "off" && session.telephonyEnabled),
  }),
);
const testLabel = computed(() => {
  if (testState.value === "sending") return "Sending…";
  if (testState.value === "no_number" || !masked.value) return "Send test SMS";
  return `Send test SMS to ${masked.value}`;
});

// Usage: the limit's author is named to the admin only, and only while the instance sets it (10a;
// an editor does not see "who set the limit", 10b); a block's own limits read "this project" (10j-2).
const usageScopeLabel = computed(() => (shape.value === "admin" && own.value ? "this project" : ""));
const usageLimitNote = computed(() =>
  shape.value === "admin" && !own.value ? "set for each project by the instance's administrator" : "",
);
const usageSuffix = computed(() => (shape.value === "admin" ? warningsSuffix(usage.value) : ""));
const usedSms = computed(() => (usageFailed.value ? null : (usage.value?.sms_segments.used ?? null)));
const usedMinutes = computed(() => (usageFailed.value ? null : (usage.value?.call_minutes.used ?? null)));
const minutesHint = computed(() => quotaMinutesHint(own.value?.inbound?.state ?? null, "project"));
const removalUsed = computed(() => (usageFailed.value ? "" : removalUsedText(usage.value)));

const unroutableText = computed(() => {
  const u = unroutable.value;
  return u ? unroutableWords(u.mode, u.cause, u.total, u.serverSentence, !own.value) : null;
});
const unroutableGroups = computed(() => groupServices(unroutable.value?.services ?? []));
const unroutableMore = computed(() => {
  const u = unroutable.value;
  return u ? Math.max(0, u.total - u.services.length) : 0;
});

// ── The project a request belongs to ────────────────────────────────────────────────────────────
// A project is a tenant boundary: an answer for project A must never be drawn as project B's — a
// slow save would show A's block (and the next Save would write A's fields into B). Every request
// captures the project and a generation when it is sent; a project switch (or a change of role) and
// leaving the page move the generation on, and an answer, an error or a `finally` of an older one
// changes nothing. On a switch the previous project's state is dropped at once (review P2-2), before
// the new project's answer arrives: its block, form, baseline, usage, notes and confirmations.
let generation = 0;
interface RequestScope {
  pid: string;
  gen: number;
}
function beginRequest(): RequestScope {
  return { pid: props.projectId, gen: generation };
}
function isCurrent(r: RequestScope): boolean {
  return r.gen === generation && r.pid === props.projectId;
}
/** Moves the generation on: every request in flight, read or write, is dropped when it answers. */
function invalidateRequests() {
  generation += 1;
  readSeq += 1;
  usageSeq += 1;
}
/** The form a project without a read starts from: nothing of a previous project, no secret. */
function resetForm() {
  Object.assign(form, formFromOwn(null));
  baseline.value = JSON.stringify(form);
}
/** Everything the panel holds of one project, dropped at once on a switch and on leaving. */
function resetProjectState() {
  read.value = null;
  loadError.value = "";
  reading.value = false;
  resetForm();
  usage.value = null;
  usageFailed.value = false;
  usageLoading.value = false;
  loadedProject = "";
  saving.value = false;
  removing.value = false;
  testing.value = false;
  resetTransient();
}
function scopeChanged() {
  invalidateRequests();
  resetProjectState();
  void load();
}

// ── Load ────────────────────────────────────────────────────────────────────────────────────────
function applyRead(r: ProjectTelephonyRead) {
  read.value = r;
  Object.assign(form, formFromOwn(r.own));
  baseline.value = JSON.stringify(form);
}
/** No read to draw (403, a failure, no project:write): no block, and no form of an earlier read. */
function clearRead() {
  read.value = null;
  resetForm();
}

// A project switch, a removal and a save may overlap reads: only the newest answer is drawn.
let readSeq = 0;
async function loadRead() {
  const seq = ++readSeq;
  // A reader without project:write is answered 403: not asked, and not an error (10b).
  if (!props.projectId || !props.canWrite) {
    clearRead();
    loadError.value = "";
    return;
  }
  reading.value = true;
  try {
    const res = await api.GET("/api/v1/projects/{projectID}/telephony", {
      params: { path: { projectID: props.projectId } },
    });
    if (seq !== readSeq) return;
    loadError.value = "";
    // An answer without `effective` is not a read: drawing it would invent a state.
    if (res.data?.effective) {
      applyRead(res.data);
    } else if (res.response?.status === 403) {
      clearRead();
    } else {
      clearRead();
      loadError.value = phoneErrorMessage(res.error, "Could not load this project's phone settings.");
    }
  } catch {
    if (seq !== readSeq) return;
    clearRead();
    loadError.value = "Could not load this project's phone settings.";
  } finally {
    if (seq === readSeq) reading.value = false;
  }
}

/** Try again after a failed read: the read alone; the usage has its own Try again. */
async function retryRead() {
  if (reading.value) return;
  resetTransient();
  await loadRead();
}

/** The project's usage read (§9, project:read). A failure is "could not be read", never zero (10j-4). */
// The mount's read, a save's, a test's, a removal's and Try again may overlap: only the newest
// answer is drawn.
let usageSeq = 0;
async function loadUsage() {
  // Counted before the early return: a switch to no project still drops the last project's answer.
  const seq = ++usageSeq;
  if (!props.projectId) return;
  usageLoading.value = true;
  try {
    const res = await api.GET("/api/v1/projects/{projectID}/telephony/usage", {
      params: { path: { projectID: props.projectId } },
    });
    if (seq !== usageSeq) return;
    if (!unread(res) && res.data?.sms_segments && res.data.call_minutes) {
      usage.value = res.data;
      usageFailed.value = false;
    } else {
      usage.value = null;
      usageFailed.value = true;
    }
  } catch {
    if (seq !== usageSeq) return;
    usage.value = null;
    usageFailed.value = true;
  } finally {
    if (seq === usageSeq) usageLoading.value = false;
  }
}

function resetTransient() {
  formOpen.value = false;
  unroutable.value = null;
  confirmingRemove.value = false;
  removeError.value = "";
  testResult.value = null;
  testError.value = "";
  testRefusal.value = "";
  clearNotes();
}

let loadedProject = "";
async function load() {
  const gen = generation;
  loading.value = true;
  resetTransient();
  // Another project's figures are never drawn while this one's are read.
  if (loadedProject !== props.projectId) {
    usage.value = null;
    usageFailed.value = false;
    loadedProject = props.projectId;
  }
  try {
    await Promise.all([loadRead(), loadUsage()]);
  } finally {
    // A previous project's load never ends the current one's "Loading…".
    if (gen === generation) loading.value = false;
  }
}

// ── 10c: open and close the first block's form ─────────────────────────────────────────────────
function openForm() {
  resetTransient();
  Object.assign(form, formFromOwn(null));
  baseline.value = JSON.stringify(form);
  formOpen.value = true;
}
function cancelForm() {
  resetTransient();
  Object.assign(form, formFromOwn(own.value));
  baseline.value = JSON.stringify(form);
}

// ── Save ────────────────────────────────────────────────────────────────────────────────────────
type QuotaKey = "quota_sms_segments" | "quota_call_minutes";

/** The limits the form changed (omitted keeps, null removes); null when a field is not a limit. */
function quotaBody(): Partial<Record<QuotaKey, number | null>> | null {
  const fields: [QuotaKey, string][] = [
    ["quota_sms_segments", form.quota.sms],
    ["quota_call_minutes", form.quota.minutes],
  ];
  const out: Partial<Record<QuotaKey, number | null>> = {};
  for (const [key, text] of fields) {
    const p = parseQuotaLimit(text);
    if (!p.ok) return null;
    if (p.value !== (own.value?.[key] ?? null)) out[key] = p.value;
  }
  return out;
}

/** The storm limits as sent: an empty field is 0, the instance's limit (§6.5); null when a field is not a limit. */
function stormBody(): { per_incident_per_hour: number; per_number_per_hour: number } | null {
  const incident = parseStormLimit(form.storm.per_incident_per_hour);
  const number = parseStormLimit(form.storm.per_number_per_hour);
  if (!incident.ok || !number.ok) return null;
  return { per_incident_per_hour: incident.value, per_number_per_hour: number.value };
}

/** The whole block, from the form: both provider blocks travel; a secret only when typed. */
function buildBody(
  headers: Record<string, string>,
  storm: NonNullable<ReturnType<typeof stormBody>>,
  quota: Partial<Record<QuotaKey, number | null>>,
): SetBody {
  const twilio: NonNullable<SetBody["twilio"]> = { account_sid: form.twilio.account_sid, from: form.twilio.from };
  if (form.twilio.auth_token.trim()) twilio.auth_token = form.twilio.auth_token;
  const g = form.generic;
  const generic: NonNullable<SetBody["generic_http"]> = {
    method: g.method,
    url: g.url,
    content_type: g.content_type,
    body_template: g.body_template,
    from: g.from,
    response_code_field: g.response_code_field,
  };
  if (form.provider === "generic_http") {
    if (g.headers_clear) generic.headers_clear = true;
    else if (Object.keys(headers).length) generic.headers = headers;
  }
  return {
    enabled: form.enabled,
    provider: form.provider,
    twilio,
    generic_http: generic,
    voice_language: form.voice_language,
    sms_encoding: form.sms_encoding,
    sms_max_segments: Number(form.sms_max_segments),
    storm,
    ...quota,
  };
}

function clearNotes() {
  saved.value = false;
  saveNote.value = "";
  saveNoteIsKey.value = false;
  templateError.value = "";
  headersError.value = "";
}

async function save() {
  if (keyMissing.value || saving.value) return;
  clearNotes();
  unroutable.value = null;
  confirmingRemove.value = false;
  let headers: Record<string, string> = {};
  if (form.provider === "generic_http" && !form.generic.headers_clear) {
    const parsed = parseHeaderLines(form.generic.headers);
    if (!parsed.ok) {
      headersError.value = `Line ${parsed.line} is not a header: write one “Name: value” per line.`;
      return;
    }
    headers = parsed.headers;
  }
  const storm = stormBody();
  if (!storm) {
    saveNote.value = STORM_LIMIT_NOT_SAVED;
    return;
  }
  const quota = quotaBody();
  if (!quota) {
    saveNote.value = QUOTA_LIMIT_NOT_SAVED;
    return;
  }
  // Before a first block, `effective` is the instance's: saving one switched off while the instance is
  // on is switching this project off.
  const cause = saveCause(
    { own: own.value, instanceEnabled: read.value?.effective.enabled === true },
    { enabled: form.enabled, provider: form.provider, twilioFrom: form.twilio.from },
  );
  await send(buildBody(headers, storm, quota), cause, JSON.stringify(form));
}

async function send(body: SetBody, cause: SaveCause, formKey: string) {
  const req = beginRequest();
  saving.value = true;
  try {
    const res = await api.PUT("/api/v1/projects/{projectID}/telephony", {
      params: { path: { projectID: req.pid } },
      body,
    });
    if (!isCurrent(req)) return;
    if (!refused(res) && res.data) {
      unroutable.value = null;
      testRefusal.value = "";
      testResult.value = null;
      testError.value = "";
      formOpen.value = false;
      applyRead(res.data);
      saved.value = true;
      // A changed limit changes the read-out's limits and warnings (§6.1): read it again.
      void loadUsage();
      return;
    }
    const err = res.error as unknown;
    switch (phoneErrorReason(err) as string) {
      case "services_without_route": {
        const e = err as components["schemas"]["ServicesWithoutRouteError"];
        unroutable.value = {
          mode: "save",
          services: e.services_without_route ?? [],
          total: e.services_without_route_total ?? e.services_without_route?.length ?? 0,
          cause,
          body,
          formKey,
          serverSentence: phoneErrorMessage(err, ""),
        };
        if (JSON.stringify(form) !== formKey) unroutable.value = null;
        return;
      }
      case "encryption_key_missing":
        saveNoteIsKey.value = true;
        saveNote.value = `${KEY_MISSING_LEAD} ${KEY_MISSING_REST}`;
        return;
      case "template_invalid":
        templateError.value = phoneErrorMessage(err, "The body template was refused.");
        saveNote.value = TEMPLATE_NOTE;
        return;
      case "headers_conflict":
        saveNote.value = HEADERS_CONFLICT_NOTE;
        return;
      default:
        saveNote.value = phoneErrorMessage(err, "Could not save.");
    }
  } catch {
    if (isCurrent(req)) saveNote.value = "Could not save.";
  } finally {
    if (isCurrent(req)) saving.value = false;
  }
}

/** "Switch anyway" / "Turn off anyway" / "Remove anyway": the refused request again, confirmed. */
async function confirmUnroutable() {
  const u = unroutable.value;
  if (!u || saving.value || removing.value) return;
  if (u.mode === "remove") {
    await remove(true);
    return;
  }
  clearNotes();
  if (u.body) await send({ ...u.body, confirm_unroutable: true }, u.cause, u.formKey);
}

/** "Keep Twilio" / "Keep phone alerts on" / "Keep this project's provider": nothing is sent. On a
 *  first block there is no stored From to go back to: its "Cancel" leaves the typed From alone. */
function keepUnroutable() {
  const u = unroutable.value;
  if (!u) return;
  if (u.mode === "remove") confirmingRemove.value = false;
  else if (u.cause === "off") form.enabled = true;
  else if (u.cause === "gateway") form.provider = "twilio";
  else if (u.cause === "messaging" && own.value) form.twilio.from = own.value.twilio?.from ?? "";
  unroutable.value = null;
}

// A save's warning answers ONE body: any change of the form withdraws it. Every change clears "✓ Saved".
watch(
  form,
  () => {
    if (unroutable.value?.mode === "save" && JSON.stringify(form) !== unroutable.value.formKey) unroutable.value = null;
    if (saved.value && dirty.value) saved.value = false;
  },
  { deep: true },
);
watch(() => form.generic.body_template, () => (templateError.value = ""));
watch(() => form.generic.headers, () => (headersError.value = ""));

function removeHeaders() {
  form.generic.headers = "";
  form.generic.headers_clear = true;
}
function undoRemoveHeaders() {
  form.generic.headers_clear = false;
}

// ── 10g-2: remove the block ─────────────────────────────────────────────────────────────────────
function askRemove() {
  clearNotes();
  unroutable.value = null;
  removeError.value = "";
  confirmingRemove.value = true;
}
function cancelRemove() {
  confirmingRemove.value = false;
}

async function remove(confirmed: boolean) {
  if (removing.value) return;
  const req = beginRequest();
  removing.value = true;
  removeError.value = "";
  try {
    const res = await api.DELETE("/api/v1/projects/{projectID}/telephony", {
      params: { path: { projectID: req.pid }, query: confirmed ? { confirm_unroutable: true } : undefined },
    });
    if (!isCurrent(req)) return;
    const status = res.response?.status ?? 0;
    if (!refused(res)) {
      await load(); // ends on 10a: the project is back on the instance's provider
      return;
    }
    if (status === 404) {
      await load(); // removed meanwhile: there is no block to remove
      return;
    }
    const err = res.error as unknown;
    if ((phoneErrorReason(err) as string) === "services_without_route") {
      const e = err as components["schemas"]["ServicesWithoutRouteError"];
      unroutable.value = {
        mode: "remove",
        services: e.services_without_route ?? [],
        total: e.services_without_route_total ?? e.services_without_route?.length ?? 0,
        cause: "other",
        body: null,
        formKey: "",
        serverSentence: phoneErrorMessage(err, ""),
      };
      return;
    }
    removeError.value = phoneErrorMessage(err, "Could not remove this project's provider.");
  } catch {
    if (isCurrent(req)) removeError.value = "Could not remove this project's provider.";
  } finally {
    if (isCurrent(req)) removing.value = false;
  }
}

// ── Regenerate's answer replaces `inbound` alone ────────────────────────────────────────────────
// The card drops an answer that comes back after it was unmounted or after its project changed; the
// card is unmounted on every project switch (the panel reloads), so a stale answer never gets here.
function setInbound(inbound: Inbound, projectId?: string) {
  if (projectId !== undefined && projectId !== props.projectId) return;
  const r = read.value;
  if (r?.own) read.value = { ...r, own: { ...r.own, inbound } };
}

// ── 10i: the project's test SMS ─────────────────────────────────────────────────────────────────
async function sendTest() {
  if (testState.value !== "ready") return;
  const req = beginRequest();
  testing.value = true;
  testResult.value = null;
  testError.value = "";
  try {
    const res = await api.POST("/api/v1/projects/{projectID}/telephony/test-sms", {
      params: { path: { projectID: req.pid } },
    });
    if (!isCurrent(req)) return;
    if (!refused(res) && res.data) {
      testResult.value = testSmsMessage(
        res.data as TelephonyTestSMSResult,
        own.value?.provider ?? "",
        own.value?.generic_http?.response_code_field ?? "",
      );
      // An answered test spends a segment of this project's SMS limit (10i): read the usage again.
      void loadUsage();
      return;
    }
    const err = res.error as unknown;
    const reason = phoneErrorReason(err);
    if (reason === "telephony_disabled") {
      // The instance's switch or the block's: /me says which, and the project's read redraws the
      // pill, the switch and the master-switch box to match the note.
      testRefusal.value = "off";
      await Promise.all([session.fetchMe(), loadRead()]);
    } else if (reason === "no_verified_number") {
      testRefusal.value = "no_number";
      await session.fetchMe();
    } else if (reason === "quota_exceeded") {
      // The server's sentence carries the figures and the reset; the button stays enabled.
      testError.value = `Not sent: ${phoneErrorMessage(err, "this project's SMS limit for this month is reached.")}`;
    } else {
      testError.value = phoneErrorMessage(err, "Could not send the test SMS.");
    }
  } catch {
    if (isCurrent(req)) testError.value = "Could not send the test SMS.";
  } finally {
    if (isCurrent(req)) testing.value = false;
  }
}

function openPhoneTab() {
  emit("open-tab", "phone");
}

onMounted(load);
watch(() => [props.projectId, props.canWrite, props.canManage], scopeChanged);
// Leaving the page (P3-1): typed secrets are blanked, the read with its inbound addresses is
// dropped, and every request in flight is invalidated, so a late answer refills nothing.
onBeforeUnmount(() => {
  invalidateRequests();
  resetProjectState();
});

// ── Classes (the instance card's) ───────────────────────────────────────────────────────────────
const LABEL = "text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-3";
const INPUT =
  "rounded-sm border border-border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent disabled:opacity-55";
const SELECT =
  "rounded-sm border border-border bg-surface-2 px-3 py-2 text-[13px] outline-none focus:border-accent disabled:opacity-55";
/** INPUT without its border colour, for a field that turns red when refused (the quota fields' way). */
const INPUT_FIELD =
  "rounded-sm border bg-surface-2 px-3 py-2 font-mono text-[12.5px] outline-none focus:border-accent disabled:opacity-55";
const OPT = "ml-1 font-normal normal-case text-ink-3";
const HINT = "text-[11.5px] leading-[1.45] text-ink-3";
const SUBHEAD = "border-t border-border pt-[14px] text-[11px] font-semibold uppercase tracking-[0.07em] text-ink-2";
const QUIET = "rounded border border-border bg-surface-2 px-3 py-[9px] text-[12.5px] leading-[1.55] text-ink-2";
const BTN_SEC =
  "h-[30px] rounded-sm border border-border px-[12px] text-[12.5px] text-ink-2 hover:border-border-strong disabled:opacity-50";
const PILL_ON = "bg-up-weak text-up";
const PILL_OFF = "bg-inset text-ink-3";
</script>

<template>
  <div v-if="loading" class="text-[13px] text-ink-3">Loading…</div>
  <!-- No project (an organization without projects, or the workspace still resolving): nothing is
       read, so the usage would wait for an answer that never comes. -->
  <div v-else-if="!projectId" class="text-[13px] text-ink-3" data-testid="project-telephony-no-project">Select a project to manage its phone settings.</div>
  <section v-else class="flex flex-col gap-4 rounded border border-border bg-surface p-[18px] shadow-card" data-testid="project-telephony-panel">
    <div class="flex items-center justify-between gap-3">
      <h2 class="text-[14px] font-semibold" data-testid="project-telephony-title">{{ showBlock ? "This project's own provider" : "Phone alerts for this project" }}</h2>
      <span v-if="shape === 'admin' && pill" class="whitespace-nowrap rounded-full px-[10px] py-[3px] text-[11.5px] font-medium" :class="pill.on ? PILL_ON : PILL_OFF" data-testid="project-telephony-pill">{{ pill.text }}</span>
    </div>

    <!-- ── The read failed (not a 403): its error and Try again; the usage stays ── -->
    <template v-if="shape === 'failed'">
      <div class="flex flex-wrap items-center gap-x-3 gap-y-2 rounded border border-down/40 bg-down-weak p-3 text-[12.5px] text-down" data-testid="project-telephony-load-error">
        <span class="min-w-0 flex-1" data-testid="project-telephony-load-error-text">{{ loadError }}</span>
        <button type="button" :disabled="reading" class="h-[26px] rounded-sm border border-border bg-surface px-[10px] text-[12px] text-ink-2 hover:border-border-strong disabled:opacity-50" data-testid="project-telephony-load-retry" @click="retryRead">{{ reading ? "Reading…" : "Try again" }}</button>
      </div>
      <PhoneQuotaUsage :usage="usage" :loading="usageLoading" :failed="usageFailed" scope="project" :show-warnings="false" testid="project-telephony-usage" @retry="loadUsage" />
    </template>

    <!-- ── 10b: an editor reads `effective`; a reader reads the usage only ── -->
    <template v-else-if="shape !== 'admin'">
      <div v-if="shape === 'editor' && readerPill" class="flex flex-wrap items-center gap-x-[10px] gap-y-2" data-testid="project-telephony-status">
        <span class="whitespace-nowrap rounded-full px-[10px] py-[3px] text-[11.5px] font-medium" :class="readerPill.on ? PILL_ON : PILL_OFF" data-testid="project-telephony-pill">{{ readerPill.text }}</span>
        <span class="text-[12.5px] text-ink-3" data-testid="project-telephony-status-line">{{ statusLine }}</span>
      </div>
      <PhoneQuotaUsage :usage="usage" :loading="usageLoading" :failed="usageFailed" scope="project" :show-warnings="false" testid="project-telephony-usage" @retry="loadUsage" />
      <p class="text-[12.5px] text-ink-3" data-testid="project-telephony-managed">This project's phone settings are managed by its admins.</p>
    </template>

    <!-- ── 10a, 10a-2, 10a-3, 10k: the project on the instance's provider ── -->
    <template v-else-if="!showBlock">
      <p v-if="providerText" class="text-[12.5px] leading-[1.5] text-ink-3" data-testid="project-telephony-expl">{{ providerText }}</p>
      <div v-else :class="QUIET" data-testid="project-telephony-instance-off">Phone alerts are off for the instance, so this project's phone channels are not texted or called, and new ones cannot be created. A global admin turns them on under Administration → Telephony. A provider account of this project's own would not change this: the instance's switch is the master switch.</div>
      <div v-if="read?.effective.enabled && !read.effective.can_call" :class="QUIET" data-testid="project-telephony-sms-only">Phone alerts are on for the instance, <b class="font-semibold text-ink">SMS only</b>: its provider cannot place calls, so this project's Voice call channels are not called. Give this project its own provider account to call from it.</div>

      <div :class="SUBHEAD">Usage this month</div>
      <PhoneQuotaUsage :usage="usage" :loading="usageLoading" :failed="usageFailed" scope="project" :scope-label="usageScopeLabel" :limit-note="usageLimitNote" :warnings-suffix="usageSuffix" testid="project-telephony-usage" @retry="loadUsage" />
      <p v-if="usage && !usageFailed" :class="HINT" data-testid="project-telephony-counted">Counted here: this project's alerts and the codes sent to its fixed-number channels. The same alerts also count against the instance's own limits, which this page does not show.</p>

      <div class="flex flex-wrap items-center gap-3 border-t border-border pt-[14px]">
        <button type="button" :class="BTN_SEC" data-testid="project-telephony-open-form" @click="openForm">Use this project's own provider account</button>
        <span class="text-[12.5px] text-ink-3" data-testid="project-telephony-open-note">{{ read?.effective.enabled ? "Opens the form. Nothing changes until you save it." : "It can be stored now; it takes effect once phone alerts are on for the instance." }}</span>
      </div>
    </template>

    <!-- ── 10c–10i: the project's own block ── -->
    <template v-else>
      <!-- 10c: before the first save -->
      <p v-if="!own" class="text-[12.5px] leading-[1.5] text-ink-3" data-testid="project-telephony-block-expl">Alerts of this project are sent through this account instead of the instance's: it decides whether its phone channels can be created, whether Voice call channels can be called, and where replies to its messages arrive. Phone alerts must be on for the instance too — its switch is the master switch, and while it is off this project sends nothing. Its monthly limits count against this project only.</p>

      <!-- 10h -->
      <div v-if="keyMissing" class="rounded border border-down/40 bg-down-weak px-[13px] py-3 text-[12.5px] leading-[1.5] text-ink-2" data-testid="project-telephony-key-missing">
        <b class="font-semibold text-down">{{ KEY_MISSING_LEAD }}</b>
        cerbix keeps provider credentials only encrypted. The server's administrator sets <span class="font-mono">security.encryption_key</span> and restarts; this form opens once the key is there.
      </div>

      <!-- 10f: on here, off for the instance -->
      <div v-if="own && own.enabled && !instanceOn" class="rounded bg-degraded-weak px-[13px] py-3 text-[12.5px] leading-[1.5] text-ink-2" data-testid="project-telephony-master-off">
        <b class="font-semibold text-degraded">Phone alerts are off for the instance, so this project's are not in effect.</b>
        Its own settings stay stored and on, but nothing is texted or called through this project's account, and no phone channel can be created in it, until a global admin turns phone alerts on under Administration → Telephony. A phone channel stays a route only through a fallback channel. Alerts not phoned are recorded as “Phone alerts off” and go to the fallback, if there is one. The block stays editable: Save keeps it, and it takes effect when phone alerts are on for the instance again.
      </div>
      <!-- 10e: off here -->
      <div v-else-if="own && !own.enabled" :class="QUIET" data-testid="project-telephony-project-off">
        <template v-if="instanceOn">Phone alerts are on for the instance, but this project's own settings are off, which switches this project off.</template>
        <template v-else>This project's own settings are off, which switches this project off; phone alerts are off for the instance too.</template>
        Its phone channels are not texted or called; new ones cannot be created in this project; a phone channel stays a route only through a fallback channel. Alerts not phoned are recorded as “Phone alerts off” and go to the fallback, if there is one.
      </div>

      <fieldset :disabled="formDisabled" class="flex min-w-0 flex-col gap-4">
        <label class="inline-flex cursor-pointer items-center gap-[8px] text-[13px]"><input v-model="form.enabled" type="checkbox" class="h-[15px] w-[15px] accent-accent" data-testid="project-telephony-enabled" />Enable phone alerts for this project</label>

        <div class="flex flex-col gap-[6px]">
          <span :class="LABEL">Provider</span>
          <div class="flex flex-wrap gap-x-6 gap-y-2">
            <label class="inline-flex cursor-pointer items-start gap-[8px] text-[13px]">
              <input v-model="form.provider" type="radio" name="project-telephony-provider" value="twilio" class="mt-[3px] accent-accent" data-testid="project-telephony-provider-twilio" />
              <span>Twilio<span class="block text-[11.5px] text-ink-3">SMS and voice calls</span></span>
            </label>
            <label class="inline-flex cursor-pointer items-start gap-[8px] text-[13px]">
              <input v-model="form.provider" type="radio" name="project-telephony-provider" value="generic_http" class="mt-[3px] accent-accent" data-testid="project-telephony-provider-generic" />
              <span>Generic HTTP gateway<span class="block text-[11.5px] text-ink-3">SMS only, through a request you define — no voice calls</span></span>
            </label>
          </div>
        </div>

        <!-- Twilio -->
        <template v-if="form.provider === 'twilio'">
          <div class="grid grid-cols-3 gap-4 max-[760px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]"><span :class="LABEL">Account SID</span>
              <input v-model="form.twilio.account_sid" type="text" autocomplete="off" placeholder="AC…" :class="INPUT" data-testid="project-twilio-account-sid" /></label>
            <label class="flex flex-col gap-[6px]"><span :class="LABEL">Auth token<span v-if="tokenUnreadable" class="ml-1 font-normal normal-case text-down" data-testid="project-twilio-auth-token-stored">{{ UNREADABLE_LABEL }}</span><span v-else-if="tokenStored" class="ml-1 font-normal normal-case text-up" data-testid="project-twilio-auth-token-stored">✓ stored</span></span>
              <input v-model="form.twilio.auth_token" type="password" autocomplete="new-password" :placeholder="tokenPlaceholder" :class="INPUT" data-testid="project-twilio-auth-token" /></label>
            <label class="flex flex-col gap-[6px]"><span :class="LABEL">From</span>
              <input v-model="form.twilio.from" type="text" autocomplete="off" placeholder="E.164 number or MG…" :class="INPUT" data-testid="project-twilio-from" />
              <span :class="HINT">An E.164 number or a Messaging Service SID.</span></label>
          </div>
          <div v-if="isMessagingService(form.twilio.from)" class="rounded bg-inset px-[13px] py-[10px] text-[12.5px] leading-[1.5] text-ink-3" data-testid="project-telephony-messaging-note">
            <b class="font-semibold text-ink">SMS only.</b> A Messaging Service cannot place calls: a Voice call channel cannot be created in this project, and existing ones are not called while it is the From.
          </div>
        </template>

        <!-- Generic HTTP gateway -->
        <template v-else>
          <div class="rounded bg-inset px-[13px] py-[10px] text-[12.5px] leading-[1.5] text-ink-3" data-testid="project-telephony-gateway-note">
            <b class="font-semibold text-ink">SMS only.</b> A gateway cannot place calls: a Voice call channel cannot be created in this project, and existing ones are not called while this provider is in use.
          </div>
          <div class="grid grid-cols-[2fr_1fr] gap-4 max-[560px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]"><span :class="LABEL">URL</span>
              <input v-model="form.generic.url" type="text" autocomplete="off" placeholder="https://sms-gw.example.net/v2/messages" :class="INPUT" data-testid="project-generic-url" /></label>
            <label class="flex flex-col gap-[6px]"><span :class="LABEL">Method</span>
              <select v-model="form.generic.method" :class="SELECT" data-testid="project-generic-method"><option value="POST">POST</option><option value="PUT">PUT</option></select></label>
          </div>
          <label class="flex flex-col gap-[6px]"><span :class="LABEL">Content type</span>
            <select v-model="form.generic.content_type" :class="[SELECT, 'max-w-[320px]']" data-testid="project-generic-content-type">
              <option value="application/json">application/json</option>
              <option value="application/x-www-form-urlencoded">application/x-www-form-urlencoded</option>
            </select>
            <span :class="HINT">Fixes how placeholders are encoded: JSON string escaping, or form percent-encoding for <span class="font-mono">application/x-www-form-urlencoded</span>.</span></label>

          <div class="flex flex-col gap-[6px]">
            <label for="project-telephony-generic-headers" :class="LABEL">Headers<span v-if="headersUnreadable" class="ml-1 font-normal normal-case text-down" data-testid="project-generic-headers-stored">{{ UNREADABLE_LABEL }}</span><span v-else-if="headersStored" class="ml-1 font-normal normal-case text-up" data-testid="project-generic-headers-stored">✓ stored</span></label>
            <textarea
              id="project-telephony-generic-headers"
              v-model="form.generic.headers"
              rows="3"
              autocomplete="off"
              spellcheck="false"
              :disabled="form.generic.headers_clear || keyMissing"
              :placeholder="headersPlaceholder"
              :class="[INPUT, 'min-h-[60px]', headersError ? 'border-down' : '']"
              data-testid="project-generic-headers"
            />
            <span v-if="headersError" class="text-[12px] text-down" data-testid="project-generic-headers-error">{{ headersError }}</span>
            <template v-if="form.generic.headers_clear">
              <span class="flex flex-wrap items-center gap-2">
                <span class="rounded bg-degraded-weak px-[10px] py-[4px] text-[12px] text-ink-2" data-testid="project-generic-headers-removal"><b class="font-semibold text-degraded">Removed when you save.</b> The gateway will be called with no extra headers.</span>
                <button type="button" :class="BTN_SEC" data-testid="project-generic-headers-undo" @click="undoRemoveHeaders">Undo</button>
              </span>
            </template>
            <template v-else>
              <span :class="HINT">Headers can hold credentials, so they are never shown back. Leave empty to keep the stored set; type headers here to replace all of them.</span>
              <span v-if="headersStored" class="flex flex-wrap items-center gap-2">
                <button type="button" class="h-[26px] rounded-sm border border-down/50 px-[10px] text-[12px] text-down hover:bg-down-weak disabled:opacity-50" data-testid="project-generic-headers-remove" @click="removeHeaders">Remove stored headers</button>
                <span :class="HINT">for a gateway that no longer needs any</span>
              </span>
            </template>
          </div>

          <label class="flex flex-col gap-[6px]"><span :class="LABEL">Body template</span>
            <textarea v-model="form.generic.body_template" rows="3" spellcheck="false" placeholder='{"to": "{{to}}", "from": "{{from}}", "message": "{{text}}"}' :class="[INPUT, 'min-h-[60px]', templateError ? 'border-down' : '']" data-testid="project-generic-body-template" />
            <span v-if="templateError" class="text-[12px] text-down" data-testid="project-generic-template-error">{{ templateError }}</span>
            <span :class="HINT">Placeholders <span class="font-mono" v-text="'{{to}}'" />, <span class="font-mono" v-text="'{{from}}'" />, <span class="font-mono" v-text="'{{text}}'" /> are inserted as values, encoded for the content type. They must sit inside a JSON string or a form value.</span></label>

          <div class="grid grid-cols-2 gap-4 max-[560px]:grid-cols-1">
            <label class="flex flex-col gap-[6px]"><span :class="LABEL">From</span>
              <input v-model="form.generic.from" type="text" autocomplete="off" placeholder="CERBIX" :class="INPUT" data-testid="project-generic-from" /></label>
            <label class="flex flex-col gap-[6px]"><span :class="LABEL">Error code field<span class="ml-1 font-normal normal-case text-ink-3">(optional)</span></span>
              <input v-model="form.generic.response_code_field" type="text" autocomplete="off" placeholder="error_code" :class="INPUT" data-testid="project-generic-response-code-field" /></label>
          </div>
          <p :class="HINT">The top-level key of the gateway's JSON response that holds its own error code. cerbix keeps that code (letters, digits, <span class="font-mono">_ . -</span>, up to 32) and never the response text, which can quote the number. <b class="font-semibold text-ink-2">Without it, a refusal is recorded as its HTTP status alone</b> — a bad template and an empty balance then look the same. Any 2xx answer counts as sent: a gateway that reports failure inside a 200 is not supported, and a redirect is treated as a refusal.</p>
        </template>

        <!-- Messages: no Public base URL here, it is the instance's (§6.5) -->
        <div :class="SUBHEAD">Messages</div>
        <div :class="QUIET" data-testid="project-telephony-public-url-note">Links in messages, and the addresses where replies arrive, use the instance's Public base URL: it is one for the instance, because the inbound address is. A global admin sets it.</div>
        <div class="grid grid-cols-[2fr_1fr] gap-4 max-[560px]:grid-cols-1">
          <div class="flex flex-col gap-[6px]">
            <span :class="LABEL">Names in SMS</span>
            <label class="inline-flex cursor-pointer items-start gap-[8px] text-[13px]">
              <input v-model="form.sms_encoding" type="radio" name="project-telephony-encoding" value="transliterate" class="mt-[3px] accent-accent" data-testid="project-telephony-encoding-transliterate" />
              <span>Transliterate to Latin<span class="block text-[11.5px] text-ink-3">Names become ASCII; a message stays at 160 characters a segment. Characters with no Latin form become “?”.</span></span>
            </label>
            <label class="inline-flex cursor-pointer items-start gap-[8px] text-[13px]">
              <input v-model="form.sms_encoding" type="radio" name="project-telephony-encoding" value="unicode" class="mt-[3px] accent-accent" data-testid="project-telephony-encoding-unicode" />
              <span>Send as written (Unicode)<span class="block text-[11.5px] text-ink-3">Names keep their script; the whole message then costs 70 characters a segment.</span></span>
            </label>
          </div>
          <label class="flex flex-col gap-[6px]"><span :class="LABEL">Longest SMS</span>
            <select v-model.number="form.sms_max_segments" :class="SELECT" data-testid="project-telephony-max-segments">
              <option v-for="n in [1, 2, 3, 4]" :key="n" :value="n">{{ n }} {{ n === 1 ? "segment" : "segments" }}</option>
            </select>
            <span :class="HINT">1–4. Longer names are shortened to fit; the link is never cut.</span></label>
        </div>
        <label class="flex max-w-[320px] flex-col gap-[6px]"><span :class="LABEL">Voice language</span>
          <input v-model="form.voice_language" type="text" autocomplete="off" placeholder="en-US" :class="INPUT" data-testid="project-telephony-voice-language" />
          <span :class="HINT">Spoken in this project's alert calls. A person's own choice under Account → Phone still wins.</span></label>
      </fieldset>

      <!-- Replies and keypresses (10d, 10d-2/3/4, 10d-5): the saved block's own addresses -->
      <template v-if="own?.inbound">
        <div :class="SUBHEAD">Replies and keypresses</div>
        <TelephonyInboundCard :inbound="own.inbound" :dirty="dirty" :public-url-typed="false" :project-id="projectId" @update:inbound="setInbound" />
      </template>

      <fieldset :disabled="formDisabled" class="flex min-w-0 flex-col gap-4">
        <!-- Storm limits: this project's own (§6.2) -->
        <div :class="SUBHEAD">Storm limits</div>
        <div class="grid grid-cols-2 gap-4 max-[560px]:grid-cols-1">
          <label class="flex flex-col gap-[6px]"><span :class="LABEL">Per number, per incident, per hour<span :class="OPT">(optional)</span></span>
            <input v-model="form.storm.per_incident_per_hour" type="text" inputmode="numeric" autocomplete="off" placeholder="the instance's limit" :aria-invalid="stormIncidentError ? 'true' : undefined" :class="[INPUT_FIELD, stormIncidentError ? 'border-down' : 'border-border']" data-testid="project-telephony-storm-incident" />
            <span v-if="stormIncidentError" class="text-[12px] text-down" data-testid="project-telephony-storm-incident-error">{{ stormIncidentError }}</span></label>
          <label class="flex flex-col gap-[6px]"><span :class="LABEL">Per number, per hour<span :class="OPT">(optional)</span></span>
            <input v-model="form.storm.per_number_per_hour" type="text" inputmode="numeric" autocomplete="off" placeholder="the instance's limit" :aria-invalid="stormNumberError ? 'true' : undefined" :class="[INPUT_FIELD, stormNumberError ? 'border-down' : 'border-border']" data-testid="project-telephony-storm-number" />
            <span v-if="stormNumberError" class="text-[12px] text-down" data-testid="project-telephony-storm-number-error">{{ stormNumberError }}</span></label>
        </div>
        <p :class="HINT" data-testid="project-telephony-storm-hint">Empty: the instance's limits apply to this project's alerts. A limit set here applies to this project's own alerts; the per-number count it is compared with is every phone message sent to that number in the hour, from any project — a person's number receives alerts of many projects. A delivery past one is recorded as “Storm limit”.</p>

        <!-- Monthly quotas: this project's own pair (§6.1, §6.5) -->
        <div :class="SUBHEAD">Monthly quotas</div>
        <p class="-mt-2 text-[12.5px] leading-[1.5] text-ink-3">With its own account this project is not under the instance's limits: only these count. When one is reached, nothing more is texted or called for this project until the month ends (UTC); each alert that is not phoned goes to its channel's fallback. Empty = no limit.</p>
        <PhoneQuotaLimitsFields
          v-model:sms="form.quota.sms"
          v-model:minutes="form.quota.minutes"
          sms-label="This project · SMS segments a month"
          minutes-label="This project · call minutes a month"
          :disabled="formDisabled"
          :minutes-hint="minutesHint"
          :used-sms="usedSms"
          :used-minutes="usedMinutes"
          :resets-at="usage?.resets_at ?? null"
          :stored-sms="own?.quota_sms_segments ?? null"
          :stored-minutes="own?.quota_call_minutes ?? null"
          scope="project"
          testid="project-telephony-quota"
        />
      </fieldset>

      <!-- 10j: usage — still shown without the key (10h) -->
      <div :class="SUBHEAD">Usage this month</div>
      <PhoneQuotaUsage :usage="usage" :loading="usageLoading" :failed="usageFailed" scope="project" :scope-label="usageScopeLabel" :limit-note="usageLimitNote" :warnings-suffix="usageSuffix" testid="project-telephony-usage" @retry="loadUsage" />
      <p v-if="own && usage && !usageFailed" :class="HINT" data-testid="project-telephony-counted">Counted here: this project's alerts, the codes sent to its fixed-number channels, the test SMS below, and the replies cerbix sends to SMS that arrive on this project's address — once the SMS limit is spent a reply is not sent, and the acknowledgement or snooze it would have confirmed is still made. The instance's limits do not apply to this project.</p>

      <!-- Save (10c, 10d, 10h) -->
      <div class="flex flex-wrap items-center gap-3 border-t border-border pt-[14px]">
        <button type="button" :disabled="formDisabled" class="h-[36px] rounded-sm bg-accent px-[16px] text-[13px] font-medium text-accent-ink hover:bg-accent-2 disabled:opacity-50" data-testid="project-telephony-save" @click="save">{{ saving ? "Saving…" : "Save project phone settings" }}</button>
        <button v-if="!own" type="button" :disabled="saving" :class="[BTN_SEC, 'h-[36px]']" data-testid="project-telephony-cancel" @click="cancelForm">Cancel</button>
        <span v-if="saved" class="text-[12.5px] text-up" data-testid="project-telephony-saved">✓ Saved</span>
        <span v-else-if="keyMissing" class="text-[12.5px] text-ink-3" data-testid="project-telephony-save-note">Needs the encryption key.</span>
        <span v-else-if="saveNote" class="min-w-0 flex-1 text-[12.5px] text-down" data-testid="project-telephony-save-note"><b v-if="saveNoteIsKey" class="font-semibold">{{ KEY_MISSING_LEAD }}</b> {{ saveNoteIsKey ? KEY_MISSING_REST : saveNote }}</span>
        <span v-else-if="!own && !unroutable" class="text-[12.5px] text-ink-3" data-testid="project-telephony-save-note">Nothing is stored until you save.</span>
        <button
          v-if="own && !confirmingRemove"
          type="button"
          :disabled="saving || removing"
          class="ml-auto h-[30px] rounded-sm border border-down/50 px-[12px] text-[12.5px] text-down hover:bg-down-weak disabled:opacity-50"
          data-testid="project-telephony-remove"
          @click="askRemove"
        >Remove this project's provider</button>
      </div>

      <!-- 10g-2: the removal's confirmation -->
      <template v-if="own && confirmingRemove && !unroutable">
        <div class="rounded bg-degraded-weak px-[13px] py-3 text-[12.5px] leading-[1.55] text-ink-2" data-testid="project-telephony-remove-confirm">
          <b class="font-semibold text-degraded">Remove this project's own provider?</b> Its credentials are deleted, and this project's phone alerts go through the instance's provider again, under the instance's settings.
          <ul class="m-0 mt-2 flex flex-col gap-[7px] pl-[18px]">
            <li data-testid="project-telephony-remove-limits">This project's limits become the instance's limits for each project. What it used this month on its own account counts toward them from now on{{ removalUsed ? ` ${removalUsed}` : "" }}.</li>
            <li v-if="own.provider === 'twilio'" data-testid="project-telephony-remove-replies">Replies to messages sent from this project's number stop working: its addresses are removed with the block, and the reply codes issued through them are closed.</li>
          </ul>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <button type="button" :disabled="removing" class="h-[34px] rounded-sm bg-down px-[14px] text-[13px] font-medium text-white hover:opacity-90 disabled:opacity-50" data-testid="project-telephony-remove-go" @click="remove(false)">{{ removing ? "Removing…" : "Remove" }}</button>
          <button type="button" :disabled="removing" class="h-[34px] rounded-sm border border-border px-[14px] text-[13px] text-ink-2 hover:border-border-strong disabled:opacity-50" data-testid="project-telephony-remove-cancel" @click="cancelRemove">Cancel</button>
        </div>
      </template>
      <p v-if="removeError" class="text-[12.5px] text-down" data-testid="project-telephony-remove-error">{{ removeError }}</p>

      <!-- 10g-1 / 10g-2: the 409 card -->
      <template v-if="unroutable && unroutableText">
        <div class="rounded bg-degraded-weak px-[13px] py-3 text-[12.5px] leading-[1.5] text-ink-2" data-testid="project-telephony-unroutable">
          <b class="font-semibold text-degraded">{{ unroutableText.head }}</b><template v-if="unroutableText.text"> {{ unroutableText.text }}</template>
          <div v-for="(g, gi) in unroutableGroups" :key="`${gi}/${g.project}`" class="mt-2 flex flex-wrap items-center gap-[6px]" data-testid="project-telephony-unroutable-group">
            <span v-for="(s, si) in g.services" :key="`${si}/${s.slug}`" class="inline-flex items-center gap-[5px] rounded-[5px] border border-border bg-surface px-[7px] py-[2px] text-[11.5px] text-ink-2" :title="s.service"><span class="text-ink-3">service</span><span class="font-mono">{{ s.slug }}</span></span>
            <span class="text-ink-3">· project <b class="font-medium text-ink-2">{{ g.project }}</b></span>
          </div>
          <div v-if="unroutableMore > 0" class="mt-2 font-medium text-ink-2" data-testid="project-telephony-unroutable-more">… and {{ unroutableMore }} more.</div>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <button
            type="button"
            :disabled="saving || removing"
            class="h-[34px] rounded-sm px-[14px] text-[13px] font-medium disabled:opacity-50"
            :class="unroutableText.danger ? 'bg-down text-white hover:opacity-90' : 'bg-accent text-accent-ink hover:bg-accent-2'"
            data-testid="project-telephony-unroutable-confirm"
            @click="confirmUnroutable"
          >{{ unroutableText.confirm }}</button>
          <button type="button" :disabled="saving || removing" class="h-[34px] rounded-sm border border-border px-[14px] text-[13px] text-ink-2 hover:border-border-strong disabled:opacity-50" data-testid="project-telephony-unroutable-keep" @click="keepUnroutable">{{ unroutableText.keep }}</button>
        </div>
      </template>

      <!-- 10i: Test — only with a stored block (G36) -->
      <template v-if="own">
        <div :class="SUBHEAD">Test</div>
        <div class="flex flex-wrap items-center gap-3" data-testid="project-telephony-test">
          <button type="button" :disabled="testState !== 'ready'" :class="BTN_SEC" data-testid="project-telephony-test-send" @click="sendTest">{{ testLabel }}</button>
          <span v-if="testState === 'no_number'" class="text-[12.5px] text-ink-3" data-testid="project-telephony-test-note">{{ PROJECT_TEST_NOTE.no_number }} <a href="/settings?tab=phone" class="text-accent hover:underline" data-testid="project-telephony-test-phone-link" @click.prevent="openPhoneTab">Add one under Account → Phone</a>.</span>
          <span v-else-if="testState === 'instance_off' || testState === 'unsaved' || testState === 'project_off'" class="text-[12.5px] text-ink-3" data-testid="project-telephony-test-note">{{ PROJECT_TEST_NOTE[testState] }}</span>
          <span v-else-if="testState === 'ready' && testResult" class="text-[12.5px]" :class="testResult.tone === 'ok' ? 'text-up' : 'text-down'" data-testid="project-telephony-test-result">{{ testResult.lead }}<template v-if="testResult.status"> · <span class="font-mono">{{ testResult.status }}</span></template><template v-if="testResult.transportClass"> (<span class="font-mono">{{ testResult.transportClass }}</span>)</template>. {{ testResult.advice }}</span>
          <span v-else-if="testState === 'ready' && testError" class="text-[12.5px] text-down" data-testid="project-telephony-test-error">{{ testError }}</span>
          <span v-else-if="testState === 'ready'" class="text-[12.5px] text-ink-3" data-testid="project-telephony-test-note">{{ PROJECT_TEST_NOTE.ready }}</span>
        </div>
      </template>
    </template>
  </section>
</template>
