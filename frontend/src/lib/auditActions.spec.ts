import { describe, expect, it } from "vitest";

import { AUDIT_ACTION_LABELS, DESTRUCTIVE_AUDIT_ACTIONS } from "@/lib/auditActions";

// The shared audit vocabulary (iter-0229 J). Completeness against the server is the Go guard's job
// (internal/web/auditlabels_test.go); this pins the two rules the panels rely on.
describe("audit action vocabulary", () => {
  it("words every action as a lower-case phrase that is not its raw name", () => {
    for (const [action, label] of Object.entries(AUDIT_ACTION_LABELS)) {
      expect(label, action).toMatch(/^[a-z]/);
      expect(label, action).not.toMatch(/[.!]$/);
      expect(label, action).not.toContain(action);
    }
  });

  it("marks only labelled actions destructive, and none of them is the prefix of another action", () => {
    // AuditRows matches the destructive list by prefix, so `x.delete` must not also paint `x.delete_all`.
    const actions = Object.keys(AUDIT_ACTION_LABELS);
    for (const d of DESTRUCTIVE_AUDIT_ACTIONS) {
      expect(actions, d).toContain(d);
      expect(actions.filter((a) => a.startsWith(d)), d).toEqual([d]);
    }
  });
});
