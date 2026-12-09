// Package api serves the cerbix REST API over stdlib net/http routing. Every
// handler runs behind the auth middleware (a principal is in the request
// context) and enforces authorization via package authz. Tenant isolation is
// applied on every read and write: a caller only sees and mutates orgs/projects
// they are authorized for.
package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/settings"
	"github.com/teamlead-com/cerbix/internal/sla"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// Store is the persistence surface the API needs.
type Store interface {
	ListOrganizations(ctx context.Context) ([]domain.Organization, error)
	ListOrganizationsForUser(ctx context.Context, userID string) ([]domain.Organization, error)
	CreateOrganization(ctx context.Context, slug, name string) (domain.Organization, error)
	GetOrganization(ctx context.Context, id string) (domain.Organization, error)
	DeleteOrganization(ctx context.Context, orgID string, actor store.AuditActor) error
	ListProjectsByOrg(ctx context.Context, orgID string) ([]domain.Project, error)
	CreateProject(ctx context.Context, orgID, slug, name string) (domain.Project, error)
	GetProject(ctx context.Context, id string) (domain.Project, error)
	SetProjectDefaultIncidentImpact(ctx context.Context, projectID string, impact domain.IncidentImpact, actor store.AuditActor) (domain.Project, error)
	DeleteProject(ctx context.Context, orgID, projectID string, actor store.AuditActor) error
	CreateMembership(ctx context.Context, m domain.Membership, actor store.AuditActor) (domain.Membership, error)
	ListOrgMembers(ctx context.Context, orgID string) ([]domain.Member, error)
	GetMembership(ctx context.Context, id string) (domain.Membership, error)
	UpdateMembershipRole(ctx context.Context, id string, role domain.Role, actor store.AuditActor) (domain.Membership, error)
	DeleteMembership(ctx context.Context, id string, actor store.AuditActor) (domain.Membership, error)
	ListProjectMembers(ctx context.Context, projectID string) ([]domain.Member, error)
	ListProjectInheritedMembers(ctx context.Context, projectID string) ([]domain.InheritedMember, error)
	CreateProjectMembership(ctx context.Context, projectID, userID string, role domain.Role, actor store.AuditActor) (domain.Membership, error)
	UpdateProjectMembershipRole(ctx context.Context, projectID, id string, role domain.Role, actor store.AuditActor) (domain.Membership, error)
	DeleteProjectMembership(ctx context.Context, projectID, id string, actor store.AuditActor) (domain.Membership, error)
	CountOrgAdmins(ctx context.Context, orgID string) (int, error)
	GetUser(ctx context.Context, id string) (domain.User, error)
	GetUserByEmail(ctx context.Context, email string) (domain.User, error)
	ListAllUsers(ctx context.Context, q string) ([]domain.AdminUser, error)
	SetGlobalAdminByPrincipal(ctx context.Context, id string, admin bool, actor store.AuditActor) error
	DeleteUser(ctx context.Context, id string, actor store.AuditActor) error
	CountGlobalAdmins(ctx context.Context) (int, error)
	ListMonitorsByProject(ctx context.Context, projectID string) ([]domain.Monitor, error)
	// ListMonitorsByProjectForWriter is the same list for a principal already authorized to
	// write: it decrypts the writer-only config (the synthetic scenario) and still never
	// returns a credential (FR-028).
	ListMonitorsByProjectForWriter(ctx context.Context, projectID string) ([]domain.Monitor, error)
	GetMonitorForWriter(ctx context.Context, id string) (domain.Monitor, error)
	ListRegions(ctx context.Context) ([]string, error)
	// FR-026 §10 (D-0233): the three monitor writers take the principal. There is no unaudited form.
	// The create writes the monitor, its dependency parents and its channel links in one
	// transaction (iter-0232 round 4, item 7).
	CreateMonitorWithLinksByPrincipal(ctx context.Context, m domain.Monitor, links store.MonitorLinks, actor store.AuditActor) (domain.Monitor, error)
	CreateMonitorSetByPrincipal(ctx context.Context, members []store.MonitorDraft, composite store.MonitorDraft, actor store.AuditActor) (domain.Monitor, []domain.Monitor, error)
	UpdateMonitorByPrincipal(ctx context.Context, m domain.Monitor, actor store.AuditActor, configSubmitted bool, dependsOn *[]string) (domain.Monitor, error)
	GetMonitor(ctx context.Context, id string) (domain.Monitor, error)
	GetMonitorByPushToken(ctx context.Context, token string) (domain.Monitor, time.Time, error)
	DeleteMonitorByPrincipal(ctx context.Context, id string, actor store.AuditActor) error
	MonitorProvenance(ctx context.Context, monitorID string) (store.FileManagement, bool, error)
	MonitorProvenanceBatch(ctx context.Context, monitorIDs []string) (map[string]store.FileManagement, error)
	FileProviderDiagnostics(ctx context.Context, orgID string) ([]store.FileProviderDiagnostic, error)
	ListRecentHeartbeats(ctx context.Context, monitorID string, limit int) ([]domain.Heartbeat, error)
	// FR-032 §13a. One page of a monitor's due windows plus the two facts that bound what the
	// answer means. The project predicate is in the query's own SQL and not only in the handler
	// above it, which is invariant 26a: a handler check alone is one refactor away from being
	// bypassed, and a query that is safe only because of its caller is not safe.
	ListExpectedRuns(ctx context.Context, q store.ExpectedRunQuery) (store.ExpectedRunPage, error)
	// ExpectedRunRetentionDays bounds the range §13a will answer. It is ASKED rather than
	// re-derived from `domain`'s default: the store is where `ledger.expected_run_retention_days`
	// lands, and a handler holding its own copy refused a thirty-day range on an instance
	// configured to keep ninety days of windows.
	ExpectedRunRetentionDays() int
	PasswordHashByID(ctx context.Context, id string) (string, error)
	ChangePassword(ctx context.Context, userID, passwordHash, keepSessionToken string) (int64, error)
	SetTOTPSecret(ctx context.Context, userID, secret string) error
	GetTOTP(ctx context.Context, userID string) (secret string, enabled bool, err error)
	EnableTOTP(ctx context.Context, userID, confirmedSecret string, recoveryHashes []string) error
	DisableTOTP(ctx context.Context, userID string) error
	// FR-041a §4.2: a person's own phone number. Reads return the mask; only
	// VerifiedUserPhoneNumber opens the ciphertext, and only for a verified number (P1).
	// FR-041c §6.1: a code-issuing write takes the code's quota charge (nil: none), reserved before the
	// code is stored and its Month set; a spent quota is a *domain.PhoneQuotaExceededError.
	SetUserPhone(ctx context.Context, userID, number string, actor store.AuditActor, charge ...*domain.PhoneQuotaCharge) (domain.UserPhone, string, error)
	VerifyUserPhone(ctx context.Context, userID, code string, actor store.AuditActor) (domain.UserPhone, error)
	DeleteUserPhone(ctx context.Context, userID string, actor store.AuditActor) error
	SetUserPhonePreferences(ctx context.Context, userID string, prefs domain.UserPhonePreferences) (domain.UserPhone, error)
	GetUserPhone(ctx context.Context, userID string) (*domain.UserPhone, error)
	VerifiedUserPhoneNumber(ctx context.Context, userID string) (string, error)
	// SendUserPhoneCode issues a new code for the user's STORED unverified number (§4.2, R6) and
	// returns the number to send it to; domain.ErrPhoneNoNumber, domain.ErrPhoneAlreadyVerified.
	SendUserPhoneCode(ctx context.Context, userID string, charge ...*domain.PhoneQuotaCharge) (number, code string, err error)
	// TelephonyVoiceLanguage is the instance's voice_language (§4.1), read without opening a secret.
	TelephonyVoiceLanguage(ctx context.Context) (string, error)
	// TelephonyCanCall is telephony on AND the provider can place calls (D3) — GET /api/v1/me's
	// telephony_can_call (FR-041a revision 9, §4.2) — read without opening a secret.
	TelephonyCanCall(ctx context.Context) (bool, error)

	// FR-041a §4.2, §4.3: the sms and voice channels. Every write runs its gates and its audit row in
	// one transaction; authorize is the handler's D28 decision about the row as locked.
	CreatePhoneChannel(ctx context.Context, ch domain.NotificationChannel, number string, actor store.AuditActor) (domain.NotificationChannel, error)
	UpdatePhoneChannel(ctx context.Context, id string, patch store.PhoneChannelPatch, actor store.AuditActor,
		authorize func(stored domain.NotificationChannel) error) (domain.NotificationChannel, error)
	DeletePhoneChannel(ctx context.Context, id string, actor store.AuditActor, authorize func(stored domain.NotificationChannel) error) error
	SendChannelVerificationCode(ctx context.Context, id, requester string, charge ...*domain.PhoneQuotaCharge) (number, code string, err error)
	VerifyChannelNumber(ctx context.Context, id, code string, actor store.AuditActor) (domain.NotificationChannel, error)
	ListPhoneRecipients(ctx context.Context, projectID string) ([]domain.PhoneRecipient, error)
	// PhoneChannelsOnlyRouteFor is §4.3's only_route_for of each phone channel among ids (D31's route
	// predicate, in SQL); the four other types have no entry.
	PhoneChannelsOnlyRouteFor(ctx context.Context, ids []string) (map[string]domain.OnlyRouteFor, error)
	TelephonyEnabled(ctx context.Context) (bool, error)
	EncryptionKeyConfigured() bool
	MonitorSLI(ctx context.Context, monitorID string, since time.Time) (store.SLICounts, error)
	ProjectSLI(ctx context.Context, projectID string, since time.Time) (store.SLICounts, error)
	MonitorDailyAvailability(ctx context.Context, monitorID string, since time.Time) ([]store.DailyAvailability, error)
	ProjectDailyAvailability(ctx context.Context, projectID string, since time.Time) ([]store.DailyAvailability, error)
	UpsertMonitorSLATarget(ctx context.Context, monitorID, window string, objective float64, burnAlert bool, rules []domain.BurnRule) (domain.SLATarget, error)
	GetMonitorSLATarget(ctx context.Context, monitorID, window string) (domain.SLATarget, error)
	SetProjectSLAReport(ctx context.Context, projectID string, enabled bool) (bool, error)
	ProjectSLAReportEnabled(ctx context.Context, projectID string) (bool, error)
	GetOIDCSettings(ctx context.Context) (domain.OIDCSettings, error)
	UpsertOIDCSettings(ctx context.Context, s domain.OIDCSettings) error
	CreateMaintenanceWindowChecked(ctx context.Context, mw domain.MaintenanceWindow, previewID string, rawRetention time.Duration, actor store.AuditActor) (domain.MaintenanceWindow, error)
	PreviewMutationOf(ctx context.Context, projectID, monitorID, targetID string, mutation store.MaintenanceMutation, from, to time.Time, rawRetention time.Duration, createdBy string) (store.MaintenancePreview, error)
	ArchiveMaintenanceWindow(ctx context.Context, projectID, id string, actor store.AuditActor) error
	AnnulMaintenanceWindow(ctx context.Context, projectID, id, previewID string, rawRetention time.Duration, actor store.AuditActor) error
	ListMaintenanceWindowsByProject(ctx context.Context, projectID string) ([]domain.MaintenanceWindow, error)
	GetMaintenanceWindow(ctx context.Context, id string) (domain.MaintenanceWindow, error)
	// FR-026 D3: two doors, and the API may only ever call the PRINCIPAL one. A forgotten actor is
	// then a compile error rather than an unaudited write — which is the whole reason this is a
	// split and not an extra argument. `TestTheAPINeverCallsASystemDoor` pins it over the syntax
	// tree, and there is NO exemption: the Alertmanager receiver posts with a project-write token,
	// which is a principal, so it comes through this door like every other handler.
	//
	// The system doors are NOT declared here (D4). They had no caller in this package and never
	// could have one — guard 1 refuses the call — so declaring them put an unaudited door in the
	// API's own contract and made every fake implement it. What stood above this line described the
	// exemption that used to excuse the receiver by name; the exemption was removed when it turned
	// out to be hiding a real defect, and the sentence outlived it by a release.
	CreateIncidentByPrincipal(ctx context.Context, inc domain.Incident, basis domain.ImpactBasisSource, openingBody, author string, actor store.AuditActor) (domain.Incident, error)
	GetIncident(ctx context.Context, id string) (domain.Incident, error)
	AcknowledgeIncidentByPrincipal(ctx context.Context, id, by string, actor store.AuditActor) (domain.Incident, error)
	CreateEscalationPolicy(ctx context.Context, p domain.EscalationPolicy) (domain.EscalationPolicy, error)
	GetEscalationPolicy(ctx context.Context, id string) (domain.EscalationPolicy, error)
	ListEscalationPolicies(ctx context.Context, projectID string) ([]domain.EscalationPolicy, error)
	UpdateEscalationPolicy(ctx context.Context, p domain.EscalationPolicy) (domain.EscalationPolicy, error)
	DeleteEscalationPolicy(ctx context.Context, id string) error
	ClaimPullJobs(ctx context.Context, region string, max, leaseSeconds int, workflowKinds []string) ([]store.PullJob, error)
	ClaimPullJobsV2(ctx context.Context, region string, max, leaseSeconds int, workflowKinds []string) ([]store.PullJob, error)
	ClaimPullJobsV3(ctx context.Context, region string, max, leaseSeconds int, workflowKinds []string) ([]store.PullJob, error)
	ClaimPullJobsV4(ctx context.Context, region string, max, leaseSeconds int, workflowKinds []string) ([]store.PullJob, error)
	AckPullJobs(ctx context.Context, tokens []string) error
	ClaimPullTest(ctx context.Context, region string) (id string, payload []byte, protocolVersion int, ok bool, err error)
	ClaimPullTestV2(ctx context.Context, region string) (id string, payload []byte, protocolVersion int, ok bool, err error)
	ClaimPullTestV3(ctx context.Context, region string) (id string, payload []byte, protocolVersion int, ok bool, err error)
	SavePullTestResult(ctx context.Context, id, region string, result []byte) error
	RecordAgentHeartbeat(ctx context.Context, region, agentID string) error
	RecordAgentCapabilities(ctx context.Context, region, agentID string, credentialEnvelope int, credentialReady bool, workflowKinds []string, ledger int) error
	RecordHistoricalResults(ctx context.Context, hbs []domain.Heartbeat) (inserted, skipped int, err error)
	MonitorRegions(ctx context.Context, ids []string) (map[string]string, error)
	CreateAgentToken(ctx context.Context, name, region, hash string, actor store.AuditActor) (domain.AgentToken, error)
	ResolveAgentTokenRegion(ctx context.Context, hash string) (region string, ok bool, err error)
	ListAgentTokens(ctx context.Context) ([]domain.AgentToken, error)
	RevokeAgentToken(ctx context.Context, id string, actor store.AuditActor) (bool, error)
	CreateOnCallSchedule(ctx context.Context, sc domain.OnCallSchedule) (domain.OnCallSchedule, error)
	GetOnCallSchedule(ctx context.Context, id string) (domain.OnCallSchedule, error)
	ListOnCallSchedules(ctx context.Context, projectID string) ([]domain.OnCallSchedule, error)
	UpdateOnCallSchedule(ctx context.Context, sc domain.OnCallSchedule) (domain.OnCallSchedule, error)
	DeleteOnCallSchedule(ctx context.Context, id string) error
	AddOnCallOverride(ctx context.Context, o domain.OnCallOverride) (domain.OnCallOverride, error)
	ListOnCallOverrides(ctx context.Context, scheduleID string) ([]domain.OnCallOverride, error)
	GetOnCallOverride(ctx context.Context, id string) (domain.OnCallOverride, error)
	DeleteOnCallOverride(ctx context.Context, id string) error
	FindOpenIncidentByExternalKey(ctx context.Context, projectID, key, legacyKey string) (domain.Incident, error)
	ListIncidentsByProject(ctx context.Context, projectID string) ([]domain.Incident, error)
	// FR-041a D21, §4.5: the short reference of an incident, the resolver behind /i/:ref, and the two
	// operator reads of phone deliveries.
	IncidentRef(ctx context.Context, id string) (string, error)
	IncidentRefs(ctx context.Context, ids []string) (map[string]string, error)
	IncidentByRef(ctx context.Context, ref string) (domain.Incident, error)
	ListIncidentPhoneDeliveries(ctx context.Context, incidentID string) ([]domain.PhoneDeliveryView, error)
	ListChannelPhoneDeliveries(ctx context.Context, channelID string, limit int) ([]domain.PhoneDeliveryView, error)
	// FR-041b §5.5: an incident's acknowledgements and snoozes made from a phone, and its snooze.
	ListIncidentPhoneActions(ctx context.Context, incidentID string) ([]domain.PhoneActionView, error)
	IncidentSnooze(ctx context.Context, incidentID string) (*domain.IncidentSnoozeView, error)
	// FR-041b §5.1: the inbound URLs of the stored telephony group, and a new route key for them
	// (store.ErrTelephonyNotConfigured while the group was never saved).
	TelephonyInbound(ctx context.Context) (domain.TelephonyInbound, error)
	RegenerateTelephonyRoutes(ctx context.Context, actor store.AuditActor) (domain.TelephonyInbound, error)
	// FR-041c §6.5: a project's own telephony block. The effective configuration (store.ErrNotFound for
	// no project), the block with its secrets opened (ok false without one), its `inbound` object
	// (store.ErrNotFound without a block), its writes — each audited in its own transaction, the 409 of
	// §4.1 as *domain.ServicesWithoutRouteError — and a new route key for it
	// (store.ErrTelephonyNotConfigured when it has none).
	ProjectTelephonyEffective(ctx context.Context, projectID string) (domain.EffectiveTelephony, error)
	// FR-041c §6.1: the monthly quotas — a charge of a message that is not an alert (a test SMS, a
	// reply), its give-back, and the two usage reads.
	ReservePhoneQuota(ctx context.Context, charge *domain.PhoneQuotaCharge) error
	ReleasePhoneQuota(ctx context.Context, charge domain.PhoneQuotaCharge) error
	InstancePhoneQuotaUsage(ctx context.Context) (domain.PhoneQuotaUsage, []domain.PhoneQuotaProjectUsage, error)
	ProjectPhoneQuotaUsage(ctx context.Context, projectID string) (domain.PhoneQuotaUsage, error)
	GetProjectTelephony(ctx context.Context, projectID string) (domain.ProjectTelephony, bool, error)
	ProjectTelephonyInbound(ctx context.Context, projectID string) (domain.TelephonyInbound, error)
	SaveProjectTelephony(ctx context.Context, projectID string, pt domain.ProjectTelephony, opts domain.TelephonySaveOptions, actor store.AuditActor) error
	DeleteProjectTelephony(ctx context.Context, projectID string, opts domain.TelephonySaveOptions, actor store.AuditActor) error
	RegenerateProjectTelephonyRoutes(ctx context.Context, projectID string, actor store.AuditActor) (domain.TelephonyInbound, error)
	// FR-041b §5.1–§5.4: what the TelephonyRouter reads and writes once a request is verified — the
	// route a key selects (store.ErrNotFound for any other key), the person a number is now (P11), the
	// ACK codes open for them, what a reply or a keypress acts on, the two phone doors (the caller
	// checks the permission, the delivery's ownership and P11), the provider's status callback — and
	// the memberships the replying person's principal is built from.
	TelephonyRouteByKey(ctx context.Context, key string) (domain.TelephonyRoute, error)
	VerifiedPhoneSender(ctx context.Context, number string) (domain.PhoneSender, bool, error)
	OpenPhoneAckCodes(ctx context.Context, sender domain.PhoneSender) ([]domain.PhoneOpenCode, error)
	PhoneActionTarget(ctx context.Context, deliveryID string) (domain.PhoneActionTarget, error)
	AcknowledgeIncidentByPrincipalViaPhone(ctx context.Context, incidentID, userID string, actor store.AuditActor,
		ref store.PhoneActionRef) (store.IncidentAckResult, error)
	SnoozeIncidentByPrincipal(ctx context.Context, incidentID string, minutes int, actor store.AuditActor,
		ref store.PhoneActionRef) (store.IncidentSnoozeResult, error)
	// RecordPhoneCallback records a callback that arrived on route — only on a row route covers
	// (domain.TelephonyRoute.Covers, FR-041c).
	RecordPhoneCallback(ctx context.Context, deliveryID string, route domain.TelephonyRoute, cb domain.PhoneCallback) (domain.PhoneCallbackResult, error)
	ListMembershipsForUser(ctx context.Context, userID string) ([]domain.Membership, error)
	AddIncidentUpdateByPrincipal(ctx context.Context, upd domain.IncidentUpdate, actor store.AuditActor) (domain.IncidentUpdate, error)
	ListIncidentUpdates(ctx context.Context, incidentID string) ([]domain.IncidentUpdate, error)
	UpsertPostmortemByPrincipal(ctx context.Context, incidentID, body, author string, actor store.AuditActor) (domain.Postmortem, error)
	GetPostmortem(ctx context.Context, incidentID string) (domain.Postmortem, error)
	CreateStatusPage(ctx context.Context, sp domain.StatusPage, actor store.AuditActor) (domain.StatusPage, error)
	UpdateStatusPage(ctx context.Context, sp domain.StatusPage, actor store.AuditActor) (domain.StatusPage, error)
	DeleteStatusPage(ctx context.Context, id string, actor store.AuditActor) error
	GetStatusPage(ctx context.Context, id string) (domain.StatusPage, error)
	GetStatusPageBySlug(ctx context.Context, slug string) (domain.StatusPage, error)
	ListStatusPagesByOrg(ctx context.Context, orgID string) ([]domain.StatusPage, error)
	CreateComponent(ctx context.Context, c domain.Component, actor store.AuditActor) (domain.Component, error)
	ListComponentsByPage(ctx context.Context, pageID string) ([]domain.Component, error)
	// StatusPageProjectIDs is the ONE owner of "which projects does this page report" (D-0180).
	// The render, the feed and the subscriber fan-out all derive from it, in both directions.
	StatusPageProjectIDs(ctx context.Context, pageID string) ([]string, error)
	GetComponent(ctx context.Context, id string) (domain.Component, error)
	DeleteComponent(ctx context.Context, id string, actor store.AuditActor) error
	// FR-021 §15.0/§15.5 — the status-page service projection and the composite lifecycle.
	UpdateComponent(ctx context.Context, orgID string, c domain.Component, actor store.AuditActor) (domain.Component, error)
	// ONE page-scoped snapshot over (project, service) pairs, plus three set-wise monitor reads:
	// an org-level page spans projects, so a per-project batch was never one snapshot ([314] P1-3).
	ServicePageProjections(ctx context.Context, refs []store.ServiceRef, withHistory bool) (map[string]store.ServicePageProjection, error)
	MonitorPageProjections(ctx context.Context, monitorIDs []string, since time.Time, withHistory bool) (map[string]store.MonitorPageProjection, error)
	PreviewComponentConversion(ctx context.Context, orgID, componentID string, target store.ComponentConversionTarget) (store.ComponentConversionPlan, error)
	ConfirmComponentConversion(ctx context.Context, orgID, componentID string, target store.ComponentConversionTarget, revision, pageGeneration int64, actor store.GraphActor) (domain.Component, error)
	SetMonitorSuccessor(ctx context.Context, projectID, monitorID, serviceID string, actor store.GraphActor) (domain.Monitor, error)
	RetireMonitor(ctx context.Context, projectID, monitorID string, actor store.GraphActor) (domain.Monitor, error)
	ReactivateMonitor(ctx context.Context, projectID, monitorID string, actor store.GraphActor) (domain.Monitor, error)
	ConvertCompositeToService(ctx context.Context, projectID, monitorID string, sli []string, actor store.GraphActor) (store.CompositeConversion, error)
	ListMonitorsSupersededBy(ctx context.Context, projectID, serviceID string) ([]domain.Monitor, error)
	ListOpenIncidentsByProject(ctx context.Context, projectID string) ([]domain.Incident, error)
	// The page's incident/maintenance context, batched across ALL its projects: an org page spans
	// projects, and a per-project loop made the unauthenticated render O(projects) ([318] P1-1).
	DatabaseNow(ctx context.Context) (time.Time, error)
	IncidentsForPage(ctx context.Context, projectIDs []string, since, until time.Time, recentLimit int) (store.PageIncidents, error)
	IncidentHistory(ctx context.Context, projectIDs []string, since, until, monthStart, monthEnd time.Time, after *store.HistoryCursor, limit int) (store.IncidentHistoryPage, error)
	MaintenanceForPage(ctx context.Context, projectIDs []string, now time.Time) ([]domain.MaintenanceWindow, error)
	IncidentTimelines(ctx context.Context, incidentIDs []string) (map[string][]domain.IncidentUpdate, error)
	PostmortemsForIncidents(ctx context.Context, incidentIDs []string) (map[string]domain.Postmortem, error)
	CreateApiToken(ctx context.Context, t domain.ApiToken, hash string, actor store.AuditActor) (domain.ApiToken, error)
	ListApiTokensByOrg(ctx context.Context, orgID string) ([]domain.ApiToken, error)
	GetApiToken(ctx context.Context, id string) (domain.ApiToken, error)
	DeleteApiToken(ctx context.Context, id string, actor store.AuditActor) error
	CreateWebhook(ctx context.Context, h domain.Webhook, actor store.AuditActor) (domain.Webhook, error)
	GetWebhook(ctx context.Context, id string) (domain.Webhook, error)
	SetWebhookEnabled(ctx context.Context, id string, enabled bool, actor store.AuditActor) error
	ListWebhooksByOrg(ctx context.Context, orgID string) ([]domain.Webhook, error)
	DeleteWebhook(ctx context.Context, id string, actor store.AuditActor) error
	CreateNotificationChannel(ctx context.Context, ch domain.NotificationChannel) (domain.NotificationChannel, error)
	GetNotificationChannel(ctx context.Context, id string) (domain.NotificationChannel, error)
	UpdateNotificationChannel(ctx context.Context, ch domain.NotificationChannel) (domain.NotificationChannel, error)
	SetNotificationChannelEnabled(ctx context.Context, id string, enabled bool) error
	ListChannelsByProject(ctx context.Context, projectID string) ([]domain.NotificationChannel, error)
	DeleteNotificationChannel(ctx context.Context, id string) error
	LinkMonitorChannel(ctx context.Context, monitorID, channelID string) error
	UnlinkMonitorChannel(ctx context.Context, monitorID, channelID string) error
	ListMonitorChannels(ctx context.Context, monitorID string) ([]domain.NotificationChannel, error)
	ListDeadOutbox(ctx context.Context, limit int) ([]domain.OutboxEventView, error)
	ReplayDeadOutbox(ctx context.Context, id string, actor store.AuditActor) (int, error)
	ReplayAllDeadOutbox(ctx context.Context, actor store.AuditActor) (int, error)
	Search(ctx context.Context, q string, limit int, scope store.SearchScope) ([]domain.SearchHit, error)
	CreateSubscriber(ctx context.Context, sub domain.Subscriber) (domain.Subscriber, error)
	ListSubscribersByPage(ctx context.Context, pageID string) ([]domain.Subscriber, error)
	DeleteSubscriber(ctx context.Context, pageID, id string, actor store.AuditActor) error
	ConfirmSubscriber(ctx context.Context, token string) (domain.Subscriber, error)
	DeleteSubscriberByToken(ctx context.Context, token string) error
	EnqueueOutbox(ctx context.Context, topic string, payload []byte) error
	// Project-scoped SLO objective (iter-0155). REPORTING ONLY — the schema refuses burn alerting
	// on this scope, so neither method takes a burn argument.
	GetProjectSLATarget(ctx context.Context, projectID, window string) (domain.SLATarget, error)
	UpsertProjectSLATarget(ctx context.Context, projectID, window string, objective float64, actor store.AuditActor) (domain.SLATarget, error)
	DeleteProjectSLATarget(ctx context.Context, projectID, window string, actor store.AuditActor) error
	ListAuditByOrg(ctx context.Context, orgID string, limit int) ([]domain.AuditEntry, error)
	// ListGlobalAudit reads the INSTANCE-level entries (org_id IS NULL) — a global admin's own
	// history, which no org listing may widen into.
	ListGlobalAudit(ctx context.Context, limit int) ([]domain.AuditEntry, error)
	CreateProjectSecret(ctx context.Context, actor store.SecretActor, projectID, name, value string) (store.ProjectSecret, error)
	UpdateProjectSecret(ctx context.Context, actor store.SecretActor, projectID, name string, newName, newValue *string) (renamed, rotated bool, repointed int, err error)
	DeleteProjectSecret(ctx context.Context, actor store.SecretActor, projectID, name string) error
	// Service reliability (FR-021 phase 1).
	ListServiceSummaries(ctx context.Context, projectID string) ([]store.ServiceSummary, error)
	CreateService(ctx context.Context, svc domain.Service) (domain.Service, error)
	ServiceDetail(ctx context.Context, projectID, serviceID string) (store.ServiceDetail, error)
	PutServiceDeclaration(ctx context.Context, projectID, serviceID string, decl domain.ServiceDeclaration, expectedRevision int64, opts store.DeclarationOptions, actor store.AuditActor) (domain.DefinitionRevision, domain.EvaluationEpoch, error)
	DeleteService(ctx context.Context, projectID, serviceID string, actor store.AuditActor) error
	// Service reliability reporting (FR-021 phase 2, iter-0141).
	ServiceReliabilityReport(ctx context.Context, projectID, serviceID string, window sla.Window) (domain.ServiceWindowReport, error)
	ServiceHealthNow(ctx context.Context, projectID, serviceID string) (domain.ServiceHealthNow, error)
	ServiceReliabilitySeries(ctx context.Context, projectID, serviceID string, from, to time.Time, step time.Duration) ([]domain.ReliabilitySeriesPoint, error)
	UpsertServiceSLATarget(ctx context.Context, projectID, serviceID, window string, objective float64) error
	// ListServiceSLATargets is the SLO target inventory the detail payload carries (FR-024
	// AC-0163-8): the gate policy editor offers only the windows this service has a target for.
	// Canonical window order; empty (never nil) for a service with none.
	ListServiceSLATargets(ctx context.Context, projectID, serviceID string) ([]domain.ServiceSLATarget, error)
	// Alerting ownership (FR-021 phase 5, §16.6a). Both are transactional, audit inside the
	// transaction and enqueue the §16.4a lifecycle closes their edit orphans. The READ half is
	// asserted separately (see serviceAlertPolicyReader) because the store does not offer it yet.
	// The paging declaration (FR-021 §16.6a): the read is what a PATCH merges onto, and a merge
	// whose base was invented is how "leave ownership alone" becomes a silent disowning.
	ServiceAlertPolicy(ctx context.Context, projectID, serviceID string) (domain.ServiceAlertPolicy, error)
	// The COVERAGE that declaration is currently producing, per signal (§16.1/§16.6b). Read from
	// the delegation lookup's own predicates, so a badge cannot disagree with the delivery gate.
	ServiceAlertingState(ctx context.Context, projectID, serviceID string) (store.ServiceAlertingState, error)
	// The same question from the MONITOR's side: which of its own alerts a service is delivering
	// instead, and who. Read through the delivery gate's own lookup, never re-derived.
	MonitorDelegation(ctx context.Context, monitorID, projectID string) (store.MonitorDelegation, error)
	UpdateServiceAlertPolicy(ctx context.Context, projectID, serviceID string, patch store.ServiceAlertPolicyPatch, actor store.AuditActor) (domain.ServiceAlertPolicy, error)
	SetServiceBurnAlerting(ctx context.Context, projectID, serviceID, window string, enabled bool, rules []domain.BurnRule, actor store.AlertActor) error
	// Service impact graph + correlation reads (FR-021 phase 3, iter-0147).
	GetServiceDependencies(ctx context.Context, projectID, serviceID string) (store.ServiceGraphView, error)
	ReplaceServiceDependencies(ctx context.Context, projectID, serviceID string, parents []string, expectedGeneration int64, actor store.GraphActor) (store.ServiceGraphView, error)
	CreateServiceWithDependencies(ctx context.Context, svc domain.Service, parents []string, actor store.GraphActor) (domain.Service, error)
	ServiceNeighbourHealth(ctx context.Context, projectID string, serviceIDs []string) (map[string]domain.ServiceHealthNow, error)
	ListIncidentImpacts(ctx context.Context, projectID, incidentID string) ([]domain.ServiceImpactLink, error)
	// IncidentImpactBasis is the basis of an incident's impact (FR-042 D15): its own read, project-scoped.
	IncidentImpactBasis(ctx context.Context, projectID, incidentID string) (*domain.ImpactBasis, error)
	SetServiceEscalationPolicy(ctx context.Context, projectID, serviceID, policyID string, actor store.AlertActor) (string, error)
	IncidentMemberSnapshot(ctx context.Context, incidentID string) ([]domain.IncidentMember, bool, error)

	ListProjectSecrets(ctx context.Context, projectID string) ([]store.ProjectSecret, error)

	// The reliability gate (FR-024). Every mutation takes the actor so its audit row is written
	// INSIDE the mutation transaction (D9, D-0188); decisions are a ledger, not audit rows (D10).
	// Sentinels the handlers map: store.ErrNotFound (foreign/unknown service, D15),
	// ErrGatePolicyNotConfigured, ErrGateRevisionConflict, ErrGateOverrideActive,
	// ErrGateOverrideNotActive, ErrGateOverrideNone, ErrGateSnapshotConflict,
	// ErrGateLedgerUnwritable, ErrGateBudgetExceeded, ErrGateCursorInvalid, and the two
	// field-naming validation errors (*domain.GatePolicyError, *store.GateValidationError).
	GetGatePolicy(ctx context.Context, projectID, serviceID string) (domain.GatePolicy, error)
	PutGatePolicy(ctx context.Context, projectID, serviceID string, expected *int64, doc domain.GatePolicyDocument, actor store.GateActor) (revision int64, changed bool, err error)
	DeleteGatePolicy(ctx context.Context, projectID, serviceID string, expected int64, actor store.GateActor) error
	CreateGateOverride(ctx context.Context, projectID, serviceID string, policyRevision int64, reason string, expiresAt time.Time, actor store.GateActor) (string, error)
	RevokeGateOverride(ctx context.Context, projectID, serviceID, overrideID string, actor store.GateActor) error
	ActiveGateOverride(ctx context.Context, projectID, serviceID string) (store.GateOverrideRecord, error)
	GetGateOverride(ctx context.Context, projectID, serviceID, overrideID string) (store.GateOverrideRecord, error)
	ListGateOverrides(ctx context.Context, projectID, serviceID string) ([]store.GateOverrideRecord, error)
	DecideGate(ctx context.Context, projectID, serviceID string, budget time.Duration) (domain.GateDecision, error)
	GetGateDecision(ctx context.Context, projectID, decisionID string) (domain.GateDecision, error)
	ListGateDecisions(ctx context.Context, projectID string, from, to time.Time, serviceID *string, states []domain.GateState, cursor *store.GateCursor, limit int) ([]domain.GateDecisionSummary, *store.GateCursor, error)

	// Change intelligence (FR-025). The record is the ONE writer of `service_changes` (D2–D5,
	// D11); the three reads answer from one report snapshot each. Sentinels the handlers map:
	// store.ErrNotFound (foreign/unknown service or incident, unknown identity) and
	// *domain.ChangeError carrying one of the closed codes (400/404/409 by code).
	RecordChangePhase(ctx context.Context, in store.RecordChangeInput) (domain.ChangePhaseRow, bool, error)
	ListChangeGroups(ctx context.Context, projectID, serviceID string, from, to time.Time, kinds []domain.ChangeKind, source *string, cursor *store.ChangeCursor, limit int) ([]domain.ChangeGroup, *store.ChangeCursor, error)
	ServiceReliabilityCompare(ctx context.Context, projectID, serviceID, source, externalID string, horizon time.Duration) (domain.ChangeComparison, error)
	ListIncidentChanges(ctx context.Context, projectID, incidentID string) ([]domain.IncidentChangeLink, error)
}

