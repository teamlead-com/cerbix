// Package store is the infra layer: a Postgres-backed persistence implementation
// (pgx v5) for the cerbix domain entities. It owns technical guarantees
// (connections, transactions, SQL) but not business rules — those live in
// package domain and are re-checked here only where the schema enforces them.
package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teamlead-com/cerbix/internal/dispatch"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// ErrNotFound is returned when a lookup matches no row.
var ErrNotFound = errors.New("store: not found")

// ErrRoutingReferenceNotInProject is returned when alert routing names a channel,
// schedule, or policy outside the subject's project. Missing, malformed, and foreign
// identifiers deliberately share one refusal so callers cannot use the distinction as
// a cross-tenant existence oracle.
var ErrRoutingReferenceNotInProject = errors.New("store: routing reference does not belong to this project")

// ErrAlreadyOpen is returned by CreateIncident when a monitor already has an open
// auto-incident (the incidents_one_open_auto partial unique index fired). The
// caller treats it as a benign no-op — the concurrent create won the race.
var ErrAlreadyOpen = errors.New("store: auto-incident already open")

// ErrIncidentTerminal is returned when a write targets an incident that is already resolved.
// Resolved is TERMINAL, and the check that enforces it has to live in the same statement as the
// write: a handler that reads the status, decides, and then writes is correct only until two
// requests overlap. The one that loses re-opens an incident somebody already closed, and for an
// auto-incident it also re-enters the partial unique index that admits one open incident per
// service, blocking the NEXT outage from opening its own.
var ErrIncidentTerminal = errors.New("store: incident is resolved")

// ErrStatusRegression is returned when an update would move an incident BACKWARD through its
// lifecycle. The lifecycle is documented as forward-flowing, and until now only its last step was
// enforced: `resolved` was terminal, while `monitoring → identified` was accepted without comment.
var ErrStatusRegression = errors.New("store: incident status cannot move backward")

// ErrConflict is returned when a create violates a unique constraint (e.g. a
// duplicate slug), so the API can answer 409 instead of a raw 500.
var ErrConflict = errors.New("store: conflict")

// isUniqueViolation reports whether err is a Postgres unique-constraint (23505) error.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// isDeadlockError reports a transaction Postgres aborted to break a deadlock (40P01).
func isDeadlockError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

// Pool sizing. Several long-lived connections are checked out for the whole
// process lifetime — the scheduler's leadership advisory lock plus the LISTEN
// notifiers (confirm-phase, pull) — so pgx's default MaxConns of max(4, numCPU)
// can starve query traffic on a small host (2 CPUs → 4 conns, 3 pinned, 1 left).
// Enforce a floor and set lifetimes/health-check so dead connections are pruned.
//
// The floor alone is NOT enough once Monitoring-as-Code file providers are in play:
// each configured file provider elects its own leader and pins ONE connection for the
// leader's whole life (fencing, see LeaderSession). With up to maxConfiguredFileProviders
// (64) providers, that many pinned conns would exhaust a floor-sized pool and block both
// further leader acquisition AND the reconcile pool queries (FileProviderProjects/Counts)
// — a subsystem deadlock. So Open sizes MaxConns to fit every leader pin plus reconcile
// and app headroom; see RequiredMaxConns.
const (
	poolMinConns          = 2
	poolMaxConnsFloor     = 12
	poolMaxConnLifetime   = time.Hour
	poolMaxConnIdleTime   = 30 * time.Minute
	poolHealthCheckPeriod = time.Minute
	// poolPinnedAppBaseline covers the connections that OTHER subsystems pin for the whole
	// process lifetime, independent of file providers: the scheduler's leadership advisory
	// lock and the Confirm/Config/Pull LISTEN notifiers. Like file-provider leaders these
	// are checked out for life, so they must be reserved on top of the leader pins.
	poolPinnedAppBaseline = 4
	// poolQueryHeadroom is a small extra reserve for ordinary, short-lived pooled query
	// traffic (API reads, ingest, metrics) so it is not starved by the pinned connections
	// and the concurrent reconcile queries. Kept small on purpose.
	poolQueryHeadroom = 2
)

