// FR-041a — the vocabulary every phone surface shares: Settings → Telephony (mock 1i), Account →
// Phone (2), the channel editor and list (3), the incident's Phone panel (4) and `/i/:ref` (5).
// Pure: no Vue, no store, no request — the components take their words from here so the same
// delivery reads the same in the channel's list and on the incident.
//
// Rulings of the owner that shape it (spec revision 7/8, §14 "SPA plan of FR-041a"):
//   * a delivery row shows the provider's HTTP status, its code and the number of attempts, and
//     never says "timeout", "within 5 s" or "retrying" — the record holds neither (§4.5);
//   * a `storm_limited` row names the limit from `notes`, never its value (point 3);
//   * names come from `recipient_display_name`; without one the text is neutral (points 1, 2);
//   * a monitor's recovery has ONE label in every list ("Monitor recovery");
//   * the test SMS alone shows the class of a transport failure (`transport_class`, revision 8).
//
// FR-041c (spec revision 15, mock phone-alerts-c 3m′, 3o, 4r, 4w): the reasons `quota_exceeded` and
// `quiet_hours_deferred`, the notes naming a quota's scope and the rule a phone rang through quiet
// hours by, and the words of `telephony_disabled` / `voice_unsupported_by_provider`, which no longer
// say whose switch or provider it is (§6.5 "Words": a project's own block may be the one).

import type { components } from "@/api/schema";
import { CHIP_DORM, CHIP_DOWN, CHIP_WARN } from "@/lib/gate";
import { type ClockDayLabel, instantClockDayLabel } from "@/lib/wallclock";

type Schemas = components["schemas"];

export type PhoneDelivery = Schemas["PhoneDelivery"];
export type PhoneDeliveryReason = PhoneDelivery["reason"];
export type PhoneAction = Schemas["PhoneAction"];
export type IncidentSnooze = Schemas["IncidentSnooze"];
export type UserPhone = Schemas["UserPhone"];
export type TelephonyView = Schemas["TelephonySettingsView"];
export type TelephonyTestSMSResult = Schemas["TelephonyTestSMSResult"];
export type TransportClass = NonNullable<TelephonyTestSMSResult["transport_class"]>;
export type ChannelDeliverable = Schemas["ChannelDeliverable"];
export type NotificationChannel = Schemas["NotificationChannel"];
export type ChannelType = NonNullable<NotificationChannel["type"]>;
export type PhoneChannelType = "sms" | "voice";
export type TelephonyProvider = NonNullable<TelephonyView["provider"]>;
export type PhoneReason = NonNullable<Schemas["ReasonError"]["reason"]>;
export type DeliverableReason = NonNullable<ChannelDeliverable["reason"]>;

/** Compile-time proof that a literal tuple lists exactly the members of a schema enum: a member
 *  added to openapi (and to schema.d.ts) without being listed here fails vue-tsc. */
type Same<A, B> = [A] extends [B] ? ([B] extends [A] ? true : false) : false;

// ── Channel types ───────────────────────────────────────────────────────────────────────────────

export function isPhoneChannel(type: string | null | undefined): type is PhoneChannelType {
  return type === "sms" || type === "voice";
}

/** The type select's words (mock 3a); the table's Type column keeps the raw `sms` / `voice` (3g). */
export const CHANNEL_TYPE_LABEL: Record<PhoneChannelType, string> = { sms: "SMS", voice: "Voice call" };

/** A delivery's kind as the Phone panel prints it (mock 4a). */
export function kindLabel(kind: PhoneDelivery["kind"]): string {
  return kind === "voice" ? "Call" : "SMS";
}

// ── Delivery reasons (§4.5, parts a, b and c: the whole closed set, P6) ─────────────────────────

export type DeliveryTone = "ok" | "warn" | "bad" | "config" | "pending";

const REASON_LABEL: Record<PhoneDeliveryReason, string> = {
  sending: "Sending",
  sent: "Sent",
  provider_unreachable: "Provider unreachable",
  provider_rejected: "Rejected by provider",
  outcome_unknown: "Outcome unknown",
  not_deliverable: "Not deliverable",
  voice_unsupported_by_provider: "Calls not supported",
  telephony_disabled: "Phone alerts off",
  storm_limited: "Storm limit",
  incident_settled: "Incident settled",
  quota_exceeded: "Quota spent",
  quiet_hours_deferred: "Quiet hours",
};

/** The nine reasons of part (a), part (b)'s `incident_settled` and part (c)'s `quota_exceeded` and
 *  `quiet_hours_deferred`, in the order of §4.5's table — a literal list, held equal to the schema
 *  enum by the type below. */
export const DELIVERY_REASONS = [
  "sending",
  "sent",
  "provider_unreachable",
  "provider_rejected",
  "outcome_unknown",
  "not_deliverable",
  "voice_unsupported_by_provider",
  "telephony_disabled",
  "storm_limited",
  "incident_settled",
  "quota_exceeded",
  "quiet_hours_deferred",
] as const;
const deliveryReasonsComplete: Same<(typeof DELIVERY_REASONS)[number], PhoneDeliveryReason> = true;
void deliveryReasonsComplete;

/** The reason chip's words (mock decision 14: reasons read in words). Unknown → the raw value. */
export function deliveryReasonLabel(reason: PhoneDeliveryReason): string {
  return REASON_LABEL[reason] ?? String(reason);
}

/** The chip's hue (mock 4 note; mock c 4r): green sent; amber unreachable / unknown / storm / a spent
 *  quota (a bound was hit); red rejected; grey the configuration reasons and quiet hours (a person's
 *  setting doing what it was set to do); dashed while sending. */
export function deliveryReasonTone(reason: PhoneDeliveryReason): DeliveryTone {
  switch (reason) {
    case "sent":
      return "ok";
    case "provider_unreachable":
    case "outcome_unknown":
    case "storm_limited":
    case "quota_exceeded":
      return "warn";
    case "provider_rejected":
      return "bad";
    case "not_deliverable":
    case "voice_unsupported_by_provider":
    case "telephony_disabled":
    case "incident_settled":
    case "quiet_hours_deferred":
      return "config";
    case "sending":
      return "pending";
    default: {
      const unreachable: never = reason;
      void unreachable;
      return "config";
    }
  }
}

/** Colour classes per tone, on the tokens of style.css (both themes); combine with CHIP_BASE. */
export const DELIVERY_TONE_CLASS: Record<DeliveryTone, string> = {
  ok: "border-up bg-up-weak text-up",
  warn: CHIP_WARN,
  bad: CHIP_DOWN,
  config: "border-border bg-surface text-ink-3",
  pending: CHIP_DORM,
};

// ── The second line of a delivery (mock 4b) ─────────────────────────────────────────────────────

