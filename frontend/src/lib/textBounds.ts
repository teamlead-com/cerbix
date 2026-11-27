// FR-044 / NFR-037 (func-alert-text-bounds.md §3 D1–D3, §8): the length of a typed name, title or
// body, counted and judged the way the server's doors count and judge it.
//
// The three limits below are read by a Go test that parses these exact lines and compares them with
// the server's constants, so the two sides cannot drift. Keep each one on its own line, in this form.
export const NAME_MAX = 120
export const TITLE_MAX = 200
export const BODY_MAX = 10000

// FR-046 / NFR-039 (func-field-bounds.md §3 D1, §4.2, I10): the remaining typed fields. Read by the
// same Go test in the same way — one per line, in this form; the region's pattern in double quotes.
// In code points unless the name says BYTES.
export const SLUG_MAX = 63
export const POSTMORTEM_MAX = 100000
export const REASON_MAX = 500
export const COMPONENT_DESCRIPTION_MAX = 500
export const COMPONENT_GROUP_MAX = 120
export const SERVICE_DESCRIPTION_MAX = 500
export const TOKEN_NAME_MAX = 120
export const PRODUCT_NAME_MAX = 60
export const BRANDING_TEXT_MAX = 500
export const BUTTON_LABEL_MAX = 60
export const URL_MAX = 2000
export const DATA_LOGO_URL_MAX = 100000
export const OIDC_ISSUER_MAX_BYTES = 1024
export const REGION_PATTERN = "^[a-z0-9-]{1,40}$"

// FR-047 / NFR-040 (func-channel-config-bounds.md §3 D1, §4.2, I10): a text notification channel's
// config keys — the eight lengths, the address count of `to` and the two ends of `smtp_port`. Read by
// the same Go test in the same way — one per line, in this form. In code points.
export const CHANNEL_URL_MAX = 2000
export const CHANNEL_BOT_TOKEN_MAX = 200
export const CHANNEL_CHAT_ID_MAX = 100
export const CHANNEL_TO_MAX = 15000
export const CHANNEL_TO_ADDRESSES_MAX = 50
export const CHANNEL_FROM_MAX = 320
export const CHANNEL_SMTP_HOST_MAX = 253
export const CHANNEL_SMTP_PORT_MIN = 1
export const CHANNEL_SMTP_PORT_MAX = 65535
export const CHANNEL_SMTP_USERNAME_MAX = 255
export const CHANNEL_SMTP_PASSWORD_MAX = 1024

/**
 * The word the server's refusal starts with: `<field> must be at most <N> characters|bytes` — the JSON
 * key of the request, with its parent where the key is nested (FR-044 D2, FR-046 D2). The SPA's own
 * sentence names the field by the form's label, or by the key read as words (FIELD_WORDS, §10 item 6).
 */
export type BoundField =
  | "name"
  | "title"
  | "body"
  | "slug"
  | "reason"
  | "description"
  | "group"
  | "product_name"
  | "footer_text"
  | "announcement.text"
  | "button_label"
  | "logo_url"
  | "support_url"
  | "public_base_url"
  | "url"
  | "issuer"
  | "agent_id";

/** What a limit counts: code points, or UTF-8 bytes where D1 says so (the OIDC issuer). */
export type BoundUnit = "characters" | "bytes";

/**
 * Length as the server counts it: Unicode code points (`utf8.RuneCountInString`), not UTF-16 units
 * and not bytes — the way `monitorBounds.ts` counts a description. The HTML `maxlength` attribute
 * counts UTF-16 units and would stop an emoji name at half the limit, so it is never used for this.
 */
export const textLength = (s: string): number => [...s].length;

const encoder = new TextEncoder();

/** Length in UTF-8 bytes (`len(s)` on the server), for a limit D1 states in bytes. */
export const byteLength = (s: string): number => encoder.encode(s).length;

