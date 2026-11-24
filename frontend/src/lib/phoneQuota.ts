// FR-041c §6.1, §4.1 — the monthly phone quotas: the words and the arithmetic every usage read-out
// and every limit field shares. Settings → Administration → Telephony (mock 1o–1w) draws the
// instance's; Project → Telephony (10a–10j) draws a project's with the same functions.
// Pure: no Vue, no store, no request.
//
// Rules that shape it:
//   * every number is the server's — `used`, `limit` and `warned` of a `PhoneQuotaCounter` — and a
//     percentage is computed from those two numbers only, never from a clock or a guess;
//   * a count is printed as it comes and never capped: usage may read above its limit (§6.1);
//   * the month and its reset are UTC by definition and are printed in UTC (`lib/wallclock`);
//   * a limit is a whole number from 1 to 1,000,000,000, or empty for none (§4.1) — `0` is not
//     "send nothing", and an empty field is never read as zero.

import type { components } from "@/api/schema";
import { utcDayMonthClockLabel, utcMonthLabel } from "@/lib/wallclock";

type Schemas = components["schemas"];

export type PhoneQuotaCounter = Schemas["PhoneQuotaCounter"];
export type PhoneQuotaUsage = Schemas["PhoneQuotaUsage"];
export type InstancePhoneQuotaUsage = Schemas["InstancePhoneQuotaUsage"];
export type OwnProviderProjectUsage = Schemas["OwnProviderProjectUsage"];
export type QuotaKind = "sms_segments" | "call_minutes";
/** Whose quota a read-out or a field is: the words of a refusal and of a lowered limit follow it. */
export type QuotaScope = "instance" | "project";
export type InboundState = Schemas["TelephonyInbound"]["state"];

export const QUOTA_KINDS: readonly QuotaKind[] = ["sms_segments", "call_minutes"];

/** The largest limit the server takes (§4.1: a larger one is refused, it is no limit). */
export const QUOTA_MAX = 1_000_000_000;

/** A kind's row label in the read-out (mock 1o). */
export const QUOTA_KIND_LABEL: Record<QuotaKind, string> = {
  sms_segments: "SMS segments",
  call_minutes: "Call minutes",
};

// ── Numbers ─────────────────────────────────────────────────────────────────────────────────────

/** A whole number with thousands separators, as the mock prints it: 1000 → "1,000". */
export function quotaNumber(n: number): string {
  if (!Number.isFinite(n)) return "—";
  const sign = n < 0 ? "-" : "";
  return sign + String(Math.trunc(Math.abs(n))).replace(/\B(?=(\d{3})+(?!\d))/g, ",");
}

/** True when a limit is set and the use has reached or passed it (mock 1q). */
export function quotaSpent(c: PhoneQuotaCounter): boolean {
  return c.limit !== null && c.used >= c.limit;
}

/**
 * The hue of a kind's bar and number: `none` without a limit (an empty dashed track, 1s), the
 * accent while there is room, `warn` (the degraded hue) from 80 % (1p), `spent` (the down hue) at
 * or over the limit (1q). Judged from `used` and `limit` alone — `warned` is what was MAILED, and a
 * changed limit clears it (§6.1), so it is not the hue.
 */
export type QuotaTone = "none" | "ok" | "warn" | "spent";
export function quotaTone(c: PhoneQuotaCounter): QuotaTone {
  if (c.limit === null) return "none";
  if (c.used >= c.limit) return "spent";
  // used / limit >= 0.8, in integers: both are at most a few billion, far inside 2^53.
  if (c.used * 5 >= c.limit * 4) return "warn";
  return "ok";
}

/** The width of a bar, 0–100: `used / limit`, full at or over the limit; `null` without a limit. */
export function quotaBarPercent(c: PhoneQuotaCounter): number | null {
  if (c.limit === null) return null;
  if (c.limit <= 0 || c.used >= c.limit) return 100;
  if (c.used <= 0) return 0;
  return Math.round((c.used / c.limit) * 1000) / 10;
}

/**
 * The count beside a bar, in two parts so the used figure can be bold (mock 1o, 1q, 1s):
 * `{ used: "412", rest: " of 1,000" }`, `" of 1,000 · limit reached"`, `" of 100 · over the
 * limit"`, `" used · no limit"`.
 */
export function quotaCountParts(c: PhoneQuotaCounter): { used: string; rest: string } {
  const used = quotaNumber(c.used);
  if (c.limit === null) return { used, rest: " used · no limit" };
  const of = ` of ${quotaNumber(c.limit)}`;
  if (c.used > c.limit) return { used, rest: `${of} · over the limit` };
  if (c.used === c.limit) return { used, rest: `${of} · limit reached` };
  return { used, rest: of };
}