// openConfig holds Open's tunables set via Option.
type openConfig struct {
	fileProviderCount    int
	reconcileConcurrency int
}

// Option customizes Open (pool sizing so far).
type Option func(*openConfig)

// WithFileProviderPool tells Open that up to fileProviders Monitoring-as-Code file
// providers will run in this process, each pinning ONE leader connection for its whole
// life (fencing, see LeaderSession). reconcileConcurrency is the process-wide cap on
// concurrent reconciles, whose pool queries must not be starved by those pinned leaders.
// Open sizes MaxConns to fit all of them plus an app baseline (see requiredMaxConns).
func WithFileProviderPool(fileProviders, reconcileConcurrency int) Option {
	return func(o *openConfig) {
		o.fileProviderCount = fileProviders
		o.reconcileConcurrency = reconcileConcurrency
	}
}

// RequiredMaxConns is the minimum pool MaxConns that lets every file-provider leader pin
// its connection for life while reconcile queries and the rest of the app still acquire
// connections. It sums the connections that are pinned or in-flight concurrently:
//
//	fileProviders        — one pinned leader conn each (fencing, LeaderSession)
//	reconcileConcurrency  — concurrent reconcile pool queries (FileProviderProjects/Counts)
//	poolPinnedAppBaseline — scheduler lock + Confirm/Config/Pull LISTEN pins (pinned for life)
//	poolQueryHeadroom     — small reserve for ordinary short-lived query traffic
//
// The result is never below poolMaxConnsFloor.
func RequiredMaxConns(fileProviders, reconcileConcurrency int) int32 {
	if fileProviders < 0 {
		fileProviders = 0
	}
	if reconcileConcurrency < 0 {
		reconcileConcurrency = 0
	}
	need := fileProviders + reconcileConcurrency + poolPinnedAppBaseline + poolQueryHeadroom
	if need < poolMaxConnsFloor {
		need = poolMaxConnsFloor
	}
	return int32(need)
}

// dsnSetsMaxConns reports whether the operator EXPLICITLY set a pool_max_conns cap in the
// DSN. Rather than reimplement the libpq keyword/URL grammar (spaces around '=', single-
// quoted values with embedded spaces, backslash escapes, service-file merges) — where a
// hand-rolled scan mis-handles `pool_max_conns = 8`, a quoted password containing the
// literal, or a `://` inside a quoted value — it defers to pgx's own parser, the exact
// first stage pgxpool.ParseConfig runs, and checks RuntimeParams for the pool_max_conns
// key. That is precisely where pgxpool reads the cap (before consuming it), so detection is
// identical to what the pool actually honors, and the literal appearing inside a
// username/password/dbname is never mistaken for a cap. Used so an explicit-but-too-small
// cap fails fast instead of silently deadlocking the file-provider subsystem. A DSN pgx
// cannot parse yields false here; Open's own pgxpool.ParseConfig surfaces the real error.
func dsnSetsMaxConns(dsn string) bool {
	cc, err := pgx.ParseConfig(dsn)
	if err != nil {
		return false
	}
	_, ok := cc.RuntimeParams["pool_max_conns"]
	return ok
}

// PoolMaxConns returns the pool's effective MaxConns after Open applied sizing (leader
// pins + reconcile/app headroom, or a larger operator-set cap). Exposed so startup logging
// can report the ACTUAL configured cap rather than only the computed minimum.
func (s *Store) PoolMaxConns() int32 {
	return s.pool.Config().MaxConns
}

