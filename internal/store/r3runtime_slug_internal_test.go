package store

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 3 (D-0297), P3-1: a create whose derived slug is taken by another create between
// its resolution and its INSERT resolves again, at most derivedSlugInsertAttempts times. Racers that
// also DELETE free the slugs they took, so the counter never runs out: every resolution lands on a
// counter slug another create takes and commits first, and the create used to end with "every
// derived slug tried was taken meanwhile" — a 500. On its LAST attempt a create now takes the slug
// carrying its own id, bypassing the counter: no other create can take that one, so the bound holds
// whatever the racers do.
func TestACreateOnItsLastSlugAttemptTakesItsOwnIDPastTheCounter(t *testing.T) {
	st, ctx, projectID := raceProject(t)
	idSlug := regexp.MustCompile(`^web-[0-9a-f]{32}$`)
	var blocker string // the racer's row holding the slug resolved last
	var attempts int
	derivedSlugAttemptHook = func(attempt int, slug string) {
		attempts = attempt
		// A racer that deletes the row it holds (freeing that slug) and creates one of the slug just
		// resolved, committed before this attempt's INSERT. A slug carrying an id is one nobody else
		// can take: the racer leaves it.
		if blocker != "" {
			if _, err := st.pool.Exec(ctx, `DELETE FROM monitors WHERE id = $1`, blocker); err != nil {
				t.Errorf("the racer's delete: %v", err)
			}
			blocker = ""
		}
		if idSlug.MatchString(slug) {
			return
		}
		m := webMonitor(projectID)
		m.Slug = slug
		got, err := st.CreateMonitorWithLinksByPrincipal(context.WithoutCancel(ctx), m, MonitorLinks{}, fixtureActor)
		if err != nil {
			t.Errorf("the racer's create of %s: %v", slug, err)
			return
		}
		blocker = got.ID
	}
	t.Cleanup(func() { derivedSlugAttemptHook = nil })

	m, err := st.CreateMonitorWithLinksByPrincipal(ctx, webMonitor(projectID), MonitorLinks{}, fixtureActor)
	derivedSlugAttemptHook = nil
	if err != nil {
		t.Fatalf("a create whose every counter slug a racer took first: %v", err)
	}
	if attempts != derivedSlugInsertAttempts {
		t.Fatalf("the create ended at attempt %d; want the last, %d", attempts, derivedSlugInsertAttempts)
	}
	if want := "web-" + strings.ReplaceAll(m.ID, "-", ""); m.Slug != want {
		t.Fatalf("on its last attempt the create took the slug %q; want %q, its own id", m.Slug, want)
	}
	if !domain.ValidMonitorSlug(m.Slug) {
		t.Fatalf("the slug %q is not a valid monitor slug", m.Slug)
	}
}
