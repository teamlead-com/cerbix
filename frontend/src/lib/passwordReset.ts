// iter-0232 round 2 (defects 3 and 4): the sentence a password-reset page says for a refusal the server
// answered. Each refusal in its own words:
//
// - a 429 is "too many": the server's own sentence when it sends one, otherwise a fixed one;
// - a 5xx, and any refusal without a sentence, could not be done: the caller's `couldNot`;
// - `known`, when given, names the one answer that has a sentence of its own (the confirm page's
//   expired link), matched on its status AND the server's exact `error`;
// - any other refusal with a sentence says the server's sentence (a 400 about the password).
//
// A request that got no answer at all is the caller's catch, not this.

export const TOO_MANY_ATTEMPTS = "Too many attempts. Try again later.";

export async function refusalSentence(
  res: Response,
  couldNot: string,
  known?: { status: number; error: string; sentence: string },
): Promise<string> {
  const body: unknown = await res.json().catch(() => null);
  const said =
    body && typeof body === "object" && "error" in body && typeof body.error === "string" ? body.error.trim() : "";
  if (known && res.status === known.status && said === known.error) return known.sentence;
  if (res.status === 429) return said || TOO_MANY_ATTEMPTS;
  if (res.status >= 500 || !said) return couldNot;
  return said;
}