/** One span of the second line: `mono` for status, code and reference; `note` for a stored enum
 *  shown as the small mono chip (the cause of `not_deliverable`); `plain` for words. */
export interface DeliveryLinePart {
  text: string;
  style: "plain" | "mono" | "note";
}

export interface DeliveryDetail {
  parts: DeliveryLinePart[];
  /** A full sentence under the line — only `outcome_unknown` has one. */
  why: string | null;
}

/** Mock 3h, 4i, 4n: why a voice retry was closed without a call (§5.4). */
const INCIDENT_SETTLED_WHY = "The incident was acknowledged or resolved before the call was due again.";

const OUTCOME_UNKNOWN_WHY =
  "The process sending it stopped before the provider's answer was stored. It may have arrived; cerbix did not send it again, so it is not counted as delivered.";

/** A provider reference longer than 10 characters is shortened to its first 4 and last 4. */
export function shortProviderRef(ref: string): string {
  return ref.length > 10 ? `${ref.slice(0, 4)}…${ref.slice(-4)}` : ref;
}

function plural(n: number, one: string): string {
  return `${n} ${one}${n === 1 ? "" : "s"}`;
}

function statusText(status: number | null, code: string | null): string {
  const bits: string[] = [];
  if (status !== null && status > 0) bits.push(`HTTP ${status}`);
  if (code) bits.push(`code ${code}`);
  return bits.join(" · ");
}

function attemptsPart(d: PhoneDelivery): DeliveryLinePart[] {
  return d.attempts > 0 ? [{ text: plural(d.attempts, "attempt"), style: "plain" }] : [];
}

// ── Notes: the closed set of Go's `PhoneNote*` (internal/domain/phone.go) ─────────────────────────
// The schema types `notes` as string[], so the set is pinned here and in the spec.

export const LINK_NOTES = ["no_incident_ref", "no_public_url", "link_omitted"] as const;
export const CAUSE_NOTES = ["no_verified_number", "recipient_not_eligible"] as const;
export const STORM_NOTES = ["storm_per_incident", "storm_per_number"] as const;
/** FR-041c (§4.5, §6.1): which monthly quota refused a `quota_exceeded` row (`domain.PhoneNoteQuota*`). */
export const QUOTA_NOTES = ["quota_project", "quota_instance"] as const;
/** FR-041c (§6.4): a call or an SMS that rang through quiet hours, by the rule that let it
 *  (`domain.PhoneNoteQuietHoursBroken` with `QuietHoursRule*`). */
export const QUIET_HOURS_BROKEN_NOTES = [
  "quiet_hours_broken:critical",
  "quiet_hours_broken:escalation_step",
  "quiet_hours_broken:unknown_critical",
] as const;
export const PHONE_NOTES = [...LINK_NOTES, ...CAUSE_NOTES, ...STORM_NOTES, ...QUOTA_NOTES, ...QUIET_HOURS_BROKEN_NOTES] as const;
export type LinkNote = (typeof LINK_NOTES)[number];
export type CauseNote = (typeof CAUSE_NOTES)[number];
export type StormNote = (typeof STORM_NOTES)[number];
export type QuotaNote = (typeof QUOTA_NOTES)[number];
export type QuietHoursBrokenNote = (typeof QUIET_HOURS_BROKEN_NOTES)[number];
export type PhoneNote = (typeof PHONE_NOTES)[number];

const CAUSE_TEXT: Record<CauseNote, string> = {
  no_verified_number: "had no verified number when it was sent",
  recipient_not_eligible: "could no longer open this project when it was sent",
};

const STORM_TEXT: Record<StormNote, string> = {
  storm_per_incident: "too many messages to this number for this incident in the last hour",
  storm_per_number: "too many messages to this number in the last hour",
};

/** Mock c 3o, 4r (G45): the scope of the quota from `notes`, the kind from the row's `kind`; never a
 *  figure. Without a scope note (not expected) the line names none rather than guess. */
const QUOTA_SCOPE_TEXT: Record<QuotaNote, string> = {
  quota_project: "this project's",
  quota_instance: "the instance's",
};

/** Mock c 4w: the rule a call or an SMS rang through quiet hours by (§6.4, D17, D23). The page
 *  computes nothing — the rule is the row's, written at the send. */
export const QUIET_HOURS_BROKEN_TEXT: Record<QuietHoursBrokenNote, string> = {
  "quiet_hours_broken:critical": "Rang through quiet hours: the incident is critical.",
  "quiet_hours_broken:escalation_step": "Rang through quiet hours: an escalation step.",
  "quiet_hours_broken:unknown_critical":
    "Rang through quiet hours: the service lost sight of its checks and grades an outage as critical.",
};

/** Mock c 3o, 4r, 4s (G17): whose quiet hours is the channel beside it; never the window. */
const QUIET_HOURS_DEFERRED_TEXT = "Not phoned: the recipient's quiet hours.";

function firstOf<T extends string>(notes: string[], set: readonly T[]): T | null {
  return (notes.find((n) => (set as readonly string[]).includes(n)) as T | undefined) ?? null;
}

function notDeliverableParts(d: PhoneDelivery): DeliveryLinePart[] {
  const cause = firstOf(d.notes, CAUSE_NOTES);
  if (!cause) return [{ text: "The recipient could not be reached when it was sent", style: "plain" }];
  return [
    { text: cause, style: "note" },
    { text: `${d.recipient_display_name || "The recipient"} ${CAUSE_TEXT[cause]}`, style: "plain" },
  ];
}

function stormText(d: PhoneDelivery): string {
  const limit = firstOf(d.notes, STORM_NOTES);
  return limit ? STORM_TEXT[limit] : "refused by the storm limit";
}

function quotaText(d: Pick<PhoneDelivery, "kind" | "notes">): string {
  const scope = firstOf(d.notes, QUOTA_NOTES);
  const what = d.kind === "voice" ? "monthly call-minute quota" : "monthly SMS quota";
  return `Not phoned: ${scope ? `${QUOTA_SCOPE_TEXT[scope]} ` : "the "}${what} is spent.`;
}

/** The words of a `quiet_hours_broken:<rule>` note, beside any reason (§6.4: a call or an SMS). */
function quietHoursBrokenParts(d: Pick<PhoneDelivery, "notes">): DeliveryLinePart[] {
  const note = firstOf(d.notes, QUIET_HOURS_BROKEN_NOTES);
  return note ? [{ text: QUIET_HOURS_BROKEN_TEXT[note], style: "plain" }] : [];
}

/** The second line of a delivery row, as parts (for rendering) and its one sentence of why. A
 *  `quiet_hours_broken:<rule>` note ends the parts, on whatever reason carries it (mock c 4w). */
