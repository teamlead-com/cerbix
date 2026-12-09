package api

import "github.com/teamlead-com/cerbix/internal/domain"

// emptyIfNil returns s, or an empty slice when s is nil (iter-0232 round 3, API 5a). Go encodes a
// nil slice as JSON null, and a client reads null as no data rather than as an empty list; every
// list the API answers — a list route's answer, and a list inside an answer — goes through it at the
// handler, where the JSON contract is made. TestEveryListAnswersAnEmptyArrayNotNull walks every
// route whose openapi.yaml answer describes an array and fails on a null.
func emptyIfNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// authPolicyOut is the auth policy as the API answers it: the allowed domains [] when there are none.
func authPolicyOut(p domain.AuthPolicy) domain.AuthPolicy {
	p.AllowedEmailDomains = emptyIfNil(p.AllowedEmailDomains)
	return p
}
