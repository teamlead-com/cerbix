// The phone stub's Twilio face (FR-041b §11, E2E (b)). Dependency-free; run in the stock image:
//
//   docker run --rm -v "$PWD/docker/phone-stub":/srv:ro -w /srv node:22-alpine node --test
//
// The signing is checked against the same vectors as internal/telephony/inbound_test.go: Twilio's
// published example and an openssl-computed one with a repeated key.

import test from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import { server, twilioSignature, parseTwiml, sendTarget } from "./server.mjs";

test("signature: Twilio's published vector", () => {
  const params = [
    ["CallSid", "CA1234567890ABCDE"],
    ["Caller", "+14158675310"],
    ["Digits", "1234"],
    ["From", "+14158675310"],
    ["To", "+18005551212"],
  ];
  // The token is spelt in two parts, as in the Go test.
  assert.equal(twilioSignature("1" + "2345", "https://mycompany.com/myapp.php?foo=1&bar=2", params), "GvWf1cFY/Q7PnoempGyD5oXAezc=");
});

test("signature: a repeated key keeps its order, an upper-case key sorts first", () => {
  const params = [["d", "1"], ["Body", "a b"], ["d", "2"], ["Zed", "1"]];
  const got = twilioSignature("secret-" + "token", "https://cerbix.example.com/api/v1/telephony/k/status?d=7", params);
  assert.equal(got, "+ryWXF83yJU3DhiDft72HO4yzI8=");
});

test("TwiML: the Gather action and the spoken text, unescaped", () => {
  const twiml =
    '<Response><Gather numDigits="1" action="http://localhost:8080/api/v1/telephony/K/voice/gather?d=1&amp;x=&#34;2&#34;">' +
    '<Say language="en-US">Down &amp; out</Say><Say language="en-US">Press 1.</Say></Gather></Response>';
  assert.deepEqual(parseTwiml(twiml), {
    gather_action: 'http://localhost:8080/api/v1/telephony/K/voice/gather?d=1&x="2"',
    say: ["Down & out", "Press 1."],
  });
  assert.deepEqual(parseTwiml("<Response><Say>Hi</Say></Response>"), { gather_action: null, say: ["Hi"] });
});

test("a loopback origin is sent to forward_to, any other URL as given", () => {
  const fwd = "http://cerbix:8080";
  assert.equal(sendTarget("http://localhost:8080/api/v1/telephony/K/sms", fwd), "http://cerbix:8080/api/v1/telephony/K/sms");
  assert.equal(sendTarget("http://127.0.0.1:8082/a/status?d=9", "http://api:8080"), "http://api:8080/a/status?d=9");
  assert.equal(sendTarget("http://[::1]:8080/x?d=1", fwd), "http://cerbix:8080/x?d=1");
  assert.equal(sendTarget("https://cerbix.example.com/x?d=1", fwd), "https://cerbix.example.com/x?d=1");
});

// ── the loop, in process: cerbix's outbound requests in, signed inbound requests out ─────────────────

function listen(srv) {
  return new Promise((resolve) => srv.listen(0, "127.0.0.1", () => resolve(`http://127.0.0.1:${srv.address().port}`)));
}

