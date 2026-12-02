package subscribe

import (
	"sync"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// fr045TestRecorder is a domain.DeliveryRecorder that keeps what the fan-out asked and told it (FR-045
// §4.3): Skip answers from its set, Accepted adds to it.
type fr045TestRecorder struct {
	mu       sync.Mutex
	set      domain.DeliveredTargets
	asked    []string // every Skip, "kind|key"
	has      []string // every HasRecord, "kind|key"
	accepted []string // every Accepted, "kind|key"
	failed   []string // every Failed, the kind
	skipped  []string // every Skip answered true
	// FR-048: the targets Held answers true for, and every Held asked ("kind|key").
	// EarlierUnfinishedAddresses always answers false: D7 is the fan-out's (internal/incidentfanout).
	holds     map[string]bool
	heldAsked []string
}

func newFR045TestRecorder(seed ...string) *fr045TestRecorder {
	r := &fr045TestRecorder{set: domain.DeliveredTargets{}}
	for _, k := range seed {
		kind, key, _ := cutKindKey(k)
		r.set.Add(kind, key)
	}
	return r
}

func cutKindKey(s string) (domain.DeliveryTargetKind, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '|' {
			return domain.DeliveryTargetKind(s[:i]), s[i+1:], true
		}
	}
	return "", s, false
}

func (r *fr045TestRecorder) Skip(kind domain.DeliveryTargetKind, key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, string(kind)+"|"+key)
	if r.set.Has(kind, key) {
		r.skipped = append(r.skipped, string(kind)+"|"+key)
		return true
	}
	return false
}

func (r *fr045TestRecorder) HasRecord(kind domain.DeliveryTargetKind, key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.has = append(r.has, string(kind)+"|"+key)
	return r.set.Has(kind, key)
}

func (r *fr045TestRecorder) Accepted(kind domain.DeliveryTargetKind, key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accepted = append(r.accepted, string(kind)+"|"+key)
	r.set.Add(kind, key)
}

func (r *fr045TestRecorder) Failed(kind domain.DeliveryTargetKind) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failed = append(r.failed, string(kind))
}

// hold makes Held answer true for each "kind|key" given (FR-048 D1).
func (r *fr045TestRecorder) hold(keys ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.holds == nil {
		r.holds = map[string]bool{}
	}
	for _, k := range keys {
		r.holds[k] = true
	}
}

func (r *fr045TestRecorder) Held(kind domain.DeliveryTargetKind, key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heldAsked = append(r.heldAsked, string(kind)+"|"+key)
	return r.holds[string(kind)+"|"+key]
}

func (r *fr045TestRecorder) EarlierUnfinishedAddresses(domain.DeliveryTargetKind) bool { return false }
