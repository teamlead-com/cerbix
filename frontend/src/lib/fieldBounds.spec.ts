import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";

import cases from "./fieldBounds.cases.json";
import {
  BRANDING_TEXT_MAX,
  BUTTON_LABEL_MAX,
  COMPONENT_DESCRIPTION_MAX,
  COMPONENT_GROUP_MAX,
  DATA_LOGO_URL_MAX,
  OIDC_ISSUER_MAX_BYTES,
  POSTMORTEM_MAX,
  PRODUCT_NAME_MAX,
  REASON_MAX,
  REGION_PATTERN,
  REGION_SENTENCE,
  SERVICE_DESCRIPTION_MAX,
  SLUG_MAX,
  TOKEN_NAME_MAX,
  URL_MAX,
  boundState,
  byteLength,
  checkBound,
  checkRegion,
  isDataLogoUrl,
  logoUrlMax,
  oldLongHint,
  overLimitSentence,
  textLength,
} from "./textBounds";

// FR-046 / NFR-039 (func-field-bounds.md §3 D1–D3, §4.2, I10): the remaining typed fields, counted and
// judged the way the server's doors count and judge them — in code points, or in bytes where D1 says
// so; with the server's sentence naming its unit; with an old over-long value kept after trimming
// (the postmortem, FR-044's rule) or only byte for byte (the instance settings, D3).

const EMOJI = "🙂"; // one code point, two UTF-16 units, four bytes

describe("FR-046 limits", () => {
  it("are D1's numbers", () => {
    expect(SLUG_MAX).toBe(63);
    expect(POSTMORTEM_MAX).toBe(100000);
    expect(REASON_MAX).toBe(500);
    expect(COMPONENT_DESCRIPTION_MAX).toBe(500);
    expect(COMPONENT_GROUP_MAX).toBe(120);
    expect(SERVICE_DESCRIPTION_MAX).toBe(500);
    expect(TOKEN_NAME_MAX).toBe(120);
    expect(PRODUCT_NAME_MAX).toBe(60);
    expect(BRANDING_TEXT_MAX).toBe(500);
    expect(BUTTON_LABEL_MAX).toBe(60);
    expect(URL_MAX).toBe(2000);
    expect(DATA_LOGO_URL_MAX).toBe(100000);
    expect(OIDC_ISSUER_MAX_BYTES).toBe(1024);
    expect(REGION_PATTERN).toBe("^[a-z0-9-]{1,40}$");
  });

  it("are written in the one form the server's Go test parses", () => {
    const src = readFileSync(resolve(__dirname, "textBounds.ts"), "utf8").split("\n");
    for (const line of [
      "export const SLUG_MAX = 63",
      "export const POSTMORTEM_MAX = 100000",
      "export const REASON_MAX = 500",
      "export const COMPONENT_DESCRIPTION_MAX = 500",
      "export const COMPONENT_GROUP_MAX = 120",
      "export const SERVICE_DESCRIPTION_MAX = 500",
      "export const TOKEN_NAME_MAX = 120",
      "export const PRODUCT_NAME_MAX = 60",
      "export const BRANDING_TEXT_MAX = 500",
      "export const BUTTON_LABEL_MAX = 60",
      "export const URL_MAX = 2000",
      "export const DATA_LOGO_URL_MAX = 100000",
      "export const OIDC_ISSUER_MAX_BYTES = 1024",
      'export const REGION_PATTERN = "^[a-z0-9-]{1,40}$"',
    ]) {
      expect(src, line).toContain(line);
    }
  });
});

describe("byteLength", () => {
  it("counts UTF-8 bytes, as the server counts the issuer", () => {
    expect(byteLength("a".repeat(10))).toBe(10);
    expect(byteLength("я")).toBe(2);
    expect(byteLength(EMOJI)).toBe(4);
    expect(textLength(EMOJI.repeat(256)), "256 code points").toBe(256);
    expect(byteLength(EMOJI.repeat(256)), "are 1,024 bytes").toBe(1024);
  });
});

