// Package cli is the cerbix command-line entrypoint. It dispatches subcommands
// and wires the operational server for the selected role.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/teamlead-com/cerbix/internal/agent"
	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/appmux"
	"github.com/teamlead-com/cerbix/internal/auth"
	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/events"
	fpruntime "github.com/teamlead-com/cerbix/internal/fileprovider/runtime"
	"github.com/teamlead-com/cerbix/internal/httpsrv"
	"github.com/teamlead-com/cerbix/internal/incidentfanout"
	"github.com/teamlead-com/cerbix/internal/ingest"
	"github.com/teamlead-com/cerbix/internal/logging"
	"github.com/teamlead-com/cerbix/internal/mailer"
	"github.com/teamlead-com/cerbix/internal/metrics"
	"github.com/teamlead-com/cerbix/internal/mqadmin"
	"github.com/teamlead-com/cerbix/internal/notify"
	"github.com/teamlead-com/cerbix/internal/outbox"
	"github.com/teamlead-com/cerbix/internal/prober"
	"github.com/teamlead-com/cerbix/internal/scheduler"
	"github.com/teamlead-com/cerbix/internal/secret"
	"github.com/teamlead-com/cerbix/internal/settings"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/subscribe"
	"github.com/teamlead-com/cerbix/internal/telephony"
	"github.com/teamlead-com/cerbix/internal/web"
	"github.com/teamlead-com/cerbix/internal/webhook"
	"github.com/teamlead-com/cerbix/internal/worker"
)

// validRoles are the process roles cerbix can run as. "all" runs every role in
// a single process (local dev); in production they are separate deployments.
var validRoles = map[string]bool{
	"all":       true,
	"api":       true,
	"scheduler": true,
	"worker":    true,
	"agent":     true,
}

// roleServices is the single owner map for role-specific runtime components.
// Executors intentionally have no core control-plane services: in particular a
// master-less worker must never claim the generic outbox or mount the user API.
// API/scheduler/all are the master-key trust domain and own delivery today; the
// same materializing bit is reserved for the authoritative secret materializer.
type roleServices struct {
	api           bool
	coreDelivery  bool
	materializing bool
}

// executorLedgerCapability decides whether this process announces that it CONSUMES the
// generation-4 carrier (FR-032). Consuming the queue IS the announcement core reads through
// `LiveLedgerJobRegions`.
//
// It follows the ROLE and nothing else. Deriving it from the envelope capability — which the first
// version did — left an envelope-disabled deployment with no ledger-capable worker at all, so
// `LiveLedgerJobRegions` stayed false and FR-032 could never schedule the ordinary secretless
// monitor it exists for. That is the coupling §13.0 forbids, removed from the publisher and then
// reintroduced in the wiring (reviewer [450]).
//
// The pull agent's rule is deliberately different and not an inconsistency: a v4 CLAIM returns
// every generation at or below 4, envelope-bearing ones included, so an agent that cannot open one
// must not claim. An AMQP v4 QUEUE carries generation-4 deliveries only.
func executorLedgerCapability(role string) int {
	if role == "worker" {
		return 1
	}
	return 0
}

func servicesForRole(role string) roleServices {
	switch role {
	case "all", "api":
		return roleServices{api: true, coreDelivery: true, materializing: true}
	case "scheduler":
		return roleServices{coreDelivery: true, materializing: true}
	default: // worker/agent (unknown roles are rejected before this is called)
		return roleServices{}
	}
}

func buildCredentialKeyrings(cfg config.DispatchConfig) (dispatch.CredentialKeyrings, error) {
	build := func(path string, kr config.DispatchRegionKeys) (*dispatch.CredentialKeyring, error) {
		primary, err := kr.Primary.Bytes(path + ".primary.key")
		if err != nil {
			return nil, err
		}
		previous := make([]dispatch.CredentialKeyMaterial, 0, len(kr.Previous))
		for i, entry := range kr.Previous {
			key, err := entry.Bytes(fmt.Sprintf("%s.previous[%d].key", path, i))
			if err != nil {
				return nil, err
			}
			previous = append(previous, dispatch.CredentialKeyMaterial{ID: entry.ID, Key: key})
		}
		return dispatch.NewCredentialKeyring(dispatch.CredentialKeyMaterial{ID: kr.Primary.ID, Key: primary}, previous)
	}
	out := dispatch.CredentialKeyrings{Regions: make(map[string]*dispatch.CredentialKeyring, len(cfg.Regions))}
	for region, configured := range cfg.Regions {
		ring, err := build("security.dispatch.regions["+region+"]", configured)
		if err != nil {
			return dispatch.CredentialKeyrings{}, err
		}
		out.Regions[region] = ring
	}
	if cfg.Default != nil {
		ring, err := build("security.dispatch.default", *cfg.Default)
		if err != nil {
			return dispatch.CredentialKeyrings{}, err
		}
		out.Default = ring
	}
	return out, nil
}

const (
	dbPingInterval = 10 * time.Second
	workerPoolSize = 4
	// maxConcurrentReconciles bounds file-provider reconciles running at once, process-wide.
	maxConcurrentReconciles = 4
)

// Main runs the CLI and returns a process exit code.
func Main(args []string) int {
	return mainWithWriters(args, os.Stdout, os.Stderr)
}

func mainWithWriters(args []string, stdout, stderr io.Writer) int {
	root := newRootCommand(stdout, stderr)
	return executeCommand(root, args, stderr)
}

// rabbitManagementClient builds the RabbitMQ management client for the region
// picker: the explicit management_url if set, else derived from the AMQP url. Nil
// (no error) when no RabbitMQ is configured.
func rabbitManagementClient(cfg config.RabbitMQConfig) (*mqadmin.Client, error) {
	switch {
	case cfg.ManagementURL != "":
		return mqadmin.New(cfg.ManagementURL)
	case cfg.URL != "":
		return mqadmin.FromAMQP(cfg.URL)
	default:
		return nil, nil
	}
}

// agentLiveWindow is how recently a pull agent must have heartbeated for its region to
// count as live (agents heartbeat every ~15s).
const agentLiveWindow = 45 * time.Second

// liveRegionsUnion reports a region live if it has a RabbitMQ consumer (mgmt, optional)
// OR a recent pull-agent heartbeat — so the region picker and region-worker alert cover
// both transports. A mgmt lookup error propagates (callers skip on error); the agent
// lookup is best-effort.
type liveRegionsUnion struct {
	mgmt interface {
		LiveJobRegions(context.Context) (map[string]bool, error)
	}
	store *store.Store
}

// newLiveRegions builds the union source (nil-safe on the optional mgmt client).
func newLiveRegions(mgmt *mqadmin.Client, st *store.Store) liveRegionsUnion {
	u := liveRegionsUnion{store: st}
	if mgmt != nil {
		u.mgmt = mgmt
	}
	return u
}

func (u liveRegionsUnion) LiveJobRegions(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	if u.mgmt != nil {
		m, err := u.mgmt.LiveJobRegions(ctx)
		if err != nil {
			return nil, err
		}
		for k := range m {
			out[k] = true
		}
	}
	if ag, err := u.store.LiveAgentRegions(ctx, agentLiveWindow); err == nil {
		for k := range ag {
			out[k] = true
		}
	}
	return out, nil
}

// localTester adapts a local prober to api.RegionTester for the inproc (--role=all)
// build, where region is cosmetic and the probe runs in-process.
type localTester struct {
	run         func(ctx context.Context, m domain.Monitor) domain.Heartbeat
	credentials *dispatch.CredentialKeyring
}

func (l localTester) RunTest(ctx context.Context, m domain.Monitor) (domain.Heartbeat, error) {
	return l.run(ctx, m), nil
}

