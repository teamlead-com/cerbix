package cli

// FR-041b R20, R30: the API's telephony router reaches the inbound configuration and the inbound metric
// through type assertions on what cli wires with WithTelephony and WithMetrics. These lines make a
// mismatch — a renamed or re-typed method — a build failure instead of a router that silently refuses
// everything or counts nothing.

import (
	"github.com/teamlead-com/cerbix/internal/api"
	"github.com/teamlead-com/cerbix/internal/metrics"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

var (
	_ api.TelephonyInboundSource = (*telephony.Service)(nil)
	_ api.PhoneInboundMetrics    = (*metrics.Registry)(nil)
	_ api.AgentResultMetrics     = (*metrics.Registry)(nil) // iter-0232 round 4: an agent's dropped result
)