// What Go's strings.TrimSpace removes from the ends of a string: unicode.IsSpace — the ASCII white
// space, U+0085 (NEL), U+00A0 and the other Unicode White_Space characters. String.prototype.trim
// differs in two: it removes U+FEFF, which Go keeps, and keeps U+0085, which Go removes; so the SPA
// trims with this set, the server's own.
const GO_SPACE = "\\t\\n\\v\\f\\r \\u0085\\u00A0\\u1680\\u2000-\\u200A\\u2028\\u2029\\u202F\\u205F\\u3000";
const GO_TRIM = new RegExp(`^[${GO_SPACE}]+|[${GO_SPACE}]+$`, "g");

/** `s` with the white space at both ends removed, as the server's `strings.TrimSpace` removes it. */
export const trimSpace = (s: string): string => s.replace(GO_TRIM, "");

/** The length of `s` in `unit`. */
export const measure = (s: string, unit: BoundUnit = "characters"): number => (unit === "bytes" ? byteLength(s) : textLength(s));

/**
 * How the SPA names a field by default: the JSON key read as words. The server's sentence starts with
 * the JSON key (D2); the SPA names the field as the form labels it instead (func-field-bounds.md §10
 * item 6), so no refusal shows a word with an underscore or a dot. A form whose visible label differs
 * from these words passes `label`.
 */
const FIELD_WORDS: Record<BoundField, string> = {
  name: "name",
  title: "title",
  body: "body",
  slug: "slug",
  reason: "reason",
  description: "description",
  group: "group",
  product_name: "product name",
  footer_text: "footer text",
  "announcement.text": "announcement text",
  button_label: "button label",
  logo_url: "logo URL",
  support_url: "support URL",
  public_base_url: "public base URL",
  url: "URL",
  issuer: "issuer",
  agent_id: "agent id",
};

const capitalise = (s: string): string => `${s.charAt(0).toUpperCase()}${s.slice(1)}`;

/** A label inside a sentence: its first letter lower-cased, unless it starts an acronym ("URL"). */
const inSentence = (label: string): string =>
  label.length > 1 && label.charAt(1) === label.charAt(1).toUpperCase() && label.charAt(1) !== label.charAt(1).toLowerCase()
    ? label
    : `${label.charAt(0).toLowerCase()}${label.slice(1)}`;

/**
 * D2's sentence, the field named by `label` (the form's label for it) or else by its words, the first
 * letter a capital: `Product name must be at most 60 characters`. The number, the unit and the rest are
 * the server's.
 */
export function overLimitSentence(field: BoundField, max: number, unit: BoundUnit = "characters", label?: string): string {
  return `${capitalise(label ?? FIELD_WORDS[field])} must be at most ${max} ${unit}`;
}

/**
 * FR-044 §8, for every field (FR-046 §4.2): the line under a field whose loaded value is already over
 * the limit and is sent back as it is. The field is named by `noun` when given (the postmortem, whose
 * key is `body`), else by the form's `label` inside the sentence, else by its words.
 */
