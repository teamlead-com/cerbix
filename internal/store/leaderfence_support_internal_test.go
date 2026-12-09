package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teamlead-com/cerbix/internal/testdb"
)

// ── FR-049 test support (func-leader-epoch-fence §6) ───────────────────────────────────────────
//
// What the leader-fence tests need beyond the store's own helpers: a statement recorder that sees
// every statement with the backend it ran on and the client deadline it ran under, a TCP proxy that
// can delay or freeze a connection the way a slow or silent server does, a check that every idle
// pooled connection is clean, and a log capture.

// stmtRecord is one statement a pgx connection sent.
type stmtRecord struct {
	pid      uint32
	sql      string
	deadline time.Time // the statement's client deadline; zero when it had none
	at       time.Time
	err      error
}

// stmtRecorder is a pgx.QueryTracer. It records only while on, so fixtures stay out of it.
type stmtRecorder struct {
	mu   sync.Mutex
	recs []stmtRecord
	on   atomic.Bool
}

type stmtRecorderKey struct{}

func (r *stmtRecorder) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !r.on.Load() {
		return ctx
	}
	dl, _ := ctx.Deadline()
	r.mu.Lock()
	r.recs = append(r.recs, stmtRecord{pid: conn.PgConn().PID(), sql: data.SQL, deadline: dl, at: time.Now()})
	idx := len(r.recs) - 1
	r.mu.Unlock()
	return context.WithValue(ctx, stmtRecorderKey{}, idx)
}

func (r *stmtRecorder) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	idx, ok := ctx.Value(stmtRecorderKey{}).(int)
	if !ok {
		return
	}
	r.mu.Lock()
	if idx < len(r.recs) {
		r.recs[idx].err = data.Err
	}
	r.mu.Unlock()
}

// start clears what was recorded and records from now on.
func (r *stmtRecorder) start() {
	r.mu.Lock()
	r.recs = nil
	r.mu.Unlock()
	r.on.Store(true)
}

// stop ends the recording and answers it.
func (r *stmtRecorder) stop() []stmtRecord {
	r.on.Store(false)
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stmtRecord(nil), r.recs...)
}

func (r *stmtRecorder) snapshot() []stmtRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stmtRecord(nil), r.recs...)
}

// fenceSQLPrefix recognises the fence statement of func-leader-epoch-fence D2.
const fenceSQLPrefix = "SELECT statement_timestamp() FROM leader_epochs WHERE lock_key = $1 AND epoch = $2 FOR SHARE"

func isFenceStatement(sql string) bool { return strings.TrimSpace(sql) == fenceSQLPrefix }

func isSetLocal(sql string) bool {
	return strings.HasPrefix(strings.TrimSpace(strings.ToUpper(sql)), "SET LOCAL ")
}

func isBegin(sql string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(sql)), "begin")
}

func isTxEnd(sql string) bool {
	s := strings.ToLower(strings.TrimSpace(sql))
	return s == "commit" || s == "rollback"
}

// recordedTx is one transaction the recorder saw on one backend: BEGIN through COMMIT/ROLLBACK.
type recordedTx struct {
	pid   uint32
	stmts []stmtRecord // the statements between BEGIN and its end, both excluded
	begin stmtRecord
	end   *stmtRecord
}

// transactions groups recs into the transactions of each backend, in order of their BEGIN.
// Statements outside a transaction are answered separately.
func transactions(recs []stmtRecord) (txs []recordedTx, outside []stmtRecord) {
	open := map[uint32]int{}
	for _, r := range recs {
		i, inTx := open[r.pid]
		switch {
		case isBegin(r.sql):
			txs = append(txs, recordedTx{pid: r.pid, begin: r})
			open[r.pid] = len(txs) - 1
		case inTx && isTxEnd(r.sql):
			rr := r
			txs[i].end = &rr
			delete(open, r.pid)
		case inTx:
			txs[i].stmts = append(txs[i].stmts, r)
		default:
			outside = append(outside, r)
		}
	}
	return txs, outside
}