export function deliveryDetail(d: PhoneDelivery): DeliveryDetail {
  const det = reasonDetail(d);
  const quiet = quietHoursBrokenParts(d);
  return quiet.length ? { parts: [...det.parts, ...quiet], why: det.why } : det;
}

function reasonDetail(d: PhoneDelivery): DeliveryDetail {
  switch (d.reason) {
    case "sent": {
      const parts: DeliveryLinePart[] = [];
      const st = statusText(d.provider_status, null);
      if (st) parts.push({ text: st, style: "mono" });
      if (d.kind === "sms" && d.segments > 0) parts.push({ text: plural(d.segments, "segment"), style: "plain" });
      parts.push(...attemptsPart(d));
      if (d.provider_ref) parts.push({ text: `ref ${shortProviderRef(d.provider_ref)}`, style: "mono" });
      return { parts, why: null };
    }
    case "provider_rejected": {
      const s = d.provider_status;
      const head =
        s !== null && s >= 300 && s < 400 ? `HTTP ${s} · redirect not followed` : statusText(s, d.provider_code);
      return { parts: [...(head ? [{ text: head, style: "mono" as const }] : []), ...attemptsPart(d)], why: null };
    }
    case "provider_unreachable": {
      const head = statusText(d.provider_status, d.provider_code);
      const parts = [...(head ? [{ text: head, style: "mono" as const }] : []), ...attemptsPart(d)];
      return { parts: parts.length ? parts : [{ text: "no answer from the provider", style: "plain" }], why: null };
    }
    case "outcome_unknown":
      return { parts: attemptsPart(d), why: OUTCOME_UNKNOWN_WHY };
    case "not_deliverable":
      return { parts: notDeliverableParts(d), why: null };
    // §6.5 "Words", mock c 4r (G31): neither says whose switch or whose provider it is — a project's
    // own block may be the one, and the row stores no scope.
    case "voice_unsupported_by_provider":
      return { parts: [{ text: "The provider in use cannot place calls.", style: "plain" }], why: null };
    case "telephony_disabled":
      return { parts: [{ text: "Phone alerts were switched off for this project.", style: "plain" }], why: null };
    case "storm_limited":
      return { parts: [{ text: stormText(d), style: "plain" }], why: null };
    case "sending":
      return { parts: [{ text: "waiting for the provider's answer", style: "plain" }], why: null };
    case "incident_settled":
      return { parts: [], why: INCIDENT_SETTLED_WHY };
    case "quota_exceeded":
      return { parts: [{ text: quotaText(d), style: "plain" }], why: null };
    case "quiet_hours_deferred":
      return { parts: [{ text: QUIET_HOURS_DEFERRED_TEXT, style: "plain" }], why: null };
    default: {
      const unreachable: never = d.reason;
      return { parts: [{ text: String(unreachable), style: "mono" }], why: null };
    }
  }
}

/** The second line as one string: parts joined by " · ", then the why (tests, titles, aria). */
export function deliverySecondLine(d: PhoneDelivery): string {
  const det = deliveryDetail(d);
  const line = det.parts.map((p) => p.text).join(" · ");
  if (!det.why) return line;
  return line ? `${line} — ${det.why}` : det.why;
}

// ── Notes (mock 4b "Notes, beside any reason") ──────────────────────────────────────────────────

/** The link notes and their words. The causes of `not_deliverable`, the storm limits, the quota's
 *  scope and the quiet-hours rule are part of the second line (deliveryDetail), not separate notes. */
export const NOTE_LABEL: Record<LinkNote, string> = {
  no_incident_ref: "sent before the incident opened — no link",
  no_public_url: "sent without a link",
  link_omitted: "link dropped to fit the message",
};

/** A delivery's notes as chips, in stored order: the mono chip (`code`) and its words (`label`).
 *  Cause, storm, quota and quiet-hours notes are left out — the second line says them. A note
 *  outside the closed set (a quiet-hours rule this SPA does not know included) is shown raw with no
 *  words rather than dropped: a trace is never hidden (P7). */
export function deliveryNotes(d: Pick<PhoneDelivery, "notes">): { code: string; label: string }[] {
  const consumed: readonly string[] = [...CAUSE_NOTES, ...STORM_NOTES, ...QUOTA_NOTES, ...QUIET_HOURS_BROKEN_NOTES];
  return d.notes
    .filter((n) => !consumed.includes(n))
    .map((n) => ({ code: n, label: Object.hasOwn(NOTE_LABEL, n) ? NOTE_LABEL[n as LinkNote] : "" }));
}

// ── What a delivery was about ───────────────────────────────────────────────────────────────────

/** The seven alert kinds (`domain.PhoneAlert*`). A monitor's recovery is "Monitor recovery" in
 *  every list; a service's recovery reads as the mock's message table does, "Service alert ·
 *  recovered" (alertSummary adds the word). */
export const ALERT_KIND_LABEL: Record<string, string> = {
  monitor_down: "Monitor down",
  monitor_recovered: "Monitor recovery",
  service_health: "Service alert",
  service_recovered: "Service alert",
  escalation_step: "Escalation step",
  monitor_burn: "Budget burn",
  service_burn: "Budget burn",
};

/** The alert kind's words; an unknown kind is shown raw, never a crash. */
export function alertKindLabel(kind: string): string {
  return Object.hasOwn(ALERT_KIND_LABEL, kind) ? ALERT_KIND_LABEL[kind] : kind;
}

/**
 * What a delivery was about, as one label: the kind (with the escalation step's number), then the
 * subject's name and a service alert's state — "Monitor down · payments-api", "Service alert ·
 * checkout down", "Service alert · checkout recovered", "Escalation step 2". `withSubject: false` drops the name where the page already
 * names the subject (the incident's Phone panel: "Service alert · down").
 */
export function alertSummary(
  d: Pick<PhoneDelivery, "alert_kind" | "subject" | "service_state" | "escalation_step">,
  opts: { withSubject?: boolean } = {},
): string {
  let head = alertKindLabel(d.alert_kind);
  if (d.alert_kind === "escalation_step" && d.escalation_step !== null && d.escalation_step !== undefined) {
    head = `${head} ${d.escalation_step}`;
  }
  const tail: string[] = [];
  if (opts.withSubject !== false && d.subject?.name) tail.push(d.subject.name);
  if (d.service_state) tail.push(d.service_state);
  else if (d.alert_kind === "service_recovered") tail.push("recovered"); // service_state is null for it
  return tail.length ? `${head} · ${tail.join(" ")}` : head;
}

// ── A phone channel's route state (mock 3e, 3e′, 3e‴) ───────────────────────────────────────────

