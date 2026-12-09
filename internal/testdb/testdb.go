// Package testdb is test support for the PostgreSQL-backed tests: it empties a test database's
// domain tables and returns its runtime-partitioned tables to their migration baseline.
//
// It is imported by tests only. The product binary must not contain it
// (TestTheProductBinaryDoesNotContainTheTestDatabaseHelper), and nothing else in the product empties
// tables or ends backends (TestNoProductCodeTruncatesOrEndsBackends) — iter-0230 B, D-0295.
//
// It does not import internal/store: the store package's own internal tests use it, and that
// import would be a cycle in their test build. It works on a pgx pool or connection instead.
package testdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DB is what TruncateAll needs of a database handle; *pgxpool.Pool and *pgx.Conn both have it.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// TruncateAll's bounds for a leftover backend: how long one must have sat idle in a transaction
// (or waited on a lock) before it is ended, how long one TRUNCATE attempt waits on a lock, and how
// many attempts there are. A leftover of a killed run has sat far longer than StaleAfter by the
// time the next run starts; the lock wait lets one that was still fresh at the first attempt
// become stale before the second.
const (
	StaleAfter = 2 * time.Second
	lockWait   = 3 * time.Second
	attempts   = 6
)

// TruncateAllDSN is TruncateAll on a connection of its own to dsn, closed before it returns. It is
// for a test that holds no pgx handle of its own on the database (the store keeps its pool private).
// The DSN is read as the store reads it (pool_* parameters are accepted), and the pool holds one
// connection, so the leftover sweep and the TRUNCATE run on the same backend.
func TruncateAllDSN(ctx context.Context, dsn string) error {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("testdb: truncate all: parse dsn: %w", err)
	}
	cfg.MinConns, cfg.MaxConns = 0, 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("testdb: truncate all: connect: %w", err)
	}
	defer pool.Close()
	return TruncateAll(ctx, pool)
}