export function oldLongHint(field: BoundField, max: number, unit: BoundUnit = "characters", noun?: string, label?: string): string {
  const word = noun ?? (label != null ? inSentence(label) : FIELD_WORDS[field]);
  return `This ${word} is longer than ${max} ${unit}. Shorten it to change it.`;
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
 *
 * FR-046 D3: `compare: "exact"` is the instance settings' rule — an over-long value is let through
 * only when it is byte for byte the loaded one (what the settings' `GET`, or the last save, returned);
 * nothing is trimmed. `unit: "bytes"` counts UTF-8 bytes.
 */
export type BoundState = "ok" | "blocked" | "allowed-old-long";

export interface BoundOptions {
  unit?: BoundUnit;
  compare?: "trim" | "exact";
  /**
   * The length is measured on the value with the white space at both ends removed, as `trimSpace`
   * removes it — for a field the server stores trimmed and measures trimmed (the branding support URL,
   * the mail and telephony public base URLs, the SSO button label and issuer). Only the measuring is
   * trimmed: `compare: "exact"` still compares the value as sent, untrimmed, with the loaded one, as the
   * server does.
   */
  trim?: boolean;
  /** The hint's word for the field, when the form's own differs from the JSON key's. */
  noun?: string;
  /**
   * The label the form shows for the field ("Product name", "Issuer URL"): the refusal and the hint name
   * the field by it instead of by the JSON key (§10 item 6). The API's sentence does not change.
   */
  label?: string;
}

export function boundState(sent: string, max: number, loaded?: string | null, opts: BoundOptions = {}): BoundState {
  const unit = opts.unit ?? "characters";
  if (measure(opts.trim ? trimSpace(sent) : sent, unit) <= max) return "ok";
  if (loaded == null) return "blocked";
  if (opts.compare === "exact") return sent === loaded ? "allowed-old-long" : "blocked";
  if (measure(loaded, unit) > max && sent.trim() === loaded.trim()) return "allowed-old-long";
  return "blocked";
}

/** What a form shows for one bounded field: the refusal where it shows its errors, or the hint under it. */
export interface BoundCheck {
  state: BoundState;
  /** D2's sentence when `blocked`, else "". */
  error: string;
  /** §8's old-value line when `allowed-old-long`, else "". */
  hint: string;
}

export function checkBound(field: BoundField, max: number, sent: string, loaded?: string | null, opts: BoundOptions = {}): BoundCheck {
  const state = boundState(sent, max, loaded, opts);
  const unit = opts.unit ?? "characters";
  return {
    state,
    error: state === "blocked" ? overLimitSentence(field, max, unit, opts.label) : "",
    hint: state === "allowed-old-long" ? oldLongHint(field, max, unit, opts.noun, opts.label) : "",
  };
}

/**
 * FR-046 D1: a branding logo given as a `data:` URI — the prefix compared without regard to case and
 * the value NOT trimmed, as the server tests it — may be DATA_LOGO_URL_MAX; any other logo URL_MAX.
 */
export const isDataLogoUrl = (s: string): boolean => /^data:/i.test(s);

export const logoUrlMax = (s: string): number => (isDataLogoUrl(s) ? DATA_LOGO_URL_MAX : URL_MAX);

/** FR-046 D2: a new agent token's region has one rule and one answer; its length is part of its pattern. */
export const REGION_SENTENCE = "Region must be 1 to 40 lower-case letters, digits or hyphens";

const REGION_RE = new RegExp(REGION_PATTERN);

/** "" when `region` (as the form sends it) matches the server's pattern, else the sentence. */
export const checkRegion = (region: string): string => (REGION_RE.test(region) ? "" : REGION_SENTENCE);

/** FR-047: the text channel types, whose fields are a `config` map judged by checkChannelField. */
export type ChannelTextType = "webhook" | "slack" | "telegram" | "email";

/**
 * One key of a text channel's config: how §4.2's table names it in a sentence, the length D1 gives it,
 * and the hint under an untouched loaded value that is over that length (none for a secret, which is
 * never loaded).
 */
interface ChannelLength {
  name: string;
  max: number;
  hint: string;
}

const shorten = (what: string, max: number) => `This ${what} is longer than ${max} characters. Shorten it to change it.`;

const CHANNEL_LENGTHS: Record<ChannelTextType, Record<string, ChannelLength>> = {
  webhook: { url: { name: "URL", max: CHANNEL_URL_MAX, hint: "" } },
  slack: { url: { name: "Slack webhook URL", max: CHANNEL_URL_MAX, hint: "" } },
  telegram: {
    bot_token: { name: "Bot token", max: CHANNEL_BOT_TOKEN_MAX, hint: "" },
    chat_id: { name: "Chat ID", max: CHANNEL_CHAT_ID_MAX, hint: shorten("chat ID", CHANNEL_CHAT_ID_MAX) },
  },
  email: {
    to: { name: "To", max: CHANNEL_TO_MAX, hint: shorten("recipient list", CHANNEL_TO_MAX) },
    from: { name: "From", max: CHANNEL_FROM_MAX, hint: shorten("sender address", CHANNEL_FROM_MAX) },
    smtp_host: { name: "SMTP host", max: CHANNEL_SMTP_HOST_MAX, hint: shorten("SMTP host", CHANNEL_SMTP_HOST_MAX) },
    smtp_username: { name: "SMTP username", max: CHANNEL_SMTP_USERNAME_MAX, hint: shorten("SMTP username", CHANNEL_SMTP_USERNAME_MAX) },
    smtp_password: { name: "SMTP password", max: CHANNEL_SMTP_PASSWORD_MAX, hint: "" },
  },
};

const PORT_SENTENCE = `SMTP port must be a number from ${CHANNEL_SMTP_PORT_MIN} to ${CHANNEL_SMTP_PORT_MAX}`;
const PORT_HINT = `This SMTP port is not a number from ${CHANNEL_SMTP_PORT_MIN} to ${CHANNEL_SMTP_PORT_MAX}. Correct it to change it.`;
const COUNT_SENTENCE = `To must name at most ${CHANNEL_TO_ADDRESSES_MAX} addresses`;
const COUNT_HINT = `This recipient list names more than ${CHANNEL_TO_ADDRESSES_MAX} addresses. Shorten it to change it.`;

/** D1's port: empty, or one to five ASCII digits, the first not `0`, from 1 to 65535. */
const validSMTPPort = (s: string): boolean =>
  s === "" || (/^[1-9][0-9]{0,4}$/.test(s) && Number(s) >= CHANNEL_SMTP_PORT_MIN && Number(s) <= CHANNEL_SMTP_PORT_MAX);

/** The addresses of `to` as the server counts them: split at commas, trimmed by trimSpace, empties left out. */
const countAddresses = (s: string): number => s.split(",").filter((a) => trimSpace(a) !== "").length;

/**
 * The first rule of D1 that `sent` breaks, in D2's order — for `to` the length before the count — as
 * the SPA says it: the sentence, and the hint for an untouched loaded value. Null when none is broken
 * or the key is not one of the type's (the form sends only those).
 */
function brokenChannelRule(type: ChannelTextType, key: string, sent: string): { error: string; hint: string } | null {
  if (type === "email" && key === "smtp_port") return validSMTPPort(sent) ? null : { error: PORT_SENTENCE, hint: PORT_HINT };
  const rule = CHANNEL_LENGTHS[type]?.[key];
  if (!rule) return null;
  if (textLength(sent) > rule.max) return { error: `${rule.name} must be at most ${rule.max} characters`, hint: rule.hint };
  if (type === "email" && key === "to" && countAddresses(sent) > CHANNEL_TO_ADDRESSES_MAX) return { error: COUNT_SENTENCE, hint: COUNT_HINT };
  return null;
}

/**
 * FR-047 §4.2: the rule of one field of a text channel's form, judged on `sent` — the value the form
 * puts in the request body (trimmed as typed, or the loaded value as loaded when untouched).
 *
 * `loaded` is the stored value the edit form opened on (undefined for a create, and for a secret, which
 * is never loaded). When `sent` is byte for byte `loaded` the field is untouched and is not judged, as
 * the server does not judge a repeated value (D3): it is `ok`, or — when it breaks its rule —
 * `allowed-old-long` with §4.2's hint (the name is BoundCheck's; for a port it means an old value that
 * is not a number). Otherwise a broken rule is `blocked` with the server's sentence, the field named by
 * the table of §4.2 instead of `config.<key>`.
 */
export function checkChannelField(type: ChannelTextType, key: string, sent: string, loaded?: string | null): BoundCheck {
  const broken = brokenChannelRule(type, key, sent);
  if (!broken) return { state: "ok", error: "", hint: "" };
  if (loaded != null && sent === loaded) return { state: "allowed-old-long", error: "", hint: broken.hint };
  return { state: "blocked", error: broken.error, hint: "" };
}
