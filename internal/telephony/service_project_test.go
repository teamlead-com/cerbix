package telephony

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041c §6.5: the provider of a project's EFFECTIVE configuration — its own block when it has one,
// the instance's otherwise — with the instance's switch as the master switch.

type projectBlocks struct {
	mu     sync.Mutex
	blocks map[string]domain.ProjectTelephony
	err    error
	reads  int
}

func (p *projectBlocks) GetProjectTelephony(_ context.Context, projectID string) (domain.ProjectTelephony, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	if p.err != nil {
		return domain.ProjectTelephony{}, false, p.err
	}
	b, ok := p.blocks[projectID]
	return b, ok, nil
}

func (p *projectBlocks) set(projectID string, b *domain.ProjectTelephony) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b == nil {
		delete(p.blocks, projectID)
		return
	}
	p.blocks[projectID] = *b
}

func genericBlock(enabled bool) domain.ProjectTelephony {
	g := genericSettings("https://sms.example/project")
	b := domain.ProjectTelephony{Enabled: enabled, Provider: g.Provider, GenericHTTP: g.GenericHTTP, VoiceLanguage: "tr-TR"}
	b.Normalize()
	return b
}

func twilioBlock(enabled bool) domain.ProjectTelephony {
	tw := twilioSettings()
	b := domain.ProjectTelephony{Enabled: enabled, Provider: tw.Provider, Twilio: tw.Twilio}
	b.Normalize()
	return b
}

func TestProjectProviderFollowsTheEffectiveConfiguration(t *testing.T) {
	ctx := context.Background()
	inst := twilioSettings()
	inst.PublicBaseURL = "https://cerbix.example"
	src := &staticSettings{ts: inst}
	blocks := &projectBlocks{blocks: map[string]domain.ProjectTelephony{}}
	svc := NewService(src, nil).WithProjects(blocks)

	// No block: the instance's provider, scope instance.
	for _, current := range []bool{false, true} {
		get := svc.ProjectProvider
		if current {
			get = svc.CurrentProjectProvider
		}
		p, eff, err := get(ctx, "p1")
		if err != nil || p.Name() != domain.TelephonyProviderTwilio || eff.ProviderScope != domain.PhoneProviderScopeInstance || eff.OwnBlock {
			t.Fatalf("no block (current %v): %v %+v %v", current, p, eff, err)
		}
	}

	// A block: its provider, its language, scope project — the next send sees the save at once.
	gb := genericBlock(true)
	blocks.set("p1", &gb)
	for _, current := range []bool{false, true} {
		get := svc.ProjectProvider
		if current {
			get = svc.CurrentProjectProvider
		}
		p, eff, err := get(ctx, "p1")
		if err != nil || p.Name() != domain.TelephonyProviderGenericHTTP || eff.ProviderScope != domain.PhoneProviderScopeProject ||
			!eff.OwnBlock || eff.Settings.VoiceLanguage != "tr-TR" || eff.CanCall {
			t.Fatalf("generic block (current %v): %v %+v %v", current, p, eff, err)
		}
	}
	// Another project is untouched by p1's block.
	if p, _, err := svc.ProjectProvider(ctx, "p2"); err != nil || p.Name() != domain.TelephonyProviderTwilio {
		t.Fatalf("p2: %v %v", p, err)
	}

	// The block's own switch off: that project is off, the instance and other projects are not.
	off := genericBlock(false)
	blocks.set("p1", &off)
	if _, eff, err := svc.ProjectProvider(ctx, "p1"); !errors.Is(err, ErrTelephonyDisabled) || eff.Enabled || !eff.OwnBlock {
		t.Fatalf("block off: %+v %v; want ErrTelephonyDisabled", eff, err)
	}
	if _, err := svc.Provider(); err != nil {
		t.Fatalf("the instance after a project's block went off: %v", err)
	}

	// The instance's switch is the master switch: an enabled block does not send while it is off.
	on := twilioBlock(true)
	blocks.set("p1", &on)
	inst.Enabled = false
	src.set(inst)
	for _, current := range []bool{false, true} {
		get := svc.ProjectProvider
		if current {
			get = svc.CurrentProjectProvider
		}
		if _, eff, err := get(ctx, "p1"); !errors.Is(err, ErrTelephonyDisabled) || eff.Enabled {
			t.Fatalf("instance off, block on (current %v): %+v %v", current, eff, err)
		}
	}

	// An unreadable token of the block's provider refuses that project only.
	inst.Enabled = true
	src.set(inst)
	bad := twilioBlock(true)
	bad.Twilio.AuthToken, bad.AuthTokenUnreadable = "", true
	blocks.set("p1", &bad)
	if _, _, err := svc.ProjectProvider(ctx, "p1"); !errors.Is(err, ErrSecretsUnreadable) {
		t.Fatalf("unreadable block token: %v", err)
	}
	if _, _, err := svc.ProjectProvider(ctx, "p2"); err != nil {
		t.Fatalf("p2 with p1's token unreadable: %v", err)
	}

	// A failed read of the block is an error, never the instance's provider.
	down := errors.New("database down")
	blocks.err = down
	if _, _, err := svc.ProjectProvider(ctx, "p1"); !errors.Is(err, down) {
		t.Fatalf("a failed block read: %v", err)
	}
	if _, err := svc.CurrentProjectEffective(ctx, "p1"); !errors.Is(err, down) {
		t.Fatalf("a failed block read (current): %v", err)
	}
}