// Mailer sends status-page subscription emails. Optional; nil means email is not
// configured, and subscription endpoints report as much.
type Mailer interface {
	Send(to, subject, body string) error
	BaseURL() string
}

// Metrics is the optional observability surface the API records into. It is
// nil-safe: handlers guard on it, so tests and embed-only modes can omit it.
type Metrics interface {
	RecordIncidentOpened()
	// RecordStatusPageUnreadableComponent counts a status-page component whose ACTIVE service could
	// not be read (§15.0, invariant 71a). It is a FAILED read, not absent measurement, and a log
	// alone leaves it invisible to anything watching trends.
	RecordStatusPageUnreadableComponent()
}

// GateMetrics is the reliability gate's metric surface (func-reliability-gate §5a, D9):
// decisions by state/action/overridden, refusals by the four bounds, admitted evaluations that
// failed by kind, and the decision duration histogram. Satisfied by *metrics.Registry; nil-safe
// in the handlers so tests and embed-only modes can omit it. The recorders return an error for
// a label outside their closed set — the handlers only ever pass the closed vocabulary, so the
// error is a programming fault and is logged, never surfaced to the caller.
type GateMetrics interface {
	RecordGateDecision(state, action string, overridden bool) error
	RecordGateEvaluateRejected(reason string) error
	RecordGateEvaluateError(kind string) error
	ObserveGateDecisionDuration(d time.Duration)
}

