package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// iter-0220 § 7 "Not done" item 3: the two writers of a person's own rows that met DeleteUser in the
// other order. DeleteUser locks the user FOR UPDATE and then, deleting it, cascades into the
// person's reset tokens and recovery codes. ResetPasswordWithToken used to lock its token first and
// the user second (its UPDATE of the password); ReplaceRecoveryCodes its old codes first and the user
// second (the FOR KEY SHARE of the new codes' foreign key). A deletion that took the user in between
// waited for the token or the codes while the writer waited for the user (40P01). Both writers now
// take the user row first.
//
// Each case forces that interleaving with forceDeletionRace (lock_order_internal_test.go): a HOLDER
// locks the user FOR UPDATE; deleteUserOnce queues behind it first; the writer takes its early locks
// and queues behind the deletion for the user (fixed, it queues at the user, holding nothing); the
// holder lets go. deleteUserOnce is DeleteUser's one-pass body, and neither writer is a retrying door,
// so no retry can turn the case green; assertNoDeadlockRetry checks that nothing retried anyway.

// holdUser is the holder's row: the person, FOR UPDATE, as DeleteUser takes it.
func holdUser(userID string) lockOrderHold {
	return lockOrderHold{`SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, userID}
}

// raceUserDeletion runs one forced race of deleteUserOnce (queued first) against writer, and fails
// on a 40P01 from either side or on any retry.
func raceUserDeletion(t *testing.T, st *Store, ctx context.Context, userID string,
	writer func(ctx context.Context) error) (writerErr error) {
	t.Helper()
	attempts := countAttempts(t, st)
	werr, derr := forceDeletionRace(t, st, ctx, holdUser(userID),
		func(ctx context.Context) error { return st.deleteUserOnce(ctx, userID, fixtureActor) }, writer)
	assertNoDeadlockRetry(t, attempts)
	if isDeadlock(werr) || isDeadlock(derr) {
		t.Fatalf("40P01: writer %v; DeleteUser %v", werr, derr)
	}
	if derr != nil {
		t.Fatalf("DeleteUser: %v", derr)
	}
	return werr
}

func userRaceCtx(t *testing.T) (*Store, context.Context) {
	t.Helper()
	st, _ := serviceSchemaStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return st, ctx
}

// TestPasswordResetDoesNotDeadlockWithDeleteUser: a reset that meets the deletion of its person
// waits for it holding nothing, and then answers ErrNotFound — what a reset of a person deleted
// before it answers — while the deletion commits. A reset ahead of the deletion completes, and the
// deletion then removes the person.
func TestPasswordResetDoesNotDeadlockWithDeleteUser(t *testing.T) {
	t.Run("deletion first", func(t *testing.T) {
		st, ctx := userRaceCtx(t)
		u := phoneUser(t, st, ctx, "reset-race@example.com")
		if err := st.CreatePasswordResetToken(ctx, u, HashToken("reset-race"), time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		werr := raceUserDeletion(t, st, ctx, u, func(ctx context.Context) error {
			_, err := st.ResetPasswordWithToken(ctx, HashToken("reset-race"), "new-hash")
			return err
		})
		if !errors.Is(werr, ErrNotFound) {
			t.Fatalf("a reset after its person's deletion answered %v, want ErrNotFound", werr)
		}
		if n := countRows(t, st, ctx, `SELECT count(*) FROM users WHERE id = $1`, u); n != 0 {
			t.Fatalf("the person is still there")
		}
		if n := countRows(t, st, ctx, `SELECT count(*) FROM password_reset_tokens WHERE user_id = $1`, u); n != 0 {
			t.Fatalf("%d reset tokens outlived their person", n)
		}
	})
	t.Run("reset first", func(t *testing.T) {
		st, ctx := userRaceCtx(t)
		u := phoneUser(t, st, ctx, "reset-ahead@example.com")
		if err := st.CreatePasswordResetToken(ctx, u, HashToken("reset-ahead"), time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		var uid string
		attempts := countAttempts(t, st)
		rerr, derr := forceDeletionRace(t, st, ctx, holdUser(u),
			func(ctx context.Context) (err error) {
				uid, err = st.ResetPasswordWithToken(ctx, HashToken("reset-ahead"), "new-hash")
				return err
			},
			func(ctx context.Context) error { return st.deleteUserOnce(ctx, u, fixtureActor) })
		assertNoDeadlockRetry(t, attempts)
		if rerr != nil || uid != u {
			t.Fatalf("a reset ahead of the deletion answered (%q, %v), want (%q, nil)", uid, rerr, u)
		}
		if derr != nil {
			t.Fatalf("DeleteUser after a reset: %v", derr)
		}
		if n := countRows(t, st, ctx, `SELECT count(*) FROM users WHERE id = $1`, u); n != 0 {
			t.Fatalf("the person is still there")
		}
	})
	// The token stays single-use with the user locked before it: two resets with one token, both
	// queued at the user, the second behind the first. The first sets its password; the second finds
	// the token used and changes nothing.
	t.Run("two resets with one token", func(t *testing.T) {
		st, ctx := userRaceCtx(t)
		u := phoneUser(t, st, ctx, "reset-twice@example.com")
		if err := st.CreatePasswordResetToken(ctx, u, HashToken("reset-twice"), time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		reset := func(hash string) func(ctx context.Context) error {
			return func(ctx context.Context) error {
				_, err := st.ResetPasswordWithToken(ctx, HashToken("reset-twice"), hash)
				return err
			}
		}
		second, first := forceDeletionRace(t, st, ctx, holdUser(u), reset("first-hash"), reset("second-hash"))
		if first != nil || !errors.Is(second, ErrNotFound) {
			t.Fatalf("two resets with one token answered (%v, %v), want (nil, ErrNotFound)", first, second)
		}
		if got := passwordHash(t, st, ctx, u); got != "first-hash" {
			t.Fatalf("password hash %q, want the first reset's", got)
		}
	})
}

// TestRecoveryCodeReplacementDoesNotDeadlockWithDeleteUser: a replacement of recovery codes that
// meets the deletion of its person waits for it holding nothing, and then fails on the new codes'
// foreign key (23503, "store: insert recovery code") — what a replacement for a person deleted before
// it answers — while the deletion commits. A replacement ahead of the deletion completes, and the
// deletion then removes the person and every code.
func TestRecoveryCodeReplacementDoesNotDeadlockWithDeleteUser(t *testing.T) {
	seed := func(t *testing.T, st *Store, ctx context.Context, email string) string {
		t.Helper()
		u := phoneUser(t, st, ctx, email)
		if err := st.ReplaceRecoveryCodes(ctx, u, []string{HashToken("old-a"), HashToken("old-b")}); err != nil {
			t.Fatal(err)
		}
		return u
	}
	fresh := []string{HashToken("new-a"), HashToken("new-b")}
	t.Run("deletion first", func(t *testing.T) {
		st, ctx := userRaceCtx(t)
		u := seed(t, st, ctx, "codes-race@example.com")
		werr := raceUserDeletion(t, st, ctx, u, func(ctx context.Context) error {
			return st.ReplaceRecoveryCodes(ctx, u, fresh)
		})
		var pgErr *pgconn.PgError
		if !errors.As(werr, &pgErr) || pgErr.Code != "23503" || !strings.HasPrefix(werr.Error(), "store: insert recovery code:") {
			t.Fatalf("a replacement after its person's deletion answered %v, want the foreign key's 23503 from the insert", werr)
		}
		if n := countRows(t, st, ctx, `SELECT count(*) FROM totp_recovery_codes WHERE user_id = $1`, u); n != 0 {
			t.Fatalf("%d recovery codes outlived their person", n)
		}
	})
	t.Run("replacement first", func(t *testing.T) {
		st, ctx := userRaceCtx(t)
		u := seed(t, st, ctx, "codes-ahead@example.com")
		attempts := countAttempts(t, st)
		rerr, derr := forceDeletionRace(t, st, ctx, holdUser(u),
			func(ctx context.Context) error { return st.ReplaceRecoveryCodes(ctx, u, fresh) },
			func(ctx context.Context) error { return st.deleteUserOnce(ctx, u, fixtureActor) })
		assertNoDeadlockRetry(t, attempts)
		if rerr != nil {
			t.Fatalf("a replacement ahead of the deletion: %v", rerr)
		}
		if derr != nil {
			t.Fatalf("DeleteUser after a replacement: %v", derr)
		}
		if n := countRows(t, st, ctx, `SELECT count(*) FROM totp_recovery_codes WHERE user_id = $1`, u); n != 0 {
			t.Fatalf("%d recovery codes outlived their person", n)
		}
	})
}

// iter-0227 "Defects found outside the task" item 6: two replacements of one person's recovery codes
// at once must leave ONE complete set — the later commit's — not both. A replacement deletes the old
// set and inserts its own; when the second replacement's DELETE takes its snapshot before the first
// commits, it cannot see the codes the first inserted, and both sets survive.
//
// The interleaving is forced with forceDeletionRace: a HOLDER locks the person's old code rows FOR
// UPDATE; the first replacement queues behind it at its DELETE and the second queues after it — on
// the old rows too while replacements of one person run side by side, at the person's row once they
// are serialized. Then the holder lets go. Neither call retries; assertNoDeadlockRetry checks that
// nothing retried anyway.
func TestConcurrentRecoveryCodeReplacementsLeaveOneSet(t *testing.T) {
	st, ctx := userRaceCtx(t)
	u := phoneUser(t, st, ctx, "codes-twice@example.com")
	if err := st.ReplaceRecoveryCodes(ctx, u, []string{HashToken("old-a"), HashToken("old-b")}); err != nil {
		t.Fatal(err)
	}
	firstSet := []string{HashToken("first-a"), HashToken("first-b")}
	secondSet := []string{HashToken("second-a"), HashToken("second-b")}
	hold := lockOrderHold{
		`SELECT count(*) FROM (SELECT 1 FROM totp_recovery_codes WHERE user_id = $1 FOR UPDATE) held`, u}
	attempts := countAttempts(t, st)
	second, first := forceDeletionRace(t, st, ctx, hold,
		func(ctx context.Context) error { return st.ReplaceRecoveryCodes(ctx, u, firstSet) },
		func(ctx context.Context) error { return st.ReplaceRecoveryCodes(ctx, u, secondSet) })
	assertNoDeadlockRetry(t, attempts)
	if first != nil || second != nil {
		t.Fatalf("two replacements answered (%v, %v), want (nil, nil)", first, second)
	}
	rows, err := st.pool.Query(ctx, `SELECT code_hash FROM totp_recovery_codes WHERE user_id = $1 ORDER BY code_hash`, u)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			t.Fatal(err)
		}
		got = append(got, h)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{secondSet[0]: true, secondSet[1]: true}
	if len(got) != len(want) || !want[got[0]] || !want[got[1]] {
		labels := map[string]string{firstSet[0]: "first-a", firstSet[1]: "first-b",
			secondSet[0]: "second-a", secondSet[1]: "second-b", HashToken("old-a"): "old-a", HashToken("old-b"): "old-b"}
		named := make([]string, 0, len(got))
		for _, h := range got {
			named = append(named, labels[h])
		}
		t.Fatalf("after two concurrent replacements the person holds %d codes %v, want exactly the later commit's set [second-a second-b]",
			len(got), named)
	}
}

// The replacement's FOR NO KEY UPDATE of the person keeps iter-0220's order — the person before the
// codes — so it closes no cycle with the other writers of a person's codes: EnableTOTP and
// DisableTOTP (the person, then the codes) and a sign-in's consumption of a code (the code row
// alone). Each pair is forced both ways with forceDeletionRace: the first writer queues behind a
// holder of the row both need first, the second queues after it, then the holder lets go.
func TestRecoveryCodeReplacementDoesNotDeadlockWithTOTPWriters(t *testing.T) {
	fresh := []string{HashToken("fresh-a"), HashToken("fresh-b")}
	type writer struct {
		name string
		hold func(u string) lockOrderHold
		run  func(st *Store, u string) func(ctx context.Context) error
	}
	enrolled := func(t *testing.T, st *Store, ctx context.Context, email string) string {
		t.Helper()
		u := phoneUser(t, st, ctx, email)
		if err := st.SetTOTPSecret(ctx, u, "JBSWY3DPEHPK3PXP"); err != nil {
			t.Fatal(err)
		}
		if err := st.ReplaceRecoveryCodes(ctx, u, []string{HashToken("old-a"), HashToken("old-b")}); err != nil {
			t.Fatal(err)
		}
		return u
	}
	holdCode := func(u string) lockOrderHold {
		return lockOrderHold{`SELECT count(*) FROM (SELECT 1 FROM totp_recovery_codes WHERE user_id = $1 FOR UPDATE) held`, u}
	}
	for _, w := range []writer{
		{"EnableTOTP", holdUser, func(st *Store, u string) func(ctx context.Context) error {
			return func(ctx context.Context) error {
				return st.EnableTOTP(ctx, u, "JBSWY3DPEHPK3PXP", []string{HashToken("enable-a")})
			}
		}},
		{"DisableTOTP", holdUser, func(st *Store, u string) func(ctx context.Context) error {
			return func(ctx context.Context) error { return st.DisableTOTP(ctx, u) }
		}},
		{"ConsumeRecoveryCode", holdCode, func(st *Store, u string) func(ctx context.Context) error {
			return func(ctx context.Context) error {
				_, err := st.ConsumeRecoveryCode(ctx, u, HashToken("old-a"))
				return err
			}
		}},
	} {
		for _, replacementFirst := range []bool{true, false} {
			order := w.name + " first"
			if replacementFirst {
				order = "replacement first"
			}
			t.Run(w.name+"/"+order, func(t *testing.T) {
				st, ctx := userRaceCtx(t)
				u := enrolled(t, st, ctx, "codes-"+strings.ToLower(w.name)+"@example.com")
				replace := func(ctx context.Context) error { return st.ReplaceRecoveryCodes(ctx, u, fresh) }
				first, second := w.run(st, u), replace
				if replacementFirst {
					first, second = replace, w.run(st, u)
				}
				attempts := countAttempts(t, st)
				secondErr, firstErr := forceDeletionRace(t, st, ctx, w.hold(u), first, second)
				assertNoDeadlockRetry(t, attempts)
				if isDeadlock(firstErr) || isDeadlock(secondErr) {
					t.Fatalf("40P01: first %v; second %v", firstErr, secondErr)
				}
				if firstErr != nil || secondErr != nil {
					t.Fatalf("the writers answered (%v, %v), want (nil, nil)", firstErr, secondErr)
				}
			})
		}
	}
}

// iter-0232 round 8, step 2 (P2-2): DeleteUser takes two rows of `users` — its actor's FOR KEY SHARE,
// so a deletion of the actor waits for the act, and the deleted person's FOR UPDATE. It took them in
// the order of its own steps: the actor first, then the person's channels, then the person. Two
// administrators deleting each other each held their own row and asked for the other's (40P01). Both
// rows are now one pass in ascending id order, after the person's channels (lock_order.go, "Rows of
// users"): the two deletions meet at the lower id, and the one that comes second finds its actor gone
// and answers what an act of a person deleted meanwhile answers, ActingUserGone (the API's 401), with
// nothing kept.
//
// The interleaving is forced: a holder locks one channel naming each person; each deletion queues at
// its person's channel — under the old order holding its actor's row — and the holder lets go. Both
// calls are the retrying door, DeleteUser: the store's attempt seam (countAttempts) sees the second
// run a 40P01 victim would get, and assertNoDeadlockRetry fails it.
func TestTwoAdministratorsDeletingEachOtherDoNotDeadlock(t *testing.T) {
	st, ctx := userRaceCtx(t)
	org, err := st.CreateOrganization(ctx, "mutual", "Mutual deletion")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "mutual-p", "Mutual deletion project")
	if err != nil {
		t.Fatal(err)
	}
	admins := map[string]string{}
	channels := []string{}
	for _, email := range []string{"admin-a@example.com", "admin-b@example.com"} {
		u := phoneUser(t, st, ctx, email)
		admins[email] = u
		if _, err := st.pool.Exec(ctx, `UPDATE users SET is_global_admin = true WHERE id = $1`, u); err != nil {
			t.Fatal(err)
		}
		var ch string
		if err := st.pool.QueryRow(ctx, `INSERT INTO notification_channels (project_id, type, name, recipient, recipient_user_id)
			 VALUES ($1, 'sms', $2, 'user', $3) RETURNING id::text`, proj.ID, "page "+email, u).Scan(&ch); err != nil {
			t.Fatal(err)
		}
		channels = append(channels, ch)
	}
	a, b := admins["admin-a@example.com"], admins["admin-b@example.com"]
	actorA := AuditActor{ActorUserID: a, Label: "admin-a@example.com"}
	actorB := AuditActor{ActorUserID: b, Label: "admin-b@example.com"}

	holder, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var pid int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SELECT 1 FROM notification_channels WHERE id = ANY($1::uuid[]) ORDER BY id FOR UPDATE`, channels); err != nil {
		t.Fatal(err)
	}
	attempts := countAttempts(t, st)
	type answer struct {
		deleter, deleted string
		err              error
	}
	done := make(chan error, 2)
	answers := make(chan answer, 2)
	for _, d := range []struct {
		actor   AuditActor
		deleted string
	}{{actorA, b}, {actorB, a}} {
		d := d
		go func() {
			err := st.DeleteUser(ctx, d.deleted, d.actor)
			answers <- answer{d.actor.Label, d.deleted, err}
			done <- err
		}()
	}
	if ok, err := waitForBlockedBy(st, ctx, pid, 2, done); err != nil || !ok {
		_ = holder.Rollback(ctx)
		t.Fatalf("the two deletions never both queued at their person's channel (%v): the interleaving was not forced", err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	got := []answer{<-answers, <-answers}
	for _, g := range got {
		t.Logf("%s deleting %s answered %v", g.deleter, g.deleted, g.err)
	}
	assertNoDeadlockRetry(t, attempts)
	var won, lost []answer
	for _, g := range got {
		switch {
		case g.err == nil:
			won = append(won, g)
		case isDeadlock(g.err):
			t.Fatalf("%s deleting the other answered 40P01: %v", g.deleter, g.err)
		case ActingUserGone(g.err):
			lost = append(lost, g)
		default:
			t.Fatalf("%s deleting the other answered %v, want nil or ActingUserGone", g.deleter, g.err)
		}
	}
	if len(won) != 1 || len(lost) != 1 {
		t.Fatalf("%d deletions succeeded and %d found their actor gone, want one of each", len(won), len(lost))
	}
	if n := countRows(t, st, ctx, `SELECT count(*) FROM users WHERE id = $1`, won[0].deleted); n != 0 {
		t.Fatalf("the winner's deletion of %s is not there", won[0].deleted)
	}
	if n := countRows(t, st, ctx, `SELECT count(*) FROM users WHERE id = $1`, lost[0].deleted); n != 1 {
		t.Fatalf("the loser's act stood: %s is gone", lost[0].deleted)
	}
	if n := countRows(t, st, ctx, `SELECT count(*) FROM audit_logs WHERE action = 'user.delete'`); n != 1 {
		t.Fatalf("%d user.delete rows, want the winner's one", n)
	}
}