// Store wraps a pgx connection pool.
type Store struct {
	pool   *pgxpool.Pool
	cipher *secret.Cipher // nil = secrets stored/read as plaintext
	// correlateNoteFault is a TEST-ONLY fault injection point for the §14.3
	// links+notes atomicity proof ([276] P1-5a): when set (in-package tests
	// only), CorrelateIncident fails at the 🕸-note insert so the regression can
	// assert the link batch rolled back with it. Always nil in production.
	correlateNoteFault func() error
	// changeNoteFault is the same kind of TEST-ONLY hook for FR-025 D7's links+note
	// atomicity: when set, LinkPrecedingChanges fails between the link inserts and the
	// 🚀 note so the regression can assert that neither survives. Always nil in production.
	changeNoteFault func() error
	// historyBetweenReads is a TEST-ONLY seam for the incident history's one-snapshot rule
	// (func-status-pages-incidents.md §13.4 rule 3): when set, IncidentHistory calls it between
	// the month counts and the incident list, so a regression can write in between and assert
	// that neither read sees it. Always nil in production.
	historyBetweenReads func()
	// secretsEnabled is the authoritative persistence-boundary feature gate for
	// project inventory references. API handlers also gate the public surface, but
	// MaC and future internal writers must fail closed here rather than bypass it.
	secretsEnabled bool
	// credentialKeyrings are the separate per-region dispatch trust domain. They are
	// configured only on materializing roles; executors never instantiate Store.
	credentialKeyrings dispatch.CredentialKeyrings
	// serviceEvents receives §21 service-reliability EVENT counters (epoch fan-out,
	// lifecycle outcomes, late arrivals) at their event sites. Nil-safe: a role without a
	// registry (tests, agents) simply records nothing.
	serviceEvents ServiceEventsSink
	// timescale reports that heartbeats is a TimescaleDB hypertable (migration
	// 00043 converts it when the extension is installed). Partition maintenance
	// branches on it: hypertables auto-create chunks and are purged with
	// drop_chunks; without the extension the declarative daily partitions are
	// managed by hand. Detected once at Open.
	timescale bool
	// Result-ingest policy (spec func-result-protocol). resultSkew bounds how far ahead of
	// the DB clock a scheduled result's timestamp may be before it is quarantined;
	// resultRetention is the lower bound below which a result is ignored (outside the raw
	// window). Zero → sane fallbacks (skew 5m; retention floor disabled). Set via
	// WithResultPolicy at wiring.
	resultSkew      time.Duration
	resultRetention time.Duration
	// svcLimits is the configured service fan-out policy, capped to the hard maxima on read.
	svcLimits ServiceLimits
	// previewBudget overrides the maintenance-preview wall budget; zero means the default.
	// It exists for tests — production uses the default.
	previewBudget      time.Duration
	resultRevisionMode string // "enforce" (default) | "observe"
	// Expected-run ledger policy (FR-032, spec func-expected-run-ledger §9.3/§12.3). The two
	// bounds live on the STORE and not on each caller because §7.1's advance and §10's segment
	// close both need them, from two different roles' processes: the scheduler leader and the API
	// role's configuration write. A bound each caller supplied for itself is a bound two callers
	// would eventually disagree about. Zero takes the documented defaults, so a test store and a
	// role that never wires the policy still write correct windows.
	expectedRunRetentionDays int
	expectedRunGapCap        int
	// logger carries the few facts only the store can see and an operator must be told, such as
	// a person's number changing hands (FR-041a). Nil logs nothing; see WithLogger.
	logger *slog.Logger
	// phoneClaimStep is a TEST-ONLY seam for FR-041a's concurrent number claims: when set,
	// SetUserPhone calls it at named steps so a regression can hold two claims at the same point.
	// Always nil in production.
	phoneClaimStep func(userID, step string)
	// deadlockAttempt is a TEST-ONLY seam for retryOnDeadlock (deadlock_retry.go): when set, it is
	// called with the attempt number (1, 2, 3) before each run of a retried transaction, so a
	// regression can count the runs and hold the first one at a forced interleaving. Always nil in
	// production.
	deadlockAttempt func(attempt int)
}

// WithExpectedRunPolicy sets the ledger's retention window and per-monitor gap cap. An
// out-of-range value is REFUSED — left unset, so the reader below answers the default — rather than
// clamped silently: the config layer rejects one before business logic starts (AGENTS.md), so
// anything arriving here outside the bounds is a caller that never went through config, which is a
// test or a role that forgot to wire it.
//
// F1: this used to name `domain.Default…` itself, which made it one of five sites resolving the
// same number. The DEFAULT now lives in the config loader and, for a store nobody wired, in the two
// readers below — one place for the configured path and one for the unconfigured one, rather than a
// third copy in the middle of them.
func (s *Store) WithExpectedRunPolicy(retentionDays, gapWindowsMax int) *Store {
	if retentionDays >= domain.MinExpectedRunRetentionDays && retentionDays <= domain.MaxExpectedRunRetentionDays {
		s.expectedRunRetentionDays = retentionDays
	}
	if gapWindowsMax >= domain.MinExpectedRunGapWindowsMax && gapWindowsMax <= domain.MaxExpectedRunGapWindowsMax {
		s.expectedRunGapCap = gapWindowsMax
	}
	return s
}

