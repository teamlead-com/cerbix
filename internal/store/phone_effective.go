package store

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// A delivery's effective telephony as its own transaction reads it (FR-041c §6.5, §6.2, PLAN L1): the
// account it goes through, the storm limits that apply, and the inbound path its callbacks and its ACK
// code belong to. The reservation (ReservePhoneDelivery) and the voice retry's claim (ClaimPhoneRetry)
// read it under their locks and decide from it — whether a code is issued, which route key the
// callbacks carry, which storm limits bound the count, and whether the provider the caller built
// outside the transaction is the account the project uses now.
//
// The project's block is read FOR SHARE, after the project's FOR KEY SHARE and before any delivery row
// is locked or written (PLAN, T2 review). A block's writer (SaveProjectTelephony, DeleteProjectTelephony)
// takes the project FOR NO KEY UPDATE — compatible with KEY SHARE — and then the block FOR UPDATE, which
// conflicts with FOR SHARE, and only then the delivery rows whose codes it closes, in id order. So a
// reservation either holds the block first, and the writer's close (a later statement) sees the row it
// commits, or it waits for the writer and reads the block as the writer committed it: a removed block
// is no block, and a block switched to a provider without inbound issues no code. A project's first
// save has no row to lock: a reservation that read no block records the instance's scope, and its code
// is the instance's, answered on the instance's route — which the first save does not touch. The
// project's KEY SHARE comes first because a deletion of the project locks it FOR UPDATE and then
// cascades into the block: holding the block first and asking for the project after (the insert's
// foreign-key check) would be the cycle.
//
// The instance's group is read under FOR KEY SHARE on its row, taken after the project's KEY SHARE and
// before the block (code review 2, P2-2; R4 read it without a lock). The quota limits the reservation
// judges by are then held to its commit: the instance's save takes the row FOR UPDATE, and so does a
// block's writer — a project's FIRST block has no row the reservation could hold, and replaces the
// instance's per-project pair. Neither writer holds anything a reservation takes before the row (the
// number's and the monitor's advisory locks, the project's KEY SHARE, a retry's channel and incident),
// and a reservation takes the row before every delivery row and counter, which a writer locks after
// it; the other settings groups' writers take FOR NO KEY UPDATE, which KEY SHARE does not wait for.

// phoneDeliveryConfig is the effective configuration a reservation or a claim read.
type phoneDeliveryConfig struct {
	// used is the account the transaction read: the scope and, for a project's own block, its save.
	used domain.PhoneProviderUsed
	// storm is the storm guard's limits of the project's effective configuration (§6.2, §6.5): each the
	// block's when the block sets it, else the instance's as this transaction read it — §6.2's default
	// when the instance has none (domain.EffectiveTelephonyFor). A bound the block leaves empty follows
	// the instance's limit at every delivery, without the block being saved again.
	storm domain.TelephonyStorm
	// route is the inbound path of the effective configuration (§5.1): the project's own route key
	// under its block, else the instance's; the zero route when inbound is not active.
	route domain.PhoneInboundRoute
	// log is the store's logger, set by the reservation or the claim that read the configuration: the
	// one warning quiet hours may raise (phoneQuietHoursTx). nil logs nothing.
	log *slog.Logger
	// quota is the limits the delivery meets (§6.1, §6.5): the project's — its block's pair, or the
	// instance's per-project pair — and the instance's, which a delivery meets only through the
	// instance's provider (throughInstance).
	quota           phoneQuotaLimits
	throughInstance bool
}

// reserveQuota reserves n units of kind for a delivery of projectID in month (§6.1): in the project's
// counter and, through the instance's provider, the instance's — the project's first, given back when
// the instance's refuses. The refusal, or nil.
func (c phoneDeliveryConfig) reserveQuota(ctx context.Context, tx pgx.Tx, projectID, kind string, n int,
	month time.Time) (*domain.PhoneQuotaExceededError, error) {
	return reservePhoneQuotaTx(ctx, tx, c.quota.scopes(projectID, c.throughInstance, kind), kind, n, month)
}

// sends reports whether a delivery whose provider was built from used may send under this
// configuration; else the caller refuses the send with domain.ErrPhoneProviderChanged.
func (c phoneDeliveryConfig) sends(used domain.PhoneProviderUsed) error {
	if c.used.Same(used) {
		return nil
	}
	return domain.ErrPhoneProviderChanged
}

// lockPhoneDeliveryProjectTx takes the project's FOR KEY SHARE for a reservation: domain.ErrPhoneChannelGone
// when the project was deleted meanwhile (its channel with it).
func lockPhoneDeliveryProjectTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR KEY SHARE`, projectID).Scan(&one)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return domain.ErrPhoneChannelGone
	}
	if err != nil {
		return fmt.Errorf("store: lock the phone delivery's project: %w", err)
	}
	return nil
}

// phoneDeliveryConfigTx reads the project's effective configuration in tx: the instance's group as
// stored (no secret opened), and the project's block FOR SHARE (no secret opened either). The caller
// holds the project's FOR KEY SHARE and no delivery row yet.
func phoneDeliveryConfigTx(ctx context.Context, tx pgx.Tx, projectID string) (phoneDeliveryConfig, error) {
	// The quota limits read here are held until the commit (code review 2, P2-2): a save of a limit
	// waits for the reservation, and judges its counters after the refusal it may record.
	if err := keyShareInstanceTelephonyTx(ctx, tx); err != nil {
		return phoneDeliveryConfig{}, err
	}
	// The storm limits are read from the document as it stands (§6.2), saved or not: the instance's own,
	// and the ones a project's block leaves empty (§6.5).
	inst, err := readInstanceTelephonyDoc(ctx, tx)
	if err != nil {
		return phoneDeliveryConfig{}, err
	}

	var (
		blockRaw []byte
		at       time.Time
		block    *domain.ProjectTelephony
	)
	err = tx.QueryRow(ctx, `SELECT telephony, updated_at FROM project_telephony WHERE project_id = $1 FOR SHARE`,
		projectID).Scan(&blockRaw, &at)
	switch {
	case err == nil:
		var b domain.ProjectTelephony
		if err := json.Unmarshal(blockRaw, &b); err != nil {
			return phoneDeliveryConfig{}, fmt.Errorf("store: decode the project's telephony for the delivery: %w", err)
		}
		b.UpdatedAt = at
		block = &b
	case noRows(err):
	default:
		return phoneDeliveryConfig{}, fmt.Errorf("store: read the project's telephony for the delivery: %w", err)
	}

	eff := domain.EffectiveTelephonyFor(inst, block)
	cfg := phoneDeliveryConfig{used: eff.Used(), storm: eff.Settings.Storm,
		quota: quotaLimitsFor(inst, block), throughInstance: eff.InstanceQuota != nil}
	if eff.InboundState != domain.TelephonyInboundActive {
		return cfg, nil
	}
	var key string
	if eff.OwnBlock {
		key, err = projectRouteKeyTx(ctx, tx, projectID)
	} else {
		key, err = instanceRouteKeyTx(ctx, tx)
	}
	if err != nil {
		return phoneDeliveryConfig{}, err
	}
	if key != "" {
		cfg.route = domain.PhoneInboundRoute{Active: true, BaseURL: eff.Settings.PublicBaseURL, RouteKey: key}
	}
	return cfg, nil
}