// tracedStore opens a store of its own on the test database whose every connection reports to
// rec, and truncates nothing: the caller's primary store (declStore, serviceSchemaStore) has already
// prepared the database. It is closed in t.Cleanup.
func tracedStore(t *testing.T, ctx context.Context, dsn string, rec *stmtRecorder, maxConns int32) *Store {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	if rec != nil {
		cfg.ConnConfig.Tracer = rec
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	} else if cfg.MaxConns < poolMaxConnsFloor {
		cfg.MaxConns = poolMaxConnsFloor
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(pool.Close)
	st := &Store{pool: pool}
	if err := st.detectTimescale(ctx); err != nil {
		t.Fatalf("detect timescale: %v", err)
	}
	return st
}

// fenceTestDSN is the test database's DSN, or a skip.
func fenceTestDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the leader-fence tests")
	}
	return dsn
}

// probeDSN is the test DSN pointed at the database name.
func probeDSN(t *testing.T, name string) string {
	t.Helper()
	u, err := url.Parse(fenceTestDSN(t))
	if err != nil {
		t.Fatalf("the test DSN is not a URL: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}

// fenceStore is the primary store of a leader-fence test: migrated, truncated, with a deadline
// generous enough for the slowest scenario (a 10 s Close bound and its retries).
func fenceStore(t *testing.T) (*Store, context.Context, string) {
	t.Helper()
	dsn := fenceTestDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	if err := Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	if err := testdb.TruncateAll(ctx, st.pool); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	return st, ctx, dsn
}

// fenceKey is a leadership key no product holder and no other test uses: a key per call, in the
// tests' own namespace (testdb.LockKey), so key+i for small i is one too.
func fenceKey() int64 {
	return testdb.LockKey()
}

// longLivedLeaderForTest is TryBecomeLongLivedLeader with the release registered in t.Cleanup when
// the session is won (see leaderSessionForTest).
func longLivedLeaderForTest(t testing.TB, st *Store, ctx context.Context, key int64, holder LeaderHolder) (*heldSession, bool, error) {
	t.Helper()
	ls, ok, err := st.TryBecomeLongLivedLeader(ctx, key, holder)
	if err != nil || !ok {
		return nil, ok, err
	}
	h := &heldSession{LeaderSession: ls}
	t.Cleanup(h.Release)
	return h, true, nil
}

// mustLead is longLivedLeaderForTest that fails the test unless the session is won.
func mustLead(t *testing.T, st *Store, ctx context.Context, key int64, holder LeaderHolder) *heldSession {
	t.Helper()
	ls, ok, err := longLivedLeaderForTest(t, st, ctx, key, holder)
	if err != nil || !ok {
		t.Fatalf("lead key %d: ok=%v err=%v", key, ok, err)
	}
	return ls
}

// leadWithinItsBound is mustLead for a test whose subject is not the election, under a key of its
// own. The election's steps are bounded by the product (the session bounds, the keepalives and the
// epoch write, each under leaderSessionBound), and a loaded host refuses them for that bound like
// any other budgeted step (iter-0232 round 6, open finding 17: `lead key …: ok=false err=store:
// leader epoch: timeout: context deadline exceeded`). Such a refusal is the host's: the election
// runs again under a new key — the refused one's lock is freed only when its closed connection's
// backend sees the close — on ctx, which must only stop a hang. Any other error, and a lock another
// session holds, fails the test.
func leadWithinItsBound(t *testing.T, st *Store, ctx context.Context, holder LeaderHolder) *heldSession {
	t.Helper()
	for n := 1; ; n++ {
		key := fenceKey()
		ls, ok, err := longLivedLeaderForTest(t, st, ctx, key, holder)
		switch {
		case err == nil && ok:
			return ls
		case err == nil:
			t.Fatalf("lead key %d: another session holds a key no other test uses", key)
		case !isBudgetRefusal(err) || ctx.Err() != nil:
			t.Fatalf("lead key %d: ok=%v err=%v", key, ok, err)
		}
		t.Logf("election %d was refused for its bound on this host, again under a new key: %v", n, err)
	}
}

// lockHolderPID is the backend that holds the advisory lock of key, 0 when nobody does. It reads
// pg_locks from q — a connection that is neither of the session's.
func lockHolderPID(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, key int64) (int, error) {
	var pid int
	err := q.QueryRow(ctx, `
		SELECT COALESCE(max(pid), 0) FROM pg_locks
		 WHERE locktype = 'advisory' AND granted AND objsubid = 1
		   AND ((classid::bigint << 32) | objid::bigint) = $1`, key).Scan(&pid)
	return pid, err
}

// waitLockFree waits until nobody holds key's advisory lock: a closed connection frees it when its
// backend sees the close, which is not at once.
func waitLockFree(t *testing.T, ctx context.Context, st *Store, key int64, within time.Duration) {
	t.Helper()
	until := time.Now().Add(within)
	for {
		pid, err := lockHolderPID(ctx, st.pool, key)
		if err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if pid == 0 {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("the advisory lock of %d is still held by backend %d after %v", key, pid, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// sessionSettings are the settings I15 reads on a pooled connection.
type sessionSettings struct {
	statementTimeout, lockTimeout, idleInTx         string
	keepalivesIdle, keepalivesInterval, keepalivesN string
	userTimeout                                     string
	advisoryLocks                                   int
}

const readSessionSettings = `
	SELECT current_setting('statement_timeout'), current_setting('lock_timeout'),
	       current_setting('idle_in_transaction_session_timeout'),
	       current_setting('tcp_keepalives_idle'), current_setting('tcp_keepalives_interval'),
	       current_setting('tcp_keepalives_count'), current_setting('tcp_user_timeout'),
	       (SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid())::int`

func scanSessionSettings(row pgx.Row) (sessionSettings, error) {
	var s sessionSettings
	err := row.Scan(&s.statementTimeout, &s.lockTimeout, &s.idleInTx,
		&s.keepalivesIdle, &s.keepalivesInterval, &s.keepalivesN, &s.userTimeout, &s.advisoryLocks)
	return s, err
}

// freshSettings reads the settings of a brand-new connection to dsn: what every pooled connection
// must show (I15).
func freshSettings(t *testing.T, ctx context.Context, dsn string) sessionSettings {
	t.Helper()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("fresh connection: %v", err)
	}
	defer c.Close(context.Background())
	s, err := scanSessionSettings(c.QueryRow(ctx, readSessionSettings))
	if err != nil {
		t.Fatalf("read fresh settings: %v", err)
	}
	return s
}

// assertPoolClean holds ALL idle connections of st's pool at once (the pool hands out the last one
// returned, so one at a time would read the same one) and requires each to show the defaults of a
// fresh connection, to be outside a transaction and to hold no advisory lock (I15).
func assertPoolClean(t *testing.T, ctx context.Context, st *Store, dsn, when string) {
	t.Helper()
	want := freshSettings(t, ctx, dsn)
	conns := st.pool.AcquireAllIdle(ctx)
	defer func() {
		for _, c := range conns {
			c.Release()
		}
	}()
	for i, c := range conns {
		if s := c.Conn().PgConn().TxStatus(); s != 'I' {
			t.Errorf("%s: idle pooled connection %d (pid %d) is in transaction status %q", when, i, c.Conn().PgConn().PID(), s)
			continue
		}
		got, err := scanSessionSettings(c.QueryRow(ctx, readSessionSettings))
		if err != nil {
			t.Errorf("%s: read settings of pooled connection %d: %v", when, i, err)
			continue
		}
		if got != want {
			t.Errorf("%s: pooled connection %d (pid %d) carries %+v, want the defaults %+v",
				when, i, c.Conn().PgConn().PID(), got, want)
		}
	}
}

// epochOf reads the epoch row of key, 0 when there is none.
func epochOf(t *testing.T, ctx context.Context, st *Store, key int64) int64 {
	t.Helper()
	var e int64
	err := st.pool.QueryRow(ctx, `SELECT epoch FROM leader_epochs WHERE lock_key = $1`, key).Scan(&e)
	if noRows(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read epoch of %d: %v", key, err)
	}
	return e
}

// moveEpoch does what a successor's increment does to key's row, from outside the session.
func moveEpoch(t *testing.T, ctx context.Context, st *Store, key int64) {
	t.Helper()
	if _, err := st.pool.Exec(ctx, `
		INSERT INTO leader_epochs (lock_key, epoch) VALUES ($1, 1)
		ON CONFLICT (lock_key) DO UPDATE SET epoch = leader_epochs.epoch + 1, acquired_at = now()`, key); err != nil {
		t.Fatalf("move the epoch of %d: %v", key, err)
	}
}

// ── log capture ─────────────────────────────────────────────────────────────────────────────

type logCapture struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.recs = append(c.recs, r.Clone())
	c.mu.Unlock()
	return nil
}
func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(string) slog.Handler      { return c }

// events answers the records whose message is msg, each as its level and attributes.
func (c *logCapture) events(msg string) []capturedEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []capturedEvent
	for _, r := range c.recs {
		if r.Message != msg {
			continue
		}
		e := capturedEvent{level: r.Level, attrs: map[string]string{}}
		r.Attrs(func(a slog.Attr) bool {
			e.attrs[a.Key] = a.Value.String()
			return true
		})
		out = append(out, e)
	}
	return out
}

type capturedEvent struct {
	level slog.Level
	attrs map[string]string
}

func capturedLogger() (*slog.Logger, *logCapture) {
	c := &logCapture{}
	return slog.New(c), c
}

// ── a TCP proxy that can be slow or silent ────────────────────────────────────────────────────

// pgProxy forwards TCP connections to the test database. It can delay every message a client sends
// (a server that answers every statement late), freeze the connections it holds (a server or a
// network that stops answering), and freeze a connection the moment its client sends a chosen text.
// A connection closed on one side is closed on the other, so a backend sees its client go.
type pgProxy struct {
	ln     net.Listener
	target string
	delay  atomic.Int64 // nanoseconds added in front of every chunk a client sends
	marker atomic.Pointer[string]
	mu     sync.Mutex
	conns  map[*proxyConn]struct{}
	wg     sync.WaitGroup
	doneCh chan struct{}
	stop   sync.Once
}

type proxyConn struct {
	client, server net.Conn
	frozen         atomic.Bool
	once           sync.Once
}

func (c *proxyConn) close() {
	c.once.Do(func() {
		_ = c.client.Close()
		_ = c.server.Close()
	})
}

// startProxy listens on loopback and forwards to the host of dsn. It is closed in t.Cleanup.
func startProxy(t *testing.T, dsn string) (*pgProxy, string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("the test DSN is not a URL: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	p := &pgProxy{ln: ln, target: u.Host, conns: map[*proxyConn]struct{}{}, doneCh: make(chan struct{})}
	t.Cleanup(p.close)
	p.wg.Add(1)
	go p.accept()
	u.Host = ln.Addr().String()
	return p, u.String()
}

func (p *pgProxy) accept() {
	defer p.wg.Done()
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		c := &proxyConn{client: client, server: server}
		p.mu.Lock()
		p.conns[c] = struct{}{}
		p.mu.Unlock()
		p.wg.Add(2)
		go p.pipe(c, client, server, true)
		go p.pipe(c, server, client, false)
	}
}

func (p *pgProxy) pipe(c *proxyConn, from, to net.Conn, fromClient bool) {
	defer p.wg.Done()
	defer func() {
		c.close()
		p.mu.Lock()
		delete(p.conns, c)
		p.mu.Unlock()
	}()
	buf := make([]byte, 64*1024)
	for {
		n, err := from.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if fromClient {
				if m := p.marker.Load(); m != nil && bytes.Contains(chunk, []byte(*m)) {
					c.frozen.Store(true)
				}
				if d := time.Duration(p.delay.Load()); d > 0 {
					time.Sleep(d)
				}
			}
			for c.frozen.Load() {
				time.Sleep(5 * time.Millisecond)
				if p.closed() {
					return
				}
			}
			if _, werr := to.Write(chunk); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *pgProxy) closed() bool {
	select {
	case <-p.doneCh:
		return true
	default:
		return false
	}
}

// setDelay delays every chunk any client sends from now on.
func (p *pgProxy) setDelay(d time.Duration) { p.delay.Store(int64(d)) }

// freezeAll stops forwarding on every connection the proxy holds now; new connections pass.
func (p *pgProxy) freezeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		c.frozen.Store(true)
	}
}

// freezeOn freezes a connection the moment its client sends text; "" stops it.
func (p *pgProxy) freezeOn(text string) {
	if text == "" {
		p.marker.Store(nil)
		return
	}
	p.marker.Store(&text)
}

// thawAll forwards again on every connection.
func (p *pgProxy) thawAll() {
	p.marker.Store(nil)
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		c.frozen.Store(false)
	}
}

func (p *pgProxy) close() {
	first := false
	p.stop.Do(func() { first = true; close(p.doneCh) })
	if !first {
		return
	}
	_ = p.ln.Close()
	p.mu.Lock()
	for c := range p.conns {
		c.close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

// ── a connection whose statements can be scripted ─────────────────────────────────────────────

// scriptedDB is a dbConn over the pool whose transactions can answer a chosen error in place of a
// statement — the batch's own client deadline, a server's refusal, a write that fails — so the
// repair's classification (D4) is tested cell by cell. onBegin runs before the n-th Begin (1-based)
// and may answer an error in its place; onStatement runs before every statement of the n-th
// transaction, the SET LOCAL bounds included, and may answer an error in its place.
type scriptedDB struct {
	*pgxpool.Pool
	mu          sync.Mutex
	begins      int
	onBegin     func(ctx context.Context, n int) error
	onStatement func(ctx context.Context, n, stmt int, sql string) error
	onCommit    func(n int)
}

func (d *scriptedDB) Begin(ctx context.Context) (pgx.Tx, error) {
	d.mu.Lock()
	d.begins++
	n := d.begins
	d.mu.Unlock()
	if d.onBegin != nil {
		if err := d.onBegin(ctx, n); err != nil {
			return nil, err
		}
	}
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &scriptedTx{Tx: tx, db: d, n: n}, nil
}

func (d *scriptedDB) beginCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.begins
}

type scriptedTx struct {
	pgx.Tx
	db    *scriptedDB
	n     int
	stmts int
}

func (x *scriptedTx) script(ctx context.Context, sql string) error {
	if isSetLocal(sql) {
		return nil
	}
	x.stmts++
	if x.db.onStatement == nil {
		return nil
	}
	return x.db.onStatement(ctx, x.n, x.stmts, sql)
}

func (x *scriptedTx) Commit(ctx context.Context) error {
	err := x.Tx.Commit(ctx)
	if err == nil && x.db.onCommit != nil {
		x.db.onCommit(x.n)
	}
	return err
}

func (x *scriptedTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := x.script(ctx, sql); err != nil {
		return pgconn.CommandTag{}, err
	}
	return x.Tx.Exec(ctx, sql, args...)
}

func (x *scriptedTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := x.script(ctx, sql); err != nil {
		return nil, err
	}
	return x.Tx.Query(ctx, sql, args...)
}

func (x *scriptedTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := x.script(ctx, sql); err != nil {
		return errRow{err}
	}
	return x.Tx.QueryRow(ctx, sql, args...)
}

// serverRefusal is the PgError a server answers with code.
func serverRefusal(code string) error {
	return &pgconn.PgError{Severity: "ERROR", Code: code, Message: "injected " + code}
}

// clientDeadline waits for ctx's end — the batch's client deadline — and answers what the driver
// answers then.
func clientDeadline(ctx context.Context) error {
	<-ctx.Done()
	return fmt.Errorf("timeout: %w", ctx.Err())
}

var errInjectedDatabase = errors.New("injected database failure")

// fencedSetting reads a setting inside a fenced transaction of ls (FR-049 §4.3: a test reads a bound
// there, never from the lock's connection).
func fencedSetting(t *testing.T, ctx context.Context, ls *LeaderSession, name string) string {
	t.Helper()
	tx, err := ls.beginFencedForTest(ctx)
	if err != nil {
		t.Fatalf("open a fenced transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var v string
	if err := tx.QueryRow(ctx, `SELECT current_setting($1)`, name).Scan(&v); err != nil {
		t.Fatalf("read %s inside a fenced transaction: %v", name, err)
	}
	return v
}