// ExpectedRunRetentionDays is the retention window in DAYS, defaulted for a store nobody wired.
// Days rather than a duration because §10's segment close derives its floor inside SQL from the
// same `statement_timestamp()` that bounds it, so the value has to cross the boundary in the unit
// `make_interval` takes.
//
// Exported because the read API needs it: §13a bounds a query's range at "the retention window",
// and the handler had that as the built-in default rather than as the configured value — so an
// instance keeping ninety days of windows refused any range wider than fourteen. One owner for the
// number, asked rather than re-derived.
func (s *Store) ExpectedRunRetentionDays() int {
	if s.expectedRunRetentionDays <= 0 {
		return domain.DefaultExpectedRunRetentionDays
	}
	return s.expectedRunRetentionDays
}

// ExpectedRunRetentionCutoff is the ONE instant that says how far back the ledger reaches, and it
// is MIDNIGHT-ALIGNED because that is what the purge actually does.
//
// C8. There were two answers. The purge drops a dated partition once its whole range is past
// `now.Truncate(24h) - days`, while the correlation floor and the gap clip used a rolling
// `now - days`. Between the two — up to a day wide, and widest just before midnight — sat windows
// that were still stored, still returned by the read API, and refused by the correlation gate: a
// result answering one of them was rejected as "outside retention" for a row an operator could see
// on the screen beside it. The gap clip disagreed in the same band, refusing to materialize a
// missed window on the grounds that it "would be dropped unread" when nothing was going to drop it.
//
// One formula, three readers: the purge that enforces it, the correlation that must not refuse what
// is kept, and §7.1's clip that must not skip what is kept.
func (s *Store) ExpectedRunRetentionCutoff(now time.Time) time.Time {
	return now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -s.ExpectedRunRetentionDays())
}

// expectedRunGapWindowsMax is the per-monitor cap, defaulted for a store nobody wired.
func (s *Store) expectedRunGapWindowsMax() int {
	if s.expectedRunGapCap <= 0 {
		return domain.DefaultExpectedRunGapWindowsMax
	}
	return s.expectedRunGapCap
}

// WithResultPolicy sets the timestamp bounds used by RecordScheduledResult. Returns the
// store for chaining, mirroring WithCipher.
// WithServiceLimits sets the service fan-out policy. Zeros take the defaults; anything past a
// hard maximum is clamped to it.
func (s *Store) WithServiceLimits(l ServiceLimits) *Store {
	s.svcLimits = l
	return s
}

func (s *Store) WithResultPolicy(skew, retention time.Duration) *Store {
	s.resultSkew = skew
	s.resultRetention = retention
	return s
}

// WithResultRevisionMode sets the execution_revision gate mode: "observe" tolerates a
// missing revision on a scheduled result (rolling-upgrade window), anything else enforces
// (a missing revision is rejected). A present-but-mismatched revision is ALWAYS rejected.
// Empty/unset behaves as enforce.
func (s *Store) WithResultRevisionMode(mode string) *Store {
	s.resultRevisionMode = mode
	return s
}

// WithCipher enables at-rest encryption of secret columns (webhook secrets,
// notification-channel credentials). A nil cipher leaves them as plaintext.
func (s *Store) WithCipher(c *secret.Cipher) *Store {
	s.cipher = c
	return s
}

// WithLogger gives the store a logger for the facts only it can see (FR-041a: a number changing
// hands, a rotation that could not rehash one). Without one they are not logged.
func (s *Store) WithLogger(l *slog.Logger) *Store {
	s.logger = l
	return s
}

// log is the store's logger, or one that discards.
func (s *Store) log() *slog.Logger {
	if s.logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.logger
}