// TruncateAll clears all domain tables of a TEST database: it cascades and resets the tenant data
// set, drops the daily heartbeat partitions created at runtime and re-registers the gate-decision
// ledger's days [today, today + 7].
func TruncateAll(ctx context.Context, db DB) error {
	// Safety gate, and the FIRST statement: this is destructive and test-only. Refuse unless the
	// connected database's name marks it as a test database, so a mis-set CERBIX_TEST_DATABASE_DSN
	// (or a stray call) can never wipe a real dev/prod database.
	var dbName string
	if err := db.QueryRow(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		return fmt.Errorf("testdb: truncate all (db check): %w", err)
	}
	if !strings.Contains(strings.ToLower(dbName), "test") {
		return fmt.Errorf("testdb: refusing TruncateAll on non-test database %q (name must contain \"test\")", dbName)
	}
	// The database CERBIX_TEST_DATABASE_DSN names is shared by every test binary started with it — the
	// packages `go test ./...` runs side by side, a second worktree's run. Emptying it empties the
	// tables under another binary's running tests (iter-0232 round 3 item 31), so a binary truncates
	// only a database of its own: RunInOwnDatabase's, or a probe database it created.
	if shared := SharedDatabase(); shared != "" && dbName == shared {
		return fmt.Errorf("testdb: refusing TruncateAll on %q, the database %s names, which every test binary "+
			"started with it shares: run the binary in a database of its own (testdb.RunInOwnDatabase) or truncate a "+
			"probe database the test created", dbName, DSNEnv)
	}
	// A test process killed mid-test leaves its backends behind (the server notices a dead client
	// only when it next writes to it), and one of them can sit in a transaction holding a lock on a
	// table emptied here: the TRUNCATE then waited on it until ctx ended, or — when the leftover was
	// itself waiting on a table the TRUNCATE had taken — answered 40P01 (iter-0229 F, D-0294). So each
	// attempt first ends such backends (endStaleLockHolders), then truncates under a lock_timeout,
	// and a lock refusal (40P01, 55P03) is tried again with a bounded backoff while ctx lives.
	//
	// One TRUNCATE attempt, its lock waits bounded by lockWait. It stays inside TruncateAll:
	// scripts/check-docs-references.py allows exactly this function to empty pull_jobs (FR-032 §13.0).
	truncateOnce := func() error {
		tx, err := db.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'`, lockWait.Milliseconds())); err != nil {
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
		endStaleLockHolders(ctx, db)
		if err = truncateOnce(); err == nil {
			break
		}
		if code := pgErrCode(err); (code != "40P01" && code != "55P03") || attempt >= attempts {
			return fmt.Errorf("testdb: truncate all: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("testdb: truncate all: %w", err)
		case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
		}
	}
	// TRUNCATE empties rows but leaves the daily heartbeat partitions that are created at runtime
	// (EnsureHeartbeatPartitions / tests). Drop them so the table returns to its migration baseline
	// (parent + heartbeats_default), otherwise a re-run against a persistent test DB collides on
	// partition creation. On a hypertable there are none: its chunks are not named this way.
	names, err := heartbeatPartitionNames(ctx, db)
	if err != nil {
		return err
	}
	for _, name := range names {
		if _, err := db.Exec(ctx, `DROP TABLE IF EXISTS `+pgx.Identifier{name}.Sanitize()); err != nil {
			return fmt.Errorf("testdb: drop partition %s: %w", name, err)
		}
	}
	// The gate-decision ledger is the other runtime-partitioned table. Its days are created by
	// migration 00093's bootstrap (today + 7) and then by the maintenance pass; a test database
	// idle for more than a week therefore had no partition for TODAY, and every test that writes a
	// decision failed until a gate-maintenance test happened to re-run the bootstrap
	// (FLAKE-0206, iter-0207). The block is idempotent — registered days are skipped.
	return RunGateLedgerBootstrap(ctx, db)
}

// endStaleLockHolders ends the leftover backends TruncateAll describes. Who is ended — every
// condition at once, so that nothing else is: a client backend of THIS database only, and only
// when this database is a test database (the condition is in the statement itself, so it holds even
// if this is ever called without TruncateAll's gate); not this connection; idle in a transaction,
// or waiting on a lock; in that state for longer than StaleAfter (server clock against server
// clock); and holding a granted table lock in this database. Pooled connections of the running
// process are idle between statements and hold no table locks, so they are not candidates; a
// transaction of the running process that blocks the TRUNCATE for that long would have made it
// wait until ctx ended anyway.
//
// Best effort: a failure here (a role without pg_signal_backend, say) leaves the TRUNCATE to answer
// for itself.
func endStaleLockHolders(ctx context.Context, db DB) {
	_, _ = db.Exec(ctx, `
		SELECT pg_terminate_backend(a.pid)
		  FROM pg_stat_activity a
		 WHERE a.datname = current_database()
		   AND lower(current_database()) LIKE '%test%'
		   AND a.pid <> pg_backend_pid()
		   AND a.backend_type = 'client backend'
		   AND (a.state IN ('idle in transaction', 'idle in transaction (aborted)')
		        OR (a.state = 'active' AND a.wait_event_type = 'Lock'))
		   AND a.state_change < clock_timestamp() - make_interval(secs => $1)
		   AND EXISTS (SELECT 1 FROM pg_locks l
		                WHERE l.pid = a.pid AND l.granted AND l.locktype = 'relation'
		                  AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database()))`,
		StaleAfter.Seconds())
}

// heartbeatPartitionNames lists the dated daily partitions of heartbeats — the same catalog query
// as the store's own (internal/store/retention.go): the catalog is the source and the pattern the
// filter.
func heartbeatPartitionNames(ctx context.Context, db DB) ([]string, error) {
	rows, err := db.Query(ctx, `
		SELECT c.relname
		  FROM pg_inherits i
		  JOIN pg_class c ON c.oid = i.inhrelid
		  JOIN pg_class p ON p.oid = i.inhparent
		 WHERE p.relname = 'heartbeats' AND c.relname ~ '^heartbeats_p[0-9]{8}$'`)
	if err != nil {
		return nil, fmt.Errorf("testdb: list heartbeat partitions: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("testdb: list heartbeat partitions: %w", err)
	}
	return names, nil
}

// gateLedgerMigration is the migration whose marked block RunGateLedgerBootstrap runs.
const gateLedgerMigration = "00093_reliability_gate.sql"

// RunGateLedgerBootstrap re-runs migration 00093's gate-ledger bootstrap block — the days
// [today, today + 7] that are not registered yet. Production keeps the ledger ahead with the
// maintenance pass; tests reset it with this.
//
// The block is read from the migration file in the source tree, the very file the store embeds and
// Migrate applies: a test binary always runs inside the module, and an embed here cannot reach a
// file outside this package's directory.
func RunGateLedgerBootstrap(ctx context.Context, db DB) error {
	path, err := migrationFile(gateLedgerMigration)
	if err != nil {
		return fmt.Errorf("testdb: read gate-ledger bootstrap: %w", err)
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("testdb: read gate-ledger bootstrap: %w", err)
	}
	text := string(src)
	begin := strings.Index(text, "-- gate-ledger-bootstrap:begin")
	end := strings.Index(text, "-- gate-ledger-bootstrap:end")
	if begin < 0 || end < begin {
		return fmt.Errorf("testdb: the gate-ledger bootstrap markers are gone from %s", gateLedgerMigration)
	}
	if _, err := db.Exec(ctx, text[begin:end]); err != nil {
		return fmt.Errorf("testdb: run gate-ledger bootstrap: %w", err)
	}
	return nil
}

// migrationFile finds internal/store/migrations/<name>: beside this source file when the build
// recorded its absolute path, else under the module root found by walking up from the working
// directory (go test runs a test in its package's directory; -trimpath records no absolute path).
func migrationFile(name string) (string, error) {
	rel := filepath.Join("internal", "store", "migrations", name)
	if _, self, _, ok := runtime.Caller(0); ok && filepath.IsAbs(self) {
		p := filepath.Join(filepath.Dir(self), "..", "..", rel)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			p := filepath.Join(dir, rel)
			if _, err := os.Stat(p); err != nil {
				return "", err
			}
			return p, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no module root above the working directory holds %s", rel)
		}
		dir = parent
	}
}

func pgErrCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}
