// FR-041c §6.3 and §4.5 (spec revision 15), mock phone-alerts-c 3o, 4s, 4u-2, 4v: the fallback
// outcome of ONE phone delivery, as the shared delivery row (PhoneDeliveryRow) draws it in both
// lists — a channel's Deliveries and the incident's Phone panel.
//
// Pure: no Vue, no store, no request. The rules it holds:
// - The mark is drawn iff the row carries a `fallback_status`. It is null on a phoned row, on a
//   reason that is not handed to the fallback AND on a handed row not judged yet, so the mark is
//   never inferred from the reason (map note on 4r/4s).
// - The mark sits BESIDE the reason, never instead of it: "Fallback · delivered · oncall-slack".
//   Only `delivered` names the channel, and only when the read carries `fallback_channel_name`
//   (null: none took it, or it was deleted since) — the channel that TOOK the alert (§4.5).
// - One why sentence per outcome, under the second line; `delivered` has none. On a retry row
//   (`retry_of`) a `failed` fallback is final, because a retry is not an outbox event (§5.4, 4v-2).
// - `outcome_unknown` whose fallback delivered replaces its own why: "…so it is not counted as
//   delivered" is false once the fallback took it (D20, 4u-2). With any other outcome the row's own
//   why comes first, then the mark's.

import type { PhoneDelivery } from "@/lib/phone";

export type FallbackStatus = NonNullable<PhoneDelivery["fallback_status"]>;
export type FallbackTone = "ok" | "bad" | "cfg";

/** The four outcomes in §6.3's order — a literal list held equal to the schema enum below. */
export const FALLBACK_STATUSES = ["none", "delivered", "failed", "unavailable"] as const;
type ExactlyTheSchema = [FallbackStatus] extends [(typeof FALLBACK_STATUSES)[number]]
  ? [(typeof FALLBACK_STATUSES)[number]] extends [FallbackStatus]
    ? true
    : never
  : never;
const exactlyTheSchema: ExactlyTheSchema = true;
void exactlyTheSchema;

export interface FallbackMark {
  status: FallbackStatus;
  /** The outcome's word, drawn bold in its hue: "delivered", "failed", "unavailable", "none". */
  word: string;
  tone: FallbackTone;
  /** The channel that took the alert — on `delivered` only, and only when the read names it. */
  channel: string | null;
}

const TONE: Record<FallbackStatus, FallbackTone> = {
  delivered: "ok",
  failed: "bad",
  unavailable: "cfg",
  none: "cfg",
};

/** The hue of the outcome's word (mock .c-fb b.ok / .bad / .cfg), on the tokens of style.css. */
export const FALLBACK_WORD_CLASS: Record<FallbackTone, string> = {
  ok: "text-up",
  bad: "text-down",
  cfg: "text-ink-3",
};

/** The square chip (mock .c-fb): radius 4px, inset background, strong border — never a pill, so it
 *  reads neither as a second reason (filled pill) nor as the provider's report (outlined pill). */
export const FALLBACK_CHIP_CLASS =
  "inline-flex items-center gap-[5px] whitespace-nowrap rounded-[4px] border border-border-strong bg-inset px-[7px] text-[11.5px] text-ink-2";

type FallbackFields = Pick<PhoneDelivery, "fallback_status" | "fallback_channel_name">;

/** The mark of a row, or null when the row carries no outcome (phoned, not handed, or not judged
 *  yet). A read without the field at all (`undefined`) is treated as null: nothing is guessed. */
export function fallbackMark(d: FallbackFields): FallbackMark | null {
  const status = d.fallback_status;
  if (status === null || status === undefined) return null;
  const channel = status === "delivered" && d.fallback_channel_name ? d.fallback_channel_name : null;
  return { status, word: status, tone: TONE[status], channel };
}

/** The mark as one line of text: "Fallback · delivered · oncall-slack" (tests, titles, aria). */
export function fallbackMarkText(d: FallbackFields): string | null {
  const m = fallbackMark(d);
  if (!m) return null;
  return m.channel ? `Fallback · ${m.word} · ${m.channel}` : `Fallback · ${m.word}`;
}

export const FALLBACK_FAILED_WHY =
  "The fallback's own delivery failed. Nothing says whether it will be tried again; if it is and the fallback takes it, this row changes to “delivered”, and the phone is not rung again.";
export const FALLBACK_FAILED_RETRY_WHY =
  "The fallback's own delivery failed, and that is final: a retry is not an outbox event, so nothing tries its fallback again.";
export const FALLBACK_UNAVAILABLE_WHY =
  "Its fallback channel was disabled, deleted or is itself a phone channel, so the alert went nowhere.";
export const FALLBACK_NONE_WHY = "The channel names no fallback. Recorded, and nothing else.";
/** 4u-2: replaces `outcome_unknown`'s own why when its fallback delivered (D20). */
export const OUTCOME_UNKNOWN_DELIVERED_WHY =
  "The process sending it stopped before the provider's answer was stored. It may have arrived; cerbix did not send it again. It was handed to the fallback, which accepted it.";

/** The mark's own why sentence; `delivered` has none. A retry row's `failed` is final. */
export function fallbackWhy(d: FallbackFields & Pick<PhoneDelivery, "retry_of">): string | null {
  const m = fallbackMark(d);
  if (!m) return null;
  switch (m.status) {
    case "delivered":
      return null;
    case "failed":
      return d.retry_of ? FALLBACK_FAILED_RETRY_WHY : FALLBACK_FAILED_WHY;
    case "unavailable":
      return FALLBACK_UNAVAILABLE_WHY;
    case "none":
      return FALLBACK_NONE_WHY;
    default: {
      const unreachable: never = m.status;
      void unreachable;
      return null;
    }
  }
}

/** The row's why line, given the why `deliveryDetail` (lib/phone.ts) gives its reason: the row's own
 *  sentence, then the mark's — except an `outcome_unknown` whose fallback delivered, whose own
 *  sentence is replaced (4u-2). Null when there is nothing to say. */
export function deliveryWhy(
  d: FallbackFields & Pick<PhoneDelivery, "reason" | "retry_of">,
  reasonWhy: string | null,
): string | null {
  if (d.reason === "outcome_unknown" && d.fallback_status === "delivered") return OUTCOME_UNKNOWN_DELIVERED_WHY;
  const parts = [reasonWhy, fallbackWhy(d)].filter((s): s is string => !!s);
  return parts.length ? parts.join(" ") : null;
}