describe("the sentences name the unit (§4.2)", () => {
  it("refuses with any key of D2, read as words, the first letter a capital", () => {
    expect(overLimitSentence("slug", SLUG_MAX)).toBe("Slug must be at most 63 characters");
    expect(overLimitSentence("body", POSTMORTEM_MAX)).toBe("Body must be at most 100000 characters");
    expect(overLimitSentence("reason", REASON_MAX)).toBe("Reason must be at most 500 characters");
    expect(overLimitSentence("issuer", OIDC_ISSUER_MAX_BYTES, "bytes")).toBe("Issuer must be at most 1024 bytes");
  });

  // §10 item 6: the SPA names a field as the form labels it, never by a JSON word with an underscore
  // or a dot; the number, the unit and the rest of the sentence are the server's.
  it("never names a field by a JSON word with an underscore or a dot", () => {
    expect(overLimitSentence("product_name", PRODUCT_NAME_MAX)).toBe("Product name must be at most 60 characters");
    expect(overLimitSentence("announcement.text", BRANDING_TEXT_MAX)).toBe("Announcement text must be at most 500 characters");
    expect(overLimitSentence("url", URL_MAX)).toBe("URL must be at most 2000 characters");
    expect(overLimitSentence("agent_id", 300)).toBe("Agent id must be at most 300 characters");
    for (const f of ["product_name", "footer_text", "announcement.text", "button_label", "logo_url", "support_url", "public_base_url", "agent_id"] as const) {
      expect(overLimitSentence(f, 1).split(" must ")[0], f).not.toMatch(/[_.]/);
    }
  });

  it("names the field by the label a form gives it, in the refusal and in the hint", () => {
    expect(overLimitSentence("issuer", OIDC_ISSUER_MAX_BYTES, "bytes", "Issuer URL")).toBe("Issuer URL must be at most 1024 bytes");
    const old = "x".repeat(PRODUCT_NAME_MAX + 1);
    expect(checkBound("product_name", PRODUCT_NAME_MAX, `${old}y`, old, { compare: "exact", label: "Product name" }).error).toBe(
      "Product name must be at most 60 characters",
    );
    expect(checkBound("product_name", PRODUCT_NAME_MAX, old, old, { compare: "exact", label: "Product name" }).hint).toBe(
      "This product name is longer than 60 characters. Shorten it to change it.",
    );
    const iss = EMOJI.repeat(300);
    expect(checkBound("issuer", OIDC_ISSUER_MAX_BYTES, iss, iss, { unit: "bytes", compare: "exact", label: "Issuer URL" }).hint).toBe(
      "This issuer URL is longer than 1024 bytes. Shorten it to change it.",
    );
    expect(checkBound("button_label", BUTTON_LABEL_MAX, "b".repeat(61), null, { label: "Button label" }).error).toBe(
      "Button label must be at most 60 characters",
    );
  });

  it("gives the old-value hint for every field, the body included, with the unit", () => {
    expect(oldLongHint("slug", SLUG_MAX)).toBe("This slug is longer than 63 characters. Shorten it to change it.");
    expect(oldLongHint("body", POSTMORTEM_MAX)).toBe("This body is longer than 100000 characters. Shorten it to change it.");
    expect(oldLongHint("product_name", PRODUCT_NAME_MAX)).toBe("This product name is longer than 60 characters. Shorten it to change it.");
    expect(oldLongHint("announcement.text", BRANDING_TEXT_MAX)).toBe(
      "This announcement text is longer than 500 characters. Shorten it to change it.",
    );
    expect(oldLongHint("logo_url", URL_MAX)).toBe("This logo URL is longer than 2000 characters. Shorten it to change it.");
    expect(oldLongHint("issuer", OIDC_ISSUER_MAX_BYTES, "bytes")).toBe("This issuer is longer than 1024 bytes. Shorten it to change it.");
  });

  it("lets a form name the field in its own word", () => {
    expect(oldLongHint("body", POSTMORTEM_MAX, "characters", "postmortem")).toBe(
      "This postmortem is longer than 100000 characters. Shorten it to change it.",
    );
  });
});

describe("boundState in bytes", () => {
  it("accepts 1,024 bytes and refuses 1,025, however few the characters", () => {
    const opts = { unit: "bytes" as const };
    expect(boundState(EMOJI.repeat(256), OIDC_ISSUER_MAX_BYTES, null, opts)).toBe("ok");
    expect(boundState(`${EMOJI.repeat(256)}a`, OIDC_ISSUER_MAX_BYTES, null, opts)).toBe("blocked");
    expect(boundState(`${EMOJI.repeat(256)}a`, OIDC_ISSUER_MAX_BYTES, null), "counted in characters it fits").toBe("ok");
  });
});

describe("boundState, exact comparison (D3, the settings forms)", () => {
  const exact = { compare: "exact" as const };
  const long = "x".repeat(PRODUCT_NAME_MAX + 5);

  it("keeps an old over-long value sent back byte for byte", () => {
    expect(boundState(long, PRODUCT_NAME_MAX, long, exact)).toBe("allowed-old-long");
  });

  it("refuses it with other white space at its ends, which the trimming mode would keep", () => {
    expect(boundState(` ${long}`, PRODUCT_NAME_MAX, long, exact)).toBe("blocked");
    expect(boundState(long, PRODUCT_NAME_MAX, `${long} `, exact)).toBe("blocked");
    expect(boundState(` ${long}`, PRODUCT_NAME_MAX, long), "the trimming mode").toBe("allowed-old-long");
  });

  it("refuses an old over-long value changed to another over-long one, and a new one", () => {
    expect(boundState(`${long}y`, PRODUCT_NAME_MAX, long, exact)).toBe("blocked");
    expect(boundState(long, PRODUCT_NAME_MAX, "", exact)).toBe("blocked");
    expect(boundState(long, PRODUCT_NAME_MAX, null, exact)).toBe("blocked");
  });

  it("accepts a value within the limit whatever was loaded", () => {
    expect(boundState(EMOJI.repeat(PRODUCT_NAME_MAX), PRODUCT_NAME_MAX, long, exact)).toBe("ok");
  });

  it("compares in bytes for the issuer", () => {
    const old = EMOJI.repeat(300); // 1,200 bytes
    const opts = { unit: "bytes" as const, compare: "exact" as const };
    expect(boundState(old, OIDC_ISSUER_MAX_BYTES, old, opts)).toBe("allowed-old-long");
    expect(boundState(`${old}a`, OIDC_ISSUER_MAX_BYTES, old, opts)).toBe("blocked");
  });
});

