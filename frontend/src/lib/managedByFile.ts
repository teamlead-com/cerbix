// iter-0232 round 3, item 23 (D-0297): the 409 `managed_by_file` of a monitor route, said in words.
//
// The body is `{"error": "managed_by_file", "management": {…}}`: `management` names the file that owns
// the monitor — or, with `via: "service"`, the file of the file-owned SERVICE that declares it, which a
// delete would rewrite. `management` may be absent (the code alone), and so may its `path`: the
// provider alone is named then. The shape is `ManagedByFileError` of openapi.yaml, `via` included; it
// is typed here with every field optional because the body comes in as `unknown` and is not trusted
// to match it.

interface ManagedByFileBody {
  error?: unknown;
  management?: { provider?: string; path?: string; via?: string } | null;
}

/** "“provider” (path)", or the provider alone when the path is not given. */
function fileOf(m: { provider?: string; path?: string }): string {
  return m.path ? `“${m.provider}” (${m.path})` : `“${m.provider}”`;
}

/** The sentence of a `managed_by_file` refusal, or null for any other body. */
export function managedByFileSentence(body: unknown): string | null {
  const b = body as ManagedByFileBody | null | undefined;
  if (b?.error !== "managed_by_file") return null;
  const m = b.management;
  if (m?.provider && m.via === "service") {
    return `A service from the file provider ${fileOf(m)} declares this monitor. Remove it from that service's file first.`;
  }
  if (m?.provider) return `This monitor is managed by the file provider ${fileOf(m)}. Change it in that file.`;
  return "This monitor is managed by a file provider. Change it in the provider's file.";
}
