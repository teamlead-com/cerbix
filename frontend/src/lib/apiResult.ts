// iter-0232 round 3, item 8 (D-0297): how the SPA judges an openapi-fetch answer.
//
// openapi-fetch gives `error` only when a refusal carried a body it could read. An empty 502 or 503
// from a proxy answers with `error` undefined (a `Content-Length: 0`) or `""` (an empty text) — and
// `if (res.error)` took both for success: an empty 502 to a delete removed the row from the list, an
// empty 503 to a password change said "Password changed.". So every answer is judged here, by its
// status first: `refused(res)` is the one test of an action's answer (the source guard
// `apiResult.guard.spec.ts` holds every call site to it).
//
// A request that is rejected (no answer at all) throws; each caller catches it and says its own
// sentence, never the browser's words ("Failed to fetch").

/** The parts of an openapi-fetch answer judged here; a test double may leave `response` out. */
export interface ApiAnswer {
  data?: unknown;
  error?: unknown;
  response?: { ok?: boolean; status?: number } | Response;
}

/**
 * The server did not do what was asked: the answer is not a 2xx — with a body or without one — or it
 * carries an error body. An action whose answer is needed checks its body as well (`!res.data`),
 * since a 2xx without a body is no answer either.
 */
export function refused(res: ApiAnswer): boolean {
  if (res.error !== undefined) return true;
  const r = res.response;
  if (!r) return false;
  if (typeof r.ok === "boolean") return !r.ok;
  // A double that gives the status alone is judged by it, as `ok` would be.
  return typeof r.status === "number" && (r.status < 200 || r.status > 299);
}

/**
 * A read that brought nothing to show: refused, or a 2xx without a body (iter-0232 round 2: only a
 * MISSING body — a JSON `null` is a body, and a list's `null` is an empty list).
 */
export function unread(res: ApiAnswer): boolean {
  return refused(res) || res.data === undefined;
}

/** The server's own sentence of a refusal (`{"error": "…"}`), or the caller's when it sent none. */
export function refusalText(res: ApiAnswer, fallback: string): string {
  const said = (res.error as { error?: unknown } | null | undefined)?.error;
  return typeof said === "string" && said.trim() !== "" ? said : fallback;
}

/**
 * iter-0232 round 4, item 13: an error whose message is a sentence the SPA wrote for the person — the
 * server's own refusal sentence included (`refusalText`). It is the only error whose text is shown:
 * any other error (a rejected request's TypeError, an abort) carries the browser's words.
 */
export class UserFacingError extends Error {
  override name = "UserFacingError";
}

/** The sentence a caught error carries for the person, or the caller's own: never the browser's words. */
export function sayOf(error: unknown, fallback: string): string {
  return error instanceof UserFacingError && error.message.trim() !== "" ? error.message : fallback;
}
