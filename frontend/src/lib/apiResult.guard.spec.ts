import { readFileSync, readdirSync, statSync } from "node:fs";
import { join, relative, resolve } from "node:path";
import { describe, expect, it } from "vitest";

import { refused, refusalText, unread } from "@/lib/apiResult";

// iter-0232 round 3, item 8 (D-0297): an action of the SPA took an empty 502 or 503 for success,
// because it judged the answer by `res.error` alone — openapi-fetch leaves `error` undefined for a
// refusal without a body, or "" for an empty text. Every answer is judged by `refused()` (lib/apiResult.ts),
// which reads the status first. This guard reads the sources and holds every call site to that:
//
//   1. No answer of the API client is judged by its `.error` — no `if (res.error)`, `!res.error`,
//      `res.error ? …`, `res.error || …`, `res.error !== undefined` — reads included; and `error` is
//      never destructured out of an answer, where only `if (error)` could judge it.
//   2. Every action (POST, PUT, PATCH, DELETE) keeps its answer in a name, and that answer is judged
//      by `refused(name)` (or `name.some(refused)` for a batch) before the name is bound again, within
//      the function that holds the action (round 4, item 22) — or it goes through a wrapper of the same
//      file that judges it with `refused()` itself. An action whose answer is thrown away is a failure
//      the person never hears of.
//   3. Every read is judged by `unread()`, or by `refused()` with a check of its body (below; round 4,
//      item 14 — wrappers included).
//   4–6. A rejection is handled and said in the SPA's own words: no API call escapes a `try … finally`
//      without a `catch`, every `ws.init()` handles its refusal, and no caught error's own text reaches
//      the person (below; round 4, items 13 and 14).

const SRC = resolve(__dirname, "..");

function walk(dir: string): string[] {
  const out: string[] = [];
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) out.push(...walk(p));
    else if (/\.(ts|vue)$/.test(name) && !/\.spec\.ts$/.test(name) && !/\.d\.ts$/.test(name)) out.push(p);
  }
  return out;
}

/** The source with its comments blanked (kept the same length, so offsets and lines stay true). */
function stripComments(src: string): string {
  let out = "";
  let i = 0;
  let quote = "";
  while (i < src.length) {
    const c = src[i];
    const n = src[i + 1];
    if (quote) {
      out += c;
      if (c === "\\") {
        out += n ?? "";
        i += 2;
        continue;
      }
      if (c === quote) quote = "";
      i++;
      continue;
    }
    if (c === '"' || c === "'" || c === "`") {
      quote = c;
      out += c;
      i++;
      continue;
    }
    if (c === "/" && n === "/") {
      while (i < src.length && src[i] !== "\n") {
        out += " ";
        i++;
      }
      continue;
    }
    if (c === "/" && n === "*") {
      while (i < src.length && !(src[i] === "*" && src[i + 1] === "/")) {
        out += src[i] === "\n" ? "\n" : " ";
        i++;
      }
      out += "  ";
      i += 2;
      continue;
    }
    // An HTML comment of a .vue template.
    if (c === "<" && src.startsWith("<!--", i)) {
      while (i < src.length && !src.startsWith("-->", i)) {
        out += src[i] === "\n" ? "\n" : " ";
        i++;
      }
      out += "   ";
      i += 3;
      continue;
    }
    out += c;
    i++;
  }
  return out;
}

/**
 * A source's lines and the offset each starts at, split once per source: the sweeps ask for the line of
 * every site they look at, and splitting the text again for each made them quadratic in a file's
 * length (iter-0232 round 5, open defect 11).
 */
const lineIndex = new Map<string, { lines: string[]; starts: number[] }>();
function linesOf(src: string): { lines: string[]; starts: number[] } {
  let index = lineIndex.get(src);
  if (!index) {
    const lines = src.split("\n");
    const starts = [0];
    for (let i = 0, at = 0; i < lines.length - 1; i++) starts.push((at += lines[i].length + 1));
    index = { lines, starts };
    lineIndex.set(src, index);
  }
  return index;
}

/** The 1-based line of offset `at`: one more than the line breaks before it. */
function lineOf(src: string, at: number): number {
  const { starts } = linesOf(src);
  let lo = 0;
  let hi = starts.length - 1;
  while (lo < hi) {
    const mid = (lo + hi + 1) >> 1;
    if (starts[mid] <= at) lo = mid;
    else hi = mid - 1;
  }
  return lo + 1;
}

/** The text of the 1-based line `line`. */
const lineText = (src: string, line: number) => linesOf(src).lines[line - 1];