/** The closed set of `deliverable.reason`, held equal to the schema enum. */
export const DELIVERABLE_REASONS = [
  "disabled",
  "telephony_disabled",
  "voice_unsupported_by_provider",
  "number_unverified",
  "no_verified_number",
  "recipient_not_eligible",
  "recipient_deleted",
] as const;
const deliverableReasonsComplete: Same<(typeof DELIVERABLE_REASONS)[number], DeliverableReason> = true;
void deliverableReasonsComplete;

export type RouteChannel = Pick<
  NotificationChannel,
  "type" | "recipient" | "recipient_user_id" | "recipient_display_name" | "disabled_reason" | "deliverable"
>;

export type RouteChip =
  | { kind: "none" }
  /** Solid chip; the toggle is locked and `unlock` is its tooltip. */
  | { kind: "disabled"; text: string; unlock: string }
  /** Dashed chip; the channel keeps its own switch. */
  | { kind: "notRoute"; text: string }
  /** FR-041c mock 3m′ / 3m″: dashed chip with an ink head — the channel IS a route, through its
   *  live fallback (`deliverable.via: "fallback"`, §6.3). */
  | { kind: "via"; text: string };

/**
 * The chip under a channel's name. `disabled_reason` wins; then a route through the channel's live
 * fallback (`deliverable.via`, FR-041c §6.3 — read from the server, never inferred); then a
 * `deliverable.route === false` whose reason is not the channel's own switch (`disabled` needs no
 * mark, ruling 9); else none. `selfUserId` is the signed-in user, whose own channel reads "you … —
 * add one". `fallbackName` is the name of the channel `fallback_channel_id` names, looked up in the
 * same project's list (the read carries only the id); without it the chip says "its fallback".
 */
export function routeChip(
  ch: RouteChannel,
  ctx: { selfUserId: string | null | undefined; fallbackName?: string | null },
): RouteChip {
  if (!isPhoneChannel(ch.type)) return { kind: "none" };
  if (ch.disabled_reason === "number_unverified") {
    return { kind: "disabled", text: "Disabled · number not confirmed", unlock: "Confirm the number to enable this channel" };
  }
  if (ch.disabled_reason === "recipient_deleted") {
    return {
      kind: "disabled",
      text: "Disabled · the recipient's account was deleted",
      unlock: "The recipient was deleted — pick another person or delete the channel",
    };
  }
  const dv = ch.deliverable;
  if (dv?.route === true && dv.via === "fallback") {
    const to = ctx.fallbackName ? `alerts go to ${ctx.fallbackName}` : "alerts go to its fallback channel";
    // Mock 3m′ / 3m″: the obstacle the fallback stands in for, then where the alerts go.
    const why =
      dv.reason === "telephony_disabled"
        ? "phone alerts are off — "
        : dv.reason === "voice_unsupported_by_provider"
          ? "the provider cannot place calls — "
          : "";
    return { kind: "via", text: `Route via fallback · ${why}${to}` };
  }
  if (!dv || dv.route !== false || dv.reason === "disabled") return { kind: "none" };
  const self = ch.recipient === "user" && !!ctx.selfUserId && ch.recipient_user_id === ctx.selfUserId;
  const name = ch.recipient_display_name || "";
  const reason = dv.reason;
  const why = ((): string => {
    if (reason === undefined) return "";
    switch (reason) {
      // §6.5 "Words", mock c 3m′/3m″ (G31): the obstacle may be the project's own block.
      case "telephony_disabled":
        return "phone alerts are off for this project";
      case "voice_unsupported_by_provider":
        return "the provider in use cannot place calls";
      case "no_verified_number":
        if (self) return "you have no verified number — add one";
        return name ? `${name} has no verified number` : "the recipient has no verified number";
      case "recipient_not_eligible":
        return name ? `${name} can no longer open this project` : "the recipient can no longer open this project";
      case "number_unverified":
        return "number not confirmed";
      case "recipient_deleted":
        return "the recipient's account was deleted";
      default: {
        const unreachable: never = reason;
        return String(unreachable);
      }
    }
  })();
  return { kind: "notRoute", text: why ? `Not a route · ${why}` : "Not a route" };
}

/** Whom a phone channel sends to, for the row's "to …" line (mock 3e): the mask of a number
 *  (`mono`), "you" for the reader's own channel, the recipient's name (§14 point 1), or "a deleted
 *  account" (`deleted`, drawn in italics) once the recipient is gone. Only a missing
 *  `recipient_user_id` means deleted — a living person may have an empty name. Null for a text
 *  channel. */
export function channelRecipientLabel(
  ch: Pick<NotificationChannel, "type" | "recipient" | "recipient_user_id" | "recipient_display_name" | "number_masked">,
  ctx: { selfUserId: string | null | undefined },
): { text: string; style: "plain" | "mono" | "deleted" } | null {
  if (!isPhoneChannel(ch.type)) return null;
  if (ch.recipient === "number") return ch.number_masked ? { text: ch.number_masked, style: "mono" } : null;
  if (!ch.recipient_user_id) return { text: "a deleted account", style: "deleted" };
  if (ctx.selfUserId && ch.recipient_user_id === ctx.selfUserId) return { text: "you", style: "plain" };
  // A living person with no name reads as the route chip under it does: "the recipient" (review M-5).
  return { text: ch.recipient_display_name || "the recipient", style: "plain" };
}

// ── Incident references (D21) ───────────────────────────────────────────────────────────────────

const CROCKFORD = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";

/** Mirrors `domain.NormalizeIncidentRef`: exactly 8 characters, any case, I/L → 1 and O → 0, the
 *  Crockford alphabet only. `null` → the "No incident found" page without a request (mock 5d). */
export function normalizeIncidentRef(s: string): string | null {
  if (s.length !== 8) return null;
  let out = "";
  for (const raw of s) {
    if (raw.charCodeAt(0) >= 0x80) return null;
    let ch = raw.toUpperCase();
    if (ch === "I" || ch === "L") ch = "1";
    else if (ch === "O") ch = "0";
    if (!CROCKFORD.includes(ch)) return null;
    out += ch;
  }
  return out.length === 8 ? out : null;
}

// ── generic_http headers ────────────────────────────────────────────────────────────────────────

const TOKEN_RE = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/;

export type HeaderParse = { ok: true; headers: Record<string, string> } | { ok: false; line: number };

/** "Name: value" per non-empty line; the name is an HTTP token, the value is trimmed. A line that
 *  is not one reports its 1-based number. Empty text is an empty map. */
