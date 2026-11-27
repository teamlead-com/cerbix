package store

import (
	"crypto/rand"
	"errors"
	"math/big"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-047 / NFR-040 (func-channel-config-bounds.md §3 D5; §5 I9): the store's side of an identity
// too large for the index of (oidc_issuer, oidc_sub). Both upserts answer ErrOIDCIdentityTooLong
// when the claim of a legacy user or the insert overflows it, and the transaction writes nothing.
//
// The values are random over the 66 characters a URL path takes unescaped, so they are
// incompressible: PostgreSQL compresses an index entry (pglz or lz4) before it judges its size, and a
// repeated character would fit — an issuer of 3,000 'a' and a subject of 250 'b' fit the index.

// fcoUnreserved is the alphabet of every random value: what a URL path holds unescaped (RFC 3986).
const fcoUnreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"

// fcoRandom is exactly n random bytes of fcoUnreserved.
func fcoRandom(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	for i := range b {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(fcoUnreserved))))
		if err != nil {
			t.Fatal(err)
		}
		b[i] = fcoUnreserved[k.Int64()]
	}
	return string(b)
}

// fcoIssuer is an issuer of exactly n bytes, incompressible after its scheme and host.
func fcoIssuer(t *testing.T, n int) string {
	t.Helper()
	const prefix = "https://idp.example/"
	return prefix + fcoRandom(t, n-len(prefix))
}

// I9 (c)'s sizes. Measured on PostgreSQL 16 (TimescaleDB 2.17.2-pg16 with lz4, postgres:16-alpine
// with pglz — the same in both) by inserting random fcoUnreserved values into a copy of the index:
// under an issuer of 2,500 such bytes the longest subject that fits is 188 bytes (a btree entry
// holds at most 2,704 bytes: 8 of tuple header, 4 + 2,500 of issuer, the subject with its header,
// aligned). So a 36-byte subject fits with 150 bytes to spare and a 250-byte one — under FR-046's
// 255 — overflows by about 60. The issuer is over domain.OIDCIssuerMaxBytes, as I9 (c) requires.
const (
	fcoBetweenIssuerBytes = 2500
	fcoShortSubjectBytes  = 36
	fcoLongSubjectBytes   = 250
	fcoHugeIssuerBytes    = 3000 // I9 (a), (b): no subject fits
	// Over the 8,191 bytes of an index tuple: the overflow is raised without a constraint's name.
	fcoOverTupleIssuerBytes = 10000
)

func (s *Store) fcoUserRow(t *testing.T, sub string) (row string, n int) {
	t.Helper()
	if err := s.pool.QueryRow(t.Context(),
		`SELECT coalesce(string_agg(to_jsonb(u)::text, ','), ''), count(*) FROM users u WHERE oidc_sub = $1`, sub).Scan(&row, &n); err != nil {
		t.Fatal(err)
	}
	return row, n
}

