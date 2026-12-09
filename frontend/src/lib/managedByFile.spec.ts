import { describe, expect, it } from "vitest";

import { managedByFileSentence } from "@/lib/managedByFile";

// iter-0232 round 3, item 23: the 409 `managed_by_file` said in words.
describe("managedByFileSentence", () => {
  it("names the provider and the file that own the monitor", () => {
    expect(managedByFileSentence({ error: "managed_by_file", management: { source: "file", provider: "ops", path: "m/a.yaml", read_only: true } })).toBe(
      "This monitor is managed by the file provider “ops” (m/a.yaml). Change it in that file.",
    );
  });
  it("names the service's file when a file-owned service declares it", () => {
    expect(managedByFileSentence({ error: "managed_by_file", management: { provider: "ops", path: "s/a.yaml", via: "service" } })).toBe(
      "A service from the file provider “ops” (s/a.yaml) declares this monitor. Remove it from that service's file first.",
    );
  });
  it("says it without a path, and without management at all", () => {
    expect(managedByFileSentence({ error: "managed_by_file", management: { provider: "ops" } })).toBe(
      "This monitor is managed by the file provider “ops”. Change it in that file.",
    );
    expect(managedByFileSentence({ error: "managed_by_file" })).toBe("This monitor is managed by a file provider. Change it in the provider's file.");
    expect(managedByFileSentence({ error: "managed_by_file", management: null })).toBe("This monitor is managed by a file provider. Change it in the provider's file.");
  });
  it("is null for any other body", () => {
    expect(managedByFileSentence({ error: "monitor is already retired" })).toBeNull();
    expect(managedByFileSentence("")).toBeNull();
    expect(managedByFileSentence(undefined)).toBeNull();
  });
});