export function parseHeaderLines(text: string): HeaderParse {
  const headers: Record<string, string> = {};
  const lines = text.split(/\r?\n/);
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].trim();
    if (line === "") continue;
    const at = line.indexOf(":");
    if (at <= 0) return { ok: false, line: i + 1 };
    const name = line.slice(0, at).trim();
    if (!TOKEN_RE.test(name)) return { ok: false, line: i + 1 };
    headers[name] = line.slice(at + 1).trim();
  }
  return { ok: true, headers };
}

// ── The test SMS (mock 1i, revision 8 §4.1) ─────────────────────────────────────────────────────

/** Short words for the closed set of `transport_class`. */
export const TRANSPORT_CLASS_LABEL: Record<TransportClass, string> = {
  "destination refused by the delivery egress policy": "egress policy refused",
  "certificate not accepted": "certificate not accepted",
  "the server does not speak TLS": "no TLS",
  "TLS handshake failed": "TLS handshake failed",
  timeout: "timeout",
  "DNS lookup failed": "DNS lookup failed",
  "connection refused": "connection refused",
  "connection failed": "connection failed",
};

export interface TestSmsMessage {
  tone: "ok" | "bad" | "warn";
  /** "✓ Accepted by the provider", "Rejected by the gateway", … */
  lead: string;
  /** The mono part: "HTTP 201", "HTTP 400 · code 21211", or "". */
  status: string;
  /** The short label of `transport_class`, when the provider was not reached. */
  transportClass: string | null;
  /** What to do next: "Check your phone.", … */
  advice: string;
  /** The whole row as one sentence. */
  text: string;
}

function testMsg(tone: TestSmsMessage["tone"], lead: string, status: string, transportClass: string | null, advice: string): TestSmsMessage {
  const text = `${lead}${status ? ` · ${status}` : ""}${transportClass ? ` (${transportClass})` : ""}. ${advice}`;
  return { tone, lead, status, transportClass, advice, text };
}

/** The 1i row for a 200 answer of `POST /settings/telephony/test-sms` (a refusal is a 200 too). */
export function testSmsMessage(
  r: TelephonyTestSMSResult,
  provider: TelephonyProvider | string,
  responseCodeField: string,
): TestSmsMessage {
  const gateway = provider === "generic_http";
  const status = r.http_status > 0 ? `HTTP ${r.http_status}` : "";
  switch (r.outcome) {
    case "sent":
      return testMsg("ok", "✓ Accepted by the provider", status, null, "Check your phone.");
    case "rejected": {
      if (r.http_status >= 300 && r.http_status < 400) {
        return testMsg("bad", "Rejected", status, null, "A redirect is not followed; put the final URL in the settings.");
      }
      const lead = gateway ? "Rejected by the gateway" : "Rejected by the provider";
      const full = statusText(r.http_status, r.provider_code || null);
      if (gateway && !r.provider_code && !responseCodeField.trim()) {
        return testMsg("bad", lead, full, null, "Set “Error code field” to see the gateway's own code.");
      }
      return testMsg("bad", lead, full, null, "Check the From number and the account.");
    }
    case "unreachable":
    default: {
      const tc = r.transport_class ? (TRANSPORT_CLASS_LABEL[r.transport_class] ?? r.transport_class) : null;
      const lead = r.http_status > 0 ? "No usable answer from the provider" : "No answer from the provider";
      return testMsg("warn", lead, statusText(r.http_status, r.provider_code || null), tc, "The message may or may not have been sent.");
    }
  }
}

// ── Errors (ReasonError: branch on `reason`, show `error`) ──────────────────────────────────────

/** The `reason` of a ReasonError, or "" — branch on it, never on the text or the status alone. */
export function phoneErrorReason(err: unknown): PhoneReason | "" {
  if (err && typeof err === "object" && "reason" in err) {
    const r = (err as { reason?: unknown }).reason;
    if (typeof r === "string") return r as PhoneReason;
  }
  return "";
}

/** The server's sentence as it is (rulings 8 and 9), or the fallback when it sent none. */
export function phoneErrorMessage(err: unknown, fallback: string): string {
  if (err && typeof err === "object" && "error" in err) {
    const e = (err as { error?: unknown }).error;
    if (typeof e === "string" && e !== "") return e;
  }
  return fallback;
}

/**
 * A send refused by a monthly quota (FR-041c §6.1, mock 2v-1 / 2v-2 / 3q): the server's sentence
 * starts lower-case and carries no lead ("this instance's monthly SMS limit is reached. …"), so the
 * SPA puts "Not sent: " — or "Not called: " for a code spoken by a call — before it. Any other
 * refusal reads `phoneErrorMessage` as before.
 */
export function sendRefusalMessage(err: unknown, fallback: string, via: "sms" | "voice" = "sms"): string {
  const sentence = phoneErrorMessage(err, fallback);
  if (phoneErrorReason(err) !== "quota_exceeded" || sentence === fallback) return sentence;
  return `${via === "voice" ? "Not called" : "Not sent"}: ${sentence}`;
}

// ── Code states (mock §2, 2c–2f) — Account → Phone and a number channel's verification (3b-2) ────

/** The way a code was sent: by SMS, or spoken by a call (spec revision 9, `via`). */
export type CodeVia = "sms" | "voice";

/**
 * What the last send of a code from Account → Phone did: it went by SMS or by a call, or the
 * provider refused or could not be reached ("undelivered", a 502). The backend stores the new code
 * (ending the previous one) before it calls the provider, so after a 502 no running code reached
 * the phone.
 */
export type PhoneCodeSend = CodeVia | "undelivered";

/** What a Verify refusal does to the form: its line, a red code field, or a spent code. */
export interface CodeAnswer {
  line: string;
  /** 2c: the field turns red; Verify stays usable. */
  incorrect: boolean;
  /** 2d / 2e: the code is spent; Verify waits for a new one. */
  dead: boolean;
}

/**
 * The mock's line for a code state, or null when `reason` is not one (read the server's sentence).
 * `via` is the way the running code went; null when the page does not know it (a code sent before a
 * reload while calls are possible), and the line then names neither way.
 */
export function codeAnswer(reason: PhoneReason | "", via: CodeVia | null): CodeAnswer | null {
  switch (reason) {
    case "code_incorrect":
      return {
        line:
          via === "voice"
            ? "That code is not right. Check the code from the most recent call and try again."
            : via === "sms"
              ? "That code is not right. Check the most recent SMS and try again."
              : "That code is not right. Check the most recent code and try again.",
        incorrect: true,
        dead: false,
      };
    case "code_expired":
      return { line: "This code has expired — codes work for 10 minutes. Send a new one.", incorrect: false, dead: true };
    case "code_attempts_exhausted":
      return { line: "Too many wrong codes — this code no longer works. Send a new one.", incorrect: false, dead: true };
    default:
      return null;
  }
}