// TestFR047OIDCUpsertsRefuseAnIdentityTooLongForTheIndex pins D5 in the store, in I9's three
// settings: (a) a first sign-in under an issuer of 3,000 incompressible bytes writes no row; (b) the
// claim of a legacy row under that issuer leaves the row unchanged; (c) under an issuer between the
// limit and the index's capacity a short subject is stored and found again, and a 250-byte one is
// refused.
func TestFR047OIDCUpsertsRefuseAnIdentityTooLongForTheIndex(t *testing.T) {
	st, ctx := outboxTestStore(t)
	huge := fcoIssuer(t, fcoHugeIssuerBytes)

	t.Run("first sign-in under a 3,000-byte issuer", func(t *testing.T) {
		// 3,000 bytes overflow the btree's third of a page, which names the index; 10,000 overflow
		// the index tuple itself, where PostgreSQL names no constraint (D5: recognised without it).
		for _, iss := range []string{huge, fcoIssuer(t, fcoOverTupleIssuerBytes)} {
			for _, kind := range []string{"human", "machine"} {
				sub := kind + "-" + fcoRandom(t, 30)
				var err error
				if kind == "human" {
					_, _, err = st.UpsertHumanUserByOIDCIdentity(ctx, iss, sub, "h@example.com", "H")
				} else {
					_, err = st.UpsertMachineUserByOIDCIdentity(ctx, iss, sub, "m@clients", "M")
				}
				if !errors.Is(err, ErrOIDCIdentityTooLong) {
					t.Fatalf("%s upsert under a %d-byte issuer: err = %v, want ErrOIDCIdentityTooLong", kind, len(iss), err)
				}
				if _, n := st.fcoUserRow(t, sub); n != 0 {
					t.Fatalf("a refused %s upsert wrote %d rows", kind, n)
				}
			}
		}
	})

	t.Run("legacy row under a 3,000-byte issuer", func(t *testing.T) {
		for _, kind := range []string{"human", "machine"} {
			sub := "legacy-" + kind + "-" + fcoRandom(t, 30)
			if _, err := st.pool.Exec(ctx, `INSERT INTO users (oidc_issuer, oidc_sub, email, display_name, kind)
				VALUES (NULL, $1, $2, 'Old', $3)`, sub, kind+"-legacy@example.com", kind); err != nil {
				t.Fatal(err)
			}
			before, _ := st.fcoUserRow(t, sub)
			if _, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, huge, sub, "new@example.com", "New"); !errors.Is(err, ErrOIDCIdentityTooLong) {
				t.Fatalf("human upsert claiming a legacy %s: err = %v, want ErrOIDCIdentityTooLong", kind, err)
			}
			if _, err := st.UpsertMachineUserByOIDCIdentity(ctx, huge, sub, "new@clients", "New"); !errors.Is(err, ErrOIDCIdentityTooLong) {
				t.Fatalf("machine upsert claiming a legacy %s: err = %v, want ErrOIDCIdentityTooLong", kind, err)
			}
			after, n := st.fcoUserRow(t, sub)
			if n != 1 || after != before {
				t.Fatalf("a refused claim changed the legacy %s row:\nbefore %s\nafter  %s", kind, before, after)
			}
			var issuerIsNull bool
			if err := st.pool.QueryRow(ctx, `SELECT oidc_issuer IS NULL FROM users WHERE oidc_sub = $1`, sub).Scan(&issuerIsNull); err != nil || !issuerIsNull {
				t.Fatalf("the legacy %s row has an issuer after a refused claim (err %v)", kind, err)
			}
		}
	})

	t.Run("an issuer between the limit and the index's capacity", func(t *testing.T) {
		between := fcoIssuer(t, fcoBetweenIssuerBytes)
		if len(between) <= domain.OIDCIssuerMaxBytes {
			t.Fatal("the issuer is not over the limit")
		}
		hShort, mShort := fcoRandom(t, fcoShortSubjectBytes), fcoRandom(t, fcoShortSubjectBytes)
		hu, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, between, hShort, "h@example.com", "H")
		if err != nil {
			t.Fatalf("human upsert of a short subject: %v", err)
		}
		mu, err := st.UpsertMachineUserByOIDCIdentity(ctx, between, mShort, "m@clients", "M")
		if err != nil {
			t.Fatalf("machine upsert of a short subject: %v", err)
		}
		// The stored users sign in again: their entries fit.
		again, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, between, hShort, "h2@example.com", "H2")
		if err != nil || again.ID != hu.ID || again.Email != "h2@example.com" {
			t.Fatalf("stored human again: %+v %v", again, err)
		}
		mAgain, err := st.UpsertMachineUserByOIDCIdentity(ctx, between, mShort, "m2@clients", "M2")
		if err != nil || mAgain.ID != mu.ID || mAgain.Email != "m2@clients" {
			t.Fatalf("stored machine again: %+v %v", mAgain, err)
		}

		long := fcoRandom(t, fcoLongSubjectBytes)
		if !domain.OIDCSubjectStorable(long) {
			t.Fatal("the long subject is over FR-046's bound: the test would prove FR-046, not FR-047")
		}
		if _, _, err := st.UpsertHumanUserByOIDCIdentity(ctx, between, long, "h@example.com", "H"); !errors.Is(err, ErrOIDCIdentityTooLong) {
			t.Fatalf("human upsert of a %d-byte subject: err = %v, want ErrOIDCIdentityTooLong", len(long), err)
		}
		if _, err := st.UpsertMachineUserByOIDCIdentity(ctx, between, long, "m@clients", "M"); !errors.Is(err, ErrOIDCIdentityTooLong) {
			t.Fatalf("machine upsert of a %d-byte subject: err = %v, want ErrOIDCIdentityTooLong", len(long), err)
		}
		if _, n := st.fcoUserRow(t, long); n != 0 {
			t.Fatalf("a refused upsert wrote %d rows", n)
		}
		for _, sub := range []string{hShort, mShort} {
			if _, n := st.fcoUserRow(t, sub); n != 1 {
				t.Fatalf("users under a short subject = %d, want 1", n)
			}
		}
	})
}
