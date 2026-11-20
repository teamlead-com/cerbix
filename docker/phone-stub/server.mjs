// The phone provider stub of the dev stack. It stands where a provider would, in two ways:
//
//   - as a generic HTTP SMS gateway (FR-041a, e2e/tests/phone-alerts.spec.ts): cerbix's telephony
//     settings point at http://phonestub:8026/sms;
//   - as Twilio (FR-041b): the dev cerbix services set CERBIX_TELEPHONY_TWILIO_API_BASE to
//     http://phonestub:8026, so a configuration with provider twilio sends its Messages and Calls
//     here; and on an E2E command the stub posts SIGNED inbound requests back to cerbix — an SMS
//     reply, a keypress on a recorded call, a status callback — signed exactly as Twilio signs them.
//
// Every outbound request it receives is RECORDED and answered — never forwarded. No real provider is
// ever called from the dev stack.
//
// Dependency-free Node 22; run by the stock node:22-alpine image (docker/docker-compose.yml, profile
// "phone"). Dev stacks only. server.test.mjs beside it checks the signing against Twilio's published
// vector and drives the loop in process:
//   docker run --rm -v "$PWD/docker/phone-stub":/srv:ro -w /srv node:22-alpine node --test
//
//   POST|PUT  <any other path outside /_stub/>   recorded; answers 201 {"sid":"STUB<seq>"} or the
//                                                next programmed answer
//   POST      /2010-04-01/Accounts/{sid}/Messages.json   Twilio-shaped: recorded with kind "sms" /
//   POST      /2010-04-01/Accounts/{sid}/Calls.json      "call"; answers 201 {"sid":"SM…"|"CA…",
//                                                "status":"queued"} or the next programmed answer
//   GET       /_stub/messages[?to=E.164][&kind=sms|call]  the recorded list, oldest first
//   DELETE    /_stub/messages                    clears the list and the programmed queue (not the
//                                                Twilio config)
//   POST      /_stub/next {status, body}         queues one programmed answer
//   GET       /_stub/health                      200
//   POST      /_stub/twilio/config {auth_token?, forward_to?}   the token inbound requests are signed
//                                                with; where a loopback origin is sent. 204
//   GET       /_stub/twilio/config               {auth_token_set, forward_to} — never the token
//   POST      /_stub/twilio/sms {to_url, from, to, body, account_sid?, signature?}
//                                                a signed inbound SMS to to_url
//   POST      /_stub/twilio/press {sid|call_sid|seq|index, digits, signature?}
//                                                a keypress: posted to the recorded call's Gather action
//   POST      /_stub/twilio/status {sid|call_sid|message_sid|seq|index, kind?, status, duration?,
//                                   error_code?, signature?}
//                                                a status callback to the record's StatusCallback
//
// The three inbound commands answer 200 {status, content_type, body, signed_url, sent_to}: cerbix's
// own status code and body (TwiML), the URL that was signed and the URL the request went to. They
// answer 400 for a malformed command, 404 when no record matches, 409 without a token or when the
// record has no Gather action / StatusCallback, 502 when cerbix could not be reached.
//
// The URL that is signed is ALWAYS the one cerbix gave — to_url, the Gather action, the
// StatusCallback — all built from public_base_url. public_base_url accepts http only for a loopback
// host, and the stub's loopback is not cerbix's, so a URL whose host is loopback is SENT to
// forward_to's origin (default PHONESTUB_FORWARD_TO, else http://cerbix:8080) with the same path and
// query: a reverse proxy in front of cerbix, which rebuilds the signed URL from public_base_url and
// never from Host. Any other URL is sent as given.
//
// Header VALUES are never stored, only their names: a header can carry a gateway credential (and a
// Twilio request carries the account's Basic auth), and the E2E spec checks that the one it sets
// reaches the stub without the stub keeping it. The auth token lives in memory only and is never
// returned or logged.

import http from "node:http";
import crypto from "node:crypto";
import { pathToFileURL } from "node:url";

const PORT = Number(process.env.PORT || 8026);
const KEEP = 500;
const MAX_BODY = 64 * 1024;
const SEND_TIMEOUT_MS = 10_000;

