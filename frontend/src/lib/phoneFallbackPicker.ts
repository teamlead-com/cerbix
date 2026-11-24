// FR-041c §6.3 — a phone channel's fallback channel, as Settings → Notification channels shows it:
// the picker of the phone part of the form (mock 3j, 3j′, 3j″, 3k, 3k′, 3k″), the row's second "to"
// line and its warning (3m), the refusal of deleting a channel that is a fallback (3m‴), and the
// only-route warning's words (3n). Pure: no Vue, no store, no request.
//
// What the server decides and the SPA only reads (§6.3): whether the named fallback is live
// (`fallback_live`), whether a channel is a route through it (`deliverable.via`), and every refusal
// of a write. The SPA looks up the fallback's NAME and switch in the same project's channel list,
// because the channel read carries only the id.

import type { components } from "@/api/schema";
import { isPhoneChannel } from "@/lib/phone";

type Channel = components["schemas"]["NotificationChannel"];
type ChannelRef = components["schemas"]["ChannelRef"];

/** A fallback's type as the picker names it (mock 3j: "oncall-slack  Slack"). */
export const FALLBACK_TYPE_WORD: Record<string, string> = {
  slack: "Slack",
  telegram: "Telegram",
  email: "Email",
  webhook: "Webhook",
};

export interface FallbackOption {
  /** The channel's id; "" is "None", which sends `null`. */
  value: string;
  label: string;
  /** The stored fallback, switched off since (3k″): shown selected and marked, never offered. */
  disabled?: boolean;
}

export interface FallbackPicker {
  options: FallbackOption[];
  /** `ok`: something to pick; `none_exist` (3k): no non-phone channel; `all_disabled` (3k′). */
  state: "ok" | "none_exist" | "all_disabled";
  /** Whether the select can be used: something to pick, or a stored value to move away from. */
  usable: boolean;
}

/**
 * The picker's options (§6.3, G13, G47): "None" first, then the project's ENABLED non-phone channels
 * in the list's order, by name and type word. A stored fallback that is not among them — switched
 * off since (3k″), or no longer in the list — stays as an option so the select still shows it, and
 * is marked so it cannot be picked again once left.
 */
export function fallbackPicker(channels: readonly Channel[], stored: string | null | undefined): FallbackPicker {
  const textChannels = channels.filter((c) => !!c.id && !isPhoneChannel(c.type));
  const live = textChannels.filter((c) => c.enabled !== false);
  const options: FallbackOption[] = [{ value: "", label: "None" }];
  for (const c of live) options.push({ value: c.id!, label: `${c.name ?? ""} · ${FALLBACK_TYPE_WORD[c.type ?? ""] ?? c.type ?? ""}` });
  if (stored && !live.some((c) => c.id === stored)) {
    const s = channels.find((c) => c.id === stored);
    const label = s ? `${s.name ?? ""} (${s.enabled === false ? "disabled" : "not available"})` : "A channel no longer listed";
    options.splice(1, 0, { value: stored, label, disabled: true });
  }
  const state = live.length > 0 ? "ok" : textChannels.length === 0 ? "none_exist" : "all_disabled";
  return { options, state, usable: live.length > 0 || !!stored };
}

/** The hint under the picker (3j, 3j″, 3k, 3k′). */
export function fallbackHint(type: "sms" | "voice", mode: "user" | "number", state: FallbackPicker["state"]): string {
  if (state === "none_exist") {
    return "This project has no Slack, email, Telegram or webhook channel to fall back to. Add one first; it can then be picked here.";
  }
  if (state === "all_disabled") {
    return "This project's other channels are disabled. A disabled channel cannot catch an alert, so it is not offered; enable it first.";
  }
  // §6.3: the reasons handed over. A call adds "the provider cannot place calls" to both sentences
  // (an SMS channel is never refused for it); a fixed number has no quiet hours (§6.4).
  const causes = ["phone alerts are off for the project"];
  if (type === "voice") causes.push("the provider cannot place calls");
  causes.push("the storm limit is reached");
  causes.push("the monthly quota is spent");
  if (mode === "user") causes.push("it is the person's quiet hours");
  const list = `${causes.slice(0, -1).join(", ")}, or ${causes[causes.length - 1]}`;
  const offWhen = type === "voice" ? "While phone alerts are off or the provider cannot place calls" : "While phone alerts are off";
  return (
    `Gets this channel's alert, with one line saying why, when the phone is not rung because ${list} — ` +
    `and when the provider refused the message or did not confirm it. ${offWhen}, a fallback also keeps this channel a route: its alerts go there.`
  );
}