// ChangeMetrics is change intelligence's metric surface (func-change-intelligence.md D15):
// accepted records by kind/phase/outcome, refusals by closed code, comparisons by outcome.
// Satisfied by *metrics.Registry; nil-safe in the handlers. The recorders return an error for a
// label outside their closed set — the handlers only ever pass the closed vocabulary, so the
// error is a programming fault and is logged, never surfaced to the caller.
type ChangeMetrics interface {
	RecordChangeRecorded(kind, phase string, replayed bool) error
	RecordChangeRecordRejected(reason string) error
	RecordChangeCompare(outcome string) error
}

// ResultSink publishes a heartbeat into the ingestion pipeline. Used by the AGENT results
// endpoint so a remote-prober result flows through the scheduled ingest path (status
// update, notifications, incidents). Optional and nil-safe. (Push no longer uses this —
// see PushRecorder.)
type ResultSink interface {
	PublishResult(ctx context.Context, hb domain.Heartbeat) error
}

// PushRecorder applies a push (dead-man's-switch) heartbeat via its dedicated trusted
// entrypoint — NOT the shared ResultSink/dispatcher. receivedAt is the ingress DB clock
// from the token lookup; observedAt is the optional raw client timestamp (zero = absent).
// Record returns an error only when the result could not be written (the push answers 503).
// Satisfied by *ingest.PushRecorder. Optional and nil-safe.
type PushRecorder interface {
	Record(ctx context.Context, monitorID string, up bool, msg string, receivedAt, observedAt time.Time) error
}

