package telephony

import (
	"context"
	"errors"
	"fmt"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// A project's provider (FR-041c §6.5): the one its EFFECTIVE configuration describes — its own block
// when it has one, the instance's group otherwise — under the instance's switch, which stays the
// master switch (D31 rule 1). The block is read from the store on every use (one keyed read), so a
// save is in force for the next send on every replica; only the instance's half of the snapshot paths
// is the settings snapshot, as Provider's is.

// ProjectSource reads a project's own block as it is stored now — the store in production — with its
// secrets opened (an unreadable one flagged, never an error). ok is false when the project has none.
type ProjectSource interface {
	GetProjectTelephony(ctx context.Context, projectID string) (block domain.ProjectTelephony, ok bool, err error)
}

// ErrProjectSourceMissing: a project's configuration was asked of a Service built without WithProjects.
// It is a refusal, never the instance's answer: a project with its own account must not be sent
// through the instance's because the wiring forgot the source.
var ErrProjectSourceMissing = errors.New("telephony: no source of project telephony blocks is wired")

// WithProjects wires the source of the projects' own blocks and returns the service.
func (s *Service) WithProjects(src ProjectSource) *Service {
	s.projects = src
	return s
}

// ProjectEffective is a project's effective configuration over the instance's settings SNAPSHOT and
// its block as stored now.
func (s *Service) ProjectEffective(ctx context.Context, projectID string) (domain.EffectiveTelephony, error) {
	if s.projects == nil {
		return domain.EffectiveTelephony{}, ErrProjectSourceMissing
	}
	return s.projectEffective(ctx, projectID, s.settings.Telephony())
}

// CurrentProjectEffective is ProjectEffective over the instance's group as stored now — the paths a
// person waits on (a channel's code, a project's test SMS) and the inbound ones — never the snapshot.
func (s *Service) CurrentProjectEffective(ctx context.Context, projectID string) (domain.EffectiveTelephony, error) {
	if s.projects == nil {
		return domain.EffectiveTelephony{}, ErrProjectSourceMissing
	}
	ts, err := s.settings.CurrentTelephony(ctx)
	if err != nil {
		return domain.EffectiveTelephony{}, fmt.Errorf("telephony: read the current settings: %w", err)
	}
	return s.projectEffective(ctx, projectID, ts)
}

func (s *Service) projectEffective(ctx context.Context, projectID string, instance domain.TelephonySettings) (domain.EffectiveTelephony, error) {
	block, ok, err := s.projects.GetProjectTelephony(ctx, projectID)
	if err != nil {
		return domain.EffectiveTelephony{}, fmt.Errorf("telephony: read the project's block: %w", err)
	}
	if !ok {
		return domain.EffectiveTelephonyFor(instance, nil), nil
	}
	return domain.EffectiveTelephonyFor(instance, &block), nil
}

// ProjectProvider builds the provider of a project's effective configuration (instance snapshot):
// ErrTelephonyDisabled while the instance's switch or the block's is off, ErrSecretsUnreadable when
// the secret of the provider in force cannot be opened. The configuration is returned with every
// answer that read it, refusals included.
func (s *Service) ProjectProvider(ctx context.Context, projectID string) (Provider, domain.EffectiveTelephony, error) {
	eff, err := s.ProjectEffective(ctx, projectID)
	if err != nil {
		return nil, domain.EffectiveTelephony{}, err
	}
	p, err := s.build(eff.Settings)
	return p, eff, err
}

// CurrentProjectProvider is ProjectProvider over the instance's group as stored now.
func (s *Service) CurrentProjectProvider(ctx context.Context, projectID string) (Provider, domain.EffectiveTelephony, error) {
	eff, err := s.CurrentProjectEffective(ctx, projectID)
	if err != nil {
		return nil, domain.EffectiveTelephony{}, err
	}
	p, err := s.build(eff.Settings)
	return p, eff, err
}

// CurrentProjectInbound is the provider and configuration of a project's OWN inbound route (§5.1,
// §6.5), as stored now: ErrInboundInactive when the project has no block (its replies arrive on the
// instance's route), when the block's provider has no inbound, without the instance's
// public_base_url, or while the effective switch is off. Any other error is a refusal too.
func (s *Service) CurrentProjectInbound(ctx context.Context, projectID string) (Provider, domain.EffectiveTelephony, error) {
	eff, err := s.CurrentProjectEffective(ctx, projectID)
	if err != nil {
		return nil, domain.EffectiveTelephony{}, err
	}
	if !eff.OwnBlock {
		return nil, domain.EffectiveTelephony{}, ErrInboundInactive
	}
	p, err := s.build(eff.Settings)
	if err != nil {
		return nil, domain.EffectiveTelephony{}, err
	}
	if !p.SupportsInbound() || eff.InboundState != domain.TelephonyInboundActive {
		return nil, domain.EffectiveTelephony{}, ErrInboundInactive
	}
	return p, eff, nil
}

// ValidateProjectSettings is the whole save-time check of a project's block (§6.5): the domain rules
// and its quota pair, then ValidateSettings' template and header checks over the block in the
// instance group's shape — judged, as there, only while generic_http is the block's enabled provider.
// An empty storm bound (0) is the instance's (§6.5), never refused by the instance's rules.
func ValidateProjectSettings(pt domain.ProjectTelephony) error {
	if err := pt.Validate(); err != nil {
		return err
	}
	return ValidateSettings(pt.RulesSettings())
}