async function json(base, path, body, method = "POST") {
  const res = await fetch(base + path, {
    method,
    headers: { "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  return { status: res.status, doc: text ? JSON.parse(text) : null };
}

test("the Twilio loop through the stub", async (t) => {
  const seen = [];
  const cerbix = http.createServer((req, res) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      seen.push({ url: req.url, headers: req.headers, form: new URLSearchParams(Buffer.concat(chunks).toString()) });
      res.writeHead(200, { "Content-Type": "text/xml; charset=utf-8" });
      res.end("<Response><Say>Acknowledged.</Say></Response>");
    });
  });
  const cerbixURL = await listen(cerbix);
  const stub = await listen(server);
  t.after(() => {
    cerbix.close();
    server.close();
  });

  // No token yet: refused before any request is sent.
  let r = await json(stub, "/_stub/twilio/sms", { to_url: "http://localhost:8080/api/v1/telephony/K/sms", from: "+1", to: "+2", body: "ACK" });
  assert.equal(r.status, 409);
  assert.equal(seen.length, 0);

  const token = "tok-" + Math.random().toString(36).slice(2);
  r = await json(stub, "/_stub/twilio/config", { auth_token: token, forward_to: cerbixURL });
  assert.equal(r.status, 204);
  r = await json(stub, "/_stub/twilio/config", undefined, "GET");
  assert.deepEqual(r.doc, { auth_token_set: true, forward_to: cerbixURL });

  // cerbix sends an SMS and places a call, as internal/telephony/twilio.go does.
  const acct = "AC" + "0".repeat(32 - 4) + "beef";
  const form = (o) => new URLSearchParams(o).toString();
  const post = (resource, body) =>
    fetch(`${stub}/2010-04-01/Accounts/${acct}/${resource}`, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded", Authorization: "Basic c2VjcmV0" },
      body,
    });
  let res = await post("Messages.json", form({ To: "+905551236869", From: "+15005550006", Body: "[cerbix] DOWN", StatusCallback: "http://localhost:8080/api/v1/telephony/K/status?d=11" }));
  assert.equal(res.status, 201);
  const sms = await res.json();
  assert.match(sms.sid, /^SM[0-9a-f]{32}$/);
  const twiml = '<Response><Gather numDigits="1" action="http://localhost:8080/api/v1/telephony/K/voice/gather?d=12"><Say>Down</Say></Gather></Response>';
  res = await post("Calls.json", form({ To: "+905551236869", From: "+15005550006", Twiml: twiml, StatusCallback: "http://localhost:8080/api/v1/telephony/K/status?d=12" }));
  assert.equal(res.status, 201);
  const call = await res.json();
  assert.match(call.sid, /^CA[0-9a-f]{32}$/);

  r = await json(stub, "/_stub/messages?kind=call", undefined, "GET");
  assert.equal(r.doc.length, 1);
  const rec = r.doc[0];
  assert.equal(rec.provider, "twilio");
  assert.equal(rec.sid, call.sid);
  assert.equal(rec.gather_action, "http://localhost:8080/api/v1/telephony/K/voice/gather?d=12");
  assert.deepEqual(rec.say, ["Down"]);
  assert.ok(rec.header_names.includes("authorization"));
  assert.ok(!JSON.stringify(r.doc).includes("c2VjcmV0"), "a header value is never stored");

  // A keypress on the call: signed over the Gather action URL, sent to forward_to.
  r = await json(stub, "/_stub/twilio/press", { index: -1, digits: "1" });
  assert.equal(r.status, 200);
  assert.equal(r.doc.status, 200);
  assert.equal(r.doc.body, "<Response><Say>Acknowledged.</Say></Response>");
  assert.match(r.doc.content_type, /^text\/xml/);
  assert.equal(r.doc.signed_url, "http://localhost:8080/api/v1/telephony/K/voice/gather?d=12");
  assert.equal(r.doc.sent_to, cerbixURL + "/api/v1/telephony/K/voice/gather?d=12");
  let got = seen.at(-1);
  assert.equal(got.url, "/api/v1/telephony/K/voice/gather?d=12");
  assert.equal(got.form.get("Digits"), "1");
  assert.equal(got.form.get("CallSid"), call.sid);
  assert.equal(got.form.get("AccountSid"), acct);
  assert.equal(got.headers["x-twilio-signature"], twilioSignature(token, r.doc.signed_url, [...got.form]));

  // A status callback for the call, with its duration.
  r = await json(stub, "/_stub/twilio/status", { sid: call.sid, status: "completed", duration: 42 });
  assert.equal(r.status, 200);
  got = seen.at(-1);
  assert.equal(got.url, "/api/v1/telephony/K/status?d=12");
  assert.equal(got.form.get("CallStatus"), "completed");
  assert.equal(got.form.get("CallDuration"), "42");
  assert.equal(got.headers["x-twilio-signature"], twilioSignature(token, "http://localhost:8080/api/v1/telephony/K/status?d=12", [...got.form]));

  // A status callback for the SMS, chosen by kind and index.
  r = await json(stub, "/_stub/twilio/status", { kind: "sms", index: 0, status: "undelivered", error_code: 30003 });
  assert.equal(r.status, 200);
  got = seen.at(-1);
  assert.equal(got.form.get("MessageStatus"), "undelivered");
  assert.equal(got.form.get("MessageSid"), sms.sid);
  assert.equal(got.form.get("ErrorCode"), "30003");
  assert.equal(got.form.get("CallStatus"), null);

  // An inbound SMS reply, then the same with a bad signature and with none.
  const toURL = "http://localhost:8080/api/v1/telephony/K/sms";
  r = await json(stub, "/_stub/twilio/sms", { to_url: toURL, from: "+905551236869", to: "+15005550006", body: "ACK 123456" });
  assert.equal(r.status, 200);
  got = seen.at(-1);
  assert.equal(got.form.get("Body"), "ACK 123456");
  assert.equal(got.form.get("From"), "+905551236869");
  assert.equal(got.headers["x-twilio-signature"], twilioSignature(token, toURL, [...got.form]));
  await json(stub, "/_stub/twilio/sms", { to_url: toURL, from: "+1", to: "+2", body: "x", signature: "bad" });
  got = seen.at(-1);
  assert.notEqual(got.headers["x-twilio-signature"], twilioSignature(token, toURL, [...got.form]));
  await json(stub, "/_stub/twilio/sms", { to_url: toURL, from: "+1", to: "+2", body: "x", signature: "none" });
  assert.equal(seen.at(-1).headers["x-twilio-signature"], undefined);

  // Refusals the E2E can meet.
  assert.equal((await json(stub, "/_stub/twilio/press", { sid: "CAnope", digits: "1" })).status, 404);
  assert.equal((await json(stub, "/_stub/twilio/press", { digits: "1" })).status, 400);
  assert.equal((await json(stub, "/_stub/twilio/status", { kind: "fax", index: 0, status: "x" })).status, 400);
  assert.equal((await json(stub, "/_stub/twilio/config", { forward_to: "http://cerbix:8080/path" })).status, 400);

  // The generic gateway of part (a) is unchanged.
  res = await fetch(`${stub}/sms`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ to: "+1", text: "hi" }) });
  assert.equal(res.status, 201);
  assert.match((await res.json()).sid, /^STUB\d+$/);
  r = await json(stub, "/_stub/messages?to=%2B1", undefined, "GET");
  assert.equal(r.doc.at(-1).text, "hi");
  assert.equal(r.doc.at(-1).provider, undefined);
});
