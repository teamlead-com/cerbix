package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/alerttext"
	"github.com/teamlead-com/cerbix/internal/store"
)

// FR-044 §4.1 "Sign-in", D2: a display name from the identity provider's token is never refused; each
// candidate has the white space at its ends removed before the fall-back to the next, then the
// machine cut to alerttext.DisplayNameMax. For a person (OIDC callback) and for a machine client.

// signInWith runs one OIDC callback with the given name and preferred_username claims and returns
// the display name the store was handed.
func signInWith(t *testing.T, name, username string) string {
	t.Helper()
	fs := newFakeStore()
	mock := newMockOIDC(t, "cerbix")
	a := testAuthenticator(t, fs, mock)
	_ = fs.CreateAuthFlow(context.Background(), store.AuthFlow{
		State: "s1", Nonce: "n1", PKCEVerifier: "verifier-123456789012345678901234567890123456789012",
		RedirectTo: "/", ExpiresAt: time.Now().Add(time.Minute),
	})
	mock.sub, mock.email, mock.name, mock.nn = "kc-sub-bounds", "p@example.com", name, "n1"
	mock.extra = map[string]any{"preferred_username": username}
	rec := httptest.NewRecorder()
	a.CallbackHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/callback?state=s1&code=abc", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("callback = %d %s, want 302: a display name never refuses a sign-in", rec.Code, rec.Body.String())
	}
	u, ok := fs.usersBySub["kc-sub-bounds"]
	if !ok {
		t.Fatal("user not provisioned")
	}
	return u.DisplayName
}

func TestOIDCSignInNameOfSpacesFallsBackToUsername(t *testing.T) {
	if got := signInWith(t, "   \t ", "alice"); got != "alice" {
		t.Fatalf("display name = %q, want the username: a name of spaces must not hide it", got)
	}
	if got := signInWith(t, "  Alice Smith ", "alice"); got != "Alice Smith" {
		t.Fatalf("display name = %q, want the name trimmed", got)
	}
}

func TestOIDCSignInLongNameIsCut(t *testing.T) {
	got := signInWith(t, strings.Repeat("я", 500), "alice")
	if n := utf8.RuneCountInString(got); n != alerttext.DisplayNameMax || !strings.HasSuffix(got, "…") {
		t.Fatalf("display name = %d characters (%q…), want %d ending in …", n, got[:20], alerttext.DisplayNameMax)
	}
	exact := strings.Repeat("я", alerttext.DisplayNameMax)
	if got := signInWith(t, exact, "alice"); got != exact {
		t.Fatalf("a name of exactly the limit was changed to %d characters", utf8.RuneCountInString(got))
	}
}

func TestMachineClientDisplayNameBounds(t *testing.T) {
	f := newBearerFixture(t, "svc")
	// preferred_username of spaces: falls back to the client.
	if code, _ := f.call(f.mint(t, "svc-sa", map[string]any{"azp": "svc", "preferred_username": "   "})); code != http.StatusNoContent {
		t.Fatalf("code = %d", code)
	}
	if got := f.users()["svc-sa"].DisplayName; got != "svc" {
		t.Fatalf("display name = %q, want the client id: a name of spaces must not hide it", got)
	}
	// A 500-character preferred_username is cut, the token still authenticates.
	long := strings.Repeat("m", 500)
	if code, _ := f.call(f.mint(t, "svc-sa2", map[string]any{"azp": "svc", "preferred_username": long})); code != http.StatusNoContent {
		t.Fatalf("code = %d: a display name never refuses a token", code)
	}
	got := f.users()["svc-sa2"].DisplayName
	if want := strings.Repeat("m", alerttext.DisplayNameMax-1) + "…"; got != want {
		t.Fatalf("display name = %d characters, want %d ending in …", utf8.RuneCountInString(got), alerttext.DisplayNameMax)
	}
}
