// FR-041c §6.5 — Project settings → Telephony (mock §10: 10a–10k): the words of a project's own
// provider block and of the project's effective telephony, from the server's read alone. Pure: no
// Vue, no store, no request.
//
// Rules that shape it:
//   * every state is the server's: `effective` (enabled, can_call, inbound_state, own_block) for
//     `project:write`, `own` (the block, its switch and its inbound) for `project:manage`, and the
//     instance's switch from `GET /api/v1/me` where `effective` cannot tell whose switch is off;
//   * the instance's switch is the master switch (§6.5, D31 rule 1): a block chooses the account and
//     can switch its project off, never on while the instance is off;
//   * nothing here names the instance's provider, its secrets or its figures (G23).

import type { components } from "@/api/schema";
import type { PhoneQuotaUsage } from "@/lib/phoneQuota";
import { quotaNumber } from "@/lib/phoneQuota";

type Schemas = components["schemas"];

export type ProjectTelephonyRead = Schemas["ProjectTelephonyRead"];
export type ProjectTelephonyView = Schemas["ProjectTelephonyView"];
export type ProjectTelephonyEffective = Schemas["ProjectTelephonyEffective"];
export type ServiceWithoutRoute = Schemas["ServiceWithoutRoute"];

export interface Pill {
  text: string;
  on: boolean;
}

/**
 * A block's storm limits as the form opens them, as TEXT (§6.5): a limit the block leaves empty —
 * stored and read as 0, or missing — is the empty field, because the instance's limit applies to it,
 * read at delivery; it is not a default of the block's own. A stored limit is its number.
 */
export function stormFromView(storm: Schemas["TelephonyStorm"] | null | undefined): {
  per_incident_per_hour: string;
  per_number_per_hour: string;
} {
  const text = (n: number | null | undefined) => (typeof n === "number" && n > 0 ? String(n) : "");
  return { per_incident_per_hour: text(storm?.per_incident_per_hour), per_number_per_hour: text(storm?.per_number_per_hour) };
}

/** Under a storm-limit field the browser refuses before anything is sent. */
export const STORM_LIMIT_INVALID = "A storm limit is a whole number from 1. Leave it empty for the instance's limit.";
/** Under Save when a storm-limit field is refused before anything is sent. */
export const STORM_LIMIT_NOT_SAVED = "Not saved: a storm limit is a whole number from 1; leave it empty for the instance's limit.";

export type StormLimitParse = { ok: true; value: number } | { ok: false };

/**
 * A storm-limit field's text as the request carries it: empty (or blanks) is 0 — the block leaves
 * the limit empty and the instance's applies (§6.5); a whole number from 1 is that number. Everything
 * else is refused — `0`, `-1`, `2.5`, `ten` — and never sent as "empty".
 */
export function parseStormLimit(text: string | null | undefined): StormLimitParse {
  const t = (text ?? "").trim();
  if (t === "") return { ok: true, value: 0 };
  if (!/^\d{1,15}$/.test(t)) return { ok: false };
  const n = Number(t);
  if (!Number.isSafeInteger(n) || n < 1) return { ok: false };
  return { ok: true, value: n };
}

/** The field's error, or "" when its text is a limit or empty. */
export function stormLimitError(text: string | null | undefined): string {
  return parseStormLimit(text).ok ? "" : STORM_LIMIT_INVALID;
}

// ── Whose switch ────────────────────────────────────────────────────────────────────────────────

/**
 * Whether the instance's phone alerts are on, for the project's admin. Without a block `effective`
 * IS the instance's; with a block switched on, `effective.enabled` is the instance's switch AND the
 * block's, so it is the instance's; with a block switched off `effective` cannot tell, and the
 * instance's own answer (`/me`'s `telephony_enabled`) does.
 */
export function instanceOn(
  read: Pick<ProjectTelephonyRead, "own" | "effective">,
  meTelephonyEnabled: boolean,
): boolean {
  const own = read.own;
  if (!own) return read.effective.enabled;
  return own.enabled ? read.effective.enabled : meTelephonyEnabled;
}

// ── Pills ───────────────────────────────────────────────────────────────────────────────────────