func (l localTester) RunJobTest(ctx context.Context, job dispatch.CheckJob) (domain.Heartbeat, error) {
	// In-process: no wire between the materializer and this runner, so the job's own
	// protocol version IS the carrier generation. The gate still runs — every executor
	// path crosses it, including the ones that cannot be attacked from outside.
	materialized, err := dispatch.ValidateAndMaterialize(l.credentials,
		dispatch.DeliveredJob{Job: job, CarrierGeneration: job.ProtocolVersion})
	if err != nil {
		return domain.Heartbeat{}, domain.ProbeError{Reason: dispatch.CredentialProbeErrorReason(err)}
	}
	hb := l.run(ctx, materialized.Monitor)
	materialized.Cleanup()
	return hb, nil
}

// pullTester runs "Test connection" for a pull-served region: it enqueues a one-off
// test, the region's agent claims and probes it, and this polls for the result — the
// pull-transport equivalent of the AMQP test-RPC.
type pullTester struct{ store *store.Store }

func (p pullTester) RunTest(ctx context.Context, m domain.Monitor) (domain.Heartbeat, error) {
	return p.RunJobTest(ctx, dispatch.CheckJob{Monitor: m, ProtocolVersion: dispatch.ProtocolV1})
}

func (p pullTester) RunJobTest(ctx context.Context, job dispatch.CheckJob) (domain.Heartbeat, error) {
	m := job.Monitor
	payload, err := json.Marshal(job)
	if err != nil {
		return domain.Heartbeat{}, err
	}
	ttl := m.TimeoutSeconds + 6 // agent poll (~1s) + probe + result post + margin
	if ttl <= 0 {
		ttl = 26
	}
	// EXACT routing: the row's generation is the job's. Falling back to the legacy queue
	// for "anything that is not exactly 2" silently downgraded a generation-3 test onto a
	// generation-1 row, where the executor's structural gate correctly refuses it as a
	// carrier/payload mismatch — a self-inflicted failure that looked like an attack.
	var id string
	switch job.ProtocolVersion {
	case dispatch.ProtocolV3:
		id, err = p.store.EnqueuePullTestV3(ctx, m.Region, payload, ttl)
	case dispatch.ProtocolV2:
		id, err = p.store.EnqueuePullTestV2(ctx, m.Region, payload, ttl)
	case dispatch.ProtocolV1, 0:
		id, err = p.store.EnqueuePullTest(ctx, m.Region, payload, ttl)
	default:
		return domain.Heartbeat{}, fmt.Errorf("no pull tests carrier for generation %d", job.ProtocolVersion)
	}
	if err != nil {
		return domain.Heartbeat{}, err
	}
	deadline := time.NewTimer(time.Duration(ttl) * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(200 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return domain.Heartbeat{}, ctx.Err()
		case <-deadline.C:
			return domain.Heartbeat{}, fmt.Errorf("%w: no agent responded in region %q", dispatch.ErrTestUnanswered, m.Region)
		case <-poll.C:
			raw, ok, err := p.store.GetPullTestResult(ctx, id)
			if err != nil {
				return domain.Heartbeat{}, err
			}
			if ok {
				var hb domain.Heartbeat
				if err := json.Unmarshal(raw, &hb); err != nil {
					return domain.Heartbeat{}, err
				}
				if hb.ProbeError != nil {
					return domain.Heartbeat{}, *hb.ProbeError
				}
				return hb, nil
			}
		}
	}
}

// regionRoutedTester dispatches "Test connection" by region: pull regions go to the
// pull tester (HTTP → agent), everything else to the AMQP fallback tester.
type regionRoutedTester struct {
	pullRegions map[string]bool
	pull        jobRegionTester
	fallback    jobRegionTester
}

type jobRegionTester interface {
	RunJobTest(ctx context.Context, job dispatch.CheckJob) (domain.Heartbeat, error)
}

func (t regionRoutedTester) RunTest(ctx context.Context, m domain.Monitor) (domain.Heartbeat, error) {
	return t.RunJobTest(ctx, dispatch.CheckJob{Monitor: m, ProtocolVersion: dispatch.ProtocolV1})
}

func (t regionRoutedTester) RunJobTest(ctx context.Context, job dispatch.CheckJob) (domain.Heartbeat, error) {
	region := job.Monitor.Region
	if region == "" {
		region = domain.DefaultRegion
	}
	if t.pullRegions[region] {
		return t.pull.RunJobTest(ctx, job)
	}
	return t.fallback.RunJobTest(ctx, job)
}

type materializingTester struct {
	store  *store.Store
	routes jobRegionTester
	// carrierFor resolves the carrier generation this monitor's region has PROVEN it can
	// consume, from the same sources the scheduler uses. Test Connection has to answer the
	// question too: sealing a one-off probe at a fixed generation is how the execution
	// binding ended up missing from exactly the path an operator triggers by hand.
	carrierFor func(ctx context.Context, region string) int
}

func (t materializingTester) RunTest(ctx context.Context, m domain.Monitor) (domain.Heartbeat, error) {
	carrier := dispatch.ProtocolV2
	if t.carrierFor != nil {
		if g := t.carrierFor(ctx, m.Region); g > 0 {
			carrier = g
		}
	}
	item, err := t.store.MaterializeTestExecutionConfig(ctx, m, carrier)
	if err != nil {
		return domain.Heartbeat{}, err
	}
	if item.Reason != "" {
		return domain.Heartbeat{}, fmt.Errorf("%w: %s", dispatch.ErrTestCredentialRejected, item.Reason)
	}
	return t.routes.RunJobTest(ctx, item.Job)
}

// notificationEgressGuard builds the SSRF guard for OUTBOUND alert delivery
// (webhook/Slack/notify HTTP + SMTP) from the notification_egress policy — which
// defaults to deny-private — NOT the prober policy (which allows private for
// operator-chosen probe targets). Isolated so a regression that rewired delivery back
// to cfg.Prober is caught by a test rather than reopening SSRF silently.
func notificationEgressGuard(cfg *config.Config) prober.Guard {
	return prober.NewGuard(cfg.NotificationEgress.AllowPrivateIPs, cfg.NotificationEgress.AllowMetadataIPs)
}

// newTelephonyService builds the telephony in force (FR-041a): the provider the live settings describe,
// built for each send, reached through the notification egress guard's client like every other
// outbound alert — a generic_http URL is typed by an admin and must not reach loopback or a private
// range unless notification_egress allows it — and refusing redirects (D14).
func newTelephonyService(settings telephony.SettingsSource, egress prober.Guard) *telephony.Service {
	return telephony.NewService(settings, egress.HTTPClient(10*time.Second))
}

// phoneLinkSettings is the live settings a phone message's link is built from.
type phoneLinkSettings interface {
	Telephony() domain.TelephonySettings
	Mail() domain.MailSettings
}

// phoneLinkBases returns the two public base URLs of a phone message's incident link (§4.1): the
// telephony settings' own and mail's, each read at the send, so a save is in force for the next
// message.
func phoneLinkBases(s phoneLinkSettings) (telephonyBase, mailBase func() string) {
	return func() string { return s.Telephony().PublicBaseURL }, func() string { return s.Mail().PublicBaseURL }
}

// phoneFallbackLinkBase is the one base a fallback sent from outside the outbox links its incident under
// when the event it would repeat is gone (FR-041c owner answer O1): the base the outbox's phone messages
// pick from the same two (telephony.LinkBase), read at each message.
func phoneFallbackLinkBase(s phoneLinkSettings) func() string {
	tel, mail := phoneLinkBases(s)
	return func() string { return telephony.LinkBase(tel(), mail()) }
}