// The five settings fields the server stores with the white space at their ends removed (branding
// support URL, the mail and telephony public base URLs, the SSO button label and issuer): it measures
// them trimmed, and lets an over-long one through only when the value SENT is byte for byte what its
// GET returns. `trim: true` is that rule.
describe("boundState, measured trimmed (trim: true)", () => {
  const opts = { compare: "exact" as const, trim: true };
  const at = "u".repeat(URL_MAX);

  it("accepts a value at the limit with white space at its ends", () => {
    expect(boundState(`${at} `, URL_MAX, "", opts)).toBe("ok");
    expect(boundState(`\t ${at}\n`, URL_MAX, "", opts)).toBe("ok");
    expect(boundState(`${at} `, URL_MAX, "", { compare: "exact" }), "measured as sent without the flag").toBe("blocked");
    expect(boundState(`${at}u `, URL_MAX, "", opts)).toBe("blocked");
  });

  it("counts bytes after trimming for the issuer", () => {
    const iss = EMOJI.repeat(256); // 1,024 bytes
    expect(boundState(` ${iss} `, OIDC_ISSUER_MAX_BYTES, "", { ...opts, unit: "bytes" })).toBe("ok");
    expect(boundState(` ${iss}a `, OIDC_ISSUER_MAX_BYTES, "", { ...opts, unit: "bytes" })).toBe("blocked");
  });

  it("still compares an over-long value with the loaded one untrimmed", () => {
    const old = `${at}tail `;
    expect(boundState(old, URL_MAX, old, opts)).toBe("allowed-old-long");
    expect(boundState(old.trim(), URL_MAX, old, opts), "the trimmed old value is a change").toBe("blocked");
    expect(boundState(` ${old}`, URL_MAX, old, opts)).toBe("blocked");
  });

  it("trims what Go's strings.TrimSpace trims, not what String.prototype.trim alone would", () => {
    expect(boundState(`\u0085${at}\u3000`, URL_MAX, "", opts), "NEL and the ideographic space are white space to Go").toBe("ok");
    expect(boundState(`\uFEFF${at}`, URL_MAX, "", opts), "a byte-order mark is not").toBe("blocked");
  });
});

describe("checkBound with a unit and a comparison", () => {
  it("gives the byte sentence and the byte hint", () => {
    const old = EMOJI.repeat(300);
    const opts = { unit: "bytes" as const, compare: "exact" as const };
    expect(checkBound("issuer", OIDC_ISSUER_MAX_BYTES, `${old}a`, old, opts)).toEqual({
      state: "blocked",
      error: "Issuer must be at most 1024 bytes",
      hint: "",
    });
    expect(checkBound("issuer", OIDC_ISSUER_MAX_BYTES, old, old, opts)).toEqual({
      state: "allowed-old-long",
      error: "",
      hint: "This issuer is longer than 1024 bytes. Shorten it to change it.",
    });
  });

  it("gives the hint for an old over-long body, in the form's own word", () => {
    const old = "p".repeat(POSTMORTEM_MAX + 1);
    expect(checkBound("body", POSTMORTEM_MAX, old, old, { noun: "postmortem" }).hint).toBe(
      "This postmortem is longer than 100000 characters. Shorten it to change it.",
    );
    expect(checkBound("body", POSTMORTEM_MAX, `${old}q`, old, { noun: "postmortem" }).error).toBe("Body must be at most 100000 characters");
    // The postmortem form names the card in its refusal (§10 item 6); its hint keeps the noun.
    const pm = { noun: "postmortem", label: "Postmortem" };
    expect(checkBound("body", POSTMORTEM_MAX, `${old}q`, old, pm).error).toBe("Postmortem must be at most 100000 characters");
    expect(checkBound("body", POSTMORTEM_MAX, old, old, pm).hint).toBe("This postmortem is longer than 100000 characters. Shorten it to change it.");
  });
});

describe("a data: logo (D1, I10) — the cases the server's test reads too", () => {
  it.each(cases.logo)("isDataLogoUrl($value) is $data", ({ value, data }) => {
    expect(isDataLogoUrl(value)).toBe(data);
    expect(logoUrlMax(value)).toBe(data ? DATA_LOGO_URL_MAX : URL_MAX);
  });
});

describe("a new agent token's region (D1, D2, I10) — the cases the server's test reads too", () => {
  it.each(cases.region)("checkRegion($value) ok=$ok", ({ value, ok }) => {
    expect(checkRegion(value)).toBe(ok ? "" : REGION_SENTENCE);
  });

  it("has the server's one sentence", () => {
    expect(REGION_SENTENCE).toBe("Region must be 1 to 40 lower-case letters, digits or hyphens");
  });
});