let seq = 0;
let messages = [];
let queue = [];
const twilio = { token: "", forwardTo: process.env.PHONESTUB_FORWARD_TO || "http://cerbix:8080" };

function send(res, status, body) {
  const text = body === undefined ? "" : typeof body === "string" ? body : JSON.stringify(body);
  res.writeHead(status, { "Content-Type": "application/json" });
  res.end(text);
}

class HttpError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

function readBody(req) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let size = 0;
    req.on("data", (c) => {
      size += c.length;
      if (size > MAX_BODY) {
        reject(new Error("body too large"));
        req.destroy();
        return;
      }
      chunks.push(c);
    });
    req.on("end", () => resolve(Buffer.concat(chunks).toString("utf8")));
    req.on("error", reject);
  });
}

async function readJSON(req) {
  const doc = JSON.parse((await readBody(req)) || "{}");
  if (!doc || typeof doc !== "object" || Array.isArray(doc)) throw new HttpError(400, "body must be a JSON object");
  return doc;
}

// to/text from a JSON object or a form body — the keys the spec's body template uses.
function fields(contentType, body) {
  const ct = String(contentType || "").toLowerCase();
  try {
    if (ct.startsWith("application/json")) {
      const doc = JSON.parse(body);
      if (doc && typeof doc === "object") return { to: str(doc.to), text: str(doc.text) };
    } else if (ct.startsWith("application/x-www-form-urlencoded")) {
      const form = new URLSearchParams(body);
      return { to: str(form.get("to")), text: str(form.get("text")) };
    }
  } catch {
    /* recorded with to/text null */
  }
  return { to: null, text: null };
}

function str(v) {
  return typeof v === "string" ? v : v == null ? null : String(v);
}

// A "+" in a query string decodes to a space when the caller forgot to encode it.
function normalizeTo(v) {
  if (v == null) return null;
  const t = v.trim();
  return /^\d/.test(t) && v.startsWith(" ") ? "+" + t : t;
}

// ── Twilio ─────────────────────────────────────────────────────────────────────────────────────────

// The two resources internal/telephony/twilio.go posts to.
const TWILIO_RESOURCE = /^\/2010-04-01\/Accounts\/([^/]+)\/(Messages|Calls)\.json$/;

// twilioSignature is Twilio's request signature (https://www.twilio.com/docs/usage/security): the
// base64 of the HMAC-SHA1, keyed with the auth token, of the full URL followed by every POST
// parameter as key then value, the keys sorted and a repeated key's values in the order sent. params
// is a list of [key, value] pairs. The same algorithm as telephony.TwilioSignature in cerbix.
export function twilioSignature(authToken, fullURL, params) {
  const byKey = new Map();
  for (const [k, v] of params) {
    if (!byKey.has(k)) byKey.set(k, []);
    byKey.get(k).push(v);
  }
  // Byte order, as Go's sort.Strings: the keys are ASCII, where UTF-16 order is the same.
  const keys = [...byKey.keys()].sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
  let data = fullURL;
  for (const k of keys) for (const v of byKey.get(k)) data += k + v;
  return crypto.createHmac("sha1", authToken).update(data, "utf8").digest("base64");
}

// xmlUnescape undoes XML escaping — cerbix escapes with Go's xml.EscapeText (&amp; &lt; &gt; &#34;
// &#39; &#x9; &#xA; &#xD;) — named and numeric references alike.
export function xmlUnescape(s) {
  return s.replace(/&(#x[0-9a-fA-F]+|#[0-9]+|amp|lt|gt|quot|apos);/g, (_, ref) => {
    switch (ref) {
      case "amp":
        return "&";
      case "lt":
        return "<";
      case "gt":
        return ">";
      case "quot":
        return '"';
      case "apos":
        return "'";
    }
    const code = ref[1] === "x" ? parseInt(ref.slice(2), 16) : parseInt(ref.slice(1), 10);
    return String.fromCodePoint(code);
  });
}

// parseTwiml reads what an E2E asserts on from a call's TwiML: the Gather action URL (null when the
// call offers no keys) and the text of every <Say>, in order.
export function parseTwiml(twiml) {
  if (typeof twiml !== "string") return { gather_action: null, say: [] };
  const g = /<Gather\b[^>]*?\baction="([^"]*)"/.exec(twiml);
  const say = [...twiml.matchAll(/<Say\b[^>]*>([\s\S]*?)<\/Say>/g)].map((m) => xmlUnescape(m[1]));
  return { gather_action: g ? xmlUnescape(g[1]) : null, say };
}

