package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/fileprovider"
)

// FR-046 (docs/specs/func-field-bounds.md §4.1, D3, I1, I3, I8): a bundle's service description is
// judged when the bundle is applied — 500 characters, against the stored description by the three
// rules — and no longer at parse in bytes.

// descBundle is svcBundle with the service's description set (a YAML double-quoted scalar) or left
// out (omit).
func descBundle(desc string, omit bool) string {
	if omit {
		return svcBundle
	}
	return strings.Replace(svcBundle, "  checkout:\n    name: Checkout\n",
		"  checkout:\n    name: Checkout\n    description: "+yamlQuote(desc)+"\n", 1)
}

func decodeDesc(t *testing.T, desc string, omit bool) *fileprovider.DesiredProject {
	t.Helper()
	dp, err := fileprovider.Decode([]byte(descBundle(desc, omit)), config.ProviderScopeConfig{Type: "instance"})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	return dp
}

func applyDesc(st *Store, t *testing.T, dp *fileprovider.DesiredProject) (ApplyResult, error) {
	t.Helper()
	return st.ApplyFileManagedBundleForTest(t.Context(), "payments-bundle", dp, "/bundles/payments.yaml", time.Hour, 100, true)
}

func wantDescRefusal(t *testing.T, label string, err error) {
	t.Helper()
	var be *fileprovider.BundleError
	want := "domain_invalid [checkout]: description must be at most 500 characters"
	if !errors.As(err, &be) || be.Reason != fileprovider.ReasonDomainInvalid || err.Error() != want {
		t.Fatalf("%s: err = %v, want %q", label, err, want)
	}
}

type descState struct {
	desc     string
	hash     string
	revision int64
}

func readDesc(t *testing.T, st *Store) descState {
	t.Helper()
	var s descState
	if err := st.pool.QueryRow(t.Context(), `
		SELECT s.description, ms.spec_hash,
		       COALESCE((SELECT max(revision) FROM service_definition_revisions d WHERE d.service_id = s.id), 0)
		  FROM services s JOIN managed_services ms ON ms.service_id = s.id WHERE s.slug = 'checkout'`).
		Scan(&s.desc, &s.hash, &s.revision); err != nil {
		t.Fatalf("read service: %v", err)
	}
	return s
}

// I1 and I8 for a bundle: a new service's description of exactly 500 characters applies — four-byte
// characters included, 2,000 bytes, which the parse refused before (the intended difference of I8);
// 501 refuses the bundle with the existing error shape at apply and writes nothing; a description
// left out is empty, as before.
func TestFR046BundleNewServiceDescription(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	_, _ = seedTenant(t, st, ctx)

	_, err := applyDesc(st, t, decodeDesc(t, strings.Repeat("a", domain.ServiceDescriptionMax+1), false))
	wantDescRefusal(t, "a new description one over", err)
	var n int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM services`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused bundle wrote %d services (%v)", n, err)
	}

	four := strings.Repeat("𝄞", domain.ServiceDescriptionMax)
	if _, err := applyDesc(st, t, decodeDesc(t, four, false)); err != nil {
		t.Fatalf("500 four-byte characters refused: %v", err)
	}
	if got := readDesc(t, st); got.desc != four {
		t.Fatalf("stored %d characters", len([]rune(got.desc)))
	}
	if _, err := applyDesc(st, t, decodeDesc(t, "", true)); err != nil {
		t.Fatalf("description left out: %v", err)
	}
	if got := readDesc(t, st); got.desc != "" {
		t.Fatalf("a description left out stored %q, want empty", got.desc)
	}
}

// I3 for a bundle (D3): over a long stored description, a bundle that repeats it applies and keeps
// its bytes — and the hash is that of the stored bytes, so an apply of the same bundle again is a
// no-op; one with other white space at the ends keeps the stored bytes; one that changes it to
// another long one is refused and the last applied state stays; one within the limit applies.
func TestFR046BundleOldLongServiceDescription(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	_, _ = seedTenant(t, st, ctx)
	long := strings.Repeat("Ł", domain.ServiceDescriptionMax+40)
	other := strings.Repeat("Ж", domain.ServiceDescriptionMax+40)

	// An old row: applied short, then given the long description by SQL with the hash of a file that
	// declares it — what a bundle applied before the limit (or a row written by SQL) left behind.
	if _, err := applyDesc(st, t, decodeDesc(t, "short", false)); err != nil {
		t.Fatalf("seed apply: %v", err)
	}
	longFile := decodeDesc(t, long, false)
	if _, err := st.pool.Exec(ctx, `UPDATE services SET description = $1 WHERE slug = 'checkout'`, long); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE managed_services SET spec_hash = $1`, longFile.Services["checkout"].Hash); err != nil {
		t.Fatal(err)
	}
	before := readDesc(t, st)

	res, err := applyDesc(st, t, longFile)
	if err != nil {
		t.Fatalf("repeated as stored: %v", err)
	}
	if res.Services.NoOp != 1 {
		t.Fatalf("repeated as stored: %+v, want a no-op", res.Services)
	}
	if got := readDesc(t, st); got != before {
		t.Fatalf("repeated as stored changed the service: %+v → %+v", before, got)
	}

	// Other white space at the ends: rule 2 keeps the stored bytes, and the hash of the stored bytes
	// is the one recorded, so nothing is redefined.
	res, err = applyDesc(st, t, decodeDesc(t, "  "+long+"\t", false))
	if err != nil {
		t.Fatalf("other white space: %v", err)
	}
	if got := readDesc(t, st); got != before || res.Services.NoOp != 1 {
		t.Fatalf("other white space: %+v → %+v (%+v)", before, got, res.Services)
	}

	// Another long one: refused, nothing changes.
	_, err = applyDesc(st, t, decodeDesc(t, other, false))
	wantDescRefusal(t, "changed to another long description", err)
	if got := readDesc(t, st); got != before {
		t.Fatalf("a refused bundle changed the service: %+v → %+v", before, got)
	}

	// Within the limit: applies, the first change brings it in.
	if _, err := applyDesc(st, t, decodeDesc(t, "Checkout and payments", false)); err != nil {
		t.Fatalf("within the limit: %v", err)
	}
	if got := readDesc(t, st); got.desc != "Checkout and payments" {
		t.Fatalf("within the limit stored %q", got.desc)
	}
}