// Without a project source every project call refuses: a project with a block must never be sent
// through the instance's account because the wiring forgot the source.
func TestProjectProviderWithoutASourceRefuses(t *testing.T) {
	svc := NewService(&staticSettings{ts: twilioSettings()}, nil)
	ctx := context.Background()
	if _, _, err := svc.ProjectProvider(ctx, "p1"); !errors.Is(err, ErrProjectSourceMissing) {
		t.Fatalf("ProjectProvider: %v", err)
	}
	if _, _, err := svc.CurrentProjectProvider(ctx, "p1"); !errors.Is(err, ErrProjectSourceMissing) {
		t.Fatalf("CurrentProjectProvider: %v", err)
	}
	if _, err := svc.ProjectEffective(ctx, "p1"); !errors.Is(err, ErrProjectSourceMissing) {
		t.Fatalf("ProjectEffective: %v", err)
	}
	if _, _, err := svc.CurrentProjectInbound(ctx, "p1"); !errors.Is(err, ErrProjectSourceMissing) {
		t.Fatalf("CurrentProjectInbound: %v", err)
	}
}

// The current paths read the instance's group as stored now, never the snapshot (as CurrentProvider).
func TestCurrentProjectProviderReadsOnlyTheCurrentInstance(t *testing.T) {
	blocks := &projectBlocks{blocks: map[string]domain.ProjectTelephony{"p1": twilioBlock(true)}}
	inst := twilioSettings()
	inst.PublicBaseURL = "https://cerbix.example"
	svc := NewService(snapshotTrap{t: t, current: inst}, nil).WithProjects(blocks)
	if p, eff, err := svc.CurrentProjectProvider(context.Background(), "p1"); err != nil || p.Name() != "twilio" || !eff.CanCall {
		t.Fatalf("current project provider: %v %+v %v", p, eff, err)
	}
	if _, eff, err := svc.CurrentProjectInbound(context.Background(), "p1"); err != nil || eff.InboundState != domain.TelephonyInboundActive {
		t.Fatalf("current project inbound: %+v %v", eff, err)
	}
}

// A project's own route answers only for a block whose inbound is active (§5.1, §6.5): a project
// without a block has no route of its own, and a generic_http block or one without the instance's
// public_base_url has no inbound.
func TestCurrentProjectInbound(t *testing.T) {
	ctx := context.Background()
	inst := twilioSettings()
	inst.PublicBaseURL = "https://cerbix.example"
	src := &staticSettings{ts: inst}
	blocks := &projectBlocks{blocks: map[string]domain.ProjectTelephony{}}
	svc := NewService(src, nil).WithProjects(blocks)
	if _, _, err := svc.CurrentProjectInbound(ctx, "p1"); !errors.Is(err, ErrInboundInactive) {
		t.Fatalf("no block: %v", err)
	}
	gb := genericBlock(true)
	blocks.set("p1", &gb)
	if _, _, err := svc.CurrentProjectInbound(ctx, "p1"); !errors.Is(err, ErrInboundInactive) {
		t.Fatalf("generic block: %v", err)
	}
	tb := twilioBlock(true)
	blocks.set("p1", &tb)
	p, eff, err := svc.CurrentProjectInbound(ctx, "p1")
	if err != nil || p.Name() != "twilio" || eff.Settings.PublicBaseURL != "https://cerbix.example" {
		t.Fatalf("twilio block: %v %+v %v", p, eff, err)
	}
	inst.PublicBaseURL = ""
	src.set(inst)
	if _, _, err := svc.CurrentProjectInbound(ctx, "p1"); !errors.Is(err, ErrInboundInactive) {
		t.Fatalf("no public URL: %v", err)
	}
}

func TestValidateProjectSettings(t *testing.T) {
	for _, ok := range []domain.ProjectTelephony{twilioBlock(true), genericBlock(true), genericBlock(false)} {
		if err := ValidateProjectSettings(ok); err != nil {
			t.Fatalf("%s: %v", ok.Provider, err)
		}
	}
	// The template is judged when generic_http is the block's enabled provider, as the instance's.
	b := genericBlock(true)
	b.GenericHTTP.BodyTemplate = `{"to":"{{to}}"}`
	if err := ValidateProjectSettings(b); !errors.Is(err, ErrTemplate) {
		t.Fatalf("incomplete template: %v", err)
	}
	b.Enabled = false
	if err := ValidateProjectSettings(b); err != nil {
		t.Fatalf("a disabled block's draft template: %v", err)
	}
	h := genericBlock(true)
	h.GenericHTTP.Headers = map[string]string{"Bad Name": "v"}
	if err := ValidateProjectSettings(h); !errors.Is(err, domain.ErrInvalidTelephonySettings) {
		t.Fatalf("bad header name: %v", err)
	}
	zero := 0
	q := twilioBlock(true)
	q.QuotaCallMinutes = &zero
	if err := ValidateProjectSettings(q); !errors.Is(err, domain.ErrInvalidTelephonySettings) {
		t.Fatalf("quota 0: %v", err)
	}
}