function isLoopbackHost(hostname) {
  const h = hostname.toLowerCase();
  return h === "localhost" || h === "[::1]" || /^127\.\d+\.\d+\.\d+$/.test(h);
}

// sendTarget is where a request signed over signedURL goes: the URL itself, or — when its host is
// loopback, the only http form public_base_url accepts — forwardTo's origin with the same path and
// query.
export function sendTarget(signedURL, forwardTo) {
  const u = new URL(signedURL);
  if (!isLoopbackHost(u.hostname)) return u.href;
  return new URL(u.pathname + u.search, new URL(forwardTo).origin).href;
}

function httpURL(v, what) {
  let u = null;
  if (typeof v === "string" && v !== "") {
    try {
      u = new URL(v);
    } catch {
      u = null;
    }
  }
  if (!u || (u.protocol !== "http:" && u.protocol !== "https:")) throw new HttpError(400, `${what} must be an absolute http(s) URL`);
  return u;
}

function newSid(prefix) {
  return prefix + crypto.randomBytes(16).toString("hex");
}

function twilioRecords(kind) {
  return messages.filter((m) => m.provider === "twilio" && (!kind || m.kind === kind));
}

// findRecord picks one recorded Twilio message or call: by `sid` (or `call_sid` / `message_sid`), by
// the stub's `seq`, or by `index` among the records of `kind` (every Twilio record without one),
// oldest first, a negative index counting from the newest (-1 is the last).
function findRecord(doc, kind) {
  const sid = doc.sid ?? doc.call_sid ?? doc.message_sid;
  let found;
  if (sid !== undefined) {
    found = twilioRecords(kind).find((m) => m.sid === sid);
  } else if (doc.seq !== undefined) {
    found = twilioRecords(kind).find((m) => m.seq === Number(doc.seq));
  } else if (doc.index !== undefined) {
    const i = Number(doc.index);
    if (!Number.isInteger(i)) throw new HttpError(400, "index must be an integer");
    const list = twilioRecords(kind);
    found = list[i < 0 ? list.length + i : i];
  } else {
    throw new HttpError(400, "name the record: sid, seq or index");
  }
  if (!found) throw new HttpError(404, `no recorded twilio ${kind || "message or call"} matches`);
  return found;
}

// signatureHeader is the X-Twilio-Signature an inbound command sends: "valid" (the default), "bad"
// (signed with another token) or "none" (no header) — the last two for the 403 of §5.1.
function signatureHeader(mode, signedURL, params) {
  if (!twilio.token) throw new HttpError(409, "no auth token: POST /_stub/twilio/config first");
  switch (mode ?? "valid") {
    case "valid":
      return { "X-Twilio-Signature": twilioSignature(twilio.token, signedURL, params) };
    case "bad":
      return { "X-Twilio-Signature": twilioSignature(twilio.token + "-not", signedURL, params) };
    case "none":
      return {};
    default:
      throw new HttpError(400, 'signature must be "valid", "bad" or "none"');
  }
}

// postSigned posts params as a form, signed over signedURL, and returns cerbix's answer.
async function postSigned(signedURL, params, mode) {
  httpURL(signedURL, "the URL to sign");
  const headers = {
    "Content-Type": "application/x-www-form-urlencoded",
    ...signatureHeader(mode, signedURL, params),
  };
  const target = sendTarget(signedURL, twilio.forwardTo);
  let res;
  try {
    res = await fetch(target, {
      method: "POST",
      headers,
      body: new URLSearchParams(params).toString(),
      redirect: "manual",
      signal: AbortSignal.timeout(SEND_TIMEOUT_MS),
    });
  } catch (err) {
    const why = err && err.cause ? err.cause.code || err.cause.message : err && err.name;
    throw new HttpError(502, `could not reach ${target}: ${why}`);
  }
  return {
    status: res.status,
    content_type: res.headers.get("content-type"),
    body: await res.text(),
    signed_url: signedURL,
    sent_to: target,
  };
}

