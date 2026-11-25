package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// FR-041c §14, code review second pass: whoever locks a project's block (a project_telephony row) has
// the project's row first — FOR KEY SHARE is enough — and the project's row before the channel's.
//
// The finding: a code sent to a fixed number's channel locked the channel's row, and then, through its
// quota charge, the project's block FOR SHARE, without the project's row. DeleteProject and
// DeleteOrganization lock the project and cascade into the block and the channel in the order of the
// foreign-key triggers on `projects` — by trigger NAME, RI_ConstraintTrigger_a_<oid>, compared as bytes
// — so whenever the block's trigger sorts before the channel's, the cascade deletes the block and then
// waits for the channel the send holds, while the send waits for the block: 40P01.
//
// Nothing here relies on chance. The order of the cascade is forced in a PRIVATE database (the shared
// test schema is never altered: the packages running in parallel against it would see it): both
// foreign keys are recreated, the block's first, until its trigger sorts before the channel's, and the
// firing order is then observed, not assumed. The interleaving is forced by a seam inside the send,
// after it holds the channel and before its charge, that starts the deletion and waits until the
// deletion is waiting on a lock.

// blockOrderStore is a store on a private, migrated database of its own whose `projects` cascade
// reaches a project's block before its channels, and the store's cipher. It skips without
// CERBIX_TEST_DATABASE_DSN, like every DB-gated test.
func blockOrderStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	shared, _ := serviceSchemaStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	u, err := url.Parse(os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("CERBIX_TEST_DATABASE_DSN is not a postgres:// URL: %v", err)
	}
	name := fmt.Sprintf("cerbix_test_blockorder_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := shared.pool.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create private database (this gate requires CREATEDB): %v", err)
	}
	t.Cleanup(func() { dropProbeDatabase(t, shared.pool, name) })
	u.Path = "/" + name
	if err := Migrate(ctx, u.String()); err != nil {
		t.Fatalf("migrate private database: %v", err)
	}
	st, err := Open(ctx, u.String())
	if err != nil {
		t.Fatalf("open private database: %v", err)
	}
	t.Cleanup(st.Close) // runs before the drop: Cleanup is last-in first-out
	c, err := secret.New(randKey(t))
	if err != nil {
		t.Fatal(err)
	}
	st.WithCipher(c)
	reverseBlockCascade(t, st, ctx)
	return st, ctx
}

// reverseBlockCascade recreates the foreign keys of project_telephony and notification_channels on
// `projects`, the block's first, until the block's cascade trigger sorts before the channels' — a
// recreated constraint's cascade trigger is named after its own new, higher oid, and one round can straddle a
// change in the number of digits, so the order is read back and the round repeated when it did not
// take.
func reverseBlockCascade(t *testing.T, st *Store, ctx context.Context) {
	t.Helper()
	recreate := func(table string) {
		t.Helper()
		var conname, def string
		if err := st.pool.QueryRow(ctx, `SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint
			 WHERE contype = 'f' AND conrelid = $1::regclass AND confrelid = 'projects'::regclass`, table).
			Scan(&conname, &def); err != nil {
			t.Fatalf("the foreign key of %s on projects: %v", table, err)
		}
		exec(t, st, ctx, fmt.Sprintf(`ALTER TABLE %s DROP CONSTRAINT %s, ADD CONSTRAINT %s %s`, table, conname, conname, def))
	}
	for round := 0; ; round++ {
		order := projectCascadeOrder(t, st, ctx)
		if len(order) == 2 && order[0] == "project_telephony" && order[1] == "notification_channels" {
			return
		}
		if round == 4 {
			t.Fatalf("the block's cascade trigger still does not fire before the channels': %v", order)
		}
		recreate("project_telephony")
		recreate("notification_channels")
	}
}

// projectCascadeOrder is the order in which a DELETE of a project fires the cascades into
// project_telephony and notification_channels: their ON DELETE triggers on `projects`, by name in
// byte order — the order PostgreSQL fires triggers of one event in.
func projectCascadeOrder(t *testing.T, st *Store, ctx context.Context) []string {
	t.Helper()
	rows, err := st.pool.Query(ctx, `SELECT c.conrelid::regclass::text
		  FROM pg_trigger tg JOIN pg_constraint c ON c.oid = tg.tgconstraint
		 WHERE tg.tgrelid = 'projects'::regclass
		   AND tg.tgfoid = 'pg_catalog."RI_FKey_cascade_del"'::regproc
		   AND c.conrelid IN ('project_telephony'::regclass, 'notification_channels'::regclass)
		 ORDER BY tg.tgname COLLATE "C"`)
	if err != nil {
		t.Fatalf("read the cascade triggers on projects: %v", err)
	}
	defer rows.Close()
	var order []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		order = append(order, table)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return order
}

