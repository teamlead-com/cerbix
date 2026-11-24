// FR-041c §6.4 — a person's quiet hours on Settings → Account → Phone (mock 2k–2u). Pure: no Vue,
// no store, no request.
//
// What the SPA does NOT do: it never judges "in force now" — that is `quiet_hours.active`, computed
// by the server at the read (§6.4, the reason §5.5 gives for the snooze). What it does refuse itself,
// before anything is sent (spec revision 15: a 400 on quiet hours carries no `reason`): start = end,
// a time the server's HH:MM rule refuses, and an empty zone or one this browser's list lacks — in
// the mock's grammar (2q). A zone the browser knows and the server cannot load is still the
// server's sentence. The words "the next morning" are arithmetic on the two typed wall-clock values
// only, never on a clock.

import type { components } from "@/api/schema";
import { phoneErrorMessage } from "@/lib/phone";

export type QuietHours = NonNullable<components["schemas"]["UserQuietHours"]>;

/** The server's `HH:MM` rule exactly (internal/domain QuietHours.Validate): 00:00 to 23:59, two digits each. */
const TIME_RE = /^([01][0-9]|2[0-3]):[0-5][0-9]$/;
/** The server's shape of a zone name before it asks the database (the same Validate). */
const ZONE_RE = /^[A-Za-z][A-Za-z0-9_+\-/]*$/;
const ZONE_MAX = 64;

/** Minutes after midnight of an `HH:MM` value — the server's shape, so the hint never agrees with a
 *  value Save would have refused — or null when it is not one. */
function minutesOf(v: string): number | null {
  const t = v.trim();
  if (!TIME_RE.test(t)) return null;
  return Number(t.slice(0, 2)) * 60 + Number(t.slice(3, 5));
}

/** Whether the window crosses midnight (2n): Until earlier than From. False while either is not a time. */
export function crossesMidnight(start: string, end: string): boolean {
  const a = minutesOf(start);
  const b = minutesOf(end);
  return a !== null && b !== null && b < a;
}

/** The saved window as 2o prints it: "23:00 – 07:00 the next morning", or "00:30 – 06:30". */
export function quietWindowLabel(q: Pick<QuietHours, "start" | "end">): string {
  const base = `${q.start} – ${q.end}`;
  return crossesMidnight(q.start, q.end) ? `${base} the next morning` : base;
}

/**
 * The zone select's choices (2m): the IANA names this browser knows, plus the stored zone and the
 * browser's own when the list lacks them (an alias, or an older engine), and UTC. Sorted. The list
 * only offers; whether the server can load a zone is the server's answer (2q).
 */
export function timeZoneChoices(...keep: (string | null | undefined)[]): string[] {
  let known: string[] = [];
  try {
    const f = (Intl as { supportedValuesOf?: (k: "timeZone") => string[] }).supportedValuesOf;
    if (typeof f === "function") known = f("timeZone");
  } catch {
    known = [];
  }
  const set = new Set(known);
  set.add("UTC");
  for (const z of keep) if (z) set.add(z);
  return [...set].sort((a, b) => a.localeCompare(b));
}

/**
 * The SPA's own refusal of a window before it is sent (2q's grammar), or null when the server is to
 * be asked. In the server's order: the zone, From, Until, then start = end. `knownZones` is the
 * browser's list as the select offers it (with the stored zone and the browser's own); a zone outside
 * it, or not of the server's shape, is refused. The times are judged as sent (trimmed).
 */
export function quietHoursRefusal(
  q: { tz: string | null | undefined; start: string | null | undefined; end: string | null | undefined },
  knownZones: readonly string[],
): string | null {
  const tz = (q.tz ?? "").trim();
  const start = (q.start ?? "").trim();
  const end = (q.end ?? "").trim();
  if (tz === "") return QUIET_HOURS_NO_ZONE;
  if (tz.length > ZONE_MAX || !ZONE_RE.test(tz) || !knownZones.includes(tz)) {
    return `Not saved: this browser does not know the time zone ${tz}. Choose one from the list.`;
  }
  if (!TIME_RE.test(start)) return QUIET_HOURS_BAD_START;
  if (!TIME_RE.test(end)) return QUIET_HOURS_BAD_END;
  if (start === end) return QUIET_HOURS_SAME;
  return null;
}

export const QUIET_HOURS_NO_ZONE = "Not saved: choose a time zone for your quiet hours.";
export const QUIET_HOURS_BAD_START = "Not saved: “From” must be a time from 00:00 to 23:59, written HH:MM.";
export const QUIET_HOURS_BAD_END = "Not saved: “Until” must be a time from 00:00 to 23:59, written HH:MM.";
/** 2q's words for start = end. */
export const QUIET_HOURS_SAME = "Not saved: quiet hours cannot start and end at the same time.";

/** The SPA's own line when a save or Turn off gets no sentence back (2q: 5xx, or no answer). */
export const QUIET_HOURS_NO_ANSWER = "Not saved: the server did not answer. Your quiet hours are unchanged.";

/** The line under Save or Turn off for a refusal (2q): "Not saved: " + the server's sentence. */
export function quietHoursSaveError(err: unknown): string {
  const sentence = phoneErrorMessage(err, "");
  return sentence ? `Not saved: ${sentence}` : QUIET_HOURS_NO_ANSWER;
}