/** The pill of the project's admin (10a, 10a-2, 10c, 10d, 10e, 10f, 10h). */
export function adminPill(
  read: Pick<ProjectTelephonyRead, "own" | "effective">,
  opts: { formOpen: boolean; meTelephonyEnabled: boolean },
): Pill {
  const own = read.own;
  if (!own) {
    if (opts.formOpen) return { text: "Not saved", on: false };
    return read.effective.enabled
      ? { text: "On · instance's provider", on: true }
      : { text: "Off · instance's provider", on: false };
  }
  if (!own.enabled) return { text: "Off · this project", on: false };
  if (!read.effective.enabled) return { text: "On here · off for the instance", on: false };
  const provider = own.provider === "generic_http" ? "Generic HTTP" : "Twilio";
  return { text: `On · ${provider} · this project's account`, on: true };
}

/** The pill of an editor (10b): `effective` only — no provider, no figure. */
export function editorPill(effective: ProjectTelephonyEffective): Pill {
  const whose = effective.own_block ? "this project's account" : "instance's provider";
  return effective.enabled ? { text: `On · ${whose}`, on: true } : { text: `Off · ${whose}`, on: false };
}

/** The editor's status line beside the pill (10b): "calls can be placed · replies active". */
export function effectiveStatusLine(effective: ProjectTelephonyEffective): string {
  if (!effective.enabled) return "nothing is texted or called";
  const calls = effective.can_call ? "calls can be placed" : "SMS only";
  switch (effective.inbound_state) {
    case "active":
      return `${calls} · replies active`;
    case "no_public_url":
      return `${calls} · no replies without a public URL`;
    case "unsupported_by_provider":
      return `${calls} · no replies`;
    default:
      return calls;
  }
}

// ── 10a: the project on the instance's provider ─────────────────────────────────────────────────

/** The explanation of 10a / 10a-3 (on), or null when the instance is off (10a-2 has its own box). */
export function instanceProviderText(effective: ProjectTelephonyEffective): string | null {
  if (!effective.enabled) return null;
  const head = "This project's SMS and calls go through the instance's provider account, set up by a global admin.";
  const tail =
    "You can give this project its own provider account instead: its own credentials and sender, and its own monthly limits.";
  return effective.can_call ? `${head} Phone alerts are on for the instance, and calls can be placed. ${tail}` : `${head} ${tail}`;
}

// ── 10i: the project's test SMS ─────────────────────────────────────────────────────────────────

export type ProjectTestState = "sending" | "no_number" | "instance_off" | "unsaved" | "project_off" | "ready";

/** The state of the test button, in the order of the mock's table (10i). */
export function projectTestState(s: {
  sending: boolean;
  verified: boolean;
  instanceOn: boolean;
  dirty: boolean;
  ownEnabled: boolean;
}): ProjectTestState {
  if (s.sending) return "sending";
  if (!s.verified) return "no_number";
  if (!s.instanceOn) return "instance_off";
  if (s.dirty) return "unsaved";
  if (!s.ownEnabled) return "project_off";
  return "ready";
}

export const PROJECT_TEST_NOTE: Record<Exclude<ProjectTestState, "sending">, string> = {
  ready:
    "Sends a fixed text to your own verified number through this project's account, with its saved settings. It counts one segment against this project's SMS limit.",
  no_number: "You have no verified number.",
  instance_off: "Phone alerts are off for the instance; nothing is sent through this project's account until they are on.",
  unsaved: "Save first — the test uses the saved settings.",
  project_off: "Turn this project's phone alerts on and save to send a test.",
};

// ── 10g: a save or a removal that leaves services without a route ───────────────────────────────

/** Which change a save's 409 answers: switching off dominates when both changed (as on the instance). */
export type SaveCause = "off" | "gateway" | "messaging" | "other";

/** A Messaging Service SID as Twilio's From sends SMS only (D3); the server's rule. */
const MESSAGING_SERVICE_RE = /^MG[0-9a-fA-F]{32}$/;
export function isMessagingService(from: string): boolean {
  return MESSAGING_SERVICE_RE.test(from.trim());
}

/**
 * The change a refused save is about. `before` is what was in force for the project: its block, or
 * for a first block the instance's switch (`instanceEnabled`) — saving a first block switched off
 * while the instance is on is switching the project off.
 */