// Handler holds API dependencies.
type Handler struct {
	store  Store
	logger *slog.Logger
	// wellFormedID says which text names an entity: what PostgreSQL's uuid takes, unless the store
	// says otherwise (idSyntax). The one rule for an id (requestvalues.go) asks it.
	wellFormedID func(string) bool
	renderCache  *statusPageCache
	// historySlots bounds the uncached public incident-history renders in flight (iter-0203
	// review R1-6): a cursor is any valid position, so cache keys are free to mint and the cache
	// bounds memory, not work. One slot per render, independent of the key.
	historySlots      chan struct{}
	minPasswordLen    int
	metrics           Metrics
	results           ResultSink
	pushRecorder      PushRecorder
	mailer            Mailer
	eventSrc          EventSource
	oidc              OIDCController
	settings          *settings.Service
	phones            TelephonyProviders // the current provider for code sends and the test SMS; nil = not wired
	liveRegions       LiveRegionSource
	tester            RegionTester
	agentToken        string                   // optional catch-all agent token (authorizes any region)
	agentRegionTokens map[string]string        // per-region agent tokens (region → token)
	agentDBTokens     bool                     // also resolve agent tokens from the database
	pullWaiter        PullWaiter               // long-poll wake source (LISTEN/NOTIFY); nil = no long-poll
	fpStatus          FileProviderStatusSource // process-local file-provider runtime status; nil = none
	secretsEnabled    bool                     // project secret inventory feature switch (cfg.Secrets.Enabled)
	// heartbeatRetentionDays bounds how far back a retroactive maintenance mutation can be
	// repaired. It is a settings question, so the store does not answer it: the store takes
	// the resolved floor as an argument and refuses anything older.
	heartbeatRetentionDays int
	// gate is the §5a limiter and the decision budget (FR-024); nil until WithGate wires the
	// validated config, and the gate routes answer 501 until then rather than run unbounded.
	gate        *gateLimiter
	gateMetrics GateMetrics
	// change is the §5a limiter of change intelligence and the occurred_at clock bounds
	// (FR-025); nil until WithChange wires the validated config, and the change routes answer
	// 501 until then rather than run unbounded.
	change        *changeLimiter
	changeMetrics ChangeMetrics
	// The telephony router's in-memory limits (FR-041b R17) and its client-address resolver for the
	// failed-verification limit (the direct peer when nil).
	inboundLimits *inboundLimiter
	inboundAddr   func(*http.Request) string
}