/** The named fallback channel in the same project's list, or null (none named, or not listed). */
export function fallbackChannel(ch: Pick<Channel, "fallback_channel_id">, channels: readonly Channel[]): Channel | null {
  const id = ch.fallback_channel_id;
  if (!id) return null;
  return channels.find((c) => c.id === id) ?? null;
}

/** The row's second "to" line (3m): "fallback → oncall-slack", or "no fallback". Phone rows only. */
export function fallbackLine(ch: Pick<Channel, "type" | "fallback_channel_id">, channels: readonly Channel[]): string | null {
  if (!isPhoneChannel(ch.type)) return null;
  if (!ch.fallback_channel_id) return "no fallback";
  const f = fallbackChannel(ch, channels);
  return `fallback → ${f?.name || "a channel no longer listed"}`;
}

/**
 * The warning on a phone row or form whose named fallback is not live (3m, 3k″): the server's
 * `fallback_live` decides that it is shown; the list only gives the words. A switched-off one reads
 * the mock's "Fallback disabled"; one the list does not hold (a stale list) reads "unavailable".
 */
export function fallbackWarning(
  ch: Pick<Channel, "type" | "fallback_channel_id" | "fallback_live">,
  channels: readonly Channel[],
): { head: string; text: string; name: string | null } | null {
  if (!isPhoneChannel(ch.type) || !ch.fallback_channel_id || ch.fallback_live !== false) return null;
  const f = fallbackChannel(ch, channels);
  if (f && f.enabled === false) {
    const name = f.name ?? "";
    return { head: "Fallback disabled", text: `${name} is switched off, so alerts this channel does not phone go nowhere.`, name };
  }
  return {
    head: "Fallback unavailable",
    text: f?.name
      ? `${f.name} cannot take this channel's alerts, so alerts this channel does not phone go nowhere.`
      : "The channel it names is gone, so alerts this channel does not phone go nowhere.",
    name: f?.name ?? null,
  };
}

/**
 * The refusal of deleting a channel that phone channels name as their fallback (3m‴, 409
 * `fallback_in_use`). The server's own `error` is a fixed sentence with no name and no count, so the
 * mock's sentence is built from the answer's `phone_channels`; without that list, the server's.
 */
export function fallbackInUseSentence(name: string, phoneChannels: readonly ChannelRef[], serverSentence: string): { lead: string; rest: string } {
  const n = phoneChannels.length;
  if (n === 0) return { lead: "Not deleted:", rest: serverSentence };
  return n === 1
    ? { lead: `Not deleted: ${name} is the fallback of 1 phone channel.`, rest: `Give it another fallback, or none, then delete ${name}.` }
    : { lead: `Not deleted: ${name} is the fallback of ${n} phone channels.`, rest: "Give them another fallback, or none, then delete it." };
}

/** The `phone_channels` of a 409 `fallback_in_use`, or null for any other answer. */
export function fallbackInUseChannels(err: unknown): ChannelRef[] | null {
  if (!err || typeof err !== "object") return null;
  const e = err as { reason?: unknown; phone_channels?: unknown };
  if (e.reason !== "fallback_in_use") return null;
  return Array.isArray(e.phone_channels) ? (e.phone_channels as ChannelRef[]).filter((c) => c && typeof c.name === "string") : [];
}

/** The only-route warning's sentence (3n-1): "the person's quiet hours" only on a person channel. */
export function onlyRouteSentence(mode: "user" | "number", services: number): string {
  const causes = ["storm limit", "monthly quota"];
  if (mode === "user") causes.push("the person's quiet hours");
  causes.push("refused by the provider", "outcome unknown");
  const whose = services === 1 ? "that service's incidents, and its" : "those services' incidents, and their";
  return (
    `If a message to it is not sent — ${causes.join(", ")} — nobody hears about ${whose} members' own alerts stay held. ` +
    "Name a fallback channel, add a second channel, or set re-notify on the members."
  );
}
