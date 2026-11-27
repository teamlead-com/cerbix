import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";

import {
  CHANNEL_BOT_TOKEN_MAX,
  CHANNEL_CHAT_ID_MAX,
  CHANNEL_FROM_MAX,
  CHANNEL_SMTP_HOST_MAX,
  CHANNEL_SMTP_PASSWORD_MAX,
  CHANNEL_SMTP_PORT_MAX,
  CHANNEL_SMTP_PORT_MIN,
  CHANNEL_SMTP_USERNAME_MAX,
  CHANNEL_TO_ADDRESSES_MAX,
  CHANNEL_TO_MAX,
  CHANNEL_URL_MAX,
  checkChannelField,
} from "./textBounds";

// FR-047 I10 (func-channel-config-bounds.md §3 D1–D2, §4.2): the rule of one field of a text channel's
// form, judged on the value the form sends, the field named as §4.2's table names it. The form's own
// behaviour (what it sends, where it says it) is SettingsChannelConfigBounds.spec.ts.

const EMOJI = "🙂"; // one code point, two UTF-16 units, four bytes
const PORT_SENTENCE = "SMTP port must be a number from 1 to 65535";
const COUNT_SENTENCE = "To must name at most 50 addresses";
const addresses = (n: number) => Array.from({ length: n }, (_, i) => `a${i}@x.example`).join(", ");

describe("the channel limits", () => {
  it("are D1's numbers, each in the one form the server's Go test parses", () => {
    const want: Record<string, number> = {
      CHANNEL_URL_MAX: 2000,
      CHANNEL_BOT_TOKEN_MAX: 200,
      CHANNEL_CHAT_ID_MAX: 100,
      CHANNEL_TO_MAX: 15000,
      CHANNEL_TO_ADDRESSES_MAX: 50,
      CHANNEL_FROM_MAX: 320,
      CHANNEL_SMTP_HOST_MAX: 253,
      CHANNEL_SMTP_PORT_MIN: 1,
      CHANNEL_SMTP_PORT_MAX: 65535,
      CHANNEL_SMTP_USERNAME_MAX: 255,
      CHANNEL_SMTP_PASSWORD_MAX: 1024,
    };
    const got: Record<string, number> = {
      CHANNEL_URL_MAX,
      CHANNEL_BOT_TOKEN_MAX,
      CHANNEL_CHAT_ID_MAX,
      CHANNEL_TO_MAX,
      CHANNEL_TO_ADDRESSES_MAX,
      CHANNEL_FROM_MAX,
      CHANNEL_SMTP_HOST_MAX,
      CHANNEL_SMTP_PORT_MIN,
      CHANNEL_SMTP_PORT_MAX,
      CHANNEL_SMTP_USERNAME_MAX,
      CHANNEL_SMTP_PASSWORD_MAX,
    };
    expect(got).toEqual(want);
    const src = readFileSync(resolve(__dirname, "textBounds.ts"), "utf8").split("\n");
    for (const [name, n] of Object.entries(want)) expect(src).toContain(`export const ${name} = ${n}`);
  });
});

describe("checkChannelField — lengths, in code points", () => {
  const rows: [type: "webhook" | "slack" | "telegram" | "email", key: string, max: number, name: string][] = [
    ["webhook", "url", 2000, "URL"],
    ["slack", "url", 2000, "Slack webhook URL"],
    ["telegram", "bot_token", 200, "Bot token"],
    ["telegram", "chat_id", 100, "Chat ID"],
    ["email", "to", 15000, "To"],
    ["email", "from", 320, "From"],
    ["email", "smtp_host", 253, "SMTP host"],
    ["email", "smtp_username", 255, "SMTP username"],
    ["email", "smtp_password", 1024, "SMTP password"],
  ];
  for (const [type, key, max, name] of rows) {
    it(`${type} ${key}: ${max} four-byte characters pass, ${max + 1} are refused naming ${name}`, () => {
      expect(checkChannelField(type, key, EMOJI.repeat(max))).toEqual({ state: "ok", error: "", hint: "" });
      expect(checkChannelField(type, key, EMOJI.repeat(max + 1))).toEqual({
        state: "blocked",
        error: `${name} must be at most ${max} characters`,
        hint: "",
      });
    });
  }
});