// WithSecretsEnabled permits monitor writes to bind project-inventory references.
// It is deliberately independent from WithCipher: encryption may be configured for
// other persisted secrets while the inventory contract remains disabled.
func (s *Store) WithSecretsEnabled(enabled bool) *Store {
	s.secretsEnabled = enabled
	return s
}

// WithCredentialKeyrings wires the per-region envelope sealers into the authoritative
// materializer. It is intentionally separate from WithCipher: the two trust domains must
// never silently substitute for one another (D-0155).
func (s *Store) WithCredentialKeyrings(rings dispatch.CredentialKeyrings) *Store {
	s.credentialKeyrings = rings
	return s
}

// Open creates a Store from a Postgres DSN and verifies connectivity. Pass
// WithFileProviderPool so the pool is sized to fit every file-provider leader pin.
func Open(ctx context.Context, dsn string, opts ...Option) (*Store, error) {
	var oc openConfig
	for _, opt := range opts {
		opt(&oc)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("store: parse dsn: %w", err)
	}
	// Size the pool so every file-provider leader can pin its connection for life (fencing)
	// while reconcile queries and the rest of the app still acquire connections. This is
	// always at least the floor, so it subsumes the old floor-only clamp.
	want := RequiredMaxConns(oc.fileProviderCount, oc.reconcileConcurrency)
	// Honor an operator-set pool_max_conns in the DSN when it still fits the requirement, but
	// fail fast on an explicit cap that is too small: silently keeping it would deadlock the
	// file-provider subsystem (pinned leaders exhaust the pool, reconcile queries never run).
	if dsnSetsMaxConns(dsn) && cfg.MaxConns < want {
		return nil, fmt.Errorf("store: pool_max_conns=%d is too small for %d file provider(s): need at least %d connections (one pinned leader conn per provider plus reconcile/app headroom)", cfg.MaxConns, oc.fileProviderCount, want)
	}
	if cfg.MaxConns < want {
		cfg.MaxConns = want
	}
	if cfg.MinConns < poolMinConns {
		cfg.MinConns = poolMinConns
	}
	cfg.MaxConnLifetime = poolMaxConnLifetime
	cfg.MaxConnIdleTime = poolMaxConnIdleTime
	cfg.HealthCheckPeriod = poolHealthCheckPeriod
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	s := &Store{pool: pool}
	if err := s.detectTimescale(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// detectTimescale records whether heartbeats runs as a TimescaleDB hypertable.
// Two steps because timescaledb_information only exists with the extension.
func (s *Store) detectTimescale(ctx context.Context) error {
	var ext bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb')`,
	).Scan(&ext); err != nil {
		return fmt.Errorf("store: detect timescaledb extension: %w", err)
	}
	if !ext {
		return nil
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM timescaledb_information.hypertables WHERE hypertable_name = 'heartbeats')`,
	).Scan(&s.timescale); err != nil {
		return fmt.Errorf("store: detect heartbeats hypertable: %w", err)
	}
	return nil
}

// Ping checks the database is reachable.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// Close releases the pool.
func (s *Store) Close() {
	s.pool.Close()
}

// TruncateAll clears all domain tables. Intended for tests and local dev only;
// it cascades and resets the tenant data set.
func (s *Store) TruncateAll(ctx context.Context) error {
	// Safety gate: this is destructive and test/dev-only. Refuse unless the connected
	// database's name marks it as a test database, so a mis-set CERBIX_TEST_DATABASE_DSN
	// (or a stray call) can never wipe a real dev/prod database.
	var dbName string
	if err := s.pool.QueryRow(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		return fmt.Errorf("store: truncate all (db check): %w", err)
	}
	if !strings.Contains(strings.ToLower(dbName), "test") {
		return fmt.Errorf("store: refusing TruncateAll on non-test database %q (name must contain \"test\")", dbName)
	}
	// A test process killed mid-test leaves its backends behind (the server notices a dead client
	// only when it next writes to it), and one of them can sit in a transaction holding a lock on a
	// table emptied here: the TRUNCATE then waited on it until ctx ended, or — when the leftover was
	// itself waiting on a table the TRUNCATE had taken — answered 40P01 (iter-0229 F, D-0294). So each
	// attempt first ends such backends, then truncates under a lock_timeout, and a lock refusal
	// (40P01, 55P03) is tried again with a bounded backoff while ctx lives.
	//
	// Who is ended — every condition at once, so that nothing else is: a client backend of THIS
	// database only (the gate above ran first; no other database is ever touched); not this
	// connection; idle in a transaction, or waiting on a lock; in that state for longer than
	// truncateAllStaleAfter (server clock against server clock); and holding a granted table lock in
	// this database. Pooled connections of the running process are idle between statements and hold
	// no table locks, so they are not candidates; a transaction of the running process that blocks
	// the TRUNCATE for that long would have made it wait until ctx ended anyway.
	// One TRUNCATE attempt, its lock waits bounded by truncateAllLockWait. It stays inside TruncateAll:
	// scripts/check-docs-references.py allows exactly this function to empty pull_jobs (FR-032 §13.0).
	truncateOnce := func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'`, truncateAllLockWait.Milliseconds())); err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			`TRUNCATE instance_settings, phone_verifications, phone_deliveries, outbox_deliveries, phone_quota_usage, user_phones, oidc_settings, region_worker_alerts, escalation_policies, oncall_schedules, oncall_overrides, pull_jobs, pull_tests, agent_heartbeats, agent_tokens, outbox_events, heartbeats_daily, monitor_notifications, notification_channels, webhooks, api_tokens, components, status_pages, postmortems, incident_updates, incidents, sla_targets, maintenance_windows, heartbeats, monitors, sessions, auth_flows, memberships, projects, users, organizations RESTART IDENTITY CASCADE`)
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	var err error
	for attempt := 1; ; attempt++ {
		s.endStaleLockHolders(ctx)
		if err = truncateOnce(); err == nil {
			break
		}
		if code := pgErrCode(err); (code != "40P01" && code != "55P03") || attempt >= truncateAllAttempts {
			return fmt.Errorf("store: truncate all: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("store: truncate all: %w", err)
		case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
		}
	}
	// TRUNCATE empties rows but leaves the daily heartbeat partitions that are
	// created at runtime (EnsureHeartbeatPartitions / tests). Drop them so the
	// table returns to its migration baseline (parent + heartbeats_default),
	// otherwise a re-run against a persistent test DB collides on partition
	// creation. Names are catalog-sourced and regex-validated (see
	// heartbeatPartitionNames), safe to interpolate.
	names, err := s.heartbeatPartitionNames(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if _, err := s.pool.Exec(ctx, `DROP TABLE IF EXISTS `+name); err != nil {
			return fmt.Errorf("store: drop partition %s: %w", name, err)
		}
	}
	// The gate-decision ledger is the other runtime-partitioned table. Its days are created by
	// migration 00093's bootstrap (today + 7) and then by the maintenance pass; a test database
	// idle for more than a week therefore had no partition for TODAY, and every test that writes a
	// decision failed until a gate-maintenance test happened to re-run the bootstrap
	// (FLAKE-0206, iter-0207). The block is idempotent — registered days are skipped.
	return s.runGateLedgerBootstrap(ctx)
}

