package store

import (
	"crypto/rand"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-046 / NFR-039 (func-field-bounds.md §3 D2, D4, D5; §4.1): the store's side of the three machine
// fields — every writer of heartbeats.msg cuts the message, the two OIDC upserts refuse a NEW user
// whose subject is over the limit (the machine upsert without attempting the insert), and the lookup
// of an open incident by external key takes a second form.

func fbmText(t *testing.T, n int) string {
	t.Helper()
	alphabet := []rune("abcdefghijklmnopqrstuvwxyz0123456789абвгдежзийклмнопрстуфхцчшщ日本語文字列漢字仮名😀😃😄😁😆😅")
	var b strings.Builder
	for i := 0; i < n; i++ {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			t.Fatal(err)
		}
		b.WriteRune(alphabet[k.Int64()])
	}
	return b.String()
}

func storedMsg(t *testing.T, st *Store, monitorID string, ts time.Time) string {
	t.Helper()
	var m string
	if err := st.pool.QueryRow(t.Context(), `SELECT msg FROM heartbeats WHERE monitor_id = $1 AND ts = $2`, monitorID, ts).Scan(&m); err != nil {
		t.Fatalf("read heartbeat: %v", err)
	}
	return m
}

// TestFR046HeartbeatWritersCutTheMessage: each writer of heartbeats.msg stores a message over
// CheckMessageMax as its first 1,999 characters and "…", and one of exactly CheckMessageMax — white
// space at its ends included — byte for byte (I6, I8).
func TestFR046HeartbeatWritersCutTheMessage(t *testing.T) {
	st, ctx := outboxTestStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	newMon := func(typ domain.MonitorType, token string) domain.Monitor {
		m := domain.Monitor{ProjectID: proj.ID, Name: "m", Type: typ, IntervalSeconds: 60, FailureThreshold: 1,
			RecoveryThreshold: 1, Enabled: true}
		if typ == domain.MonitorPush {
			m.PushToken = token
		} else {
			m.Target = "https://example.com/health"
		}
		mon, err := st.CreateMonitor(ctx, m)
		if err != nil {
			t.Fatalf("create monitor: %v", err)
		}
		return mon
	}
	long := fbmText(t, 100000)
	wantLong := string([]rune(long)[:1999]) + "…"
	exact := " " + fbmText(t, 1998) + " " // 2,000 characters with white space at both ends: kept as is
	if utf8.RuneCountInString(exact) != domain.CheckMessageMax {
		t.Fatal("fixture is not CheckMessageMax characters")
	}

	type writer struct {
		name  string
		write func(t *testing.T, msg string) (monitorID string, ts time.Time)
	}
	writers := []writer{
		{"InsertHeartbeat", func(t *testing.T, msg string) (string, time.Time) {
			m := newMon(domain.MonitorHTTP, "")
			ts := time.Now().UTC().Truncate(time.Microsecond)
			if err := st.InsertHeartbeat(ctx, domain.Heartbeat{MonitorID: m.ID, Ts: ts, Msg: msg}); err != nil {
				t.Fatal(err)
			}
			return m.ID, ts
		}},
		{"RecordScheduledResult", func(t *testing.T, msg string) (string, time.Time) {
			m := newMon(domain.MonitorHTTP, "")
			ts := time.Now().UTC().Truncate(time.Microsecond)
			o, err := st.RecordScheduledResult(ctx, domain.Heartbeat{MonitorID: m.ID, Ts: ts, Up: false, Msg: msg,
				ExecutionRevision: m.ExecutionRevision})
			if err != nil || !o.Inserted || o.Cur != domain.StatusDown {
				t.Fatalf("scheduled result: %+v err=%v, want inserted and down", o, err)
			}
			return m.ID, ts
		}},
		{"RecordPushResult", func(t *testing.T, msg string) (string, time.Time) {
			m := newMon(domain.MonitorPush, "cbxp_fbm_"+fbmText(t, 8))
			ts := time.Now().UTC().Truncate(time.Microsecond)
			o, err := st.RecordPushResult(ctx, m.ID, false, msg, ts, time.Time{})
			if err != nil || !o.Inserted || o.Cur != domain.StatusDown {
				t.Fatalf("push result: %+v err=%v, want inserted and down", o, err)
			}
			return m.ID, ts
		}},
		{"RecordHistoricalResults", func(t *testing.T, msg string) (string, time.Time) {
			m := newMon(domain.MonitorHTTP, "")
			ts := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
			ins, sk, err := st.RecordHistoricalResults(ctx, []domain.Heartbeat{{MonitorID: m.ID, Ts: ts, Msg: msg}})
			if err != nil || ins != 1 || sk != 0 {
				t.Fatalf("backfill: inserted %d skipped %d err=%v", ins, sk, err)
			}
			return m.ID, ts
		}},
	}
	for _, w := range writers {
		t.Run(w.name, func(t *testing.T) {
			id, ts := w.write(t, long)
			if got := storedMsg(t, st, id, ts); got != wantLong {
				t.Fatalf("long message stored with %d characters, want 1,999 + \"…\"", utf8.RuneCountInString(got))
			}
			id, ts = w.write(t, exact)
			if got := storedMsg(t, st, id, ts); got != exact {
				t.Fatalf("a message of exactly %d characters changed (%d characters stored)", domain.CheckMessageMax,
					utf8.RuneCountInString(got))
			}
		})
	}
}

// subjectBytes is a subject of exactly n bytes of three-byte characters and ASCII.
func subjectBytes(n int) string {
	s := strings.Repeat("語", n/3)
	return s + strings.Repeat("a", n-len(s))
}

