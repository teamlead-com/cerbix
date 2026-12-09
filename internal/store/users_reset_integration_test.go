package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/store"
)

// TestPasswordResetTokenOfADeletedPersonIsNotFound (iter-0232 round 7, round-6 open defect 3): a reset
// request reads the person's credential and then stores the token; a person deleted between the two
// meets the token's foreign key on its user (password_reset_tokens_user_id_fkey). That is the person
// not found — what the request's answer already treats as an unknown address — never a store failure.
func TestPasswordResetTokenOfADeletedPersonIsNotFound(t *testing.T) {
	st, ctx := testStore(t)
	u, err := st.CreateLocalUser(ctx, "reset-deleted@example.com", "Gone", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUser(ctx, u.ID, storeFixtureActor); err != nil {
		t.Fatal(err)
	}
	err = st.CreatePasswordResetToken(ctx, u.ID, store.HashToken("tok-of-a-deleted-person"), time.Now().Add(time.Hour))
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a reset token for a person deleted meanwhile = %v, want ErrNotFound", err)
	}
}