export function saveCause(
  before: { own: Pick<ProjectTelephonyView, "enabled" | "provider" | "twilio"> | null; instanceEnabled: boolean },
  form: { enabled: boolean; provider: string; twilioFrom: string },
): SaveCause {
  const wasOn = before.own ? before.own.enabled : before.instanceEnabled;
  if (wasOn && !form.enabled) return "off";
  if (form.provider === "generic_http" && before.own?.provider !== "generic_http") return "gateway";
  if (
    form.provider === "twilio" &&
    isMessagingService(form.twilioFrom) &&
    !(before.own?.provider === "twilio" && isMessagingService(before.own.twilio?.from ?? ""))
  ) {
    return "messaging";
  }
  return "other";
}

export interface UnroutableWords {
  head: string;
  text: string;
  confirm: string;
  keep: string;
  danger: boolean;
}

function servicesCount(n: number): string {
  return `${n} ${n === 1 ? "service" : "services"} of this project`;
}

/**
 * The 409 card of a save (10g-1) or a removal (10g-2). A save's 409 whose cause the form cannot tell
 * reads the server's sentence as its whole explanation (ruling 9), as on the instance's card.
 * `firstBlock`: nothing is stored yet, so there is no From number to go back to — the Messaging
 * Service card then offers "Cancel", which leaves the typed From as it is.
 */
export function unroutableWords(
  mode: "save" | "remove",
  cause: SaveCause,
  total: number,
  serverSentence: string,
  firstBlock = false,
): UnroutableWords {
  if (mode === "remove") {
    return {
      head: `Not removed yet — ${servicesCount(total)} would be left with no route.`,
      text: "The instance's provider cannot place calls: without this project's own provider, its Voice call channels would not be called, and those without a fallback channel would stop counting as routes. SMS channels are not affected.",
      confirm: "Remove anyway",
      keep: "Keep this project's provider",
      danger: true,
    };
  }
  const head = `Not saved yet — ${servicesCount(total)} would be left with no route.`;
  switch (cause) {
    case "off":
      return {
        head,
        text: "This project's phone channels stay, but they would not be called or texted. A phone channel that names a fallback channel sends its alerts there and stays a route; one without stops counting as a route.",
        confirm: "Turn off anyway",
        keep: "Keep phone alerts on",
        danger: true,
      };
    case "gateway":
      return {
        head,
        text: "The generic HTTP gateway cannot place calls: this project's Voice call channels stay, but they would not be called; one that names a fallback channel sends its alerts there and stays a route, one without stops counting as a route. SMS channels are not affected.",
        confirm: "Switch anyway",
        keep: "Keep Twilio",
        danger: false,
      };
    case "messaging":
      return {
        head,
        text: "A Messaging Service cannot place calls: this project's Voice call channels stay, but they would not be called; one that names a fallback channel sends its alerts there and stays a route, one without stops counting as a route. SMS channels are not affected.",
        confirm: "Switch anyway",
        keep: firstBlock ? "Cancel" : "Keep the From number",
        danger: false,
      };
    default:
      return { head: serverSentence || head, text: "", confirm: "Save anyway", keep: "Cancel", danger: false };
  }
}

/** The services of a 409 in runs of one project, in the server's order. */
export function groupServices(services: ServiceWithoutRoute[]): { project: string; services: ServiceWithoutRoute[] }[] {
  const groups: { project: string; services: ServiceWithoutRoute[] }[] = [];
  for (const s of services) {
    const last = groups[groups.length - 1];
    if (last && last.project === s.project) last.services.push(s);
    else groups.push({ project: s.project, services: [s] });
  }
  return groups;
}

// ── 10g-2: the removal's confirmation ───────────────────────────────────────────────────────────

/** "(41 SMS segments so far)" from the project's usage read; "" while it is unknown. */
export function removalUsedText(usage: Pick<PhoneQuotaUsage, "sms_segments"> | null | undefined): string {
  if (!usage?.sms_segments) return "";
  const n = usage.sms_segments.used;
  return `(${quotaNumber(n)} SMS ${n === 1 ? "segment" : "segments"} so far)`;
}

// ── 10j: the usage footer ───────────────────────────────────────────────────────────────────────

/** ", to this project's admins" after the warnings value, only once a warning was mailed (10j-1). */
export function warningsSuffix(usage: Pick<PhoneQuotaUsage, "sms_segments" | "call_minutes"> | null | undefined): string {
  if (!usage) return "";
  return usage.sms_segments.warned !== null || usage.call_minutes.warned !== null ? ", to this project's admins" : "";
}
