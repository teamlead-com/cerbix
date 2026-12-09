package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// iter-0232 round 7 (step 14): the person a request authenticates as is deleted between the lookup of
// its credential and the read of the person — the session's row found, then the user gone; a machine
// identity upserted, then its row gone. The store answers ErrNotFound for the person, and the request
// is answered as one whose credential names nobody: 401, never 500.

func TestASessionWhosePersonIsDeletedMeanwhileIs401(t *testing.T) {
	fs := newFakeStore()
	a := testAuthenticator(t, fs, newMockOIDC(t, "cerbix"))
	// The session is found; its person is not (DeleteUser committed between the two reads).
	if _, err := fs.CreateSession(context.Background(), "u-gone", "tok-gone", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ran := false
	guarded := a.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ran = true
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: "cerbix_session", Value: "tok-gone"})
	rec := httptest.NewRecorder()
	guarded.ServeHTTP(rec, req)
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusUnauthorized || got != `{"error":"unauthorized"}` {
		t.Errorf("session of a person deleted meanwhile = %d %s, want 401 {\"error\":\"unauthorized\"}", rec.Code, got)
	}
	if ran {
		t.Error("the handler ran for a session whose person is gone")
	}
	if c := rec.Header().Get("Set-Cookie"); !strings.Contains(c, "cerbix_session=;") || !strings.Contains(c, "Max-Age=0") {
		t.Errorf("Set-Cookie = %q, want the stale session cookie cleared", c)
	}
}

func TestAMachineIdentityDeletedMeanwhileIs401(t *testing.T) {
	f := newBearerFixture(t, "svc")
	token := f.mint(t, "svc-sa", map[string]any{"azp": "svc"})
	if code, _ := f.call(token); code != http.StatusNoContent {
		t.Fatalf("first call: %d", code)
	}
	u := f.users()["svc-sa"]
	// The row is deleted after the upsert found it, while the principal is read.
	var once sync.Once
	f.fs.afterListMemberships = func(string) {
		once.Do(func() {
			f.fs.mu.Lock()
			delete(f.fs.usersByID, u.ID)
			f.fs.mu.Unlock()
		})
	}
	if code, p := f.call(token); code != http.StatusUnauthorized || p.UserID != "" {
		t.Errorf("bearer of a machine identity deleted meanwhile = %d (principal %+v), want 401", code, p)
	}
}