/** 2f, the fallback under a refused send when the server's `send_limited` carries no sentence. */
export const CODE_SEND_LIMITED =
  "No code sent: too many codes were requested. You can get 3 codes an hour, and a number gets at most 10 a day. Try again later.";
/** Fallbacks for an answer with no `error` sentence (a bare 501, a dropped connection). */
export const CODE_SEND_FAILED = "No code sent.";
export const CODE_VERIFY_FAILED = "The code could not be checked.";

// ── D28: who may edit, switch or delete a phone channel ─────────────────────────────────────────

/**
 * Whether the caller may update or delete this phone channel, judged against the channel as stored
 * (D28; `mayHold` in internal/api/handlers_phonechannels.go): a project admin any; an editor only a
 * person channel that phones themselves — never a number channel, another person's, or a deleted
 * recipient's. Callers check `canProjectWrite` first; this decides only among writers.
 */
export function canHoldPhoneChannel(
  ch: Pick<NotificationChannel, "recipient" | "recipient_user_id">,
  ctx: { projectAdmin: boolean; selfUserId: string | null | undefined },
): boolean {
  if (ctx.projectAdmin) return true;
  return ch.recipient === "user" && !!ctx.selfUserId && ch.recipient_user_id === ctx.selfUserId;
}

// ── Account → Phone (mock decision 9) ───────────────────────────────────────────────────────────

/** The fixed list of alert languages; each matches `domain.phoneLanguageRe`. */
export const VOICE_LANGUAGES: readonly string[] = [
  "en-US",
  "en-GB",
  "de-DE",
  "fr-FR",
  "es-ES",
  "it-IT",
  "nl-NL",
  "pt-BR",
  "pt-PT",
  "pl-PL",
  "tr-TR",
  "ru-RU",
  "uk-UA",
  "sv-SE",
  "da-DK",
  "nb-NO",
  "fi-FI",
  "ja-JP",
  "ko-KR",
  "zh-CN",
];

// ── FR-041b: what the provider reported, the voice retry, actions by phone, the snooze ───────────
// Mock phone-alerts-b §3 (3h, 3i) and §4 (4h–4o); spec §4.5, §5.3–§5.5. Every clock below is the
// viewer's, through wallclock's `instantClockDayLabel`, as part (a)'s rows (NFR-025).

/** The outlined chip's hue: the reason chip's hues, drawn outlined so it never reads as a second
 *  reason (mock "Two chips, two facts"). */
export type CallbackTone = "ok" | "warn" | "bad" | "cfg";

export const CALLBACK_TONE_CLASS: Record<CallbackTone, string> = {
  ok: "border-current bg-transparent text-up",
  warn: "border-current bg-transparent text-degraded",
  bad: "border-current bg-transparent text-down",
  cfg: "border-current bg-transparent text-ink-3",
};

export interface CallbackChip {
  text: string;
  /** "0:41" for an answered call (`duration_s`), drawn in mono after the text; else null. */
  duration: string | null;
  tone: CallbackTone;
}

/** A call's length as m:ss ("0:41", "2:05"). */
export function callDuration(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}

/** The statuses a provider reports on the way (domain.phoneTerminalCallbackStatuses' complement as
 *  the backend tests it): nothing is drawn for them — "the row reads as in part (a) until the final
 *  report arrives" (4o). */
const CALLBACK_NOT_FINAL = new Set(["queued", "sending", "sent", "ringing", "in-progress", "initiated", "accepted", "scheduled", "read"]);

function withCode(word: string, code: string | null): string {
  return code ? `${word} · code ${code}` : word;
}

/**
 * The provider's final report (`callback_status`) as the outlined chip after the reason (4o):
 * "Answered 0:41", "Delivered", "No answer", "Busy", "Failed · code …", "Undelivered · code …",
 * "Canceled". Nothing before a final report; any other status as stored, never dropped (P7). The
 * code is the callback's, stored in `provider_code` (§4.5).
 */
export function callbackChip(
  d: Pick<PhoneDelivery, "callback_status" | "duration_s" | "provider_code">,
): CallbackChip | null {
  const st = d.callback_status;
  if (!st || CALLBACK_NOT_FINAL.has(st)) return null;
  switch (st) {
    case "completed":
      return { text: "Answered", duration: d.duration_s === null ? null : callDuration(d.duration_s), tone: "ok" };
    case "delivered":
      return { text: "Delivered", duration: null, tone: "ok" };
    case "no-answer":
      return { text: "No answer", duration: null, tone: "warn" };
    case "busy":
      return { text: "Busy", duration: null, tone: "warn" };
    case "failed":
      return { text: withCode("Failed", d.provider_code), duration: null, tone: "bad" };
    case "undelivered":
      return { text: withCode("Undelivered", d.provider_code), duration: null, tone: "bad" };
    case "canceled":
      return { text: "Canceled", duration: null, tone: "cfg" };
    default:
      return { text: st, duration: null, tone: "cfg" };
  }
}

/** 4h's sentence on an SMS to a fixed number: it carries no reply code because a shared phone names
 *  nobody (D13), so its replies could act as no one (1j says the same on the Telephony card). */
export const FIXED_NUMBER_NO_CODE = "no reply code: a fixed number names nobody";

/** What the incident's Phone panel says about a delivery's reply code, at the end of its second line. */
export type DeliveryAck = { kind: "state"; state: "open" | "closed" } | { kind: "fixed"; text: string };

/**
 * The reply code on a delivery row (4h; owner ruling 2026-11-20): the code's state — "reply code ·
 * open|closed", never the code — when one was issued; on an SMS to a fixed number (`recipient_kind:
 * number`) that went out (`reason: sent`, as 4h draws it) without one, why it has none
 * (FIXED_NUMBER_NO_CODE); nothing otherwise — a fixed number's row that sent nothing (no message
 * carried anything), a person's SMS without a code (a recovery, replies not set up) and every call,
 * which never carries one (controller ruling 2026-11-20).
 */
export function deliveryAck(d: Pick<PhoneDelivery, "kind" | "ack" | "recipient_kind" | "reason">): DeliveryAck | null {
  if (d.ack === "open" || d.ack === "closed") return { kind: "state", state: d.ack };
  if (d.kind === "sms" && d.recipient_kind === "number" && d.reason === "sent") return { kind: "fixed", text: FIXED_NUMBER_NO_CODE };
  return null;
}

/**
 * What a retry row says in place of the alert (4n): "Called again" when the provider was asked —
 * sending, sent, rejected, and the two outcomes of an attempt that got no usable answer — and "Not
 * called again" when a check at retry time closed it (§5.4: `incident_settled` and the ordinary
 * reasons of §4.5, part (c)'s quiet hours and quota included — mock c 4r, 4v).
 */
