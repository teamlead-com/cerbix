// FR-044 / NFR-037 (func-alert-text-bounds.md §3 D1–D3, §8): the length of a typed name, title or
// body, counted and judged the way the server's doors count and judge it.
//
// The three limits below are read by a Go test that parses these exact lines and compares them with
// the server's constants, so the two sides cannot drift. Keep each one on its own line, in this form.
export const NAME_MAX = 120
export const TITLE_MAX = 200
export const BODY_MAX = 10000

/** The word the server's refusal starts with: `<field> must be at most <N> characters` (D2). */
export type BoundField = "name" | "title" | "body";

/**
 * Length as the server counts it: Unicode code points (`utf8.RuneCountInString`), not UTF-16 units
 * and not bytes — the way `monitorBounds.ts` counts a description. The HTML `maxlength` attribute
 * counts UTF-16 units and would stop an emoji name at half the limit, so it is never used for this.
 */
export const textLength = (s: string): number => [...s].length;

/** D2's sentence with its first letter a capital: `Name must be at most 120 characters`. */
export function overLimitSentence(field: BoundField, max: number): string {
  return `${field.charAt(0).toUpperCase()}${field.slice(1)} must be at most ${max} characters`;
}

/** §8: the line under a field whose loaded value is already over the limit and is left as it is. */
export function oldLongHint(field: "name" | "title", max: number): string {
  return `This ${field} is longer than ${max} characters. Shorten it to change it.`;
}

/**
 * D3, as the form can know it before the server answers:
 * - `ok` — the value the form sends is within the limit (rule 1);
 * - `allowed-old-long` — it is over, but the loaded (stored) value is itself over the limit and the
 *   two are equal once the white space at their ends is removed: the server keeps the stored value
 *   (rule 2), so the form submits and only says why the name is long;
 * - `blocked` — anything else over the limit, which the server would refuse (rule 3).
 *
 * `sent` is the value as the door counts it: what the form puts in the request body (most forms trim
 * it, and a door that trims — a notification channel's — counts it trimmed too). `loaded` is the
 * stored value as the form read it, or null/undefined for a new entity.
 */
export type BoundState = "ok" | "blocked" | "allowed-old-long";

export function boundState(sent: string, max: number, loaded?: string | null): BoundState {
  if (textLength(sent) <= max) return "ok";
  if (loaded != null && textLength(loaded) > max && sent.trim() === loaded.trim()) return "allowed-old-long";
  return "blocked";
}

/** What a form shows for one bounded field: the refusal where it shows its errors, or the hint under it. */
export interface BoundCheck {
  state: BoundState;
  /** D2's sentence when `blocked`, else "". */
  error: string;
  /** §8's old-value line when `allowed-old-long` (names and titles only), else "". */
  hint: string;
}

export function checkBound(field: BoundField, max: number, sent: string, loaded?: string | null): BoundCheck {
  const state = boundState(sent, max, loaded);
  return {
    state,
    error: state === "blocked" ? overLimitSentence(field, max) : "",
    hint: state === "allowed-old-long" && field !== "body" ? oldLongHint(field, max) : "",
  };
}