const ID = String.raw`(?<id>[A-Za-z_$][\w$]*(?:\??\.[A-Za-z_$][\w$]*)*)`;
/** Ways of judging an answer by its `.error` (rule 1); `id` is the expression whose `.error` it reads. */
const ERROR_JUDGEMENTS: RegExp[] = [
  new RegExp(String.raw`\bif\s*\(\s*!?\s*${ID}\.error\s*[)&|]`, "g"),
  new RegExp(String.raw`(?:&&|\|\|)\s*!?\s*${ID}\.error\s*(?=$|[)&|?;,:\n])`, "gm"),
  new RegExp(String.raw`!\s*${ID}\.error\b`, "g"),
  new RegExp(String.raw`\b${ID}\.error\s*\?(?![.?])`, "g"),
  new RegExp(String.raw`\b${ID}\.error\s*[!=]==?\s*(?:undefined|null)\b`, "g"),
  new RegExp(String.raw`\b(?:undefined|null)\s*[!=]==?\s*${ID}\.error\b`, "g"),
];
/** `error` destructured out of an answer. */
const DESTRUCTURED_ERROR = /\{[^{}]*\berror\b[^{}]*\}\s*=\s*\(?\s*await\s+api\s*\.\s*[A-Z]+\(/g;

const MUTATION = /\bapi\s*\.\s*(POST|PUT|PATCH|DELETE)\(/g;
const ANY_CALL = /\bapi\s*\.\s*(GET|POST|PUT|PATCH|DELETE)\(/g;

interface Site {
  file: string;
  line: number;
  text: string;
}

function sourceFiles(): { file: string; src: string }[] {
  return allSources().filter(({ src }) => new RegExp(ANY_CALL.source).test(src) || /\.error\b/.test(src));
}

/**
 * The `.error` judgements of a file that are not of an answer: state of the file's own, named here one
 * by one (file and expression), so that every other `.error` judged anywhere is taken for an answer's.
 * An answer reaches a judgement through too many hands — Promise.all, allSettled, a helper's parameter —
 * for the guard to follow it; it is held to the rule wherever it goes.
 */
const NOT_ANSWERS: Record<string, string[]> = {
  "stores/workspace.ts": ["this.transition"], // the organization switch's own failure
  "views/LoginView.vue": ["data"], // the JSON body of a plain fetch to /auth/local/login, read for its sentence
  "views/SettingsView.vue": ["alerting"], // the alerting tab's save error
};

function errorJudgements(): Site[] {
  const hits: Site[] = [];
  for (const { file, src } of sourceFiles()) {
    const own = NOT_ANSWERS[file.split("\\").join("/")] ?? [];
    const at = (index: number) => {
      const line = lineOf(src, index);
      hits.push({ file, line, text: lineText(src, line).trim() });
    };
    for (const re of ERROR_JUDGEMENTS) {
      for (const m of src.matchAll(re)) {
        if (!own.includes(m.groups!.id.replace(/\?\./g, "."))) at(m.index!);
      }
    }
    for (const m of src.matchAll(DESTRUCTURED_ERROR)) at(m.index!);
  }
  return hits;
}

/**
 * The start of the statement that holds the call at `at`: back over balanced brackets, through the
 * argument lists the call sits in (a wrapper's, `Promise.all([`), to a `;` or the `{` of its block.
 */
function statementStart(src: string, at: number): number {
  let depth = 0;
  for (let i = at - 1; i >= 0; i--) {
    const c = src[i];
    if (c === ")" || c === "]" || c === "}") depth++;
    else if (c === "(" || c === "[" || c === "{") {
      if (depth > 0) depth--;
      else if (c === "{") return i + 1;
    } else if (c === ";" && depth === 0) return i + 1;
  }
  return 0;
}

/** The name an action's answer is bound to: the last assignment of its statement, or null. */
function bindingOf(src: string, at: number): { name: string; between: string } | null {
  const head = src.slice(statementStart(src, at), at);
  const assignments = [...head.matchAll(/([A-Za-z_$][\w$]*)\s*=(?![=>])/g)];
  const last = assignments.at(-1);
  if (!last) return null;
  return { name: last[1], between: head.slice(last.index! + last[0].length) };
}

/** The functions a file declares, each with its text (its declaration to its closing brace). */
function functionsOf(src: string): { name: string; body: string }[] {
  const out: { name: string; body: string }[] = [];
  const decl = /^([ \t]*)(?:async\s+function\s+|function\s+|(?:const|let)\s+|async\s+)?([A-Za-z_$][\w$]*)\s*(?:=\s*(?:async\s*)?\(|<[^\n]*?>\s*\(|\()/gm;
  const KEYWORDS = new Set(["if", "for", "while", "switch", "catch", "with", "return", "await", "else", "function", "async"]);
  for (const m of src.matchAll(decl)) {
    if (KEYWORDS.has(m[2])) continue;
    const close = new RegExp(String.raw`\n${m[1]}\}(?!>)`, "g");
    close.lastIndex = m.index!;
    const c = close.exec(src);
    if (c) out.push({ name: m[2], body: src.slice(m.index!, c.index) });
  }
  return out;
}

/** Functions of a file that judge the answer they are handed with `refused()` or `unread()` themselves. */
function judgingWrappers(src: string): Set<string> {
  return new Set(functionsOf(src).filter((f) => /\b(?:refused|unread)\(/.test(f.body)).map((f) => f.name));
}

function unjudgedIn(file: string, src: string): Site[] {
  const hits: Site[] = [];
  const wrappers = judgingWrappers(src);
  for (const m of src.matchAll(MUTATION)) {
    const at = m.index!;
    const line = lineOf(src, at);
    const site = { file, line, text: lineText(src, line).trim() };
    const bound = bindingOf(src, at);
    if (!bound) {
      hits.push({ ...site, text: `${site.text}   ← the answer is not kept` });
      continue;
    }
    const wrapper = bound.between.match(/\bawait\s+([A-Za-z_$][\w$]*)\s*(?:<[^>()]*>)?\s*\(/)?.[1];
    if (wrapper && wrapper !== "api" && wrappers.has(wrapper)) continue;
    // The answer's judgement must come before the name is bound to another answer.
    const name = bound.name.replace(/[$]/g, "\\$");
    const rebind = new RegExp(String.raw`\b${name}\s*=(?![=>])[^;]*?\bapi\s*\.\s*[A-Z]+\(`, "g");
    rebind.lastIndex = at + m[0].length;
    const next = rebind.exec(src);
    // iter-0232 round 4, item 22: within the function that holds the action — a `refused(res)` of a
    // later function judges another answer, not this one.
    const window = src.slice(at, Math.min(next ? next.index : src.length, functionEnd(src, at)));
    const judged = new RegExp(String.raw`\brefused\(\s*${name}\b|\b${name}\.(?:some|filter|find)\(\s*refused\b`).test(window);
    if (!judged) hits.push({ ...site, text: `${site.text}   ← ${bound.name} is not judged by refused()` });
  }
  return hits;
}

function unjudgedActions(): Site[] {
  return sourceFiles().flatMap(({ file, src }) => unjudgedIn(file, src));
}

// ── Rule 3 (iter-0232 round 3, follow-up): every read is judged ─────────────────────────────────
//
// A read's answer taken as `res.data ?? []` or `res.data?.x` with no judgement made a refused read — a
// non-2xx with or without a body, a 2xx without one, a rejection — an empty list or a missing field.
// Every `api.GET` answer is held to a judgement: `unread(name)`, `name.some(unread)`, `refused(name)`
// with a check of its body, or a function of the same file that judges a read it is handed
// (`bodyOf(name)`, `readFailed(name)`, a `read(…)`/`readGroup(…)` wrapper). An answer that is first carried — `Promise.allSettled` and
// then `settledRead(reads[0])` — is followed one step: the names it is carried into must be judged.

const READ = /\bapi\s*\.\s*GET\(/g;

/** The names a read's statement binds: `x = …`, `[a, b] = …`, or none. */
function readBinding(src: string, at: number): { names: string[]; between: string } | null {
  const head = src.slice(statementStart(src, at), at);
  const many = [...head.matchAll(/\[([^\]]*)\]\s*=(?![=>])/g)].at(-1);
  const one = [...head.matchAll(/([A-Za-z_$][\w$]*)\s*=(?![=>])/g)].at(-1);
  if (many && (!one || many.index! > one.index!)) {
    const names = many[1].split(",").map((n) => n.trim());
    const between = head.slice(many.index! + many[0].length);
    // `[a, b] = await Promise.all([x, y])`: the read is the element of the array it sits in.
    const open = between.search(/Promise\.(?:all|allSettled)\(\s*\[/);
    if (open >= 0) {
      let depth = 0;
      let index = 0;
      for (const c of between.slice(between.indexOf("[", open) + 1)) {
        if ("([{".includes(c)) depth++;
        else if (")]}".includes(c)) depth--;
        else if (c === "," && depth === 0) index++;
      }
      const name = names[index];
      return { names: name && /^[A-Za-z_$][\w$]*$/.test(name) ? [name] : [], between };
    }
    return { names: names.filter((n) => /^[A-Za-z_$][\w$]*$/.test(n)), between };
  }
  if (one) return { names: [one[1]], between: head.slice(one.index! + one[0].length) };
  return null;
}

const esc = (n: string) => n.replace(/[$]/g, "\\$");

/** The end of the function that holds `at`: the closing brace at the indentation of its opening line. */
function functionEnd(src: string, at: number): number {
  return enclosingFunction(src, at).end;
}

/** The function that holds `at`: the offset of its opening line, and of its closing brace. */
function enclosingFunction(src: string, at: number): { start: number; end: number } {
  const { lines, starts } = linesOf(src);
  const k = lineOf(src, at) - 1;
  const own = src.slice(starts[k], at).match(/^[ \t]*/)![0].length;
  const opener = /^([ \t]*)(?:(?:export\s+)?(?:async\s+)?function\b.*\{\s*$|(?:async\s+)?(?!(?:if|for|while|switch|catch|with|return|await)\b)[A-Za-z_$][\w$]*\s*(?:<[^\n]*>)?\(.*\)\s*(?::[^{;]*)?\{\s*$|.*=>\s*\{\s*$)/;
  for (let i = k - 1; i >= 0; i--) {
    const offset = starts[i];
    const m = lines[i].match(opener);
    if (m && m[1].length < own) {
      // Its closing brace — not the `}>` that closes a return type written over several lines.
      const close = new RegExp(String.raw`\n${m[1]}\}(?!>)`, "g");
      close.lastIndex = offset;
      const c = close.exec(src);
      const end = c ? c.index : src.length;
      // a function declared before the call and closed already is not its own
      if (end > at) return { start: offset, end };
    }
  }
  return { start: 0, end: src.length };
}

/** The text in which `name`, bound at `from`, is judged: up to its next binding, within its function. */
function windowOf(src: string, name: string, from: number, until = functionEnd(src, from)): string {
  const n = esc(name);
  const next = new RegExp(String.raw`\b(?:const|let)\s+(?:${n}\b|\[[^\]]*\b${n}\b[^\]]*\])|(?<![.\w$])${n}\s*=(?![=>])`, "g");
  next.lastIndex = from;
  const m = next.exec(src);
  return src.slice(from, Math.min(m ? m.index : src.length, until));
}

// iter-0232 round 4, item 14: a read whose body draws state is judged by `unread()`, or by `refused()`
// together with an explicit check of its body (`!name.data`, `name.data === undefined`). `refused()`
// alone passes a 2xx without a body (openapi-fetch's `data: undefined` for a Content-Length of 0), and
// the page drew it as an empty list, "none", or kept nothing — so it is no judgement of a read, in the
// page or in a wrapper the read goes through.

/**
 * `name`'s body is checked: `!name.data`, `!name.data?.x`, `name.data === undefined`, `name.data == null`
 * — or the same of the name its `data` is destructured into (`const { data } = name; if (!data)`).
 */
function bodyChecked(text: string, name: string): boolean {
  const n = esc(name);
  const bodies = [String.raw`${n}\.data`];
  for (const m of text.matchAll(new RegExp(String.raw`\{([^{}]*)\}\s*=\s*${n}\b`, "g"))) {
    const d = m[1].match(/(?:^|,)\s*data\s*(?::\s*([A-Za-z_$][\w$]*))?\s*(?:,|$)/);
    if (d) bodies.push(String.raw`\b${esc(d[1] ?? "data")}`);
  }
  return bodies.some((b) =>
    new RegExp(String.raw`!\s*${b}\b(?!\s*\.[A-Za-z_$])|${b}\s*[!=]==?\s*(?:undefined|null)\b|\b(?:undefined|null)\s*[!=]==?\s*${b}\b`).test(text),
  );
}

/** `name` is judged by `refused()` in `text` (`refused(name)`, `name.some(refused)`). */
function refusedOf(text: string, name: string): boolean {
  const n = esc(name);
  return new RegExp(String.raw`\brefused\(\s*${n}\b|\b${n}\.(?:some|filter|find|every)\(\s*refused\b`).test(text);
}

/** `refused(name)` with no check of `name`'s body anywhere in `text`: a 2xx without a body passes it. */
function refusedAlone(text: string, name: string): boolean {
  return refusedOf(text, name) && !bodyChecked(text, name);
}

/**
 * Functions of a file that judge the READ they are handed: with `unread()`, or with `refused()` and a
 * check of the same answer's body. A wrapper that judges with `refused()` alone (an action's door) is no
 * judge of a read.
 */
function readJudges(src: string): Set<string> {
  const out = new Set<string>();
  for (const f of functionsOf(src)) {
    if (/\bunread\(/.test(f.body)) out.add(f.name);
    else if ([...f.body.matchAll(/\brefused\(\s*([A-Za-z_$][\w$]*)/g)].some((m) => bodyChecked(f.body, m[1]))) out.add(f.name);
  }
  return out;
}

function judgedIn(window: string, name: string, wrappers: Set<string>): boolean {
  const n = esc(name);
  if (new RegExp(String.raw`\bunread\(\s*${n}\b|\b${n}\.(?:some|filter|find|every)\(\s*unread\b`).test(window)) return true;
  if (refusedOf(window, name) && bodyChecked(window, name)) return true;
  for (const m of window.matchAll(new RegExp(String.raw`\b([A-Za-z_$][\w$]*)\s*\(\s*${n}\b`, "g"))) {
    if (wrappers.has(m[1])) return true;
  }
  return false;
}

/**
 * Judging functions another file exports and the views call as a method (`scope.request(gen, run)`):
 * held to the same test in the file that defines them, then accepted wherever they are called.
 */
const IMPORTED_JUDGES: { file: string; name: string }[] = [{ file: "lib/changes.ts", name: "request" }];
function importedJudges(): Set<string> {
  const out = new Set<string>();
  for (const j of IMPORTED_JUDGES) {
    const src = allSources().find(({ file }) => file === j.file)?.src;
    if (src === undefined) throw new Error(`${j.file} is not in the tree read at collection`);
    if (readJudges(src).has(j.name)) out.add(j.name);
  }
  return out;
}

function unjudgedReadsIn(file: string, src: string, imported: Set<string> = new Set()): Site[] {
  const hits: Site[] = [];
  const seen = new Set<string>();
  const wrappers = new Set([...readJudges(src), ...imported]);
  const actionDoors = judgingWrappers(src);
  for (const m of src.matchAll(READ)) {
    const at = m.index!;
    const line = lineOf(src, at);
    const site = { file, line, text: lineText(src, line).trim() };
    const bound = readBinding(src, at);
    // Handed to a judging function of this file (`await read(…, () => api.GET(…))`, `readGroup`).
    const outer = ((bound?.between ?? src.slice(statementStart(src, at), at)).match(/\b([A-Za-z_$][\w$]*)\s*(?:<[^>()]*>)?\s*\(/g) ?? []).map((c) =>
      c.replace(/\s*(?:<[^>()]*>)?\s*\($/, ""),
    );
    if (outer.some((c) => wrappers.has(c))) continue;
    const door = outer.find((c) => actionDoors.has(c));
    if (door) {
      hits.push({ ...site, text: `${site.text}   ← handed to ${door}(), which judges by refused() alone: a 2xx without a body passes` });
      continue;
    }
    if (!bound || bound.names.length === 0) {
      hits.push({ ...site, text: `${site.text}   ← the answer is not kept` });
      continue;
    }
    for (const name of bound.names) {
      const window = windowOf(src, name, at + m[0].length);
      // One line per name of a statement (a Promise.all binds several reads at once).
      const key = `${statementStart(src, at)}:${name}`;
      const hit = (why: string) => {
        if (seen.has(key)) return;
        seen.add(key);
        hits.push({ ...site, text: `${site.text}   ← ${why}` });
      };
      if (refusedAlone(window, name)) {
        hit(`${name} is judged by refused() alone: a 2xx without a body passes`);
        continue;
      }
      if (judgedIn(window, name, wrappers)) continue;
      // Carried one step: `const [a, b] = [carry(name[0]), …]` or `const a = carry(name)`.
      let carried = false;
      for (const c of window.matchAll(new RegExp(String.raw`\b[A-Za-z_$][\w$]*\s*\(\s*${esc(name)}\b`, "g"))) {
        const into = readBinding(window, c.index!);
        if (!into || !into.names.length) continue;
        const windows = into.names.map((x) => ({ x, w: windowOf(window, x, c.index!, window.length) }));
        const alone = windows.find(({ x, w }) => refusedAlone(w, x));
        if (alone) {
          hit(`${alone.x} (carried from ${name}) is judged by refused() alone: a 2xx without a body passes`);
          carried = true;
          break;
        }
        if (windows.every(({ x, w }) => judgedIn(w, x, wrappers))) {
          carried = true;
          break;
        }
      }
      if (!carried) hit(`${name} is not judged by unread() or by refused() with a check of its body`);
    }
  }
  return hits;
}

function unjudgedReads(): Site[] {
  // An imported judge that no longer judges a read is no judge: the reads handed to it are listed.
  const imported = importedJudges();
  return sourceFiles().flatMap(({ file, src }) => unjudgedReadsIn(file, src, imported));
}

// ── Rules 4–6 (iter-0232 round 4, items 13 and 14): a rejection is handled, and said in our words ──
//
//   4. No action escapes a `try … finally` without a `catch`: an API call in the body of such a `try` —
//      with no `.catch(` of its own and no enclosing `try` with a `catch` in the same function — is a
//      rejection the person never hears of (an unhandled rejection; the busy flag ends, nothing is said).
//   5. Every `ws.init()` (the workspace store's read) handles its refusal: it sits in a `try` with a
//      `catch` of the same function, or carries a `.catch(` — and that catch is not empty and does not
//      hand the error to `transportFailure()` (whose sentence is the browser's words).
//   6. No caught error's own text reaches the person: no `e.message`, `String(e)` or `${e}` of a name
//      that a `catch`, a `.catch(` or an `instanceof Error` test binds to an error. A sentence the SPA
//      wrote is shown through `sayOf(e, fallback)` (lib/apiResult.ts), which shows only a UserFacingError's.

/** A `.vue` file's script blocks (the rest blanked, its length and lines kept); a `.ts` file as it is. */
function scriptOf(file: string, src: string): string {
  if (!file.endsWith(".vue")) return src;
  let out = "";
  let at = 0;
  for (const m of src.matchAll(/(<script\b[^>]*>)([\s\S]*?)(<\/script>)/g)) {
    out += src.slice(at, m.index! + m[1].length).replace(/[^\n]/g, " ") + m[2];
    at = m.index! + m[1].length + m[2].length;
  }
  return out + src.slice(at).replace(/[^\n]/g, " ");
}

/** The source with the text of its strings blanked too (same length), so brackets can be matched. */
function codeOnly(src: string): string {
  let out = "";
  let quote = "";
  for (let i = 0; i < src.length; i++) {
    const c = src[i];
    if (quote) {
      if (c === "\\") {
        out += " " + (src[i + 1] === "\n" ? "\n" : " ");
        i++;
      } else if (c === quote) {
        quote = "";
        out += c;
      } else out += c === "\n" ? "\n" : " ";
      continue;
    }
    if (c === '"' || c === "'" || c === "`") quote = c;
    out += c;
  }
  return out;
}

/** The offset of the bracket that closes the one at `open`. */
function matchClose(code: string, open: number): number {
  let depth = 0;
  for (let i = open; i < code.length; i++) {
    const c = code[i];
    if (c === "{" || c === "(" || c === "[") depth++;
    else if (c === "}" || c === ")" || c === "]") {
      depth--;
      if (depth === 0) return i;
    }
  }
  return code.length;
}

interface TryBlock {
  at: number;
  body: [number, number];
  param: string;
  handler: [number, number] | null;
  final: boolean;
}

function tryBlocks(code: string): TryBlock[] {
  const out: TryBlock[] = [];
  for (const m of code.matchAll(/\btry\s*\{/g)) {
    const open = m.index! + m[0].length - 1;
    const close = matchClose(code, open);
    let rest = close + 1;
    let param = "";
    let handler: [number, number] | null = null;
    const c = /^\s*catch\s*(?:\(\s*([A-Za-z_$][\w$]*)?[^)]*\)\s*)?\{/.exec(code.slice(rest));
    if (c) {
      param = c[1] ?? "";
      const hOpen = rest + c[0].length - 1;
      const hClose = matchClose(code, hOpen);
      handler = [hOpen + 1, hClose];
      rest = hClose + 1;
    }
    out.push({ at: m.index!, body: [open + 1, close], param, handler, final: /^\s*finally\s*\{/.test(code.slice(rest)) });
  }
  return out;
}

/** The `.catch(…)` chained on the call that starts at `at` (past any `.then(…)`), as its argument's text, or null. */
function chainedCatch(code: string, at: number): string | null {
  let close = matchClose(code, code.indexOf("(", at));
  for (;;) {
    const c = /^\s*\.\s*(then|catch)\(/.exec(code.slice(close + 1));
    if (!c) return null;
    const hOpen = close + 1 + c[0].length - 1;
    close = matchClose(code, hOpen);
    if (c[1] === "catch") return code.slice(hOpen + 1, close);
  }
}

/** The innermost `try` with a `catch`, of the function that holds `at`, whose body holds `at`. */
function catchingTry(src: string, tries: TryBlock[], at: number): TryBlock | null {
  const fn = enclosingFunction(src, at);
  const around = tries.filter((t) => t.handler && t.at >= fn.start && t.body[0] <= at && at < t.body[1]);
  return around.sort((a, b) => b.at - a.at)[0] ?? null;
}

const siteAt = (file: string, src: string, at: number, why: string): Site => {
  const line = lineOf(src, at);
  return { file, line, text: `${lineText(src, line).trim()}   ← ${why}` };
};

/** A file's script and its code with the strings blanked, read once per source text. */
const prepared = new Map<string, { src: string; code: string; tries: TryBlock[] }>();
function prepare(file: string, raw: string): { src: string; code: string; tries: TryBlock[] } {
  const key = `${file}\0${raw}`;
  let p = prepared.get(key);
  if (!p) {
    const src = scriptOf(file, raw);
    const code = codeOnly(src);
    p = { src, code, tries: tryBlocks(code) };
    prepared.set(key, p);
  }
  return p;
}

function escapingIn(file: string, raw: string): Site[] {
  const { src, code, tries } = prepare(file, raw);
  const hits: Site[] = [];
  for (const t of tries) {
    if (t.handler || !t.final) continue;
    for (const m of code.slice(t.body[0], t.body[1]).matchAll(new RegExp(ANY_CALL.source, "g"))) {
      const at = t.body[0] + m.index!;
      if (chainedCatch(code, at) !== null) continue;
      // A call in a function of its own (a callback) is not this try's.
      if (enclosingFunction(src, at).start > t.at) continue;
      if (catchingTry(src, tries, at)) continue;
      hits.push(siteAt(file, src, t.at, `try…finally without catch: a rejected ${m[1]} escapes`));
      break;
    }
  }
  return hits;
}

function workspaceReadsIn(file: string, raw: string): Site[] {
  const { src, code, tries } = prepare(file, raw);
  const hits: Site[] = [];
  const names = [...code.matchAll(/\b(?:const|let)\s+([A-Za-z_$][\w$]*)\s*=\s*useWorkspace\(\)/g)].map((m) => m[1]);
  for (const name of names) {
    for (const m of code.matchAll(new RegExp(String.raw`\b${esc(name)}\s*\.\s*init\(`, "g"))) {
      const at = m.index!;
      const chained = chainedCatch(code, at);
      if (chained !== null) {
        if (/^\s*(?:async\s*)?\(?\s*[\w$]*\s*\)?\s*=>\s*(?:\{\s*\}|undefined|null|void\s+0)\s*$/.test(chained)) {
          hits.push(siteAt(file, src, at, "ws.init() with an empty .catch(): its failure is not said"));
        }
        continue;
      }
      const t = catchingTry(src, tries, at);
      if (!t) {
        hits.push(siteAt(file, src, at, "ws.init() without a catch: its refusal is an unhandled rejection"));
        continue;
      }
      const handler = code.slice(t.handler![0], t.handler![1]);
      if (!handler.trim()) hits.push(siteAt(file, src, at, "ws.init() with an empty catch: its failure is not said"));
      else if (t.param && new RegExp(String.raw`\btransportFailure(?:Of)?\(\s*${esc(t.param)}\b`).test(handler)) {
        hits.push(siteAt(file, src, at, "ws.init()'s error is handed to transportFailure(): the browser's words"));
      }
    }
  }
  return hits;
}

function errorTextsIn(file: string, raw: string): Site[] {
  const { src, code } = prepare(file, raw);
  const names = new Set<string>();
  for (const re of [
    /\bcatch\s*\(\s*([A-Za-z_$][\w$]*)/g,
    /\.\s*catch\(\s*(?:async\s*)?\(?\s*([A-Za-z_$][\w$]*)\s*(?::[^)=]*)?\)?\s*=>/g,
    /\b([A-Za-z_$][\w$]*)\s+instanceof\s+(?:Error|TypeError|DOMException)\b/g,
  ]) {
    for (const m of code.matchAll(re)) names.add(m[1]);
  }
  const hits: Site[] = [];
  for (const name of names) {
    const n = esc(name);
    for (const m of code.matchAll(new RegExp(String.raw`(?<![.\w$])${n}\s*\.\s*message\b|\bString\(\s*${n}\s*\)`, "g"))) {
      hits.push(siteAt(file, src, m.index!, `the error's own text (${m[0].replace(/\s+/g, "")}) reaches the person`));
    }
    // `${e}` sits in a template string, which codeOnly blanks: read it from the source.
    for (const m of src.matchAll(new RegExp(String.raw`\$\{\s*${n}\s*\}`, "g"))) {
      hits.push(siteAt(file, src, m.index!, `the error's own text (${m[0]}) reaches the person`));
    }
  }
  return hits.sort((a, b) => a.line - b.line);
}

/** Every source of the SPA (rules 4–6 are not about the API client alone), read and stripped once. */
const TREE: readonly { file: string; src: string }[] = walk(SRC)
  .filter((p) => !p.endsWith(join("lib", "apiResult.ts")))
  .map((p) => ({ file: relative(SRC, p).split("\\").join("/"), src: stripComments(readFileSync(p, "utf8")) }));
function allSources(): readonly { file: string; src: string }[] {
  return TREE;
}

/**
 * Each sweep of the tree runs ONCE, while this file is collected — no test's time budget runs then —
 * and its test below holds what it found. A sweep is a bounded walk of the sources, so its answer
 * depends on the tree alone; run inside its test it read and parsed the tree within vitest's 5 s, which
 * ran out on a loaded machine, and the 60 s given to it in round 4 only moved the line (iter-0232
 * round 5, open defect 11).
 */
const SWEPT = {
  errorJudgements: errorJudgements(),
  unjudgedActions: unjudgedActions(),
  importedJudges: importedJudges(),
  unjudgedReads: unjudgedReads(),
  escaping: allSources().flatMap(({ file, src }) => escapingIn(file, src)),
  workspaceReads: allSources().flatMap(({ file, src }) => workspaceReadsIn(file, src)),
  errorTexts: allSources().flatMap(({ file, src }) => errorTextsIn(file, src)),
};

const show = (sites: Site[]) => sites.map((s) => `${s.file}:${s.line}: ${s.text}`);

describe("every answer of the API client is judged by its status (iter-0232 round 3, item 8)", () => {
  it("refused(): a non-2xx with or without a body, or an error body; never a 2xx with its data", () => {
    const res = (status: number, extra: object = {}) => ({ response: new Response(null, { status }), ...extra });
    expect(refused(res(502)), "an empty 502 (Content-Length: 0)").toBe(true);
    expect(refused(res(503, { error: "" })), "an empty-text 503").toBe(true);
    expect(refused(res(500, { error: { error: "internal error" } }))).toBe(true);
    expect(refused(res(409, { error: { error: "managed_by_file" } }))).toBe(true);
    expect(refused(res(200, { data: { id: "x" } }))).toBe(false);
    expect(refused(res(204))).toBe(false);
    expect(refused({ data: [] }), "a double without a response").toBe(false);
    expect(refused({ error: { error: "nope" } })).toBe(true);
    expect(refused({ response: { status: 502 } }), "a double with the status alone").toBe(true);
    expect(refused({ response: { status: 204 } })).toBe(false);
  });

  it("unread(): refused, or a 2xx without a body; a JSON null is a body", () => {
    const res = (status: number, extra: object = {}) => ({ response: new Response(null, { status }), ...extra });
    expect(unread(res(200))).toBe(true);
    expect(unread(res(200, { data: null }))).toBe(false);
    expect(unread(res(200, { data: [] }))).toBe(false);
    expect(unread(res(502))).toBe(true);
  });

  it("refusalText(): the server's sentence, else the caller's — never an empty text", () => {
    expect(refusalText({ error: { error: "slug already exists" } }, "Could not.")).toBe("slug already exists");
    expect(refusalText({ error: "" }, "Could not.")).toBe("Could not.");
    expect(refusalText({ error: "<html>bad gateway</html>" }, "Could not.")).toBe("Could not.");
    expect(refusalText({ error: { error: "  " } }, "Could not.")).toBe("Could not.");
    expect(refusalText({}, "Could not.")).toBe("Could not.");
  });

  it("no answer is judged by its .error alone, reads included", () => {
    expect(show(SWEPT.errorJudgements)).toEqual([]);
  });

  it("every action keeps its answer and judges it with refused()", () => {
    expect(show(SWEPT.unjudgedActions)).toEqual([]);
  });

  it("every imported judge judges the reads handed to it (rule 3)", () => {
    expect([...SWEPT.importedJudges].sort()).toEqual(IMPORTED_JUDGES.map((j) => j.name).sort());
  });

  it("every read keeps its answer and judges it with unread(), or refused() and its body (rule 3)", () => {
    expect(show(SWEPT.unjudgedReads)).toEqual([]);
  });

  it("rule 3 refuses an unjudged read and accepts each judged shape", () => {
    const fn = (body: string) => `async function f() {\n${body}\n}\n`;
    const lines = (body: string) => unjudgedReadsIn("x.ts", fn(body)).map((h) => h.text.split("←")[1]?.trim());
    expect(lines("  const res = await api.GET('/x');\n  list.value = res.data ?? [];"), "taken as data").toEqual(["res is not judged by unread() or by refused() with a check of its body"]);
    expect(lines("  const res = await api.GET('/x');\n  if (res.error) return;"), ".error is no judgement").toEqual(["res is not judged by unread() or by refused() with a check of its body"]);
    expect(lines("  await api.GET('/x');"), "not kept").toEqual(["the answer is not kept"]);
    expect(lines("  const res = await api.GET('/x');\n  if (unread(res)) return;\n  list.value = res.data ?? [];")).toEqual([]);
    expect(lines("  const [a, b] = await Promise.all([\n    api.GET('/a'),\n    other(),\n  ]);\n  if (unread(a)) return;"), "the array element it sits in").toEqual([]);
    expect(lines("  const [a, b] = await Promise.all([\n    other(),\n    api.GET('/b'),\n  ]);\n  if (unread(a)) return;")).toEqual(["b is not judged by unread() or by refused() with a check of its body"]);
    expect(lines("  const reads = await Promise.allSettled([api.GET('/a')]);\n  const [a] = [settle(reads[0])];\n  if (unread(a)) return;"), "carried one step").toEqual([]);
    expect(unjudgedReadsIn("x.ts", "function bodyOf(r) {\n  return unread(r) ? undefined : r.data;\n}\nasync function f() {\n  const res = await api.GET('/x');\n  const list = bodyOf(res);\n}\n"), "a judging function of the file").toEqual([]);
    // iter-0232 round 4, item 14: refused() alone passes a 2xx without a body.
    const ALONE = "res is judged by refused() alone: a 2xx without a body passes";
    expect(lines("  const res = await api.GET('/x');\n  if (refused(res)) return;\n  list.value = res.data ?? [];"), "refused() alone").toEqual([ALONE]);
    expect(lines("  const res = await api.GET('/x');\n  if (refused(res)) return;\n  show(res);"), "refused() alone, the body used elsewhere").toEqual([ALONE]);
    expect(lines("  const res = await api.GET('/x');\n  if (refused(res) || !res.data) return;\n  item.value = res.data;"), "refused() and !res.data").toEqual([]);
    expect(lines("  const res = await api.GET('/x');\n  if (refused(res) || res.data === undefined) return;"), "refused() and === undefined").toEqual([]);
    expect(lines("  const res = await api.GET('/x');\n  const { data } = res;\n  if (refused(res) || !data) return;"), "refused() and its destructured body").toEqual([]);
    expect(lines("  const res = await api.GET('/x');\n  if (refused(res) || !res.data.items) return;"), "!res.data.items is no check: it throws").toEqual([ALONE]);
    expect(lines("  const res = await api.GET('/x');\n  if (unread(res)) return;\n  if (refused(res)) return;"), "unread() first, refused() after: still refused() alone").toEqual([ALONE]);
    expect(
      lines("  const reads = await Promise.allSettled([api.GET('/a')]);\n  const [a] = [settle(reads[0])];\n  if (refused(a)) return;\n  apply(a);"),
      "carried, then refused() alone",
    ).toEqual(["a (carried from reads) is judged by refused() alone: a 2xx without a body passes"]);
    const door = (judge: string) =>
      unjudgedReadsIn(
        "x.ts",
        `async function request(run) {\n  const res = await run();\n  if (${judge}) return { kind: "failed" };\n  return { kind: "ok", data: res.data };\n}\nasync function f() {\n  const out = await request(() =>\n    api.GET('/x'),\n  );\n}\n`,
      ).map((h) => h.text.split("←")[1]?.trim());
    expect(door("refused(res)"), "a wrapper that judges by refused() alone").toEqual(["handed to request(), which judges by refused() alone: a 2xx without a body passes"]);
    expect(door("unread(res)"), "a wrapper that judges by unread()").toEqual([]);
    expect(door("refused(res) || res.data === undefined"), "a wrapper that checks the body").toEqual([]);
  });

  // The guard itself bites: each shape it must refuse, in a source of its own.
  it("the guard refuses each shape it is meant to", () => {
    const judged = (line: string) =>
      ERROR_JUDGEMENTS.some((re) => [...line.matchAll(new RegExp(re.source, re.flags))].some((m) => m.groups!.id.split(/\??\./)[0] === "res")) ||
      new RegExp(DESTRUCTURED_ERROR.source).test(line);
    const shapes = [
      "if (res.error) {",
      "if (!res.error) list.value = [];",
      "msg.value = res.error ? 'no' : 'yes';",
      "if (res.error || !res.data) return;",
      "if (x && !res.error) done();",
      "if (res.error !== undefined) return;",
      "const { data, error } = await api.DELETE(\"/x\");",
    ];
    for (const s of shapes) expect(judged(s), s).toBe(true);
    for (const s of ["if (refused(res)) {", "pwError.value = refusalText(res, 'x');", "const said = (res.error as { error?: string })?.error;", "if (said === known.error) return;"]) {
      expect(judged(s), s).toBe(false);
    }
    const bare = unjudgedIn("x.ts", "async function f() {\n  await api.DELETE('/x');\n}\n");
    expect(bare.map((h) => h.line)).toEqual([2]);
    const errorOnly = unjudgedIn("x.ts", "async function f() {\n  const res = await api.DELETE('/x');\n  if (res.error) return;\n}\n");
    expect(errorOnly.map((h) => h.line)).toEqual([2]);
    const split = unjudgedIn("x.ts", "async function f() {\n  const res = await api\n    .DELETE('/x')\n    .catch(() => null);\n  if (!res) return;\n}\n");
    expect(split.map((h) => h.line), "a call split over lines is seen too").toEqual([2]);
    const wrapped = unjudgedIn("x.ts", "async function send(run) {\n  const res = await run();\n  if (refused(res)) return 1;\n}\nasync function f() {\n  const out = await send(() =>\n    api.PUT('/x'),\n  );\n}\n");
    expect(wrapped, "a wrapper of the file that judges with refused()").toEqual([]);
    const judgedOk = unjudgedIn("x.ts", "async function f() {\n  const res = await api.DELETE('/x');\n  if (refused(res)) return;\n}\n");
    expect(judgedOk).toEqual([]);
  });

  // ── iter-0232 round 4, items 13 and 14 ──────────────────────────────────────────────────────
  it("no API call escapes a try…finally without a catch (rule 4)", () => {
    expect(show(SWEPT.escaping)).toEqual([]);
  });

  it("rule 4 refuses an escaping action and accepts each caught shape", () => {
    const fn = (body: string) => `async function f() {\n${body}\n}\n`;
    const lines = (body: string) => escapingIn("x.ts", fn(body)).map((h) => h.line);
    expect(lines("  try {\n    const res = await api.POST('/x');\n    if (refused(res)) return;\n  } finally {\n    busy.value = false;\n  }"), "try…finally").toEqual([2]);
    expect(lines("  try {\n    const res = await api.POST('/x');\n  } catch {\n    error.value = 'Could not.';\n  } finally {\n    busy.value = false;\n  }")).toEqual([]);
    expect(lines("  try {\n    const res = await api.POST('/x').catch(() => null);\n  } finally {\n    busy.value = false;\n  }"), "its own .catch(").toEqual([]);
    expect(lines("  try {\n    try {\n      await api.DELETE('/x');\n    } finally {\n      busy.value = false;\n    }\n  } catch {\n    error.value = 'Could not.';\n  }"), "an outer catch").toEqual([]);
    expect(lines("  try {\n    list.value = [];\n  } finally {\n    busy.value = false;\n  }"), "no API call").toEqual([]);
    expect(lines("  try {\n    const res = await api.GET(\"/x/{id}\", { params: { path: { id } } });\n  } finally {\n    busy.value = false;\n  }"), "a read, braces in its path").toEqual([2]);
  });

  it("every ws.init() handles its refusal (rule 5)", () => {
    expect(show(SWEPT.workspaceReads)).toEqual([]);
  });

  it("rule 5 refuses an unhandled ws.init() and accepts each handled shape", () => {
    const fn = (body: string) => `const ws = useWorkspace();\nasync function f() {\n${body}\n}\n`;
    const why = (body: string) => workspaceReadsIn("x.ts", stripComments(fn(body))).map((h) => h.text.split("←")[1]?.trim());
    expect(why("  await ws.init();\n  load();")).toEqual(["ws.init() without a catch: its refusal is an unhandled rejection"]);
    expect(why("  try {\n    await ws.init();\n  } catch {\n    // nothing\n  }")).toEqual(["ws.init() with an empty catch: its failure is not said"]);
    expect(why("  try {\n    await ws.init();\n  } catch (e) {\n    error.value = transportFailure(e);\n  }")).toEqual(["ws.init()'s error is handed to transportFailure(): the browser's words"]);
    expect(why("  await ws.init().catch(() => {});")).toEqual(["ws.init() with an empty .catch(): its failure is not said"]);
    expect(why("  try {\n    await ws.init();\n  } catch (e) {\n    error.value = sayOf(e, 'Could not load the workspace.');\n  }")).toEqual([]);
    expect(why("  const ok = await ws.init().then(() => true, () => false).catch(() => false);")).toEqual([]);
    expect(why("  try {\n    onMounted(async () => {\n      await ws.init();\n    });\n  } catch {\n    error.value = 'x';\n  }"), "a catch of another function").toEqual([
      "ws.init() without a catch: its refusal is an unhandled rejection",
    ]);
  });

  it("no caught error's own text reaches the person (rule 6)", () => {
    expect(show(SWEPT.errorTexts)).toEqual([]);
  });

  it("rule 6 refuses each shape of an error's own text", () => {
    const lines = (body: string) => errorTextsIn("x.ts", body).map((h) => h.line);
    expect(lines("try {\n  x();\n} catch (e) {\n  error.value = e instanceof Error ? e.message : 'x';\n}")).toEqual([4]);
    expect(lines("p.catch((err) => {\n  msg.value = String(err);\n});")).toEqual([2]);
    expect(lines("try {\n  x();\n} catch (cause) {\n  msg.value = `Failed: ${cause}`;\n}")).toEqual([4]);
    expect(lines("try {\n  x();\n} catch (e) {\n  msg.value = sayOf(e, 'Could not.');\n}")).toEqual([]);
    expect(lines("const r = refusals.find((x) => x.field === f);\nreturn r?.message ?? '';"), "a field named message of another object").toEqual([]);
  });

  // iter-0232 round 4, item 22: rule 2 judged an action by a `refused()` anywhere after it in the file.
  it("rule 2 looks for the judgement within the action's own function only", () => {
    const later = unjudgedIn(
      "x.ts",
      "async function f() {\n  const res = await api.DELETE('/x');\n  list.value = [];\n}\nasync function g() {\n  const res = await other();\n  if (refused(res)) return;\n}\n",
    );
    expect(later.map((h) => h.line), "a refused() of a later function judges nothing here").toEqual([2]);
    const nested = unjudgedIn("x.ts", "async function f() {\n  const res = await api.DELETE('/x');\n  if (ok) {\n    if (refused(res)) return;\n  }\n}\n");
    expect(nested, "a judgement in a nested block of the same function").toEqual([]);
  });
});
