import { describe, expect, it } from "vitest";

import {
  fallbackChannel,
  fallbackHint,
  fallbackInUseChannels,
  fallbackInUseSentence,
  fallbackLine,
  fallbackPicker,
  fallbackWarning,
  onlyRouteSentence,
} from "@/lib/phoneFallbackPicker";

// FR-041c §6.3, mock c 3j–3n: the fallback's picker, the row's line and warning, the 409 of a
// deleted fallback, and the only-route sentence. Live-ness is the server's (`fallback_live`); the
// list only gives names and switches.

const ch = (id: string, type: string, name: string, enabled = true) => ({ id, project_id: "p1", type, name, enabled, config: {} }) as never;
const SLACK = ch("nc-slack", "slack", "oncall-slack");
const TG = ch("nc-tg", "telegram", "team-telegram");
const MAIL_OFF = ch("nc-mail", "email", "ops-mail", false);
const SMS = ch("nc-sms", "sms", "SMS — Ada");
const VOICE = ch("nc-voice", "voice", "Call — Ada");

describe("fallbackPicker — 3j, 3k, 3k′, 3k″", () => {
  it("3j: “None” first, then the ENABLED non-phone channels by name and type word; no phone channel, no disabled one", () => {
    const p = fallbackPicker([SLACK, SMS, TG, MAIL_OFF, VOICE], null);
    expect(p.options).toEqual([
      { value: "", label: "None" },
      { value: "nc-slack", label: "oncall-slack · Slack" },
      { value: "nc-tg", label: "team-telegram · Telegram" },
    ]);
    expect(p.state).toBe("ok");
    expect(p.usable).toBe(true);
  });

  it("3k: no non-phone channel — nothing to pick", () => {
    const p = fallbackPicker([SMS, VOICE], null);
    expect(p.options).toEqual([{ value: "", label: "None" }]);
    expect(p.state).toBe("none_exist");
    expect(p.usable).toBe(false);
  });

  it("3k′: only disabled ones — nothing offered", () => {
    const p = fallbackPicker([SMS, MAIL_OFF], null);
    expect(p.options).toEqual([{ value: "", label: "None" }]);
    expect(p.state).toBe("all_disabled");
    expect(p.usable).toBe(false);
  });

  it("3k″: a stored fallback switched off since stays, marked and not pickable; the select stays usable to leave it", () => {
    const p = fallbackPicker([SLACK, MAIL_OFF, SMS], "nc-mail");
    expect(p.options).toEqual([
      { value: "", label: "None" },
      { value: "nc-mail", label: "ops-mail (disabled)", disabled: true },
      { value: "nc-slack", label: "oncall-slack · Slack" },
    ]);
    const only = fallbackPicker([MAIL_OFF, SMS], "nc-mail");
    expect(only.state).toBe("all_disabled");
    expect(only.usable, "None can still be picked").toBe(true);
  });

  it("a stored fallback the list no longer holds stays selectable as itself, marked", () => {
    const p = fallbackPicker([SLACK], "nc-gone");
    expect(p.options[1]).toEqual({ value: "nc-gone", label: "A channel no longer listed", disabled: true });
  });

  it("a live stored fallback is just the ordinary option", () => {
    expect(fallbackPicker([SLACK, TG], "nc-tg").options).toHaveLength(3);
  });
});

describe("fallbackHint — 3j, 3j″, 3k, 3k′", () => {
  it("SMS to a person: the full sentence of 3j", () => {
    expect(fallbackHint("sms", "user", "ok")).toBe(
      "Gets this channel's alert, with one line saying why, when the phone is not rung because phone alerts are off for the project, the storm limit is reached, the monthly quota is spent, or it is the person's quiet hours — and when the provider refused the message or did not confirm it. While phone alerts are off, a fallback also keeps this channel a route: its alerts go there.",
    );
  });
  it("a Voice call adds “the provider cannot place calls” to both sentences", () => {
    const h = fallbackHint("voice", "user", "ok");
    expect(h).toContain("phone alerts are off for the project, the provider cannot place calls, the storm limit is reached");
    expect(h).toContain("While phone alerts are off or the provider cannot place calls, a fallback also keeps this channel a route");
  });
  it("a fixed number drops quiet hours (§6.4)", () => {
    const h = fallbackHint("sms", "number", "ok");
    expect(h).not.toContain("quiet hours");
    expect(h).toContain("the storm limit is reached, or the monthly quota is spent — and when");
  });
  it("3k / 3k′ read their own lines", () => {
    expect(fallbackHint("sms", "user", "none_exist")).toBe(
      "This project has no Slack, email, Telegram or webhook channel to fall back to. Add one first; it can then be picked here.",
    );
    expect(fallbackHint("voice", "number", "all_disabled")).toBe(
      "This project's other channels are disabled. A disabled channel cannot catch an alert, so it is not offered; enable it first.",
    );
  });
});