describe("checkChannelField — smtp_port", () => {
  it("accepts empty and a whole number from 1 to 65535", () => {
    for (const v of ["", "1", "587", "65535"]) expect(checkChannelField("email", "smtp_port", v).state, v).toBe("ok");
  });

  it("refuses everything else with D2's sentence", () => {
    const refused = ["0", "65536", "99999", "abc", " 587", "587 ", "+587", "5.0", "0465", "0587", "٥٨٧", "9".repeat(100000), `${"0".repeat(99999)}1`];
    for (const v of refused) {
      expect(checkChannelField("email", "smtp_port", v), v.slice(0, 12)).toEqual({ state: "blocked", error: PORT_SENTENCE, hint: "" });
    }
  });
});

describe("checkChannelField — to", () => {
  it("counts 50 addresses as within the rule and 51 as over it", () => {
    expect(checkChannelField("email", "to", addresses(50)).state).toBe("ok");
    expect(checkChannelField("email", "to", addresses(51))).toEqual({ state: "blocked", error: COUNT_SENTENCE, hint: "" });
  });

  it("leaves out the empty elements, trimmed with the server's set of spaces (U+0085 is one, U+FEFF is not)", () => {
    expect(checkChannelField("email", "to", `,${addresses(50)}, , ,\u0085,\t,`).state).toBe("ok");
    expect(checkChannelField("email", "to", `${addresses(50)},\uFEFF`).error, "U+FEFF is not a space to the server").toBe(COUNT_SENTENCE);
  });

  it("gives the length sentence over 15,000 characters whatever the value holds, before the count", () => {
    const long = addresses(2000);
    expect(long.length).toBeGreaterThan(15000);
    expect(checkChannelField("email", "to", long).error).toBe("To must be at most 15000 characters");
    expect(checkChannelField("email", "to", "x".repeat(15001)).error).toBe("To must be at most 15000 characters");
  });
});

describe("checkChannelField — an untouched loaded value (§4.2)", () => {
  it("is not judged, and says §4.2's hint when it breaks its rule", () => {
    const cases: [key: string, value: string, hint: string][] = [
      ["to", `${"x".repeat(15001)} `, "This recipient list is longer than 15000 characters. Shorten it to change it."],
      ["to", `${addresses(51)} `, "This recipient list names more than 50 addresses. Shorten it to change it."],
      ["from", `${"f".repeat(321)} `, "This sender address is longer than 320 characters. Shorten it to change it."],
      ["smtp_host", `${"h".repeat(254)} `, "This SMTP host is longer than 253 characters. Shorten it to change it."],
      ["smtp_port", "587 ", "This SMTP port is not a number from 1 to 65535. Correct it to change it."],
      ["smtp_port", "abc", "This SMTP port is not a number from 1 to 65535. Correct it to change it."],
      ["smtp_username", `${"u".repeat(256)} `, "This SMTP username is longer than 255 characters. Shorten it to change it."],
    ];
    for (const [key, value, hint] of cases) {
      expect(checkChannelField("email", key, value, value), `${key} ${value.slice(0, 8)}`).toEqual({ state: "allowed-old-long", error: "", hint });
    }
    const chat = `${"c".repeat(101)} `;
    expect(checkChannelField("telegram", "chat_id", chat, chat)).toEqual({
      state: "allowed-old-long",
      error: "",
      hint: "This chat ID is longer than 100 characters. Shorten it to change it.",
    });
  });

  it("is plainly ok when it keeps its rule", () => {
    expect(checkChannelField("email", "from", "ops@x.example ", "ops@x.example ")).toEqual({ state: "ok", error: "", hint: "" });
  });

  it("is judged once it differs from the loaded value", () => {
    expect(checkChannelField("email", "smtp_port", "abc", "abc ").error).toBe(PORT_SENTENCE);
    expect(checkChannelField("email", "smtp_port", "587", "abc ").state).toBe("ok");
    expect(checkChannelField("email", "to", addresses(51), `${addresses(51)} `).error).toBe(COUNT_SENTENCE);
  });
});