// blockOrderWorld is one organization, its project with its own enabled Twilio block, an unverified
// fixed-number SMS channel, and the charge of a code sent to it (the project's own account: the
// project's counter only).
type blockOrderWorld struct {
	st      *Store
	ctx     context.Context
	org     string
	project string
	channel string
	admin   string
}

func newBlockOrderWorld(t *testing.T, st *Store, ctx context.Context, slug string) blockOrderWorld {
	t.Helper()
	org, err := st.CreateOrganization(ctx, "o-"+slug, "Org "+slug)
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "p-"+slug, "Project "+slug)
	if err != nil {
		t.Fatal(err)
	}
	admin := phoneUser(t, st, ctx, slug+"-admin@example.com")
	if _, err := st.CreateMembership(ctx, domain.Membership{UserID: admin, OrgID: org.ID, Role: domain.RoleOrgAdmin}); err != nil {
		t.Fatal(err)
	}
	actor := AuditActor{ActorUserID: admin, Label: slug + "-admin@example.com"}
	exec(t, st, ctx, `INSERT INTO instance_settings (id) VALUES (true) ON CONFLICT (id) DO NOTHING`)
	exec(t, st, ctx, `UPDATE instance_settings SET telephony_enabled = true, telephony_provider = 'twilio' WHERE id = true`)
	if err := st.SaveProjectTelephony(ctx, proj.ID, twilioBlockPT(true, tsAuthToken), domain.TelephonySaveOptions{ConfirmUnroutable: true},
		actor); err != nil {
		t.Fatalf("the project's block: %v", err)
	}
	ch, err := st.CreatePhoneChannel(ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: domain.ChannelSMS,
		Name: "duty", Recipient: domain.PhoneRecipientNumber, Enabled: true}, "+15550100231", actor)
	if err != nil {
		t.Fatalf("the fixed-number channel: %v", err)
	}
	return blockOrderWorld{st: st, ctx: ctx, org: org.ID, project: proj.ID, channel: ch.ID, admin: admin}
}

func (w blockOrderWorld) charge() *domain.PhoneQuotaCharge {
	return &domain.PhoneQuotaCharge{ProjectID: w.project, Kind: domain.PhoneQuotaSMSSegments, Amount: 1}
}

// waitForAnyLockWaiter polls until a backend of the store's (private) database other than the
// poller's own waits on a lock; false when none did within ten seconds.
func waitForAnyLockWaiter(st *Store, ctx context.Context) (bool, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
			 WHERE NOT l.granted AND a.datname = current_database() AND l.pid <> pg_backend_pid()`).Scan(&n); err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// assertBlockCascadeFiresFirst observes the forced order on a sacrificial project: with its channel
// held, a deletion of the project stops at the channel — and by then its cascade has already locked
// the block (a NOWAIT read of the block FOR SHARE is refused, 55P03).
func assertBlockCascadeFiresFirst(t *testing.T, st *Store, ctx context.Context) {
	t.Helper()
	w := newBlockOrderWorld(t, st, ctx, "probe")
	holder, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, `SELECT 1 FROM notification_channels WHERE id = $1 FOR KEY SHARE`, w.channel); err != nil {
		t.Fatal(err)
	}
	deleter, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deleter.Rollback(ctx) }()
	deleted := make(chan error, 1)
	go func() {
		_, err := deleter.Exec(ctx, `DELETE FROM projects WHERE id = $1`, w.project)
		deleted <- err
	}()
	if ok, err := waitForAnyLockWaiter(st, ctx); err != nil || !ok {
		t.Fatalf("the probe deletion never waited for the held channel: %v", err)
	}
	_, err = st.pool.Exec(ctx, `SELECT 1 FROM project_telephony WHERE project_id = $1 FOR SHARE NOWAIT`, w.project)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("while the deletion waits for the channel, the block is not locked yet (%v): the cascade did not reach it first", err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("the probe deletion: %v", err)
	}
	if err := deleter.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}

// The finding itself, against both deletions: SendChannelVerificationCode for an unverified
// fixed-number channel of a project with its own block, charged in the project's counter, while the
// project — or its organization — is deleted. The seam holds the send after it locked the channel and
// before its charge locks the block, until the deletion waits on a lock; then the send goes on. With
// the project's row taken first, the deletion waits for the send and both succeed; without it, the
// deletion's cascade has locked the block and waits for the channel, and the send waits for the block.
func TestChannelCodeSendDoesNotDeadlockWithProjectDeletion(t *testing.T) {
	st, ctx := blockOrderStore(t)
	assertBlockCascadeFiresFirst(t, st, ctx)

	for _, c := range []struct {
		name   string
		delete func(w blockOrderWorld) error
	}{
		{"DeleteProject", func(w blockOrderWorld) error { return w.st.deleteProjectOnce(w.ctx, w.org, w.project) }},
		{"DeleteOrganization", func(w blockOrderWorld) error { return w.st.deleteOrganizationOnce(w.ctx, w.org) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newBlockOrderWorld(t, st, ctx, c.name)
			deleted := make(chan error, 1)
			var waited bool
			var waitErr error
			phoneChannelCodeLocked = func(context.Context) {
				go func() { deleted <- c.delete(w) }()
				waited, waitErr = waitForAnyLockWaiter(st, ctx)
			}
			t.Cleanup(func() { phoneChannelCodeLocked = nil })
			_, code, serr := st.SendChannelVerificationCode(ctx, w.channel, w.admin, w.charge())
			phoneChannelCodeLocked = nil
			derr := <-deleted
			if waitErr != nil || !waited {
				t.Fatalf("the deletion never waited on a lock (%v): the interleaving was not forced", waitErr)
			}
			if isDeadlock(serr) || isDeadlock(derr) {
				t.Fatalf("40P01: send %v; %s %v", serr, c.name, derr)
			}
			if serr != nil || code == "" {
				t.Fatalf("the send, which held the project first: %v", serr)
			}
			if derr != nil {
				t.Fatalf("%s after the send: %v", c.name, derr)
			}
			var left int
			if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM projects WHERE id = $1`, w.project).Scan(&left); err != nil || left != 0 {
				t.Fatalf("the project is still there (%d): %v", left, err)
			}
		})
	}
}

