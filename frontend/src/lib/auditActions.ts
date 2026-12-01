/**
 * The audit vocabulary, once, for every panel that renders audit rows (`AuditRows.vue`): the
 * organization's trail in Settings → Members and the instance's own trail in Administration.
 *
 * A label is a lower-case verb phrase in the past tense, read after the actor: "<actor> added a
 * member · <target>". An action missing here is shown by its raw name — which is what happened to
 * every status page, monitor, incident, service, gate and secret action before iter-0229 J. The guard
 * `TestEveryAuditActionTheServerWritesHasASPALabel` (internal/web/auditlabels_test.go) derives the
 * actions the server writes from the Go source and fails when one has no label here, so a new action
 * cannot ship unlabelled.
 *
 * Format, read by that guard: one `"action": "label",` entry per line, comments and blank lines
 * allowed between them.
 */
export const AUDIT_ACTION_LABELS: Record<string, string> = {
  // Organization and its people.
  "org.delete": "deleted an organization",
  "member.add": "added a member",
  "member.role_change": "changed a member's role",
  "member.remove": "removed a member",
  "member.revoke_machine_grants": "had their machine-account memberships revoked on signing in as a person",
  "token.create": "created an API token",
  "token.delete": "revoked an API token",
  "secret.create": "created a project secret",
  "secret.update": "changed a project secret",
  "secret.delete": "deleted a project secret",
  "webhook.create": "added an incident webhook",
  "webhook.toggle": "paused or resumed an incident webhook",
  "webhook.delete": "deleted an incident webhook",

  // Projects.
  "project.delete": "deleted a project",
  "project.sla_target": "set a project's SLA target",
  "project.sla_target_clear": "cleared a project's SLA target",
  "project.default_incident_impact": "changed a project's default incident impact",
  // FR-041c §6.5, mock-phone-alerts-c §7c. A project's own provider block: storing and changing it
  // are one action, removing it is destructive; the targets (`telephony · project <name>`,
  // `telephony routes · project <name>`) are shown as the server writes them.
  "project.telephony.update": "changed a project's telephony settings",
  "project.telephony.delete": "removed a project's own telephony settings",
  "project.telephony.routes.regenerate": "regenerated a project's inbound phone URLs",

  // Incidents. FR-041b, mock-phone-alerts-b §7a: a phone's acknowledgement and snooze end their
  // target in `· via=sms|voice`, shown as it comes; an in-app acknowledgement has no suffix.
  "incident.create": "opened an incident",
  "incident.status": "changed an incident's status",
  "incident.note": "posted an incident update",
  "incident.acknowledge": "acknowledged an incident",
  "incident.snooze": "snoozed an incident's escalation",
  "incident.postmortem": "saved an incident's postmortem",

  // Monitors.
  "monitor.create": "created a monitor",
  "monitor.update": "changed a monitor",
  "monitor.delete": "deleted a monitor",
  "monitor.retired": "retired a monitor",
  "monitor.reactivated": "reactivated a monitor",
  "monitor.converted_to_service": "converted a composite monitor into a service",
  "monitor.successor.set": "named a monitor's successor service",
  "monitor.successor.cleared": "cleared a monitor's successor service",

  // Notification channels (the phone channels' writes, FR-041a §9).
  "notification_channel.create": "added a notification channel",
  "notification_channel.update": "changed a notification channel",
  "notification_channel.delete": "deleted a notification channel",
  "notification_channel.verify": "verified a notification channel's number",

  // Services.
  "service.declaration_put": "changed a service's reliability definition",
  "service.dependencies.replaced": "changed a service's dependencies",
  "service.alerting": "changed a service's alerting",
  "service.burn_alerting": "changed a service's burn-rate alerting",
  "service.escalation_policy": "changed a service's escalation policy",
  "service.deleted": "deleted a service",
  "service.member_retired": "removed a deleted monitor from a service's definition",
  "service.bucket_recomputed": "recomputed a sealed period of a service's history",
  "service.maintenance_mutated": "restated a service's history for maintenance",
  "maintenance.window_archived": "archived a maintenance window",
  "file_provider.apply": "applied a file provider's configuration",

  // Release gate.
  "gate.policy.write": "changed a service's release gate policy",
  "gate.policy.delete": "removed a service's release gate policy",
  "gate.project_policy.create": "set a project's release gate policy",
  "gate.project_policy.update": "changed a project's release gate policy",
  "gate.project_policy.delete": "removed a project's release gate policy",
  "gate.override.create": "overrode a release gate",
  "gate.override.revoke": "revoked a release gate override",

  // Status pages (iter-0229 B) and their subscribers.
  "statuspage.create": "created a status page",
  "statuspage.update": "changed a status page",
  "statuspage.delete": "deleted a status page",
  "statuspage.component.create": "added a status page component",
  "statuspage.component.update": "changed a status page component",
  "statuspage.component.delete": "removed a status page component",
  "statuspage.component.converted": "changed the source of a status page component",
  "subscriber.remove": "removed a status page subscriber",

  // Instance level (no organization): a global admin's acts and a person's own account.
  "user.global_admin": "granted or revoked global admin",
  "user.delete": "deleted a user",
  "user.kind_human": "turned from a machine account into a person on sign-in",
  "user.phone.set": "set their phone number",
  "user.phone.verify": "verified their phone number",
  "user.phone.delete": "removed their phone number",
  // Phone alerts (FR-041a/b, mock-phone-alerts-b §7b); the regenerate target names the instance, never a key.
  "settings.telephony.update": "changed the telephony settings",
  "telephony.routes.regenerate": "regenerated the inbound phone URLs",
  // A global admin's operations (iter-0230 D): written since iter-0230, labelled since iter-0155.
  "outbox.replay": "replayed a dead outbox event",
  "outbox.replay_all": "replayed every dead outbox event",
  "agenttoken.create": "issued an agent token",
  "agenttoken.revoke": "revoked an agent token",
  // Labelled since iter-0155, but no server path writes them: the API has no way to reload or
  // disable a file provider (see the guard's log line). Kept so an older row would still read.
  "provider.reload": "reloaded a file provider",
  "provider.disable": "disabled a file provider",
};

/**
 * Actions drawn with the destructive dot: a removal, deletion or revocation. `AuditRows` matches by
 * prefix, so every entry is a whole action name that no other action extends.
 */
export const DESTRUCTIVE_AUDIT_ACTIONS: string[] = [
  "org.delete",
  "member.remove",
  "member.revoke_machine_grants",
  "token.delete",
  "secret.delete",
  "webhook.delete",
  "project.delete",
  "project.telephony.delete",
  "monitor.delete",
  "notification_channel.delete",
  "service.deleted",
  "gate.policy.delete",
  "gate.project_policy.delete",
  "gate.override.revoke",
  "statuspage.delete",
  "statuspage.component.delete",
  "subscriber.remove",
  "user.delete",
  "user.phone.delete",
  "provider.disable",
  "agenttoken.revoke",
];