function common(accountSid) {
  const p = [["ApiVersion", "2010-04-01"]];
  if (accountSid) p.push(["AccountSid", accountSid]);
  return p;
}

async function inboundSMS(doc) {
  for (const k of ["to_url", "from", "to", "body"]) {
    if (typeof doc[k] !== "string") throw new HttpError(400, `${k} must be a string`);
  }
  // AccountSid as Twilio sends it: the one given, else the account cerbix last sent through.
  const recorded = twilioRecords();
  const acct = typeof doc.account_sid === "string" ? doc.account_sid : recorded.length ? recorded.at(-1).account_sid : null;
  const sid = newSid("SM");
  const params = [
    ...common(acct),
    ["MessageSid", sid],
    ["SmsMessageSid", sid],
    ["SmsSid", sid],
    ["SmsStatus", "received"],
    ["NumMedia", "0"],
    ["NumSegments", "1"],
    ["From", doc.from],
    ["To", doc.to],
    ["Body", doc.body],
  ];
  return postSigned(doc.to_url, params, doc.signature);
}

async function pressKey(doc) {
  if (typeof doc.digits !== "string") throw new HttpError(400, "digits must be a string");
  const call = findRecord(doc, "call");
  if (!call.gather_action) throw new HttpError(409, "the call offers no keys (no <Gather action> in its TwiML)");
  const params = [
    ...common(call.account_sid),
    ["CallSid", call.sid ?? ""],
    ["CallStatus", "in-progress"],
    ["Direction", "outbound-api"],
    ["From", call.from ?? ""],
    ["To", call.to ?? ""],
    ["Digits", doc.digits],
  ];
  return postSigned(call.gather_action, params, doc.signature);
}

async function statusCallback(doc) {
  if (typeof doc.status !== "string") throw new HttpError(400, "status must be a string");
  if (doc.kind !== undefined && doc.kind !== "sms" && doc.kind !== "call") throw new HttpError(400, 'kind must be "sms" or "call"');
  const rec = findRecord(doc, doc.kind);
  if (!rec.status_callback) throw new HttpError(409, "the record has no StatusCallback");
  const params = [...common(rec.account_sid), ["From", rec.from ?? ""], ["To", rec.to ?? ""]];
  if (rec.kind === "call") {
    params.push(["CallSid", rec.sid ?? ""], ["CallStatus", doc.status], ["Direction", "outbound-api"]);
    if (doc.duration !== undefined && doc.duration !== null) params.push(["CallDuration", String(doc.duration)]);
  } else {
    params.push(["MessageSid", rec.sid ?? ""], ["SmsSid", rec.sid ?? ""], ["MessageStatus", doc.status], ["SmsStatus", doc.status]);
  }
  if (doc.error_code !== undefined && doc.error_code !== null) params.push(["ErrorCode", String(doc.error_code)]);
  return postSigned(rec.status_callback, params, doc.signature);
}

function setConfig(doc) {
  // Validate both before changing either.
  let token = twilio.token;
  let forwardTo = twilio.forwardTo;
  if (doc.auth_token !== undefined) {
    if (doc.auth_token === null) token = "";
    else if (typeof doc.auth_token === "string" && doc.auth_token !== "") token = doc.auth_token;
    else throw new HttpError(400, "auth_token must be a non-empty string or null");
  }
  if (doc.forward_to !== undefined) {
    const u = httpURL(doc.forward_to, "forward_to");
    if ((u.pathname !== "/" && u.pathname !== "") || u.search || u.hash || u.username || u.password) {
      throw new HttpError(400, "forward_to must be an origin: scheme, host and port only");
    }
    forwardTo = u.origin;
  }
  twilio.token = token;
  twilio.forwardTo = forwardTo;
}

// ── Server ─────────────────────────────────────────────────────────────────────────────────────────

