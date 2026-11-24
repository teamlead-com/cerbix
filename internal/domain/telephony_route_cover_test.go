package domain

import (
	"testing"
	"time"
)

// FR-041c, PLAN L1: a route covers the rows of its own account — the instance's route every project's
// instance rows, a project's route only its own project's rows sent through its block.
func TestTelephonyRouteCovers(t *testing.T) {
	inst := TelephonyRoute{Key: "k", Scope: TelephonyRouteScopeInstance}
	proj := TelephonyRoute{Key: "p", Scope: TelephonyRouteScopeProject, ProjectID: "p1"}
	for _, c := range []struct {
		route          TelephonyRoute
		project, scope string
		want           bool
	}{
		{inst, "p1", PhoneProviderScopeInstance, true},
		{inst, "p2", "", true}, // a row without a scope is the instance's
		{inst, "p1", PhoneProviderScopeProject, false},
		{proj, "p1", PhoneProviderScopeProject, true},
		{proj, "p1", PhoneProviderScopeInstance, false}, // an instance code of a project that gained a block
		{proj, "p2", PhoneProviderScopeProject, false},
		{TelephonyRoute{Scope: TelephonyRouteScopeProject}, "", PhoneProviderScopeProject, false},
		{TelephonyRoute{Scope: "other"}, "p1", PhoneProviderScopeInstance, false},
	} {
		if got := c.route.Covers(c.project, c.scope); got != c.want {
			t.Errorf("%+v covers (%s, %q) = %v, want %v", c.route, c.project, c.scope, got, c.want)
		}
	}
}

// A provider is the configuration it was built from: the same scope and, for a block, the same save.
func TestPhoneProviderUsedSame(t *testing.T) {
	at := time.Date(2026, 11, 23, 12, 0, 0, 123000, time.UTC)
	blk := PhoneProviderUsed{Scope: PhoneProviderScopeProject, BlockUpdatedAt: at}
	if !blk.Same(PhoneProviderUsed{Scope: PhoneProviderScopeProject, BlockUpdatedAt: at.In(time.FixedZone("x", 3600))}) {
		t.Error("one save in two zones is not the same")
	}
	if blk.Same(PhoneProviderUsed{Scope: PhoneProviderScopeProject, BlockUpdatedAt: at.Add(time.Microsecond)}) {
		t.Error("a later save is the same")
	}
	if blk.Same(PhoneProviderUsed{}) || (PhoneProviderUsed{}).Same(blk) {
		t.Error("the instance's account is the block's")
	}
	if !(PhoneProviderUsed{}).Same(PhoneProviderUsed{Scope: PhoneProviderScopeInstance, BlockUpdatedAt: at}) {
		t.Error("two instance configurations differ by a block time they do not have")
	}
}