// Every other locker of a block that holds nothing before it — a project's charge (its own test SMS,
// a reply on its route key: ReservePhoneQuota), the record of a code's refusal under the project's
// limit, and reencrypt's rewrite of a block — takes the project's row first as well. None of them can
// close a cycle with nothing held before the block, so this is the rule itself, observed: while
// another transaction holds the project's row FOR UPDATE, as a deletion does, each waits for that
// row instead of going straight to the block.
func TestProjectBlockLockersWaitForTheProjectRowFirst(t *testing.T) {
	w := newProjectTelephonyWorld(t)
	w.instance(t, twilioTS(true, tsAuthToken))
	if err := w.save(w.project, twilioBlockPT(true, tsAuthToken), domain.TelephonySaveOptions{ConfirmUnroutable: true}); err != nil {
		t.Fatal(err)
	}
	month, err := phoneQuotaMonthTx(w.ctx, w.st.pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		run  func() error
	}{
		{"a project's charge", func() error {
			return w.st.ReservePhoneQuota(w.ctx, &domain.PhoneQuotaCharge{ProjectID: w.project, Kind: domain.PhoneQuotaSMSSegments, Amount: 1})
		}},
		{"a refusal's record", func() error {
			w.st.recordPhoneQuotaRefusal(w.ctx, &domain.PhoneQuotaExceededError{Scope: domain.PhoneQuotaScopeProject,
				ProjectID: w.project, Kind: domain.PhoneQuotaSMSSegments, Used: 1, Limit: 1, Month: month})
			return nil
		}},
		{"reencrypt's rewrite", func() error {
			_, err := w.st.reencryptProjectTelephonyOnce(w.ctx, w.project)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			holder, err := w.st.pool.Begin(w.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(w.ctx) }()
			var pid int
			if err := holder.QueryRow(w.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if _, err := holder.Exec(w.ctx, `SELECT 1 FROM projects WHERE id = $1 FOR UPDATE`, w.project); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- c.run() }()
			deadline := time.Now().Add(10 * time.Second)
			for {
				select {
				case err := <-done:
					t.Fatalf("finished while the project's row was held (%v): it went to the block without the project", err)
				default:
				}
				var n int
				if err := w.st.pool.QueryRow(w.ctx, `SELECT count(*) FROM pg_stat_activity
					 WHERE wait_event_type = 'Lock' AND $1 = ANY (pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("neither finished nor waited for the project's row")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err := holder.Rollback(w.ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("after the project's row was let go: %v", err)
			}
		})
	}
}