export function quotaCountText(c: PhoneQuotaCounter): string {
  const p = quotaCountParts(c);
  return p.used + p.rest;
}

/** A table cell's count (mock 1o, "Projects on their own provider account"): no suffix. */
export function quotaCompactText(c: PhoneQuotaCounter): string {
  if (c.limit === null) return `${quotaNumber(c.used)} used · no limit`;
  return `${quotaNumber(c.used)} of ${quotaNumber(c.limit)}`;
}

/**
 * The grey line under a kind's label: the scope, then the limit, then who set it.
 *   ("this instance")                            → "this instance · limit 1,000" / "this instance · no limit"
 *   ("", "set for each project by the instance's administrator")
 *                                               → "limit 200 · set for each project by the instance's administrator" / "no limit"
 * The note follows a limit only: "no limit" is set by nobody (mock 10a).
 */
export function quotaLimitLine(c: PhoneQuotaCounter, scopeLabel = "", limitNote = ""): string {
  const parts: string[] = [];
  if (scopeLabel) parts.push(scopeLabel);
  if (c.limit === null) parts.push("no limit");
  else {
    parts.push(`limit ${quotaNumber(c.limit)}`);
    if (limitNote) parts.push(limitNote);
  }
  return parts.join(" · ");
}

// ── The month ───────────────────────────────────────────────────────────────────────────────────

/** "2026-11" → "November 2026" — the footer adds "· UTC" itself (mock 1o). */
export function quotaMonthLabel(month: string | null | undefined): string {
  return utcMonthLabel(month).replace(/ UTC$/, "");
}

/** `resets_at` → "1 December, 00:00 UTC": the server's instant, printed in UTC. */
export function quotaResetLabel(resetsAt: string | null | undefined): string {
  return utcDayMonthClockLabel(resetsAt);
}

/**
 * The footer's warnings, from `warned` per kind (mock 1o/1p/1q/1s): "warnings this month: none",
 * "… SMS 80 %", "… SMS 100 %, minutes 100 %"; and "warnings: none without a limit" when neither
 * kind has a limit and nothing was mailed. The send time is not in the read and is not printed.
 */
export function quotaWarnings(u: Pick<PhoneQuotaUsage, "sms_segments" | "call_minutes">): { label: string; value: string } {
  const parts: string[] = [];
  if (u.sms_segments.warned !== null) parts.push(`SMS ${u.sms_segments.warned} %`);
  if (u.call_minutes.warned !== null) parts.push(`minutes ${u.call_minutes.warned} %`);
  if (parts.length) return { label: "warnings this month", value: parts.join(", ") };
  if (u.sms_segments.limit === null && u.call_minutes.limit === null) {
    return { label: "warnings", value: "none without a limit" };
  }
  return { label: "warnings this month", value: "none" };
}

/** The kinds at or over their limit, in the read-out's order. */
export function quotaSpentKinds(u: Pick<PhoneQuotaUsage, "sms_segments" | "call_minutes">): QuotaKind[] {
  return QUOTA_KINDS.filter((k) => quotaSpent(u[k]));
}

/**
 * The refuse box under the bars while a kind is at or over its limit (mock 1q for the instance,
 * 10j-2 for a project), worded for the kinds actually spent; `null` while none is. The mock draws
 * both spent; one spent kind says "limit" and names only what it stops.
 */
export function quotaRefusal(
  u: Pick<PhoneQuotaUsage, "sms_segments" | "call_minutes" | "resets_at">,
  scope: QuotaScope,
): { lead: string; rest: string } | null {
  const spent = quotaSpentKinds(u);
  if (spent.length === 0) return null;
  const both = spent.length === 2;
  const sms = spent.includes("sms_segments");
  const until = `Until ${quotaResetLabel(u.resets_at)} or a higher limit`;
  const verb = both ? "nothing is texted or called" : sms ? "nothing is texted" : "nothing is called";
  if (scope === "project") {
    const lead = both
      ? "This project's monthly limits are reached."
      : `This project's monthly ${sms ? "SMS" : "call-minute"} limit is reached.`;
    return {
      lead,
      rest: `${until}, ${verb} for this project; each alert is recorded as “Quota spent” and goes to its channel's fallback, if it has one. Other projects are not affected.`,
    };
  }
  const lead = both ? "Monthly limits reached." : `Monthly ${sms ? "SMS" : "call-minute"} limit reached.`;
  const what = sms
    ? "alerts, codes for people's own numbers and the test SMS alike"
    : "alerts and codes spoken by a call alike";
  const reply = sms
    ? " A reply to an SMS that arrives on this instance's address is not sent either; the acknowledgement or snooze it would have confirmed is still made."
    : "";
  return {
    lead,
    rest: `${until}, ${verb} through this instance's provider — ${what}. Each alert that would have been phoned is recorded as “Quota spent” and goes to its channel's fallback, if it has one.${reply}`,
  };
}