// PullWaiter blocks until a pull job is enqueued for a region (or the max hold / request
// context elapses), letting GET /agent/jobs long-poll. Implemented by *store.PullNotifier.
type PullWaiter interface {
	Wait(ctx context.Context, region string, max time.Duration)
}

// OIDCController lets the settings API rebuild the live OIDC provider after a
// config change (implemented by *auth.Authenticator).
type OIDCController interface {
	SyncOIDC(ctx context.Context) error
	OIDCActive() bool
}

// LiveRegionSource reports which worker-pool regions currently have a live worker
// (a consumer on checks.jobs.<region>). Implemented by *mqadmin.Client.
type LiveRegionSource interface {
	LiveJobRegions(ctx context.Context) (map[string]bool, error)
}

// RegionTester runs a one-off probe (the create-form "Test connection") in the
// monitor's region and returns the result. The inproc build runs it locally; the
// AMQP build (implemented by *dispatch.AMQP) dispatches it to a worker in that region
// so a geo target is tested from its own region, not from core. It errors when no
// worker in the region answers.
type RegionTester interface {
	RunTest(ctx context.Context, m domain.Monitor) (domain.Heartbeat, error)
}

// New builds an API handler. minPasswordLen bounds local password changes
// until the settings service is wired — from then on the live auth policy
// (DB → config → default) is authoritative, so a UI change applies instantly.
func New(store Store, logger *slog.Logger, minPasswordLen int) *Handler {
	if minPasswordLen < 1 {
		minPasswordLen = 8
	}
	h := &Handler{store: store, logger: logger, minPasswordLen: minPasswordLen,
		renderCache: newStatusPageCache(), historySlots: make(chan struct{}, historyRenderSlots),
		inboundLimits: newInboundLimiter(time.Now), wellFormedID: uuidIDText}
	if syntax, ok := store.(idSyntax); ok {
		h.wellFormedID = syntax.WellFormedID
	}
	return h
}

// effectiveMinPasswordLen resolves the live policy value, falling back to the
// construction-time config value when no settings service is attached.
func (h *Handler) effectiveMinPasswordLen() int {
	if h.settings != nil {
		if n := h.settings.AuthPolicy().MinPasswordLen; n > 0 {
			return n
		}
	}
	return h.minPasswordLen
}

// WithMetrics attaches an observability recorder and returns the handler for
// chaining. Optional: without it, metric hooks are no-ops.
func (h *Handler) WithMetrics(m Metrics) *Handler {
	h.metrics = m
	return h
}

// WithResultSink attaches the pipeline result publisher used by the agent results
// endpoint. Optional and nil-safe.
func (h *Handler) WithResultSink(s ResultSink) *Handler {
	h.results = s
	return h
}

// WithPushRecorder attaches the dedicated push-result recorder used by the push endpoint.
// Optional and nil-safe (the endpoint reports 501 when unset).
func (h *Handler) WithPushRecorder(p PushRecorder) *Handler {
	h.pushRecorder = p
	return h
}

// WithMailer attaches the subscription email sender. Optional and nil-safe: the
// subscribe endpoint reports 503 when no mailer is configured.
func (h *Handler) WithMailer(m Mailer) *Handler {
	h.mailer = m
	return h
}

// WithEvents attaches the realtime event source for the SSE stream. Optional and
// nil-safe: the events endpoint reports 501 when unset.
func (h *Handler) WithEvents(s EventSource) *Handler {
	h.eventSrc = s
	return h
}