// TruncateAll's bounds for a leftover backend: how long one must have sat idle in a transaction
// (or waited on a lock) before it is ended, how long one TRUNCATE attempt waits on a lock, and how
// many attempts there are. A leftover of a killed run has sat far longer than truncateAllStaleAfter
// by the time the next run starts; the lock wait lets one that was still fresh at the first attempt
// become stale before the second.
const (
	truncateAllStaleAfter = 2 * time.Second
	truncateAllLockWait   = 3 * time.Second
	truncateAllAttempts   = 6
)

// endStaleLockHolders ends the backends TruncateAll's comment describes. Best effort: a failure
// here (a role without pg_signal_backend, say) leaves the TRUNCATE to answer for itself.
func (s *Store) endStaleLockHolders(ctx context.Context) {
	_, _ = s.pool.Exec(ctx, `
		SELECT pg_terminate_backend(a.pid)
		  FROM pg_stat_activity a
		 WHERE a.datname = current_database()
		   AND a.pid <> pg_backend_pid()
		   AND a.backend_type = 'client backend'
		   AND (a.state IN ('idle in transaction', 'idle in transaction (aborted)')
		        OR (a.state = 'active' AND a.wait_event_type = 'Lock'))
		   AND a.state_change < clock_timestamp() - make_interval(secs => $1)
		   AND EXISTS (SELECT 1 FROM pg_locks l
		                WHERE l.pid = a.pid AND l.granted AND l.locktype = 'relation'
		                  AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database()))`,
		truncateAllStaleAfter.Seconds())
}