export function retryOutcome(reason: PhoneDeliveryReason): "Called again" | "Not called again" {
  switch (reason) {
    case "sending":
    case "sent":
    case "provider_rejected":
    case "provider_unreachable":
    case "outcome_unknown":
      return "Called again";
    case "incident_settled":
    case "storm_limited":
    case "not_deliverable":
    case "telephony_disabled":
    case "voice_unsupported_by_provider":
    case "quota_exceeded":
    case "quiet_hours_deferred":
      return "Not called again";
    default: {
      const unreachable: never = reason;
      void unreachable;
      return "Not called again";
    }
  }
}

/** One delivery as a list draws it, with what part (b) adds around the row. */
export interface DeliveryEntry {
  delivery: PhoneDelivery;
  /** A retry row (`retry_of`): drawn with the joining rule and "Called again" / "Not called again". */
  child: boolean;
  /** The clock of the call it repeats, for "retry of the HH:MM:SS call"; null when that call is not
   *  in the list. */
  retryOfClock: string | null;
  /** "calling again at HH:MM:SS" (3i, 4n): the row's `retry_at` while its retry row is not there. */
  retryAtClock: string | null;
}

function deliveryEntry(d: PhoneDelivery, byId: Map<string, PhoneDelivery>, repeated: Set<string>): DeliveryEntry {
  const parent = d.retry_of ? byId.get(d.retry_of) : undefined;
  return {
    delivery: d,
    child: !!d.retry_of,
    retryOfClock: parent ? instantClockDayLabel(parent.created_at).clock : null,
    retryAtClock: d.retry_at && !repeated.has(d.id) ? instantClockDayLabel(d.retry_at).clock : null,
  };
}

function indexDeliveries(ds: PhoneDelivery[]) {
  const byId = new Map(ds.map((d) => [d.id, d]));
  const repeated = new Set(ds.flatMap((d) => (d.retry_of ? [d.retry_of] : [])));
  return { byId, repeated };
}

/**
 * A channel's list (3h, 3i): the API's newest-first order, except that a retry sits directly under
 * the call it repeats. A retry whose call is not in the list (past the last 50) keeps its place.
 */
export function channelDeliveryEntries(ds: PhoneDelivery[]): DeliveryEntry[] {
  const { byId, repeated } = indexDeliveries(ds);
  const childrenOf = new Map<string, PhoneDelivery[]>();
  for (const d of ds) {
    if (d.retry_of && byId.has(d.retry_of)) childrenOf.set(d.retry_of, [...(childrenOf.get(d.retry_of) ?? []), d]);
  }
  const out: DeliveryEntry[] = [];
  for (const d of ds) {
    if (d.retry_of && byId.has(d.retry_of)) continue; // drawn under its call
    out.push(deliveryEntry(d, byId, repeated));
    for (const c of childrenOf.get(d.id) ?? []) out.push(deliveryEntry(c, byId, repeated));
  }
  return out;
}

/** An action by phone as the incident's Phone panel draws it (4h, 4i, 4k). */
export interface PhoneActionEntry {
  action: PhoneAction;
  /** "Acknowledged" or "Snoozed 30 min". */
  chip: string;
  /** `act` the accent chip, `snz` the pause hue (mock 4 note). */
  tone: "act" | "snz";
  /** The person, resolved at read; null for a deleted or nameless one (nothing is drawn). */
  who: string | null;
  /** "SMS reply", "key 1 on a call" or "key 2 on a call". */
  via: string;
  viaKind: "sms" | "voice";
  /** "answered the 14:06:58 SMS" / "answered the 14:50:00 call"; null when that delivery is gone. */
  answered: string | null;
  /** A snooze's end — "escalation paused until 14:43:12" — or, for the one that reached the cap,
   *  "the 4 h limit is now reached" (4k). Null for an acknowledgement. */
  after: string | null;
}

export type ActivityEntry = { type: "delivery"; entry: DeliveryEntry } | { type: "action"; action: PhoneActionEntry };

/** How a person answered, in words (mock 4 note). */
export function actionVia(a: Pick<PhoneAction, "action" | "via">): string {
  if (a.via === "sms") return "SMS reply";
  return a.action === "ack" ? "key 1 on a call" : "key 2 on a call";
}

/** The facts of a snooze's limit, in whole minutes (§5.3, §5.5 revision 14) — computed from
 *  `granted_seconds`, `cap_seconds` and the two instants ALONE, never from the reader's clock: the two
 *  clocks differ, and the remainder sits on a whole minute, where a fraction of a second turns 30
 *  minutes granted into 31 and one minute left into none (the external review's P2). `granted_seconds`
 *  is the settled snoozes plus the WHOLE current window, run or not, so these numbers are the same
 *  while the snooze runs, after it ended and across the moment the page sees it end. */
interface SnoozeFacts {
  atMs: number;
  untilMs: number;
  capMin: number;
  grantedMin: number;
  /** Whole minutes of the cap not yet granted; 0 is "none left" (the door grants whole minutes). */
  leftCapMin: number;
  runningMin: number;
  endedMin: number;
}

function snoozeFacts(s: IncidentSnooze): SnoozeFacts {
  const atMs = new Date(s.snoozed_at).getTime();
  const untilMs = new Date(s.snoozed_until).getTime();
  const capMin = Math.round(s.cap_seconds / 60);
  // What the door would grant once this window has run: floor((cap - granted) / 1 min). The server
  // rounds granted_seconds UP, so this is exactly the door's answer, never a minute more.
  const leftCapMin = Math.max(0, Math.floor((s.cap_seconds - s.granted_seconds) / 60));
  const grantedMin = capMin - leftCapMin;
  // The current window, in the whole minutes the door grants; the rest of granted was settled before it.
  const runningMin = Math.min(grantedMin, Math.max(0, Math.round((untilMs - atMs) / 60000)));
  return { atMs, untilMs, capMin, grantedMin, leftCapMin, runningMin, endedMin: grantedMin - runningMin };
}

/**
 * The incident's phone activity as ONE list, oldest first (4h, 4i): deliveries and actions merged
 * by time, each keeping the API's own order; a delivery comes before an action of the same instant.
 * A retry is not moved — in an oldest-first list it already follows its call — and an action made
 * between the call and its retry stays between them (4i).
 */