func serveRuntime(opts serveOptions, stdout, stderr io.Writer) int {
	cfg := loadConfigTo(opts.ConfigPath, stderr)
	if cfg == nil {
		return 1
	}

	logger := logging.New(cfg.Log, stdout)
	// Role-dependent secret-inventory key presence/absence (spec func-secret-inventory
	// §4.1/§4.7): structural keyring validity is checked in config.Validate; which keys
	// this role must (or must NOT) hold is a pure config-owned rule — fail-fast here,
	// before any runtime wiring, for every role including the DB-less agent.
	if err := cfg.ValidateSecretsForRole(opts.Role, opts.Region); err != nil {
		logging.Critical(logger, "secrets_role_config_invalid", "role", opts.Role, "error", err.Error())
		return 1
	}
	credentialRings, err := buildCredentialKeyrings(cfg.Security.Dispatch)
	if err != nil {
		logging.Critical(logger, "dispatch_keyring_init_failed", "error", err.Error())
		return 1
	}
	info := buildinfo.Current()
	registry := metrics.New(info, opts.Role)
	registry.SetDispatchSharedTrust(cfg.Security.Dispatch.SharedTrustAcknowledged)
	// In-process realtime bus: ingest publishes status changes, the SSE handler
	// streams them. Single-process (front with Redis pub/sub for multi-replica).
	broker := events.NewBroker()

	logger.Info("starting",
		"role", opts.Role,
		"version", info.Version,
		"commit", info.Commit,
		"listen", cfg.Server.Listen)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	// bg tracks the long-lived background goroutines (outbox, ingest, scheduler,
	// worker, LISTEN notifiers) so shutdown DRAINS them — waits for each Run(ctx) to
	// return after ctx is cancelled — instead of exiting while one is mid-write.
	var bg sync.WaitGroup
	spawn := func(f func()) {
		bg.Add(1)
		go func() { defer bg.Done(); f() }()
	}
	var st *store.Store
	var disp dispatch.Dispatcher
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			cleanupServeResources(stop, &bg, func() error {
				if disp == nil {
					return nil
				}
				return disp.Close()
			}, func() {
				if st != nil {
					st.Close()
				}
			}, 10*time.Second, logger)
		})
	}
	// This defer covers every startup return as well as the normal serving path. In
	// particular, cancel and drain users of the DB before closing its pool: reversing
	// that order leaves background services retrying forever against a closed pool.
	defer cleanup()

	// The HTTP-pull agent is DB-less and broker-less: it only needs the prober and
	// outbound HTTPS to the central API. Handle it before any DB/auth/dispatcher setup.
	if opts.Role == "agent" {
		return runAgent(ctx, cfg, opts.Region, credentialRings, registry, logger)
	}
	owned := servicesForRole(opts.Role)
	// The roles that build telephony providers read the dev stack's Twilio API root override once,
	// here, before any provider exists (FR-041b §11 E2E; never a YAML key or a setting).
	if owned.coreDelivery {
		if err := applyTwilioAPIBaseOverride(os.Getenv, logger); err != nil {
			logging.Critical(logger, "telephony_twilio_api_base_invalid", "error", err.Error())
			return 1
		}
	}

	// Database wiring. Configured DB → migrate + connect (fail-fast, no
	// self-healing); readiness then tracks live connectivity. No DB → scaffold
	// mode, ready immediately.
	if cfg.Database.DSN != "" {
		if err := store.MigrateWithLedgerPolicy(ctx, cfg.Database.DSN,
			cfg.Ledger.ExpectedRunRetentionDays, cfg.Ledger.ExpectedRunGapWindowsMax); err != nil {
			logging.Critical(logger, "db_migrate_failed", "error", err.Error())
			return 1
		}
		// Only api/all actually spawn file-provider leaders (see startFileProviders), so only
		// those roles need the pool sized for them; other roles stay at the floor. Since FR-049
		// (D1) a provider pins its lock connection for life and takes a work connection per
		// fenced call, and only a running reconcile makes fenced calls, so RequiredMaxConns counts
		// one connection per provider plus two per reconcile that can run at once (the smaller of
		// the provider count and maxConcurrentReconciles); the scheduler's lock and work
		// connections are in its baseline. Without a file provider that is below the floor.
		fpCount := 0
		if opts.Role == "all" || opts.Role == "api" {
			fpCount = len(cfg.Providers.File)
		}
		opened, err := store.Open(ctx, cfg.Database.DSN, store.WithFileProviderPool(fpCount, maxConcurrentReconciles))
		if err != nil {
			logging.Critical(logger, "db_connect_failed", "error", err.Error())
			return 1
		}
		st = opened
		// Log the ACTUAL configured cap (an operator may set a larger valid pool_max_conns)
		// alongside the computed minimum and both of its inputs, so the line never understates
		// the real pool size and an operator can recompute the minimum from it.
		logger.Info("db_pool_sized",
			"actual", st.PoolMaxConns(),
			"required_min", store.RequiredMaxConns(fpCount, maxConcurrentReconciles),
			"file_providers", fpCount,
			"reconcile_concurrency", maxConcurrentReconciles)
		// Result-ingest timestamp policy (spec func-result-protocol): skew bound + the
		// retention floor below which a result is ignored (= the raw heartbeat window).
		st.WithResultPolicy(cfg.Result.AllowedSkew.Std(), time.Duration(cfg.Heartbeats.RetentionDays)*24*time.Hour)
		st.WithResultRevisionMode(cfg.Result.RevisionMode)
		// FR-032: the expected-run ledger's two bounds, wired ONCE here for every role. The store
		// owns them because §7.1's advance runs in the scheduler and §10's segment close runs in
		// the API role, and a bound each caller supplied for itself is a bound two roles would
		// eventually disagree about — the failure §16.1 exists to describe, one layer down.
		st.WithExpectedRunPolicy(cfg.Ledger.ExpectedRunRetentionDays, cfg.Ledger.ExpectedRunGapWindowsMax)
		// Service-reliability EVENT counters (§21) fire at their store-side event sites.
		st.WithServiceEvents(registry)
		st.WithLogger(logger) // FR-041a: a number changing hands is logged where it happens
		// Secret-at-rest encryption (validated in config; empty key = disabled).
		if keys, err := cfg.Security.Keys(); err != nil {
			logging.Critical(logger, "encryption_key_invalid", "error", err.Error())
			return 1
		} else if keys != nil {
			cipher, err := secret.New(keys...)
			if err != nil {
				logging.Critical(logger, "cipher_init_failed", "error", err.Error())
				return 1
			}
			st.WithCipher(cipher)
			logger.Info("secret_encryption_enabled", "keys", len(keys))
			// Readiness-gated one-time backfill: encrypt any push token still stored as
			// plaintext (migration 00053 seed). Fail-fast — never serve with a plaintext
			// bearer token when a key is configured. Idempotent + concurrency-safe.
			if n, err := st.BackfillPushTokenEnc(ctx); err != nil {
				logging.Critical(logger, "push_token_backfill_failed", "error", err.Error())
				return 1
			} else if n > 0 {
				logger.Info("push_token_backfill_complete", "converted", n)
			}
			// The monitor-config backfill (FR-028: the synthetic scenario) is deliberately
			// NOT fail-fast and NOT readiness-gated. A service must not refuse to run because
			// one row could not be converted or a variable was unset — the owner's ruling in
			// `sec-synthetic-secrets.md` §10. A row already in ciphertext is protected; the
			// rest keep working and are retried on the next start, and the failure is loud in
			// the log rather than fatal.
			if n, err := st.BackfillMonitorConfigEnc(ctx); err != nil {
				logger.Error("monitor_config_backfill_failed", "error", err.Error())
			} else if n > 0 {
				logger.Info("monitor_config_backfill_complete", "converted", n)
			}
		}
		st.WithSecretsEnabled(cfg.Secrets.Enabled)
		st.WithServiceLimits(store.ServiceLimits{
			ServicesPerProject: cfg.Services.MaxServicesPerProject,
			MembersPerRevision: cfg.Services.MaxMembersPerRevision,
			ServicesPerMonitor: cfg.Services.MaxServicesPerMonitor,
		})
		if owned.materializing && cfg.Secrets.EnvelopeEnforced() {
			st.WithCredentialKeyrings(credentialRings)
		}
		registry.SetDatabaseUp(true)
		logger.Info("database_connected")
		spawn(func() { pingDatabase(ctx, st, dbPingInterval, registry, logger) })
	} else {
		logger.Info("database_disabled", "mode", "scaffold")
	}

	// Transactional outbox delivery. Incident webhooks and monitor-transition
	// notifications are enqueued by the store in the same transaction as the state
	// change; this worker delivers them with retry/backoff. Safe to run on every
	// role/replica that has a database (claims use FOR UPDATE SKIP LOCKED).
	// Instance-wide settings (branding, auth policy, alerting, monitor defaults, mail),
	// resolved DB→config→defaults and served from an atomic snapshot. Shared by the
	// outbox (alert silence), auth (login policy + mailer), and the API. The mailer
	// resolves its SMTP endpoint per send from these settings (live-reconfigurable).
	var settingsSvc *settings.Service
	var mail *mailer.Mailer
	// telSvc is the telephony in force (FR-041a): the outbox phones through it and the API sends the
	// verification codes and the test SMS through it. Every role that delivers builds it.
	var telSvc *telephony.Service
	// phoneRetrier is the notifier that carries the phone wiring: the leader places the voice retries
	// through it (FR-041b §5.4). Nil where nothing delivers, which the leader treats as "no retry pass".
	var phoneRetrier scheduler.PhoneRetrier
	// phoneFallbacks is the same notifier as the leader's fallback sweep (FR-041c PLAN L15): the rows no
	// outbox attempt will come back to are handed to their fallbacks through it. Nil where nothing
	// delivers: no sweep.
	var phoneFallbacks scheduler.PhoneFallbackSweeper
	if st != nil && owned.coreDelivery {
		settingsSvc = settings.New(st, settings.Bootstrap{
			MinPasswordLen:    cfg.Local.MinPasswordLength,
			SessionTTLSeconds: int(cfg.Session.TTL.Std().Seconds()),
			Mail: domain.MailSettings{
				Enabled: cfg.Mail.Enabled(), SMTPHost: cfg.Mail.SMTPHost, SMTPPort: cfg.Mail.SMTPPort,
				SMTPUsername: cfg.Mail.SMTPUsername, SMTPPassword: cfg.Mail.SMTPPassword,
				From: cfg.Mail.From, PublicBaseURL: cfg.Mail.PublicBaseURL,
			},
		}, logger)
		if err := settingsSvc.Load(ctx); err != nil {
			logger.Warn("instance_settings_load_failed", "error", err.Error())
		}
		spawn(func() { settingsSvc.Run(ctx) })
		mail = mailer.NewLive(func() mailer.Settings {
			m := settingsSvc.Mail()
			return mailer.Settings{
				Enabled: m.Deliverable(), Host: m.SMTPHost, Port: m.Port(), Username: m.SMTPUsername,
				Password: m.SMTPPassword, From: m.From, PublicBaseURL: m.PublicBaseURL,
			}
		})

		// Harden outbound alert delivery against SSRF: webhook/Slack/notify HTTP and SMTP
		// dial through an egress guard (resolve → policy check → pinned IP; redirect +
		// DNS-rebind included). This uses the SEPARATE notification_egress policy, which
		// defaults to deny-private — NOT the prober policy (which allows private, since a
		// probe target is operator-chosen). A notification destination can be set by a
		// project editor, so it must not reach loopback/RFC1918/ULA/CGNAT/metadata unless
		// the deployment explicitly opts in. (OIDC is a distinct operator-trusted path and
		// is not routed through this guard — see D-0141.)
		egress := notificationEgressGuard(cfg)
		mailer.SetEgressDial(egress.EgressDialContext())
		subs := subscribe.New(st, mail)
		deliverer := incidentfanout.New(webhook.New(st, egress.HTTPClient(10*time.Second)), subs, logger)
		// FR-041c §6.5: a project's own block is read from the store at each use.
		telSvc = newTelephonyService(settingsSvc, egress).WithProjects(st)
		notifier := notify.New(st, egress.HTTPClient(10*time.Second)).WithPhone(st, telSvc, registry, logger).
			// FR-041c O1: a fallback whose event is gone links the incident under the alert texts' base.
			WithPhoneFallbackLinks(phoneFallbackLinkBase(settingsSvc))
		phoneRetrier = notifier
		phoneFallbacks = notifier
		ob := outbox.New(st, deliverer, notifier, registry, logger).
			WithMailer(mail).
			// FR-041a §4.1: a phone message links its incident under the telephony public_base_url,
			// else mail's, read at each send.
			WithPhoneLinks(phoneLinkBases(settingsSvc)).
			WithSilence(func() bool { return settingsSvc.Alerting().Silenced(time.Now()) }).
			// FR-025 D7: preceding changes are linked at a service auto-incident's opened delivery;
			// the registry counts the links by role and the fail-open errors (D15).
			WithChangeCorrelation(time.Duration(cfg.Change.CorrelationWindow), cfg.Change.CorrelationNoteMax, registry)
		spawn(func() { ob.Run(ctx) })
	}

	// RabbitMQ management lookup (which worker pools have a live consumer): used by the
	// region picker (API) and region-worker alerting (scheduler). Best-effort — derived
	// from the AMQP URL unless overridden; nil when no broker is configured.
	var mgmt *mqadmin.Client
	if owned.api || owned.materializing {
		var merr error
		mgmt, merr = rabbitManagementClient(cfg.RabbitMQ)
		if merr != nil {
			logger.Warn("mqadmin_init_failed", "error", merr.Error())
		}
	}

	// Auth + API wiring. Requires a database (sessions, JIT users, and the OIDC
	// override all live in Postgres). OIDC is built asynchronously by RunOIDC —
	// discovery is a network call that must not block or crash startup — and can be
	// (re)configured at runtime from the Settings UI.
	var app http.Handler
	var apiHandler *api.Handler
	if st != nil && owned.api {
		authn, err := auth.New(ctx, cfg, st, logger)
		if err != nil {
			logging.Critical(logger, "auth_init_failed", "error", err.Error())
			return 1
		}
		authn.WithMetrics(registry) // cerbix_oidc_bearer_refused_total (sec-hardening-2 H-1)
		if mail != nil {
			authn.WithMailer(mail) // enables self-service password reset
		}
		if err := authn.EnsureBootstrapAdmin(ctx); err != nil {
			logging.Critical(logger, "bootstrap_admin_failed", "error", err.Error())
			return 1
		}
		spawn(func() { authn.RunOIDC(ctx) }) // first sync + reloader (non-fatal, retrying)
		authn.WithSettings(settingsSvc)
		apiHandler = api.New(st, logger, cfg.Local.MinPasswordLength).WithMetrics(registry).WithEvents(broker).WithOIDC(authn).WithSettings(settingsSvc).
			WithSecretsEnabled(cfg.Secrets.Enabled).
			WithHeartbeatRetention(cfg.Heartbeats.RetentionDays).
			// The reliability gate's §5a bounds and metric surface (FR-024): the validated
			// gate.evaluate_* keys, process-local by contract.
			WithGate(api.GateLimits{
				InflightProcess:        cfg.Gate.EvaluateInflightProcess,
				InflightPrincipal:      cfg.Gate.EvaluateInflightPrincipal,
				RatePrincipalPerMinute: cfg.Gate.EvaluateRatePrincipalPerMinute,
				RateProcessPerMinute:   cfg.Gate.EvaluateRateProcessPerMinute,
				TxBudget:               time.Duration(cfg.Gate.EvaluateTxBudgetMs) * time.Millisecond,
			}, registry).
			// Change intelligence's §5a bounds, the occurred_at clock bounds and its metric surface
			// (FR-025): the validated change.* keys, process-local by contract.
			WithChange(api.ChangeLimits{
				RecordInflightProcess:        cfg.Change.RecordInflightProcess,
				RecordRatePrincipalPerMinute: cfg.Change.RecordRatePrincipalPerMinute,
				RecordRateProcessPerMinute:   cfg.Change.RecordRateProcessPerMinute,
				ReadInflightProcess:          cfg.Change.ReadInflightProcess,
				MaxPast:                      time.Duration(cfg.Change.MaxPast),
				MaxFuture:                    time.Duration(cfg.Change.MaxFuture),
			}, registry)
		if mail != nil {
			apiHandler.WithMailer(mail)
		}
		if telSvc != nil {
			// FR-041a: the verification codes and the settings' test SMS go out through the
			// telephony in force; without it those routes answer 501.
			apiHandler.WithTelephony(telSvc)
		}
		if st != nil {
			// Push results apply through a dedicated recorder (trusted entrypoint, not the
			// shared ResultSink), running the same post-commit reconciler (SSE + incidents)
			// as scheduled ingest and publishing status changes to the shared broker.
			apiHandler.WithPushRecorder(ingest.NewPushRecorder(st, ingest.NewReconciler(st, broker, registry, logger), registry, logger))
		}
		// Region picker liveness = RabbitMQ consumers (mgmt) ∪ recent pull-agent heartbeats.
		apiHandler.WithLiveRegions(newLiveRegions(mgmt, st))
		// HTTP-pull agent endpoints self-authenticate with the agent token(s) and are
		// mounted outside the session-auth middleware (agents are not users). Auth is a
		// catch-all token and/or per-region tokens (an agent token scoped to its region).
		// Enable the pull transport (agent endpoints) when any pull config is present:
		// config tokens, per-region agents, or pull-served regions (database-managed
		// agent tokens can be issued at runtime regardless).
		pullEnabled := cfg.Pull.Token != "" || len(cfg.Pull.Agents) > 0 || len(cfg.Pull.Regions) > 0
		if pullEnabled {
			regionTokens := make(map[string]string, len(cfg.Pull.Agents))
			for _, a := range cfg.Pull.Agents {
				if a.Region != "" && a.Token != "" {
					regionTokens[a.Region] = a.Token
				}
			}
			// Long-poll wake source: LISTEN pull_jobs, fan out to held /agent/jobs requests.
			notifier := st.NewPullNotifier(logger)
			spawn(func() { notifier.Run(ctx) })
			apiHandler.WithAgentToken(cfg.Pull.Token).WithAgentRegionTokens(regionTokens).
				WithAgentDBTokens().WithPullWaiter(notifier)
		}
		spa, err := web.New()
		if err != nil {
			logging.Critical(logger, "web_init_failed", "error", err.Error())
			return 1
		}
		appHandler := appmux.New(appmux.Config{Auth: authn, API: apiHandler, SPA: spa, Agent: pullEnabled})
		// Access log around the whole app: API/auth at INFO, static at DEBUG.
		app = logging.AccessLog(logger, appHandler)
		logger.Info("auth_enabled", "oidc_active", authn.OIDCActive(), "local", cfg.Local.Enabled)
	}

	// Monitoring as Code file providers (FR-017): owned only by api/all (spec §12). Startup
	// is fail-fast — a configured provider needs a DB and a readable directory here.
	if err := startFileProviders(ctx, cfg, opts.Role, st, registry, apiHandler, logger, spawn); err != nil {
		logging.Critical(logger, "file_provider_startup_failed", "error", err.Error())
		return 1
	}

	// Checking pipeline. --role=all runs every role in one process over the
	// in-process dispatcher; distributed roles (api|scheduler|worker) use the
	// RabbitMQ dispatcher and each run only their part.
	switch {
	case opts.Role == "all" && st != nil:
		disp = dispatch.NewInProc(0)
	case opts.Role == "api" || opts.Role == "scheduler" || opts.Role == "worker":
		if cfg.RabbitMQ.URL == "" {
			logging.Critical(logger, "rabbitmq_required", "role", opts.Role,
				"hint", "set rabbitmq.url for distributed roles")
			return 1
		}
		amqpd, err := dispatch.NewAMQP(cfg.RabbitMQ.URL, logger)
		if err != nil {
			logging.Critical(logger, "rabbitmq_connect_failed", "error", err.Error())
			return 1
		}
		// A worker consumes only its region's jobs queue (checks.jobs.<region>);
		// harmless no-op for scheduler/api (they don't consume jobs).
		// The capability an executor declares is the highest ENVELOPE generation it can
		// open, and it decides which carrier queues it consumes. Emission of the newer
		// carrier is gated separately, on the region's existential readiness.
		capability := 0
		if opts.Role == "worker" && cfg.Secrets.EnvelopeEnforced() {
			capability = dispatch.EnvelopeV2
		}
		amqpd.WithJobRegion(opts.Region).WithCredentialCapability(capability).
			WithLedgerCapability(executorLedgerCapability(opts.Role))
		amqpd.WithBrokerState(registry.SetBrokerUp) // cerbix_broker_up gauge
		disp = amqpd
	}
	if disp != nil {
		// The push endpoint publishes heartbeats into the same pipeline.
		if apiHandler != nil {
			apiHandler.WithResultSink(disp)
		}
		runner := prober.NewRunnerWithGuard(prober.NewGuard(cfg.Prober.AllowPrivateIPs, cfg.Prober.AllowMetadataIPs))
		if st != nil {
			// Composite monitors read child statuses. A failed read is logged here, with its error; the
			// check result carries a sentence of its own (item 22, iter-0232).
			runner.WithChildStatus(func(ctx context.Context, ids []string) (map[string]domain.MonitorStatus, error) {
				statuses, err := st.MonitorStatuses(ctx, ids)
				if err != nil {
					logger.Warn("composite_child_statuses_unreadable", "children", len(ids), "error", err.Error())
				}
				return statuses, err
			})
		}
		// FR-029 invariant 6. The announcement is derived from the RUNNER, never from a constant:
		// what this process can execute is the only honest thing to announce, and a token that
		// outruns the runner would make the region take canaries it then fails.
		canaryToken := ""
		if runner.Supports(domain.MonitorAsyncCanary) {
			canaryToken = domain.CanaryCapabilityOfThisBinary()
		}
		if amqpd, ok := disp.(*dispatch.AMQP); ok && opts.Role == "worker" {
			amqpd.WithCanaryCapability(canaryToken)
		}
		if apiHandler != nil {
			// "Test connection" runs in the target region. Pull regions dispatch the probe
			// to their agent over HTTP (pull_tests); AMQP regions dispatch it to a worker
			// via a RabbitMQ RPC; inproc (--role=all) runs non-pull regions locally. The
			// pull routing wraps EITHER base so pull-region tests reach the agent even in
			// --role=all (matching how pull jobs are routed) — strict region affinity, no
			// silent fallback to the local prober.
			var base jobRegionTester
			if amqpd, ok := disp.(*dispatch.AMQP); ok {
				base = amqpd
			} else {
				local := localTester{run: runner.Run}
				if ring, ok := credentialRings.ForRegion(domain.DefaultRegion); ok && cfg.Secrets.EnvelopeEnforced() {
					local.credentials = ring
				}
				base = local
			}
			pullSet := make(map[string]bool, len(cfg.Pull.Regions))
			for _, r := range cfg.Pull.Regions {
				if r != "" {
					pullSet[r] = true
				}
			}
			routes := regionRoutedTester{pullRegions: pullSet, pull: pullTester{store: st}, fallback: base}
			if cfg.Secrets.EnvelopeEnforced() {
				_, sameProcessWorker := disp.(*dispatch.InProc)
				carrierFor := func(ctx context.Context, region string) int {
					if region == "" {
						region = domain.DefaultRegion
					}
					// A same-process executor is this binary: its capability is ours, with no
					// wire and no skew to discover.
					if sameProcessWorker && !pullSet[region] {
						return dispatch.ProtocolV3
					}
					if pullSet[region] {
						ready, err := st.LiveCredentialReadyAgentRegions(ctx, 45*time.Second, dispatch.EnvelopeV2)
						if err == nil && ready[region] {
							return dispatch.ProtocolV3
						}
						return dispatch.ProtocolV2
					}
					if mgmt != nil {
						if ready, err := mgmt.LiveCredentialV3JobRegions(ctx); err == nil && ready[region] {
							return dispatch.ProtocolV3
						}
					}
					return dispatch.ProtocolV2
				}
				apiHandler.WithTester(materializingTester{store: st, routes: routes, carrierFor: carrierFor})
			} else {
				apiHandler.WithTester(routes)
			}
		}
		startIngest := func() {
			ing := ingest.New(st, disp, registry, logger).WithEvents(broker)
			spawn(func() { ing.Run(ctx) })
		}
		// Confirm-phase wake signals for the scheduler leader (LISTEN monitor_confirm):
		// a counted failure reschedules the next probe at the confirm interval
		// immediately, instead of waiting for the snapshot refresh.
		confirmSignals := func() <-chan string {
			cn := st.NewConfirmNotifier(logger)
			spawn(func() { cn.Run(ctx) })
			ch, _ := cn.Subscribe() // scheduler lives for the whole process — no unsubscribe
			return ch
		}
		// Config-change wake signals for the scheduler leader (LISTEN monitor_config_changed):
		// a committed file-provider apply forces a snapshot reload on the next tick instead of
		// waiting out refreshEvery (spec §12).
		configSignals := func() <-chan struct{} {
			cn := st.NewConfigNotifier(logger)
			spawn(func() { cn.Run(ctx) })
			ch, _ := cn.Subscribe()
			return ch
		}
		// role=all executes non-pull regions in this very process, so its capability is this
		// process's — announced from the same runner check the AMQP worker uses, and empty if the
		// runner has no canary, so the two paths cannot drift into announcing different things.
		var localCanaryRegions []string
		if canaryToken != "" {
			localCanaryRegions = append(localCanaryRegions, domain.DefaultRegion)
		}
		switch opts.Role {
		case "all":
			sch := scheduler.New(scheduler.NewStoreAdapter(st), disp, logger).WithLedgerCarrier(cfg.Ledger.CarrierEnabled).WithRetentionDays(cfg.Heartbeats.RetentionDays).
				WithChangeRetention(cfg.Change.RetentionDays, cfg.Change.RetentionGroupsPerBatch). // FR-025 D9: change groups removed whole by age, daily
				WithChangeRetentionMetrics(registry).                                              // FR-025 D15: cerbix_changes_retained, sampled by the pass
				WithCredentialEnvelopes(cfg.Secrets.EnvelopeEnforced()).
				WithSecretResolutionMetrics(registry).
				WithLocalCredentialRegions(domain.DefaultRegion).
				// FR-032: the in-proc worker IS the ledger announcement in role=all, and it is
				// declared from the ROLE rather than from any capability — an envelope-disabled
				// deployment is the default and must still reach the carrier.
				WithLocalLedgerRegions(domain.DefaultRegion).
				// FR-032 §11/§12.3. The gauge and the purge cutoff, wired at BOTH scheduler
				// construction sites. Without these two calls the `cerbix_expected_runs_*` series
				// were exported by no binary at all — §11's whole measurement gate — and the
				// purge always cut at the default fourteen days whatever
				// `ledger.expected_run_retention_days` said, so one setting produced two
				// retentions. `TestEveryLeaderConstructionWiresTheLedgerPass` parses this file so
				// a third construction site cannot ship without them.
				WithLedgerMetrics(registry).
				WithPhoneMetrics(registry).                       // FR-041a P7: every stale phone delivery the leader closes is counted as outcome_unknown
				WithPhoneRetry(phoneRetrier).                     // FR-041b §5.4: the leader places the voice retry
				WithPhoneFallbackSweep(phoneFallbacks).           // FR-041c §6.3, L15: rows no outbox attempt comes back to go to their fallbacks
				WithPhoneQuota(phoneQuotaMailer(mail), registry). // FR-041c §6.1, §9: the quota warnings by mail and the instance's quota gauge
				WithLocalCanaryRegions(localCanaryRegions...).    // FR-029: the in-proc worker IS the announcement in role=all
				WithLocalCanaryAnyRegionIf(canaryToken != "").    // B5: and it runs one for EVERY non-pull region, exactly as it does for every other type
				WithPullRegions(cfg.Pull.Regions).                // pull-region jobs → pull_jobs (agent claims), NOT the in-proc worker
				WithPullMetrics(registry).
				WithServiceMetrics(registry).                    // service repair queue/watermark gauges + slice outcomes                                          // per-region pull-queue depth/lag gauges
				WithGateMaintenance(store.GateMaintenanceConfig{ // FR-024 D10: the ledger's fenced partition pass, on its own advisory session
					RetentionDays:      cfg.Gate.DecisionRetentionDays,
					LeadDays:           cfg.Gate.DecisionPartitionLeadDays,
					CreateMax:          cfg.Gate.DecisionPartitionCreateMax,
					PurgeEvery:         time.Duration(cfg.Gate.DecisionPurgeEvery),
					PurgeMaxPartitions: cfg.Gate.DecisionPurgeMaxPartitions,
				}, registry).
				WithAuditRetention(store.AuditRetentionConfig{RetentionDays: cfg.Audit.RetentionDays, PurgeEvery: time.Duration(cfg.Audit.PurgeEvery), PurgeBatchRows: cfg.Audit.PurgeBatchRows}, registry).
				WithLeaderState(registry).                                          // cerbix_scheduler_leader gauge
				WithReconciler(ingest.NewReconciler(st, broker, registry, logger)). // dead-man DOWN → SSE + incident
				WithConfirmSignals(confirmSignals()).
				WithConfigSignals(configSignals()) // file-apply config changes wake the leader
			spawn(func() { sch.Run(ctx) })
			wk := worker.New(disp, runner, workerPoolSize, logger)
			if ring, ok := credentialRings.ForRegion(domain.DefaultRegion); ok && cfg.Secrets.EnvelopeEnforced() {
				wk.WithCredentialKeyring(ring).WithCredentialReadiness(registry)
			}
			spawn(func() { wk.Run(ctx) })
			startIngest()
		case "scheduler":
			if st == nil {
				logging.Critical(logger, "scheduler_requires_database", "hint", "set database.dsn")
				return 1
			}
			sch := scheduler.New(scheduler.NewStoreAdapter(st), disp, logger).WithLedgerCarrier(cfg.Ledger.CarrierEnabled).WithRetentionDays(cfg.Heartbeats.RetentionDays).
				WithChangeRetention(cfg.Change.RetentionDays, cfg.Change.RetentionGroupsPerBatch). // FR-025 D9: change groups removed whole by age, daily
				WithChangeRetentionMetrics(registry).                                              // FR-025 D15: cerbix_changes_retained, sampled by the pass
				WithCredentialEnvelopes(cfg.Secrets.EnvelopeEnforced()).
				WithSecretResolutionMetrics(registry).
				// FR-032 §11/§12.3, the same pair as the role=all construction above.
				WithLedgerMetrics(registry).
				WithPhoneMetrics(registry).                       // FR-041a P7, the same as the role=all construction above
				WithPhoneRetry(phoneRetrier).                     // FR-041b §5.4, the same
				WithPhoneFallbackSweep(phoneFallbacks).           // FR-041c §6.3, L15, the same
				WithPhoneQuota(phoneQuotaMailer(mail), registry). // FR-041c §6.1, §9, the same
				WithPullRegions(cfg.Pull.Regions).                // pull-served regions get jobs via pull_jobs, not AMQP
				WithPullMetrics(registry).
				WithServiceMetrics(registry).                    // service repair queue/watermark gauges + slice outcomes                                          // per-region pull-queue depth/lag gauges
				WithGateMaintenance(store.GateMaintenanceConfig{ // FR-024 D10: the ledger's fenced partition pass, on its own advisory session
					RetentionDays:      cfg.Gate.DecisionRetentionDays,
					LeadDays:           cfg.Gate.DecisionPartitionLeadDays,
					CreateMax:          cfg.Gate.DecisionPartitionCreateMax,
					PurgeEvery:         time.Duration(cfg.Gate.DecisionPurgeEvery),
					PurgeMaxPartitions: cfg.Gate.DecisionPurgeMaxPartitions,
				}, registry).
				WithAuditRetention(store.AuditRetentionConfig{RetentionDays: cfg.Audit.RetentionDays, PurgeEvery: time.Duration(cfg.Audit.PurgeEvery), PurgeBatchRows: cfg.Audit.PurgeBatchRows}, registry).
				WithLeaderState(registry).                                          // cerbix_scheduler_leader gauge
				WithReconciler(ingest.NewReconciler(st, broker, registry, logger)). // dead-man DOWN → incident/outbox (SSE only if this process serves it)
				WithConfirmSignals(confirmSignals()).                               // accelerated failure-confirmation probes
				WithConfigSignals(configSignals())                                  // file-apply config changes wake the leader
			// Alert when a region with enabled monitors loses its worker/agent. Liveness
			// unions RabbitMQ consumers with recent pull-agent heartbeats.
			sch.WithLiveRegions(newLiveRegions(mgmt, st))
			if mgmt != nil {
				sch.WithCredentialLiveRegions(mgmt)
			}
			spawn(func() { sch.Run(ctx) })
		case "worker":
			// One failure streak for this whole executor process: the job loop and the
			// test-RPC callback both report into it, so a test and a scheduled job failing
			// for the same reason are one unhealthy executor rather than two signals.
			workerCredentialHealth := &dispatch.CredentialHealth{}
			// Answer region-scoped "Test connection" RPCs for this worker's region.
			if amqpd, ok := disp.(*dispatch.AMQP); ok {
				workerRegion := opts.Region
				if workerRegion == "" {
					workerRegion = domain.DefaultRegion
				}
				// role validation guarantees keyring coverage in enforced mode; with the
				// feature off this is nil and the gate takes the legacy inline path.
				ring, _ := credentialRings.ForRegion(workerRegion)
				// ONE callback for both test carriers. The generation is stamped by the
				// consumer that received the message, and every delivery crosses the same
				// gate — the legacy consumer used to call the prober directly, which made
				// it the only executor path with no gate at all.
				// The test path shares the worker pool's failure streak: a test and a
				// scheduled job that fail for the same reason are the same executor being
				// unhealthy, not two independent signals.
				credentialHealth := workerCredentialHealth
				serveTest := func(ctx context.Context, delivered dispatch.DeliveredJob) (domain.Heartbeat, error) {
					materialized, err := dispatch.ValidateAndMaterialize(ring, delivered)
					if err != nil {
						reason := dispatch.CredentialProbeErrorReason(err)
						registry.RecordExecutorProbeError(reason)
						if credentialHealth.Failure(reason) {
							registry.SetCredentialReady(false, reason)
						}
						return dispatch.ProbeErrorHeartbeat(delivered.Job, reason), nil
					}
					defer materialized.Cleanup()
					if materialized.UsedCredential {
						credentialHealth.Success()
						registry.SetCredentialReady(true, "")
					}
					return runner.Run(ctx, materialized.Monitor), nil
				}
				if err := amqpd.ServeTests(serveTest); err != nil {
					logging.Critical(logger, "dispatch_test_consumer_start_failed", "error", err.Error())
					return 1
				}
				if cfg.Secrets.EnvelopeEnforced() {
					// One consumer per test carrier this worker can open — the same rule the
					// jobs consumers follow. A published generation with no consumer is a
					// queue that fills until TTL, which is how "generation 3 for jobs only"
					// would have silently broken Test Connection.
					if err := amqpd.ServeTestsV2(serveTest); err != nil {
						logging.Critical(logger, "dispatch_test_v2_consumer_start_failed", "error", err.Error())
						return 1
					}
					if err := amqpd.ServeTestsV3(serveTest); err != nil {
						logging.Critical(logger, "dispatch_test_v3_consumer_start_failed", "error", err.Error())
						return 1
					}
				}
			}
			wk := worker.New(disp, runner, workerPoolSize, logger)
			workerRegion := opts.Region
			if workerRegion == "" {
				workerRegion = domain.DefaultRegion
			}
			if ring, ok := credentialRings.ForRegion(workerRegion); ok && cfg.Secrets.EnvelopeEnforced() {
				wk.WithCredentialKeyring(ring).WithCredentialReadiness(registry).
					WithCredentialHealthTracker(workerCredentialHealth)
			}
			spawn(func() { wk.Run(ctx) })
		case "api":
			if st == nil {
				logging.Critical(logger, "api_requires_database", "hint", "set database.dsn")
				return 1
			}
			startIngest()
		}
		workerRegion := opts.Region
		if workerRegion == "" {
			workerRegion = domain.DefaultRegion
		}
		logger.Info("checking_pipeline_started", "role", opts.Role, "workers", workerPoolSize, "region", workerRegion)
	}

	srv := httpsrv.New(cfg.Server, registry, app).WithLogger(logger)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	registry.SetReady(true, "")

	select {
	case <-ctx.Done():
		logger.Info("shutdown_signal_received")
	case err := <-errCh:
		if err != nil {
			logging.Critical(logger, "http_server_failed", "error", err.Error())
			return 1
		}
	}

	registry.SetReady(false, "shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	httpErr := srv.Shutdown(shutdownCtx)
	if httpErr != nil {
		logger.Error("graceful_shutdown_failed", "error", httpErr.Error())
	}
	cleanup()
	if httpErr != nil {
		return 1
	}
	logger.Info("stopped")
	return 0
}