describe("the row (3m): the second “to” line and the warning", () => {
  const list = [SLACK, MAIL_OFF];
  it("fallback → name, no fallback, or a channel the list does not hold; nothing for a text channel", () => {
    expect(fallbackLine({ type: "sms", fallback_channel_id: "nc-slack" }, list)).toBe("fallback → oncall-slack");
    expect(fallbackLine({ type: "voice", fallback_channel_id: null }, list)).toBe("no fallback");
    expect(fallbackLine({ type: "sms" }, list)).toBe("no fallback");
    expect(fallbackLine({ type: "sms", fallback_channel_id: "nc-gone" }, list)).toBe("fallback → a channel no longer listed");
    expect(fallbackLine({ type: "slack" }, list)).toBeNull();
    expect(fallbackChannel({ fallback_channel_id: "nc-mail" }, list)).toBe(MAIL_OFF);
  });

  it("warns only on the server's `fallback_live: false` with a fallback named — live, none, or unknown: nothing", () => {
    expect(fallbackWarning({ type: "sms", fallback_channel_id: "nc-slack", fallback_live: true }, list)).toBeNull();
    expect(fallbackWarning({ type: "sms", fallback_channel_id: null, fallback_live: false }, list)).toBeNull();
    expect(fallbackWarning({ type: "sms", fallback_channel_id: "nc-slack" }, list)).toBeNull();
  });

  it("a disabled fallback reads the mock's words; one the list does not hold reads “unavailable”", () => {
    expect(fallbackWarning({ type: "sms", fallback_channel_id: "nc-mail", fallback_live: false }, list)).toEqual({
      head: "Fallback disabled",
      text: "ops-mail is switched off, so alerts this channel does not phone go nowhere.",
      name: "ops-mail",
    });
    expect(fallbackWarning({ type: "voice", fallback_channel_id: "nc-gone", fallback_live: false }, list)).toEqual({
      head: "Fallback unavailable",
      text: "The channel it names is gone, so alerts this channel does not phone go nowhere.",
      name: null,
    });
  });
});

describe("3m‴ — deleting a channel that is a fallback (409 fallback_in_use)", () => {
  const server = "this channel is the fallback of a phone channel; choose another fallback there first";
  it("reads the phone channels from the answer, and nothing from any other answer", () => {
    const backs = [
      { id: "a", name: "Call — Ada" },
      { id: "b", name: "Call — Bo" },
    ];
    expect(fallbackInUseChannels({ error: server, reason: "fallback_in_use", phone_channels: backs })).toEqual(backs);
    expect(fallbackInUseChannels({ error: server, reason: "fallback_in_use" })).toEqual([]);
    expect(fallbackInUseChannels({ error: "no", reason: "telephony_disabled" })).toBeNull();
    expect(fallbackInUseChannels(undefined)).toBeNull();
  });

  it("builds the mock's sentence from the list's count, and falls back to the server's own without one", () => {
    const three = [
      { id: "a", name: "Call — Ada" },
      { id: "b", name: "Call — Bo" },
      { id: "c", name: "SMS — Ada" },
    ];
    expect(fallbackInUseSentence("oncall-slack", three, server)).toEqual({
      lead: "Not deleted: oncall-slack is the fallback of 3 phone channels.",
      rest: "Give them another fallback, or none, then delete it.",
    });
    expect(fallbackInUseSentence("oncall-slack", three.slice(0, 1), server)).toEqual({
      lead: "Not deleted: oncall-slack is the fallback of 1 phone channel.",
      rest: "Give it another fallback, or none, then delete oncall-slack.",
    });
    expect(fallbackInUseSentence("oncall-slack", [], server)).toEqual({ lead: "Not deleted:", rest: server });
  });
});

describe("onlyRouteSentence — 3n-1", () => {
  it("names part (c)'s reasons and the fallback as the first remedy; one service reads singular", () => {
    expect(onlyRouteSentence("user", 1)).toBe(
      "If a message to it is not sent — storm limit, monthly quota, the person's quiet hours, refused by the provider, outcome unknown — nobody hears about that service's incidents, and its members' own alerts stay held. Name a fallback channel, add a second channel, or set re-notify on the members.",
    );
    expect(onlyRouteSentence("user", 3)).toContain("nobody hears about those services' incidents, and their members' own alerts stay held.");
  });
  it("leaves out the person's quiet hours on a fixed number (§6.4)", () => {
    expect(onlyRouteSentence("number", 1)).toContain("— storm limit, monthly quota, refused by the provider, outcome unknown —");
  });
});