// WithOIDC wires the live OIDC controller so saving settings can rebuild the
// provider. Without it, the OIDC settings endpoints report not-configurable.
func (h *Handler) WithOIDC(o OIDCController) *Handler {
	h.oidc = o
	return h
}

// WithSettings wires the instance-settings service (branding, auth policy,
// alerting, monitor defaults). Without it, those endpoints report not-configurable.
func (h *Handler) WithSettings(s *settings.Service) *Handler {
	h.settings = s
	return h
}

// TelephonyProviders yields the telephony provider the settings stored NOW describe
// (*telephony.Service in production; FR-041a review P2-8 — not the settings snapshot, which can be up
// to a refresh old on a replica that did not save): telephony.ErrTelephonyDisabled while telephony is
// off, telephony.ErrSecretsUnreadable when the provider's secret cannot be opened.
type TelephonyProviders interface {
	CurrentProvider(ctx context.Context) (telephony.Provider, error)
	// CurrentProjectProvider is a project's provider, as stored now (FR-041c §6.5): its own block's
	// when it has one, else the instance's, under the instance's switch. The configuration is returned
	// with every answer that read it, refusals included.
	CurrentProjectProvider(ctx context.Context, projectID string) (telephony.Provider, domain.EffectiveTelephony, error)
}

// WithTelephony wires the provider source the verification codes and the settings' test SMS are
// sent through. Without it those routes answer 501 and store nothing.
func (h *Handler) WithTelephony(p TelephonyProviders) *Handler {
	h.phones = p
	return h
}

// WithLiveRegions wires the RabbitMQ management lookup so the region picker can flag
// which pools have a live worker. Without it, regions report live=false.
func (h *Handler) WithLiveRegions(s LiveRegionSource) *Handler {
	h.liveRegions = s
	return h
}

// WithTester wires the region-aware test runner so the create form can test a monitor
// before saving, from the monitor's own region. Without it, test returns 501.
func (h *Handler) WithTester(t RegionTester) *Handler {
	h.tester = t
	return h
}

// WithFileProviderStatus wires this process's file-provider runtime status source into the
// global-admin diagnostics (leadership/last-scan/configured providers). Nil = none.
func (h *Handler) WithFileProviderStatus(src FileProviderStatusSource) *Handler {
	h.fpStatus = src
	return h
}

// WithHeartbeatRetention sets how many days of raw heartbeats are kept, which is what makes
// a retroactive maintenance mutation repairable or not.
func (h *Handler) WithHeartbeatRetention(days int) *Handler {
	h.heartbeatRetentionDays = days
	return h
}

// rawRetention is how long raw heartbeats are kept. The store resolves the actual floor on
// the DATABASE clock inside the transaction that uses it — passing a process-computed
// timestamp from here let replica clock skew accept a purged range or reject a whole one.
func (h *Handler) rawRetention() time.Duration {
	days := h.heartbeatRetentionDays
	if days <= 0 {
		days = 90
	}
	return time.Duration(days) * 24 * time.Hour
}

// WithGate wires the reliability gate's request-time bounds (the validated gate.evaluate_*
// keys, §5a) and its metric surface. The limiter is process-local by contract and lives for
// the handler's lifetime; without this call the gate routes answer 501, because a gate with
// no bound is the load §5a exists to shed.
func (h *Handler) WithGate(limits GateLimits, m GateMetrics) *Handler {
	h.gate = newGateLimiter(limits, time.Now)
	h.gateMetrics = m
	return h
}

// WithChange wires change intelligence's request-time bounds (the validated change.record_*,
// change.read_inflight_process, change.max_past and change.max_future keys, §5a) and its metric
// surface. Process-local by contract, as the gate's; without this call the change routes answer
// 501.
func (h *Handler) WithChange(limits ChangeLimits, m ChangeMetrics) *Handler {
	h.change = newChangeLimiter(limits, time.Now)
	h.changeMetrics = m
	return h
}

// WithSecretsEnabled sets the project-secret-inventory feature switch
// (cfg.Secrets.Enabled). Off (the default), every secrets endpoint answers
// 404 feature_disabled (spec func-secret-inventory §4.1).
func (h *Handler) WithSecretsEnabled(enabled bool) *Handler {
	h.secretsEnabled = enabled
	return h
}

// WithAgentToken sets the optional catch-all agent bearer token (authorizes any
// region). Empty (the default) leaves it unset.
func (h *Handler) WithAgentToken(token string) *Handler {
	h.agentToken = token
	return h
}

// WithAgentRegionTokens sets per-region agent tokens: an agent presenting one may only
// claim/heartbeat that region. The agent endpoints are enabled if a catch-all token OR
// any per-region token is configured.
func (h *Handler) WithAgentRegionTokens(tokens map[string]string) *Handler {
	h.agentRegionTokens = tokens
	return h
}

// WithPullWaiter enables long-polling on GET /agent/jobs: when the queue is empty the
// request is held until a job is enqueued for the region (or the max hold elapses).
func (h *Handler) WithPullWaiter(w PullWaiter) *Handler {
	h.pullWaiter = w
	return h
}

// WithAgentDBTokens also resolves agent tokens from the database (issued/revoked at
// runtime), in addition to any config tokens. It enables the agent endpoints and the
// agent-token admin API.
func (h *Handler) WithAgentDBTokens() *Handler {
	h.agentDBTokens = true
	return h
}

// alertmanagerRoute is the Alertmanager receiver's pattern — the one authenticated route with a
// body cap of its own (alertmanagerMaxBody).
const alertmanagerRoute = "POST /api/v1/projects/{projectID}/alerts/alertmanager"

// APIRouter is Router with the default request-body cap (apiMaxBody, sec-hardening-2 H-6): what
// the binary mounts behind the session/bearer auth middleware. The cap is chosen by the pattern
// the mux matched, so the Alertmanager receiver gets alertmanagerMaxBody instead.
func (h *Handler) APIRouter() http.Handler {
	mux := h.Router()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(apiMaxBody)
		if _, pattern := mux.Handler(r); pattern == alertmanagerRoute {
			limit = alertmanagerMaxBody
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		mux.ServeHTTP(w, r)
	})
}