func (s *Store) usersUnderSubject(t *testing.T, sub string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(t.Context(), `SELECT count(*) FROM users WHERE oidc_sub = $1`, sub).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestFR046OIDCUpsertsRefuseANewLongSubject pins D5 in the store: a subject over
// OIDCSubjectMaxBytes with no stored user is ErrOIDCSubjectTooLong from both upserts and writes no
// row — for 100,000 random bytes too, which an attempted insert would overflow the index with; one of
// 255 bytes is created; a user stored under a longer subject is found and refreshed as today, and the
// machine upsert still refuses a stored human.
func TestFR046OIDCUpsertsRefuseANewLongSubject(t *testing.T) {
	st, ctx := outboxTestStore(t)
	const iss = "https://idp.example"

	for _, sub := range []string{subjectBytes(256), fbmText(t, 40000)} {
		if _, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, iss, sub, "h@example.com", "H"); !errors.Is(err, ErrOIDCSubjectTooLong) {
			t.Fatalf("human upsert of a %d-byte subject: err = %v, want ErrOIDCSubjectTooLong", len(sub), err)
		}
		if _, err := st.UpsertMachineUserByOIDCIdentity(ctx, iss, sub, "m@clients", "M"); !errors.Is(err, ErrOIDCSubjectTooLong) {
			t.Fatalf("machine upsert of a %d-byte subject: err = %v, want ErrOIDCSubjectTooLong", len(sub), err)
		}
		if n := st.usersUnderSubject(t, sub); n != 0 {
			t.Fatalf("a refused upsert wrote %d rows", n)
		}
	}

	h255, m255 := subjectBytes(255), "m"+subjectBytes(254)
	if u, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, iss, h255, "h@example.com", "H"); err != nil || u.ID == "" {
		t.Fatalf("human upsert of a 255-byte subject: %v", err)
	}
	if u, err := st.UpsertMachineUserByOIDCIdentity(ctx, iss, m255, "m@clients", "M"); err != nil || u.Kind != domain.UserKindMachine {
		t.Fatalf("machine upsert of a 255-byte subject: %+v %v", u, err)
	}

	// Users stored before the change under 1,000-byte subjects.
	hOld, mOld := "h"+subjectBytes(999), "m"+subjectBytes(999)
	for _, r := range []struct{ sub, kind string }{{hOld, "human"}, {mOld, "machine"}} {
		if _, err := st.pool.Exec(ctx, `INSERT INTO users (oidc_issuer, oidc_sub, email, display_name, kind)
			VALUES ($1, $2, $3, 'Old', $4)`, iss, r.sub, r.kind+"-old@example.com", r.kind); err != nil {
			t.Fatal(err)
		}
	}
	u, flip, err := st.UpsertHumanUserByOIDCIdentity(ctx, iss, hOld, "new-h@example.com", "New H")
	if err != nil || u.Email != "new-h@example.com" || u.DisplayName != "New H" || flip.Flipped {
		t.Fatalf("stored human with a long subject: %+v %+v %v", u, flip, err)
	}
	m, err := st.UpsertMachineUserByOIDCIdentity(ctx, iss, mOld, "new-m@clients", "New M")
	if err != nil || m.Email != "new-m@clients" || m.DisplayName != "New M" || m.Kind != domain.UserKindMachine {
		t.Fatalf("stored machine with a long subject: %+v %v", m, err)
	}
	if _, err := st.UpsertMachineUserByOIDCIdentity(ctx, iss, hOld, "x@clients", "X"); !errors.Is(err, ErrSubjectIsHuman) {
		t.Fatalf("machine upsert over a stored human with a long subject: err = %v, want ErrSubjectIsHuman", err)
	}
	if st.usersUnderSubject(t, hOld) != 1 || st.usersUnderSubject(t, mOld) != 1 {
		t.Fatal("a long-subject sign-in duplicated its user")
	}
	// A human sign-in over a stored machine with a long subject flips it, as for any subject.
	u, flip, err = st.UpsertHumanUserByOIDCIdentity(ctx, iss, mOld, "p@example.com", "P")
	if err != nil || !flip.Flipped || u.Kind != domain.UserKindHuman {
		t.Fatalf("human over a stored long-subject machine: %+v %+v %v", u, flip, err)
	}
}

// TestFR046FindOpenIncidentByExternalKeyTakesASecondForm pins D4's lookup in the store: the second
// form is a candidate only when given.
func TestFR046FindOpenIncidentByExternalKeyTakesASecondForm(t *testing.T) {
	st, ctx := outboxTestStore(t)
	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	who, err := st.CreateLocalUser(ctx, "who@example.com", "Who", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	raw := strings.Repeat("k", 1000) // stored raw, as before FR-046
	inc, err := st.CreateIncidentByPrincipal(ctx, domain.Incident{ProjectID: proj.ID, Title: "t",
		Status: domain.IncidentInvestigating, Impact: domain.ImpactMinor, Source: domain.SourceAPI, ExternalKey: raw},
		domain.ImpactBasisAlertmanager, "b", who.ID, AuditActor{ActorUserID: who.ID, Label: "who"})
	if err != nil {
		t.Fatal(err)
	}
	hashed, legacy := domain.AlertmanagerKeys(raw)
	if legacy != raw {
		t.Fatal("a 1,000-character key has no second form")
	}
	if _, err := st.FindOpenIncidentByExternalKey(ctx, proj.ID, hashed, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the hashed form alone found the raw-key incident: %v", err)
	}
	got, err := st.FindOpenIncidentByExternalKey(ctx, proj.ID, hashed, legacy)
	if err != nil || got.ID != inc.ID {
		t.Fatalf("both forms: %+v %v, want the raw-key incident", got, err)
	}
}
