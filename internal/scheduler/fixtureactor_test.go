package scheduler

import "github.com/teamlead-com/cerbix/internal/store"

// fixtureAuditActor is the principal a fixture's audited store write names (iter-0232 round 7, step
// 13): a token, so no user row has to exist for it.
var fixtureAuditActor = store.AuditActor{ViaToken: true, Label: "token:fixture"}