export function incidentActivityEntries(
  ds: PhoneDelivery[],
  actions: PhoneAction[],
  snooze: IncidentSnooze | null,
): ActivityEntry[] {
  const { byId, repeated } = indexDeliveries(ds);
  const facts = snooze ? snoozeFacts(snooze) : null;
  const lastSnooze = [...actions].reverse().find((a) => a.action === "snooze");
  const capText = facts ? pauseLength(facts.capMin) : "";

  const words = (a: PhoneAction): PhoneActionEntry => {
    const answeredRow = a.delivery_id ? byId.get(a.delivery_id) : undefined;
    let after: string | null = null;
    if (a.action === "snooze") {
      if (a === lastSnooze && facts && facts.leftCapMin === 0) after = `the ${capText} limit is now reached`;
      else if (a === lastSnooze && snooze) after = `escalation paused until ${instantClockDayLabel(snooze.snoozed_until).clock}`;
      else if (a.minutes !== null) {
        const end = new Date(new Date(a.created_at).getTime() + a.minutes * 60000);
        after = `escalation paused until ${instantClockDayLabel(end).clock}`;
      }
    }
    return {
      action: a,
      chip: a.action === "ack" ? "Acknowledged" : a.minutes !== null ? `Snoozed ${a.minutes} min` : "Snoozed",
      tone: a.action === "ack" ? "act" : "snz",
      who: a.user_display_name || null,
      via: actionVia(a),
      viaKind: a.via,
      answered: answeredRow
        ? `answered the ${instantClockDayLabel(answeredRow.created_at).clock} ${answeredRow.kind === "voice" ? "call" : "SMS"}`
        : null,
      after,
    };
  };

  const out: ActivityEntry[] = [];
  let i = 0;
  let j = 0;
  while (i < ds.length || j < actions.length) {
    const takeAction =
      j < actions.length &&
      (i >= ds.length || new Date(actions[j].created_at).getTime() < new Date(ds[i].created_at).getTime());
    if (takeAction) out.push({ type: "action", action: words(actions[j++]) });
    else out.push({ type: "delivery", entry: deliveryEntry(ds[i++], byId, repeated) });
  }
  return out;
}

/** A length of pause as the strip prints it: "65 min", "2 h 55 min", "4 h" (4h, 4k–4m) — whole
 *  hours in hours, under two hours in minutes, else both. */
export function pauseLength(minutes: number): string {
  const m = Math.max(0, Math.round(minutes));
  if (m > 0 && m % 60 === 0) return `${m / 60} h`;
  if (m < 120) return `${m} min`;
  return `${Math.floor(m / 60)} h ${m % 60} min`;
}

/** The 4 h limit as a bar and its words (4h, 4k, 4l). */
export interface SnoozeCapBar {
  /** The settled part (4l: everything used), in % of the cap, to one decimal. */
  endedPct: number;
  /** The running snooze, drawn lighter; 0 once it ended. */
  runningPct: number;
  /** "65 min" — granted while running, used once ended. */
  granted: string;
  /** "(35 ended, 30 running)" while a snooze runs after an earlier one; else null. */
  detail: string | null;
  /** "2 h 55 min", or null for "none left". */
  left: string | null;
  /** "4 h". */
  cap: string;
}

export type SnoozeStrip =
  | { state: "running"; until: ClockDayLabel; leftMin: number; by: string | null; cap: SnoozeCapBar }
  | { state: "ended"; until: ClockDayLabel; cap: SnoozeCapBar }
  | { state: "limit"; granted: string; cap: string };

export interface SnoozeClock {
  /** The page's clock (ms). It decides only when a running snooze is drawn as ended before the next
   *  read, and the window's own countdown ("N min left", the header chip) — never a number of the
   *  4 h limit (§5.5 revision 14). */
  now: number;
  /** The incident is acknowledged or resolved: the ladder has stopped, so no strip and no chip. */
  settled: boolean;
}

const pct = (part: number, whole: number) => (whole > 0 ? Math.round((part / whole) * 1000) / 10 : 0);
/** The settled part of a running snooze's bar: the whole granted width less the running part, so the
 *  bar's outer width is the same before and after the page sees the snooze end. */
const endedPct = (f: SnoozeFacts) => Math.max(0, Math.round((pct(f.grantedMin, f.capMin) - pct(f.runningMin, f.capMin)) * 10) / 10);

function running(s: IncidentSnooze, f: SnoozeFacts, now: number): boolean {
  return s.active && now < f.untilMs;
}

/**
 * The strip at the top of the Phone panel (4j–4m): `running` while the snooze is in force (the
 * server's `active`, and its end not yet passed on the page's clock), `ended` once it is over with
 * part of the 4 h left, `limit` once it is over with none left. Null when the incident was never
 * snoozed, or is acknowledged or resolved (4m: the strip goes; the action rows stay).
 */
export function snoozeStrip(s: IncidentSnooze | null, actions: PhoneAction[], c: SnoozeClock): SnoozeStrip | null {
  if (!s || c.settled) return null;
  const f = snoozeFacts(s);
  const until = instantClockDayLabel(s.snoozed_until);
  const cap = pauseLength(f.capMin);
  const left = f.leftCapMin > 0 ? pauseLength(f.leftCapMin) : null;
  if (running(s, f, c.now)) {
    const granted = pauseLength(f.grantedMin);
    let detail: string | null = null;
    if (f.endedMin > 0) {
      let ended = pauseLength(f.endedMin);
      let run = pauseLength(f.runningMin);
      // As the mock prints it: "65 min … (35 ended, 30 running)" — the unit is the total's.
      if (/^\d+ min$/.test(granted) && /^\d+ min$/.test(ended) && /^\d+ min$/.test(run)) {
        ended = ended.replace(" min", "");
        run = run.replace(" min", "");
      }
      detail = `(${ended} ended, ${run} running)`;
    }
    const by = [...actions].reverse().find((a) => a.action === "snooze");
    return {
      state: "running",
      until,
      leftMin: Math.max(0, Math.floor((f.untilMs - c.now) / 60000)),
      by: by ? (by.user_display_name ? `by ${by.user_display_name}, ${actionVia(by)}` : `by ${actionVia(by)}`) : null,
      cap: { endedPct: endedPct(f), runningPct: pct(f.runningMin, f.capMin), granted, detail, left, cap },
    };
  }
  if (!left) return { state: "limit", granted: pauseLength(f.grantedMin), cap };
  return {
    state: "ended",
    until,
    cap: { endedPct: pct(f.grantedMin, f.capMin), runningPct: 0, granted: pauseLength(f.grantedMin), detail: null, left, cap },
  };
}

/** The header chip next to the escalation chip (4h, 4j): only while the snooze runs. */
export function snoozeHeaderChip(s: IncidentSnooze | null, c: SnoozeClock): string | null {
  if (!s || c.settled) return null;
  const f = snoozeFacts(s);
  if (!running(s, f, c.now)) return null;
  const left = Math.max(0, Math.floor((f.untilMs - c.now) / 60000));
  return `⏸ escalation snoozed until ${instantClockDayLabel(s.snoozed_until).clock.slice(0, 5)} · ${left}m left`;
}