// cleanupServeResources is the single shutdown order for normal exit and every
// fail-fast startup return: cancel producers, drain them, then close dispatcher and
// database infrastructure. Keeping it independent of concrete services makes the
// ordering deterministic under test.
func cleanupServeResources(stop func(), bg *sync.WaitGroup, closeDispatcher func() error, closeStore func(), drainTimeout time.Duration, logger *slog.Logger) {
	stop()
	drained := make(chan struct{})
	go func() { bg.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(drainTimeout):
		logger.Warn("background_drain_timeout")
	}
	if err := closeDispatcher(); err != nil {
		logger.Warn("dispatcher_close_failed", "error", err.Error())
	}
	closeStore()
}

// runAgent runs the HTTP-pull prober role: claim jobs for --region from the central
// API, probe them, post results, heartbeat. It serves only the ops endpoints
// (health/readyz/metrics) and blocks until ctx is cancelled.
func runAgent(ctx context.Context, cfg *config.Config, region string, credentialRings dispatch.CredentialKeyrings, registry *metrics.Registry, logger *slog.Logger) int {
	if cfg.Pull.ServerURL == "" || cfg.Pull.Token == "" {
		logging.Critical(logger, "agent_requires_pull_config", "hint", "set pull.server_url and pull.token for --role agent")
		return 1
	}
	if region == "" {
		region = domain.DefaultRegion
	}
	runner := prober.NewRunnerWithGuard(prober.NewGuard(cfg.Prober.AllowPrivateIPs, cfg.Prober.AllowMetadataIPs))
	a := agent.New(cfg.Pull.ServerURL, cfg.Pull.Token, region, runner, logger)
	if ring, ok := credentialRings.ForRegion(region); ok && cfg.Secrets.EnvelopeEnforced() {
		a.WithCredentialKeyring(ring).WithCredentialHealth(registry)
	}
	agentCtx, stopAgent := context.WithCancel(ctx)
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		a.Run(agentCtx)
	}()
	defer func() {
		stopAgent()
		select {
		case <-agentDone:
		case <-time.After(10 * time.Second):
			logger.Warn("agent_drain_timeout")
		}
	}()
	logger.Info("agent_role_started", "region", region, "server", cfg.Pull.ServerURL)

	srv := httpsrv.New(cfg.Server, registry, nil).WithLogger(logger)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	registry.SetReady(true, "")
	select {
	case <-ctx.Done():
		logger.Info("shutdown_signal_received")
	case err := <-errCh:
		if err != nil {
			logging.Critical(logger, "http_server_failed", "error", err.Error())
			return 1
		}
	}
	registry.SetReady(false, "shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful_shutdown_failed", "error", err.Error())
		return 1
	}
	logger.Info("stopped")
	return 0
}