function record(req, path, body) {
  const contentType = req.headers["content-type"] || "";
  seq += 1;
  const m = {
    seq,
    at: new Date().toISOString(),
    method: req.method,
    path,
    content_type: contentType,
    header_names: Object.keys(req.headers).sort(),
  };
  const tw = req.method === "POST" ? TWILIO_RESOURCE.exec(path) : null;
  if (tw) {
    const form = new URLSearchParams(body);
    const kind = tw[2] === "Messages" ? "sms" : "call";
    let acct = tw[1];
    try {
      acct = decodeURIComponent(acct);
    } catch {
      /* kept as sent */
    }
    Object.assign(m, {
      provider: "twilio",
      kind,
      account_sid: acct,
      sid: null,
      to: str(form.get("To")),
      from: str(form.get("From")),
      messaging_service_sid: str(form.get("MessagingServiceSid")),
      text: kind === "sms" ? str(form.get("Body")) : null,
      twiml: kind === "call" ? str(form.get("Twiml")) : null,
      ...parseTwiml(kind === "call" ? form.get("Twiml") : null),
      status_callback: str(form.get("StatusCallback")),
    });
  } else {
    Object.assign(m, fields(contentType, body));
  }
  m.body = body;
  messages.push(m);
  if (messages.length > KEEP) messages = messages.slice(messages.length - KEEP);
  return m;
}

export const server = http.createServer(async (req, res) => {
  const url = new URL(req.url || "/", "http://stub");
  const path = url.pathname;
  try {
    if (path === "/_stub/health" && req.method === "GET") return send(res, 200, { ok: true });
    if (path === "/_stub/messages" && req.method === "GET") {
      const to = normalizeTo(url.searchParams.get("to"));
      const kind = url.searchParams.get("kind");
      return send(res, 200, messages.filter((m) => (!to || m.to === to) && (!kind || m.kind === kind)));
    }
    if (path === "/_stub/messages" && req.method === "DELETE") {
      messages = [];
      queue = [];
      return send(res, 204);
    }
    if (path === "/_stub/next" && req.method === "POST") {
      const doc = await readJSON(req);
      const status = Number(doc.status);
      if (!Number.isInteger(status) || status < 200 || status > 599) return send(res, 400, { error: "status must be 200..599" });
      queue.push({ status, body: doc.body === undefined ? {} : doc.body });
      return send(res, 204);
    }
    if (path === "/_stub/twilio/config" && req.method === "GET") {
      return send(res, 200, { auth_token_set: twilio.token !== "", forward_to: twilio.forwardTo });
    }
    if (path === "/_stub/twilio/config" && req.method === "POST") {
      setConfig(await readJSON(req));
      return send(res, 204);
    }
    if (path === "/_stub/twilio/sms" && req.method === "POST") return send(res, 200, await inboundSMS(await readJSON(req)));
    if (path === "/_stub/twilio/press" && req.method === "POST") return send(res, 200, await pressKey(await readJSON(req)));
    if (path === "/_stub/twilio/status" && req.method === "POST") return send(res, 200, await statusCallback(await readJSON(req)));
    if (path.startsWith("/_stub/")) return send(res, 404, { error: "unknown stub route" });

    if (req.method !== "POST" && req.method !== "PUT") return send(res, 405, { error: "POST or PUT" });
    const m = record(req, path, await readBody(req));
    const programmed = queue.shift();
    if (programmed) {
      if (programmed.status >= 300 && programmed.status < 400) {
        res.writeHead(programmed.status, { Location: "http://phonestub.invalid/elsewhere" });
        return res.end();
      }
      if (m.provider === "twilio" && programmed.body && typeof programmed.body.sid === "string") m.sid = programmed.body.sid;
      return send(res, programmed.status, programmed.body);
    }
    if (m.provider === "twilio") {
      m.sid = newSid(m.kind === "sms" ? "SM" : "CA");
      return send(res, 201, { sid: m.sid, status: "queued" });
    }
    return send(res, 201, { sid: `STUB${seq}` });
  } catch (err) {
    const status = err instanceof HttpError ? err.status : 400;
    return send(res, status, { error: String(err && err.message ? err.message : err) });
  }
});

// Started only when run as the program (node /srv/server.mjs), not when server.test.mjs imports it.
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  server.listen(PORT, "0.0.0.0", () => {
    console.log(`phone stub listening on :${PORT}`);
  });
  for (const sig of ["SIGINT", "SIGTERM"]) process.on(sig, () => server.close(() => process.exit(0)));
}
