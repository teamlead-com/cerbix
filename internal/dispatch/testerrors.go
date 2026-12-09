package dispatch

import "errors"

// The two refusals of a "Test connection" a caller may answer with a sentence of its own (iter-0232
// item 19, D-0297). Every other error of a test is the server's: its text — a broker's, a database's —
// is logged and never answered.
var (
	// ErrTestUnanswered: no worker (AMQP) or agent (pull) of the monitor's region answered the test —
	// none is running, or none took it before its deadline. The result is unknown, not a target outage.
	// The detail after it names the region and, for AMQP, the broker's reply code when no queue took
	// the test — values its maker composed, never another error's text.
	ErrTestUnanswered = errors.New("the test was not answered")
	// ErrTestCredentialRejected: the test's credential could not be materialized for dispatch; the
	// detail after it is one of the store's fixed Materialize* reasons.
	ErrTestCredentialRejected = errors.New("credential test rejected")
)