// Router registers all API routes (patterns carry the full /api/v1 prefix so the
// handler can be mounted directly behind auth middleware).
func (h *Handler) Router() *http.ServeMux {
	routes := http.NewServeMux()
	// Every path id is checked before its handler runs (idCheckedMux): one rule for a malformed id.
	// Then an organization the path names is checked to exist (orgCheckedMux).
	mux := orgCheckedMux{idCheckedMux{routes, h}, h}
	mux.HandleFunc("GET /api/v1/me", h.me)
	mux.HandleFunc("GET /api/v1/version", h.version)
	mux.HandleFunc("POST /api/v1/me/password", h.changePassword)
	mux.HandleFunc("POST /api/v1/me/totp/enroll", h.totpEnroll)
	mux.HandleFunc("POST /api/v1/me/totp/enable", h.totpEnable)
	mux.HandleFunc("POST /api/v1/me/totp/disable", h.totpDisable)
	mux.HandleFunc("PUT /api/v1/me/phone", h.putMyPhone)
	mux.HandleFunc("DELETE /api/v1/me/phone", h.deleteMyPhone)
	mux.HandleFunc("POST /api/v1/me/phone/verify", h.verifyMyPhone)
	mux.HandleFunc("POST /api/v1/me/phone/verify/send", h.sendMyPhoneCode)
	mux.HandleFunc("PATCH /api/v1/me/phone/preferences", h.patchMyPhonePreferences)
	mux.HandleFunc("GET /api/v1/organizations", h.listOrganizations)
	mux.HandleFunc("POST /api/v1/organizations", h.createOrganization)
	mux.HandleFunc("GET /api/v1/organizations/{orgID}", h.getOrganization)
	mux.HandleFunc("DELETE /api/v1/organizations/{orgID}", h.deleteOrganization)
	mux.HandleFunc("GET /api/v1/organizations/{orgID}/projects", h.listProjects)
	mux.HandleFunc("POST /api/v1/organizations/{orgID}/projects", h.createProject)
	mux.HandleFunc("GET /api/v1/organizations/{orgID}/members", h.listMembers)
	mux.HandleFunc("POST /api/v1/organizations/{orgID}/members", h.addMember)
	mux.HandleFunc("PATCH /api/v1/organizations/{orgID}/members/{membershipID}", h.updateMember)
	mux.HandleFunc("DELETE /api/v1/organizations/{orgID}/members/{membershipID}", h.removeMember)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/members", h.listProjectMembers)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/members", h.addProjectMember)
	mux.HandleFunc("PATCH /api/v1/projects/{projectID}/members/{membershipID}", h.updateProjectMember)
	mux.HandleFunc("DELETE /api/v1/projects/{projectID}/members/{membershipID}", h.removeProjectMember)
	mux.HandleFunc("GET /api/v1/organizations/{orgID}/audit", h.listAudit)
	mux.HandleFunc("GET /api/v1/projects/{projectID}", h.getProject)
	mux.HandleFunc("PATCH /api/v1/projects/{projectID}", h.patchProject)
	mux.HandleFunc("DELETE /api/v1/projects/{projectID}", h.deleteProject)
	mux.HandleFunc("GET /api/v1/regions", h.listRegions)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/monitors", h.listMonitors)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/monitors", h.createMonitor)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/monitor-sets", h.createMonitorSet)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/monitors/test", h.testMonitor)
	mux.HandleFunc("GET /api/v1/monitors/{monitorID}", h.getMonitor)
	mux.HandleFunc("PATCH /api/v1/monitors/{monitorID}", h.updateMonitor)
	mux.HandleFunc("DELETE /api/v1/monitors/{monitorID}", h.deleteMonitor)
	mux.HandleFunc("GET /api/v1/monitors/{monitorID}/heartbeats", h.listHeartbeats)
	// FR-032 §13a. Project-NESTED, unlike the flat monitor routes above and unlike the gate
	// ledger, which is project-scoped and never service-nested because it OUTLIVES services. This
	// ledger does not outlive its monitor — `expected_runs` cascades on monitor deletion — so
	// monitor-nesting is correct here, and the two conventions differ for a reason.
	mux.HandleFunc("GET /api/v1/projects/{projectID}/monitors/{monitorID}/expected-runs", h.listExpectedRuns)
	mux.HandleFunc("GET /api/v1/monitors/{monitorID}/sla", h.monitorSLA)
	mux.HandleFunc("PUT /api/v1/monitors/{monitorID}/sla-target", h.setMonitorSLATarget)
	mux.HandleFunc("GET /api/v1/monitors/{monitorID}/availability", h.monitorAvailability)
	// FR-021 §15.5 composite lifecycle: the annotation, the explicit retire/reactivate pair, and
	// the composite→service conversion. Each is its own act; none is a side effect of another.
	mux.HandleFunc("PUT /api/v1/monitors/{monitorID}/successor", h.setMonitorSuccessor)
	mux.HandleFunc("POST /api/v1/monitors/{monitorID}/retire", h.retireMonitor)
	mux.HandleFunc("POST /api/v1/monitors/{monitorID}/reactivate", h.reactivateMonitor)
	mux.HandleFunc("POST /api/v1/monitors/{monitorID}/convert-to-service", h.convertCompositeToService)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/availability", h.projectAvailability)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/sla", h.projectSLA)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/sla-target", h.getProjectSLATarget)
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/sla-target", h.putProjectSLATarget)
	mux.HandleFunc("DELETE /api/v1/projects/{projectID}/sla-target", h.deleteProjectSLATarget)
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/sla-report", h.setProjectSLAReport)
	// Service reliability (FR-021). Phase 1: the resource, its declaration and the state of
	// materialization. Phase 2 (iter-0141): the reporting endpoints below — the detail still
	// embeds no number (an embedded zero would be worse than no field), the numbers live on
	// their own routes with spec-§11 honesty statuses.
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services", h.listServices)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/services", h.createService)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}", h.getService)
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/services/{serviceID}/declaration", h.putServiceDeclaration)
	mux.HandleFunc("DELETE /api/v1/projects/{projectID}/services/{serviceID}", h.deleteService)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/dependencies", h.getServiceDependencies)
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/services/{serviceID}/dependencies", h.putServiceDependencies)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/reliability", h.serviceReliability)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/health", h.serviceHealth)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/reliability/series", h.serviceReliabilitySeries)
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/services/{serviceID}/sla-target", h.setServiceSLATarget)
	// Phase 5 (§16.6a): the alerting-ownership write surface. The LIVE paging declaration and one
	// SLA target's burn declaration are separate routes because they are separate transactions
	// with separate audit actions and separate lifecycle closes — and because the objective write
	// above must stay exactly what it was.
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/alerting", h.getServiceAlerting)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/alerting/state", h.getServiceAlertingState)
	mux.HandleFunc("PATCH /api/v1/projects/{projectID}/services/{serviceID}/alerting", h.patchServiceAlerting)
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/services/{serviceID}/sla-target/burn-alerting", h.setServiceBurnAlerting)
	// FR-023: the ladder's policy. Until FR-023 this column was inert and reachable only at create
	// time or through a file provider; it now decides who is woken for this service.
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/services/{serviceID}/escalation-policy", h.setServiceEscalationPolicy)
	// The reliability gate (FR-024, D13a): the decision, the policy, the override lifecycle
	// under the service; the ledger PROJECT-scoped so a decision stays readable after its
	// service is deleted (D10).
	mux.HandleFunc("POST /api/v1/projects/{projectID}/services/{serviceID}/gate", h.postGateDecision)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/gate/policy", h.getGatePolicy)
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/services/{serviceID}/gate/policy", h.putGatePolicy)
	mux.HandleFunc("DELETE /api/v1/projects/{projectID}/services/{serviceID}/gate/policy", h.deleteGatePolicy)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/gate/policy", h.getProjectGatePolicy)
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/gate/policy", h.putProjectGatePolicy)
	mux.HandleFunc("DELETE /api/v1/projects/{projectID}/gate/policy", h.deleteProjectGatePolicy)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/gate/override", h.getGateOverride)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/services/{serviceID}/gate/override", h.createGateOverride)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/gate/overrides", h.listGateOverrides)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/gate/overrides/{overrideID}", h.getGateOverrideByID)
	mux.HandleFunc("DELETE /api/v1/projects/{projectID}/services/{serviceID}/gate/overrides/{overrideID}", h.revokeGateOverride)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/gate/decisions", h.listGateDecisions)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/gate/decisions/{decisionID}", h.getGateDecision)
	// Change intelligence (FR-025): the record under the service (`change:record`), the timeline
	// and the comparison under the service and the incident's preceding changes under the
	// project (all `project:read`). The comparison is addressed by (source, external_id, horizon)
	// — there is no by-identity group route (D-0210).
	mux.HandleFunc("POST /api/v1/projects/{projectID}/services/{serviceID}/changes", h.recordChange)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/changes", h.listChanges)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/services/{serviceID}/changes/compare", h.compareChange)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/incidents/{incidentID}/changes", h.listIncidentChanges)

	mux.HandleFunc("GET /api/v1/projects/{projectID}/secrets", h.listSecrets)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/secrets", h.createSecret)
	mux.HandleFunc("PATCH /api/v1/projects/{projectID}/secrets/{name}", h.updateSecret)
	mux.HandleFunc("DELETE /api/v1/projects/{projectID}/secrets/{name}", h.deleteSecret)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/maintenance", h.listMaintenance)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/maintenance", h.createMaintenance)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/maintenance/preview", h.previewMaintenance)
	mux.HandleFunc("DELETE /api/v1/maintenance/{maintenanceID}", h.deleteMaintenance)
	mux.HandleFunc("POST /api/v1/maintenance/{maintenanceID}/annul", h.annulMaintenance)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/incidents", h.listIncidents)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/incidents", h.createIncident)
	mux.HandleFunc(alertmanagerRoute, h.alertmanagerWebhook)
	mux.HandleFunc("GET /api/v1/incidents/{incidentID}", h.getIncident)
	// `GET /api/v1/incidents/by-ref/{ref}` (D21) cannot be registered beside the `{incidentID}/<name>`
	// routes: ServeMux refuses two patterns that each match a path the other does not. The by-ref
	// route and the three `{incidentID}/{updates|postmortem|phone-activity}` GET routes therefore
	// share one two-segment pattern, which getIncidentSubroute dispatches. Because that pattern
	// matches EVERY two-segment path, two method answers changed with it (pinned by
	// TestIncidentSubrouteMethodAnswers): a GET of a POST-only subpath such as `…/acknowledge` is
	// the dispatcher's 404, not 405; any other method on an unknown subpath is 405 (Allow: GET,
	// HEAD), not 404.
	mux.HandleFunc("GET /api/v1/incidents/{first}/{second}", h.getIncidentSubroute)
	mux.HandleFunc("POST /api/v1/incidents/{incidentID}/updates", h.addIncidentUpdate)
	mux.HandleFunc("PUT /api/v1/incidents/{incidentID}/postmortem", h.putPostmortem)
	mux.HandleFunc("POST /api/v1/incidents/{incidentID}/acknowledge", h.acknowledgeIncident)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/escalation-policies", h.listEscalationPolicies)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/escalation-policies", h.createEscalationPolicy)
	mux.HandleFunc("PUT /api/v1/escalation-policies/{policyID}", h.updateEscalationPolicy)
	mux.HandleFunc("DELETE /api/v1/escalation-policies/{policyID}", h.deleteEscalationPolicy)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/oncall-schedules", h.listOnCallSchedules)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/oncall-schedules", h.createOnCallSchedule)
	mux.HandleFunc("PUT /api/v1/oncall-schedules/{scheduleID}", h.updateOnCallSchedule)
	mux.HandleFunc("DELETE /api/v1/oncall-schedules/{scheduleID}", h.deleteOnCallSchedule)
	mux.HandleFunc("GET /api/v1/agent-tokens", h.listAgentTokens)
	mux.HandleFunc("POST /api/v1/agent-tokens", h.createAgentToken)
	mux.HandleFunc("DELETE /api/v1/agent-tokens/{tokenID}", h.revokeAgentToken)
	mux.HandleFunc("GET /api/v1/oncall-schedules/{scheduleID}/current", h.currentOnCall)
	mux.HandleFunc("GET /api/v1/oncall-schedules/{scheduleID}/overrides", h.listOverrides)
	mux.HandleFunc("POST /api/v1/oncall-schedules/{scheduleID}/overrides", h.addOverride)
	mux.HandleFunc("DELETE /api/v1/oncall-overrides/{overrideID}", h.deleteOverride)
	mux.HandleFunc("GET /api/v1/organizations/{orgID}/status-pages", h.listStatusPages)
	mux.HandleFunc("POST /api/v1/organizations/{orgID}/status-pages", h.createStatusPage)
	mux.HandleFunc("GET /api/v1/status-pages/{pageID}", h.getStatusPage)
	mux.HandleFunc("PATCH /api/v1/status-pages/{pageID}", h.updateStatusPage)
	mux.HandleFunc("DELETE /api/v1/status-pages/{pageID}", h.deleteStatusPage)
	mux.HandleFunc("GET /api/v1/status-pages/{pageID}/render", h.renderStatusPageAuthed)
	mux.HandleFunc("GET /api/v1/status-pages/{pageID}/history", h.incidentHistoryAuthed)
	mux.HandleFunc("GET /api/v1/status-pages/{pageID}/feed", h.renderFeedAuthed)
	mux.HandleFunc("GET /api/v1/status-pages/{pageID}/subscribers", h.listSubscribers)
	mux.HandleFunc("DELETE /api/v1/status-pages/{pageID}/subscribers/{subscriberID}", h.deleteSubscriber)
	mux.HandleFunc("GET /api/v1/status-pages/{pageID}/components", h.listComponents)
	mux.HandleFunc("POST /api/v1/status-pages/{pageID}/components", h.createComponent)
	mux.HandleFunc("DELETE /api/v1/components/{componentID}", h.deleteComponent)
	// FR-021 §15.0: a component's presentation is editable; its SOURCE changes only through the
	// previewed, CAS-fenced conversion below.
	mux.HandleFunc("PATCH /api/v1/components/{componentID}", h.updateComponent)
	mux.HandleFunc("POST /api/v1/components/{componentID}/conversion/preview", h.previewComponentConversion)
	mux.HandleFunc("POST /api/v1/components/{componentID}/conversion", h.confirmComponentConversion)
	mux.HandleFunc("GET /api/v1/organizations/{orgID}/tokens", h.listApiTokens)
	mux.HandleFunc("POST /api/v1/organizations/{orgID}/tokens", h.createApiToken)
	mux.HandleFunc("DELETE /api/v1/tokens/{tokenID}", h.deleteApiToken)
	mux.HandleFunc("GET /api/v1/organizations/{orgID}/webhooks", h.listWebhooks)
	mux.HandleFunc("POST /api/v1/organizations/{orgID}/webhooks", h.createWebhook)
	mux.HandleFunc("PATCH /api/v1/webhooks/{webhookID}", h.updateWebhook)
	mux.HandleFunc("DELETE /api/v1/webhooks/{webhookID}", h.deleteWebhook)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/notification-channels", h.listChannels)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/notification-channels", h.createChannel)
	mux.HandleFunc("PATCH /api/v1/notification-channels/{channelID}", h.updateChannel)
	mux.HandleFunc("DELETE /api/v1/notification-channels/{channelID}", h.deleteChannel)
	mux.HandleFunc("POST /api/v1/notification-channels/{channelID}/verify/send", h.sendChannelVerificationCode)
	mux.HandleFunc("POST /api/v1/notification-channels/{channelID}/verify", h.verifyChannelNumber)
	mux.HandleFunc("GET /api/v1/notification-channels/{channelID}/phone-deliveries", h.listChannelPhoneDeliveries)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/phone-recipients", h.listPhoneRecipients)
	mux.HandleFunc("GET /api/v1/monitors/{monitorID}/notifications", h.listMonitorChannels)
	mux.HandleFunc("POST /api/v1/monitors/{monitorID}/notifications", h.linkMonitorChannel)
	mux.HandleFunc("DELETE /api/v1/monitors/{monitorID}/notifications/{channelID}", h.unlinkMonitorChannel)
	mux.HandleFunc("GET /api/v1/search", h.search)
	mux.HandleFunc("GET /api/v1/events", h.events)
	mux.HandleFunc("GET /api/v1/settings/oidc", h.getOIDCSettings)
	mux.HandleFunc("PUT /api/v1/settings/oidc", h.setOIDCSettings)
	mux.HandleFunc("GET /api/v1/settings/branding", h.getBranding)
	mux.HandleFunc("PUT /api/v1/settings/branding", h.putBranding)
	mux.HandleFunc("GET /api/v1/settings/auth-policy", h.getAuthPolicy)
	mux.HandleFunc("PUT /api/v1/settings/auth-policy", h.putAuthPolicy)
	mux.HandleFunc("GET /api/v1/settings/alerting", h.getAlerting)
	mux.HandleFunc("PUT /api/v1/settings/alerting", h.putAlerting)
	mux.HandleFunc("GET /api/v1/settings/monitor-defaults", h.getMonitorDefaults)
	// Effective defaults for any authenticated user — the monitor form prefills
	// from these (the admin-gated settings endpoint above is for editing them).
	mux.HandleFunc("GET /api/v1/monitor-defaults", h.effectiveMonitorDefaults)
	mux.HandleFunc("PUT /api/v1/settings/monitor-defaults", h.putMonitorDefaults)
	mux.HandleFunc("GET /api/v1/settings/mail", h.getMail)
	mux.HandleFunc("PUT /api/v1/settings/mail", h.putMail)
	mux.HandleFunc("GET /api/v1/settings/telephony", h.getTelephonySettings)
	mux.HandleFunc("PUT /api/v1/settings/telephony", h.putTelephonySettings)
	mux.HandleFunc("POST /api/v1/settings/telephony/test-sms", h.postTelephonyTestSMS)
	mux.HandleFunc("POST /api/v1/settings/telephony/regenerate-routes", h.postTelephonyRegenerateRoutes)
	mux.HandleFunc("GET /api/v1/settings/telephony/usage", h.getTelephonyUsage)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/telephony/usage", h.getProjectTelephonyUsage)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/telephony", h.getProjectTelephony)
	mux.HandleFunc("PUT /api/v1/projects/{projectID}/telephony", h.putProjectTelephony)
	mux.HandleFunc("DELETE /api/v1/projects/{projectID}/telephony", h.deleteProjectTelephony)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/telephony/test-sms", h.postProjectTelephonyTestSMS)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/telephony/regenerate-routes", h.postProjectTelephonyRegenerateRoutes)
	mux.HandleFunc("GET /api/v1/admin/audit", h.listGlobalAudit)
	mux.HandleFunc("GET /api/v1/admin/users", h.listAllUsers)
	mux.HandleFunc("PATCH /api/v1/admin/users/{userID}", h.updateAdminUser)
	mux.HandleFunc("DELETE /api/v1/admin/users/{userID}", h.deleteAdminUser)
	mux.HandleFunc("GET /api/v1/admin/file-providers", h.listFileProvidersAdmin)
	mux.HandleFunc("GET /api/v1/organizations/{orgID}/file-providers", h.listOrgFileProviders)
	mux.HandleFunc("GET /api/v1/admin/outbox/dead", h.listDeadOutbox)
	mux.HandleFunc("POST /api/v1/admin/outbox/dead/replay-all", h.replayAllDeadOutbox)
	mux.HandleFunc("POST /api/v1/admin/outbox/dead/{eventID}/replay", h.replayDeadOutbox)
	return routes
}