// runGateLedgerBootstrap re-runs migration 00093's gate-ledger bootstrap block — the days
// [today, today + 7] that are not registered yet. Test/dev support (TruncateAll and the
// gate-maintenance tests' reset); production keeps the ledger ahead with the maintenance pass.
func (s *Store) runGateLedgerBootstrap(ctx context.Context) error {
	src, err := migrationsFS.ReadFile("migrations/00093_reliability_gate.sql")
	if err != nil {
		return fmt.Errorf("store: read gate-ledger bootstrap: %w", err)
	}
	text := string(src)
	begin := strings.Index(text, "-- gate-ledger-bootstrap:begin")
	end := strings.Index(text, "-- gate-ledger-bootstrap:end")
	if begin < 0 || end < begin {
		return fmt.Errorf("store: the gate-ledger bootstrap markers are gone from 00093")
	}
	if _, err := s.pool.Exec(ctx, text[begin:end]); err != nil {
		return fmt.Errorf("store: run gate-ledger bootstrap: %w", err)
	}
	return nil
}

func noRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows)
}

// ServiceEventsSink receives service-reliability event counters (§21) for events that are
// COMMIT-INDEPENDENT: a lifecycle write records after its own transaction committed, and a
// mutation rejection is the response the caller received regardless of any rollback.
// Events that happen INSIDE an outer transaction (epoch creation, late arrivals) do NOT go
// through this sink — they bump the persisted service_metric_events aggregate in the SAME
// transaction, so they live or die with it, and the sampler exports them.
// Implemented by *metrics.Registry.
type ServiceEventsSink interface {
	RecordServiceRepairOutcome(outcome, reason string)
	RecordServiceUnrecomputableRejection()
}

// WithServiceEvents wires the commit-independent event sink.
func (s *Store) WithServiceEvents(sink ServiceEventsSink) *Store {
	s.serviceEvents = sink
	return s
}

func (s *Store) recordRepairOutcome(outcome, reason string) {
	if s.serviceEvents != nil {
		s.serviceEvents.RecordServiceRepairOutcome(outcome, reason)
	}
}

func (s *Store) recordUnrecomputableRejection() {
	if s.serviceEvents != nil {
		s.serviceEvents.RecordServiceUnrecomputableRejection()
	}
}

// Persisted event kinds (service_metric_events): bumped IN the owning transaction.
const (
	metricEventEpochFanout  = "epoch_fanout"
	metricEventLateArrivals = "late_arrivals"
	metricEventLateOverflow = "late_overflow"
	// metricEventObservedBeforeIssue counts results ACCEPTED despite an observation instant before
	// their job's issue instant — inside `result.allowed_skew`. It is the signal that a region's
	// clock trails the core's: harmless one at a time, and worth seeing before it grows past the
	// tolerance and starts costing real measurements (iter-0155, func-result-protocol §9).
	metricEventObservedBeforeIssue = "observed_before_issue"
)

// bumpMetricEventTx increments one persisted event aggregate ATOMICALLY with the event it
// counts: a rollback takes the delta with it, so the exported counter never reports an epoch
// or a late arrival that did not durably happen.
func bumpMetricEventTx(ctx context.Context, tx pgx.Tx, kind string, delta int64) error {
	if delta == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO service_metric_events (kind, value) VALUES ($1, $2)
		 ON CONFLICT (kind) DO UPDATE SET value = service_metric_events.value + EXCLUDED.value`,
		kind, delta); err != nil {
		return fmt.Errorf("store: bump metric event %s: %w", kind, err)
	}
	return nil
}