// pingDatabase periodically checks connectivity and reflects it in the cerbix_database_up metric
// — and through it in readiness — until ctx is cancelled.
// pinger is what pingDatabase needs of the store: a narrow seam, so the loop is tested without a
// database (review of iter-0212, P3-3).
type pinger interface {
	Ping(ctx context.Context) error
}

func pingDatabase(ctx context.Context, st pinger, every time.Duration, reg *metrics.Registry, logger *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := st.Ping(pctx)
			cancel()
			// Readiness follows cerbix_database_up through the registry's one predicate
			// (sec-hardening-2 H-12): this loop no longer flips the process-lifecycle flag, so a
			// successful ping cannot erase another component's not-ready nor undo a shutdown.
			if err != nil {
				reg.SetDatabaseUp(false)
				logger.Error("db_ping_failed", "error", err.Error())
				continue
			}
			reg.SetDatabaseUp(true)
		}
	}
}

// startFileProviders launches the Monitoring-as-Code file providers for an api/all process
// (spec §12: only these roles own the component; scheduler/worker/agent parse the same
// config but never watch the directory). Fail-fast per §4.1: a configured provider requires
// a database, and its directory must exist and be readable at startup. Each provider runs
// its own leader-elected reconcile loop under the shutdown WaitGroup via spawn.
func startFileProviders(ctx context.Context, cfg *config.Config, role string, st *store.Store, registry *metrics.Registry, apiHandler *api.Handler, logger *slog.Logger, spawn func(func())) error {
	if len(cfg.Providers.File) == 0 {
		return nil
	}
	if role != "all" && role != "api" {
		return nil // owned only by api/all; other roles neither watch nor require the directory
	}
	if st == nil {
		return fmt.Errorf("file providers require a database (role %s)", role)
	}
	names := make([]string, 0, len(cfg.Providers.File))
	for name := range cfg.Providers.File {
		names = append(names, name)
	}
	sort.Strings(names)
	// Provider leadership advisory keys are derived from the provider name; refuse to start if
	// two configured names collide on one key, so leadership is collision-free by construction
	// rather than merely improbable (§12).
	if err := fpruntime.AssertDistinctLeaderKeys(names); err != nil {
		return err
	}
	// One process-local status registry backs the diagnostics API (§15): every provider
	// (writer) registers at New so configured-but-idle providers surface before their first
	// reconcile; the api handler reads a snapshot on demand.
	statusReg := fpruntime.NewStatusRegistry()
	if apiHandler != nil {
		apiHandler.WithFileProviderStatus(fpStatusAdapter{reg: statusReg})
	}
	// One semaphore shared by every provider bounds concurrent reconciles process-wide (§17).
	reconcileSem := make(chan struct{}, maxConcurrentReconciles)
	for _, name := range names {
		pc := cfg.Providers.File[name]
		info, err := os.Stat(pc.Directory)
		if err != nil {
			return fmt.Errorf("file provider %q: directory %q not readable at startup: %w", name, pc.Directory, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("file provider %q: %q is not a directory", name, pc.Directory)
		}
		// Stat proves existence but not that the directory can be ENUMERATED (a dir with no
		// execute/read bit stats fine yet fails ReadDir). Fail fast on that too (§4.1).
		if dh, derr := os.Open(pc.Directory); derr != nil {
			return fmt.Errorf("file provider %q: directory %q not openable at startup: %w", name, pc.Directory, derr)
		} else if _, derr := dh.ReadDir(1); derr != nil && derr != io.EOF {
			_ = dh.Close()
			return fmt.Errorf("file provider %q: directory %q not enumerable at startup: %w", name, pc.Directory, derr)
		} else {
			_ = dh.Close()
		}
		// Register a zero leadership gauge BEFORE election so every configured provider always
		// exports `cerbix_file_provider_leader{provider}` — otherwise, after the sole leader
		// disappears, the remaining followers export no series and the NoLeader alert's
		// `max by(provider)(…leader) == 0` matches an empty vector and never fires (§16).
		if registry != nil {
			registry.SetFileProviderLeader(name, false)
		}
		p := fpruntime.New(name, pc, fpruntime.NewStoreApplier(st), logger).
			WithMetrics(registry).WithReconcileLimiter(reconcileSem).WithStatus(statusReg)
		spawn(func() { p.Run(ctx) })
		logger.Info("file_provider_started", "provider", name, "directory", pc.Directory)
	}
	return nil
}

// fpStatusAdapter bridges the reconcile runtime's StatusRegistry to the api package's
// FileProviderStatusSource, mapping each snapshot entry to the API DTO. Go has no structural
// typing across packages, so this thin adapter avoids the api package importing runtime.
type fpStatusAdapter struct{ reg *fpruntime.StatusRegistry }

func (a fpStatusAdapter) FileProviderRuntimeStatuses() []api.FileProviderRuntimeStatus {
	snap := a.reg.Snapshot()
	out := make([]api.FileProviderRuntimeStatus, 0, len(snap))
	for _, s := range snap {
		out = append(out, api.FileProviderRuntimeStatus{
			Provider:        s.Provider,
			ScopeType:       s.ScopeType,
			ScopeOrg:        s.ScopeOrg,
			ScopeProject:    s.ScopeProject,
			Leader:          s.Leader,
			LastScanUnix:    s.LastScanUnix,
			LastSuccessUnix: s.LastSuccessUnix,
			LastError:       s.LastError,
			Managed:         s.Managed,
			Orphaned:        s.Orphaned,
			BundleErrors:    s.Rejected,
		})
	}
	return out
}

// phoneQuotaMailer is the mailer the leader's quota warnings go through (FR-041c §6.1), or none where
// the role built no mailer — a nil *mailer.Mailer inside the interface would be called.
func phoneQuotaMailer(mail *mailer.Mailer) scheduler.PhoneQuotaMailer {
	if mail == nil {
		return nil
	}
	return mail
}