// ── Limit fields ────────────────────────────────────────────────────────────────────────────────

/** Under a field whose text is not a limit (mock 1t-1, with §4.1's range). */
export const QUOTA_LIMIT_INVALID = "A monthly limit is a whole number from 1 to 1,000,000,000. Leave it empty for no limit.";
/** Under Save when a field is refused before anything is sent. */
export const QUOTA_LIMIT_NOT_SAVED = "Not saved: a monthly limit is a whole number from 1 to 1,000,000,000; leave it empty for no limit.";

export type QuotaLimitParse = { ok: true; value: number | null } | { ok: false };

/**
 * A field's text as a limit: empty (or blanks) is `null`, no limit; a whole number from 1 to
 * 1,000,000,000 — thousands separators "," "_" or a space allowed, as the read-out prints them — is
 * that number. Everything else is refused, `0`, `-5`, `2.5` and `ten` included: none of them is ever
 * turned into "no limit".
 */
export function parseQuotaLimit(text: string | null | undefined): QuotaLimitParse {
  const t = (text ?? "").trim();
  if (t === "") return { ok: true, value: null };
  if (!/^(\d+|\d{1,3}([,_ ]\d{3})+)$/.test(t)) return { ok: false };
  const digits = t.replace(/[,_ ]/g, "");
  if (digits.length > 10) return { ok: false };
  const n = Number(digits);
  if (!Number.isSafeInteger(n) || n < 1 || n > QUOTA_MAX) return { ok: false };
  return { ok: true, value: n };
}

/** The field's error, or "" when its text is a limit or empty. */
export function quotaLimitError(text: string | null | undefined): string {
  return parseQuotaLimit(text).ok ? "" : QUOTA_LIMIT_INVALID;
}

/** A stored limit as a field's text: `null` (no limit) is the empty field. */
export function quotaLimitText(limit: number | null | undefined): string {
  return limit === null || limit === undefined ? "" : String(limit);
}

/**
 * The line under a limit typed below this month's use (mock 1r) — the SPA's own, from the last
 * usage read and the typed value; the server is not asked and answers no 409. "" while the use is
 * unknown (1u), the text is not a limit, there is no limit, or it is not below the use.
 *
 * `stored` is the limit in force (the last settings read). When it is given, a value equal to it
 * says nothing: that limit is already stored, so nothing "stops as you save" — usage above a stored
 * limit is §6.1's unconditional call adjustment or an earlier save, and the bar already says so.
 * Left out (`undefined`), the line follows the typed value alone.
 */
export function quotaBelowUseHint(
  kind: QuotaKind,
  text: string,
  used: number | null | undefined,
  resetsAt: string | null | undefined,
  scope: QuotaScope,
  stored?: number | null,
): string {
  if (used === null || used === undefined) return "";
  const p = parseQuotaLimit(text);
  if (!p.ok || p.value === null || p.value >= used) return "";
  if (stored !== undefined && p.value === stored) return "";
  const sms = kind === "sms_segments";
  const unit = sms ? (used === 1 ? "segment" : "segments") : used === 1 ? "minute" : "minutes";
  const where = scope === "instance" ? "on this instance's provider" : "for this project";
  const what = sms ? `SMS ${where} stops` : `calls ${where} stop`;
  return `Below this month's use (${quotaNumber(used)} ${unit}): ${what} as soon as you save, until ${quotaResetLabel(resetsAt)}.`;
}

/**
 * The line under the call-minute limit, by the inbound state of the SAVED settings (mock 1o′):
 * without callbacks a call counts one minute, and the settings say so beside the quota (§6.1).
 * A project's block (10c) reads its own `inbound.state`; its Public base URL is the instance's.
 */
export function quotaMinutesHint(state: InboundState | null | undefined, scope: QuotaScope = "instance"): string {
  switch (state) {
    case "active":
      return "A call reserves one minute when it is placed; the provider's report then sets it to the minutes spoken, rounded up. A call nobody answered gives its minute back.";
    case "no_public_url":
      return scope === "instance"
        ? "Every call counts one minute, answered or not and however long it lasted: without a Public base URL on this card the provider cannot report a call's length to cerbix."
        : "Every call counts one minute, answered or not and however long it lasted: without the instance's Public base URL the provider cannot report a call's length to cerbix.";
    case "unsupported_by_provider":
      return "A generic HTTP gateway places no calls. The limit is kept, and counts nothing while this provider is in use.";
    case "telephony_disabled":
      return "Phone alerts are off: nothing is texted or called, and nothing is counted.";
    default:
      return "";
  }
}
