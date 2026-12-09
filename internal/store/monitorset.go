package store

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// A multi-region set (iter-0232 round 5, D-0297's amendment of func-multi-region-quorum.md): N
// members and the quorum composite over them, created whole or not at all.

// MonitorDraft is one monitor of a set's create: the monitor, validated by the caller as a single
// create's, and what is written beside it.
type MonitorDraft struct {
	Monitor domain.Monitor
	Links   MonitorLinks
}

// MonitorSetComposite is MonitorSetMemberError.Member for the set's composite.
const MonitorSetComposite = -1

// MonitorSetMemberError is a set's create refused or failed at one of its monitors: Member is the
// member's index in the request's order, or MonitorSetComposite. Err is what the single create of
// that monitor would have returned, so errors.Is and errors.As reach it.
type MonitorSetMemberError struct {
	Member int
	Err    error
}

func (e MonitorSetMemberError) Error() string {
	if e.Member == MonitorSetComposite {
		return "store: the set's composite: " + e.Err.Error()
	}
	return fmt.Sprintf("store: the set's member %d: %s", e.Member, e.Err.Error())
}

func (e MonitorSetMemberError) Unwrap() error { return e.Err }

// CreateMonitorSetByPrincipal creates the members and then the composite in ONE transaction: each
// monitor exactly as the single create writes it (createMonitorTx — its secret rows, parents, channel
// links and one monitor.create audit record), the composite's config.children replaced by the
// members' ids in their order. Any refusal or failure rolls every one of them back: no monitor, edge,
// link or audit record is left.
//
// The set takes the single create's locks, for all its monitors at once and before the first insert
// (lockMonitorCreatesTx, lock_order.go's "Rows of monitors"): the dependency graph's advisory lock when
// any monitor of the set names parents, the tenant, every secret row any of them references, every
// parent of any of them in one pass in id order; then, monitor after monitor, the insert, the edges,
// the channels and the audit record. A deadlock victim is run again from Begin as the single create is.
func (s *Store) CreateMonitorSetByPrincipal(ctx context.Context, members []MonitorDraft, composite MonitorDraft, actor AuditActor) (domain.Monitor, []domain.Monitor, error) {
	if err := actor.valid(); err != nil {
		return domain.Monitor{}, nil, err
	}
	prepared := make([]MonitorDraft, len(members))
	for i, d := range members {
		m, err := prepareMonitorCreate(d.Monitor)
		if err != nil {
			return domain.Monitor{}, nil, MonitorSetMemberError{Member: i, Err: err}
		}
		prepared[i] = MonitorDraft{Monitor: m, Links: d.Links}
	}
	comp, err := prepareMonitorCreate(composite.Monitor)
	if err != nil {
		return domain.Monitor{}, nil, MonitorSetMemberError{Member: MonitorSetComposite, Err: err}
	}
	composite.Monitor = comp
	audit := func(ctx context.Context, tx pgx.Tx, created domain.Monitor, _ bool) error {
		return insertProjectAudit(ctx, tx, created.ProjectID, actor, string(MonitorAuditCreate), MonitorCreateTarget(actor, created))
	}
	type set struct {
		composite domain.Monitor
		members   []domain.Monitor
	}
	out, err := retryOnDeadlockValue(ctx, s, func() (set, error) {
		c, ms, err := s.createMonitorSetOnce(ctx, prepared, composite, audit)
		return set{c, ms}, err
	})
	return out.composite, out.members, err
}

// createMonitorSetOnce is one attempt of CreateMonitorSetByPrincipal: its whole transaction.
func (s *Store) createMonitorSetOnce(ctx context.Context, members []MonitorDraft, composite MonitorDraft, audit monitorAuditHook) (domain.Monitor, []domain.Monitor, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Monitor{}, nil, fmt.Errorf("store: begin create monitor set: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// Every lock of every monitor of the set before the first insert (lockMonitorCreatesTx); the
	// composite is the last draft.
	bindings, at, err := s.lockMonitorCreatesTx(ctx, tx, append(append([]MonitorDraft(nil), members...), composite))
	if err != nil {
		if at == len(members) {
			at = MonitorSetComposite
		}
		return domain.Monitor{}, nil, MonitorSetMemberError{Member: at, Err: err}
	}
	created := make([]domain.Monitor, 0, len(members))
	ids := make([]string, 0, len(members))
	for i, d := range members {
		m, err := s.createMonitorTx(ctx, tx, d.Monitor, d.Links, bindings[i], audit)
		if err != nil {
			return domain.Monitor{}, nil, MonitorSetMemberError{Member: i, Err: err}
		}
		created = append(created, m)
		ids = append(ids, m.ID)
	}
	comp := composite.Monitor
	comp.Config = maps.Clone(comp.Config) // each attempt writes its own members' ids
	if comp.Config == nil {
		comp.Config = map[string]string{}
	}
	comp.Config["children"] = strings.Join(ids, ",")
	c, err := s.createMonitorTx(ctx, tx, comp, composite.Links, bindings[len(members)], audit)
	if err != nil {
		return domain.Monitor{}, nil, MonitorSetMemberError{Member: MonitorSetComposite, Err: err}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Monitor{}, nil, fmt.Errorf("store: commit create monitor set: %w", err)
	}
	return c, created, nil
}