// PublicRouter registers the unauthenticated status-page rendering endpoint. It
// is mounted outside the auth middleware; the handler enforces visibility itself.
func (h *Handler) PublicRouter() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/public/status-pages/{slug}", h.renderStatusPagePublic)
	mux.HandleFunc("GET /api/v1/public/status-pages/{slug}/history", h.incidentHistoryPublic)
	mux.HandleFunc("GET /api/v1/public/status-pages/{slug}/feed", h.renderFeedPublic)
	mux.HandleFunc("POST /api/v1/public/status-pages/{slug}/subscribers", h.subscribe)
	mux.HandleFunc("POST /api/v1/public/subscriptions/{token}/confirm", h.confirmSubscription)
	mux.HandleFunc("DELETE /api/v1/public/subscriptions/{token}", h.unsubscribe)
	mux.HandleFunc("POST /api/v1/public/push/{token}", h.pushHeartbeat)
	mux.HandleFunc("GET /api/v1/public/branding", h.publicBranding)
	return maxBytes(mux, publicMaxBody)
}

func (h *Handler) principal(r *http.Request) (authz.Principal, bool) {
	return auth.PrincipalFrom(r.Context())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeErrorReason is writeError with a machine reason the SPA tells refusals apart by (FR-041a R7):
// {"error": msg, "reason": reason}.
func writeErrorReason(w http.ResponseWriter, status int, reason, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "reason": reason})
}
