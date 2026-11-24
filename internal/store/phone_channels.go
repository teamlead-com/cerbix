package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// Phone channels (FR-041a §4.2, §4.3): the writes of the `sms` and `voice` types. They differ from
// the four other types' writers in four ways, each the reason they are separate:
//
//   - the gates are read in the write's transaction: telephony enabled (D27), no voice under a
//     provider without calls (D3), the at-rest key (D29), and the recipient's eligibility (§4.3);
//   - a `number` channel's number is stored three ways (R2, D35) and is verified before the channel
//     can be enabled; a number change disables it again in the same statement;
//   - every write is audited in its own transaction (§9): `notification_channel.create|update|
//     delete|verify`, target `channel <id> · <type>`, never a number;
//   - the caller's D28 decision runs against the row as LOCKED (authorize), so an edit is judged
//     against what it edits, not against a read that may have gone stale.
//
// Lock order, shared with a person's own number (user_phones.go): the verification subject's
// advisory lock, then the owning row, then the verification rows. Every writer here that audits takes
// its project's organization FOR KEY SHARE before anything else (keyShareProjectOrgTx), as the audit
// row's foreign key will. A create, and an update that
// switches a channel on, also pass the D27 barrier (telephonyGateTx): the project's row FOR SHARE —
// taken FIRST, before the subject's lock and the channel's row (DeleteProject holds the project while
// its cascade waits for the channel) — then instance_settings and the project's block FOR SHARE. A
// write that names a fallback (FR-041c §6.3) takes the project FOR KEY SHARE first as well (or holds
// it FOR SHARE already), then the channel's locks, then the fallback FOR KEY SHARE
// (lockPhoneFallbackTargetTx); a channel's DELETE takes the project FOR KEY SHARE, then the channel's
// locks and the channel FOR UPDATE (so it waits for a delivery holding the channel FOR KEY SHARE
// before it locks that delivery's row), then its delivery rows in id order.
//
// Whoever locks a project's block (project_telephony) has the project's row first — FOR KEY SHARE is
// enough — and the project's row before the channel's (FR-041c §14, code review 2 of the backend).
// DeleteProject and DeleteOrganization hold the project and cascade into the block and the channels
// in the order of their foreign-key triggers on `projects`, which is the order of the triggers' NAMES
// (RI_ConstraintTrigger_a_<oid>, compared as bytes) and so is not fixed: whenever the block's sorts
// first, the cascade holds the block while it waits for a channel. A writer here that reaches the
// block after the channel's row — the barrier of an update that switches a channel on, and a fixed
// number's code, whose quota charge locks the block FOR SHARE (lockPhoneQuotaLimitsTx) — therefore
// takes the project before the channel: the barrier's FOR SHARE (shareChannelProjectTx), the code's
// FOR KEY SHARE (keyShareChannelProjectTx in SendChannelVerificationCode). VerifyChannelNumber locks
// neither the project nor the block: it charges nothing and its audit row's key is the organization's.

// phoneChannelBeforeAudit, when set by a test, runs in a phone channel writer's transaction after its
// write and right before its audit row.
var phoneChannelBeforeAudit func(ctx context.Context, tx pgx.Tx) error

// phoneChannelAuditTx is the audit row of a phone channel's write, after the test seam.
func phoneChannelAuditTx(ctx context.Context, tx pgx.Tx, projectID string, actor AuditActor, action, target string) error {
	if phoneChannelBeforeAudit != nil {
		if err := phoneChannelBeforeAudit(ctx, tx); err != nil {
			return err
		}
	}
	return insertProjectAudit(ctx, tx, projectID, actor, action, target)
}

// channelNumberAAD binds a channel's number ciphertext to the channel (R2).
func channelNumberAAD(channelID string) []byte {
	return secret.CanonicalAAD("channel_number", channelID)
}

// phoneChannelAuditTarget is the audit target of a phone channel's writes (§9): never a number.
func phoneChannelAuditTarget(id string, typ domain.ChannelType) string {
	return "channel " + id + " · " + string(typ)
}

// Audit actions of the phone-channel writes (§9).
const (
	auditPhoneChannelCreate = "notification_channel.create"
	auditPhoneChannelUpdate = "notification_channel.update"
	auditPhoneChannelDelete = "notification_channel.delete"
	auditPhoneChannelVerify = "notification_channel.verify"
)

// PhoneChannelPatch is the editable part of a phone channel; nil leaves a field as stored. The
// recipient MODE is not here: it is fixed at creation.
type PhoneChannelPatch struct {
	Name *string
	// RecipientUserID retargets a `user` channel (domain.ErrPhoneRecipientFixed on a `number` one).
	RecipientUserID *string
	// Number replaces a `number` channel's number (domain.ErrPhoneRecipientFixed on a `user` one): the
	// verification is cleared and the channel disabled, in the same statement (§4.2).
	Number  *string
	Enabled *bool
	// FallbackChannelID names the channel's fallback (FR-041c §6.3): nil keeps the stored one, "" clears
	// it, an id sets it — an enabled non-phone channel of the channel's project.
	FallbackChannelID *string
}

// pureDisable reports whether the patch only switches the channel off — clearing its fallback with it
// counts as part of the pause — the one edit that is never refused for the channel's recipient:
// pausing must always be possible. UpdatePhoneChannel judges it after dropping a fallback equal to the
// stored one.
func (p PhoneChannelPatch) pureDisable() bool {
	return p.Name == nil && p.RecipientUserID == nil && p.Number == nil &&
		(p.FallbackChannelID == nil || *p.FallbackChannelID == "") && p.Enabled != nil && !*p.Enabled
}

// telephonyGateTx is D27's barrier over a project's EFFECTIVE configuration (FR-041c §6.5, D31 rule
// 1): telephony is in effect when the instance's is enabled AND the project's own block — when it has
// one — is enabled too; canPlaceCalls is D3's condition of the provider in force, the block's
// can_place_calls when it has one, else the instance's telephony_can_place_calls (true when nothing is
// stored). Read from the typed columns under share locks, in the block writers' order
// (project_telephony.go): the project's row FOR SHARE, then the instance's settings row, then the
// block's row — so a save of either (FOR UPDATE on its row, the project's FOR NO KEY UPDATE first for
// a block) cannot switch telephony off between this check and the commit. A project with no block
// has no row of its own to lock; its project row is what serializes this check with the block's first
// save. An unknown project locks nothing and is judged by the instance's (the write then fails on its
// key, as before).
func telephonyGateTx(ctx context.Context, tx pgx.Tx, projectID string) (enabled, canPlaceCalls bool, err error) {
	g, err := telephonyGateStateTx(ctx, tx, projectID)
	if err != nil {
		return false, false, err
	}
	return g.enabled(), g.canPlaceCalls(), nil
}

// telephonyGate is what the barrier read: the instance's switch and provider rule, and the project's
// block's when it has one.
type telephonyGate struct {
	instanceEnabled, instanceCalls bool
	ownBlock                       bool
	blockEnabled, blockCalls       bool
}

// enabled is "telephony in effect" (D31 rule 1): the instance's switch AND the block's.
func (g telephonyGate) enabled() bool { return g.instanceEnabled && (!g.ownBlock || g.blockEnabled) }

// canPlaceCalls is D3's condition of the provider in force: the block's when there is one.
func (g telephonyGate) canPlaceCalls() bool {
	if g.ownBlock {
		return g.blockCalls
	}
	return g.instanceCalls
}

// telephonyGateStateTx is telephonyGateTx's reads, kept apart so a refusal can say whose switch decided
// it (§6.5 "Words").
func telephonyGateStateTx(ctx context.Context, tx pgx.Tx, projectID string) (telephonyGate, error) {
	var g telephonyGate
	if err := shareProjectForTelephonyTx(ctx, tx, projectID); err != nil {
		return g, err
	}
	err := tx.QueryRow(ctx, `SELECT telephony_enabled, telephony_can_place_calls
		  FROM instance_settings WHERE id = true FOR SHARE`).Scan(&g.instanceEnabled, &g.instanceCalls)
	switch {
	case noRows(err):
		g.instanceEnabled, g.instanceCalls = false, true
	case err != nil:
		return g, fmt.Errorf("store: read telephony gate: %w", err)
	}
	err = tx.QueryRow(ctx, `SELECT enabled, can_place_calls FROM project_telephony WHERE project_id = $1 FOR SHARE`,
		projectID).Scan(&g.blockEnabled, &g.blockCalls)
	switch {
	case noRows(err):
		return g, nil
	case err != nil:
		return g, fmt.Errorf("store: read the project's telephony gate: %w", err)
	}
	g.ownBlock = true
	return g, nil
}

// shareProjectForTelephonyTx takes the project's row FOR SHARE — the barrier's first lock. A
// malformed id is refused as the channel's own write would refuse it.
func shareProjectForTelephonyTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR SHARE`, projectID).Scan(&one)
	if isInvalidTextRepresentation(err) {
		return ErrNotFound
	}
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: share the channel's project: %w", err)
	}
	return nil
}

// checkTelephonyInEffect refuses a phone channel of type typ in projectID that telephony would not
// phone: off for the project (D27 — the instance's switch, or the project's own block's), or a voice
// channel under an effective provider that cannot place calls (D3). A refusal that the project's own
// block decides — the instance's switch on, the block's off; or the block's provider cannot call — is
// worded without saying whose (§6.5 "Words"); the instance's own refusals keep their words.
func checkTelephonyInEffect(ctx context.Context, tx pgx.Tx, projectID string, typ domain.ChannelType) error {
	g, err := telephonyGateStateTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	switch {
	case !g.instanceEnabled:
		return domain.ErrPhoneTelephonyDisabled
	case !g.enabled():
		return domain.ErrPhoneProjectTelephonyDisabled
	case typ == domain.ChannelVoice && !g.canPlaceCalls() && g.ownBlock:
		return domain.ErrPhoneProjectVoiceUnsupported
	case typ == domain.ChannelVoice && !g.canPlaceCalls():
		return domain.ErrPhoneVoiceUnsupported
	}
	return nil
}

// shareChannelProjectTx takes FOR SHARE on the project of channel id BEFORE the channel's own locks,
// for an update that may reach the D27 barrier (switching a channel on): the barrier locks the project
// row, and DeleteProject holds that row while its cascade waits for the channel's — taking the project
// after the channel would be the other half of that cycle. The project of a channel never changes, so
// the unlocked read of it is the one lockPhoneChannelTx then locks. No channel: nothing to lock (the
// caller's lock then answers ErrNotFound).
func shareChannelProjectTx(ctx context.Context, tx pgx.Tx, id string) error {
	var projectID string
	err := tx.QueryRow(ctx, `SELECT project_id::text FROM notification_channels WHERE id = $1`, id).Scan(&projectID)
	if noRows(err) {
		return nil
	}
	if isInvalidTextRepresentation(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: read the channel's project: %w", err)
	}
	return shareProjectForTelephonyTx(ctx, tx, projectID)
}

// keyShareProjectOrgTx takes the organization of projectID FOR KEY SHARE — the VERY FIRST lock of
// every phone channel writer that audits (T3 review, a reproduced 40P01). The audit row's foreign key
// takes that same lock; met only there, it waits for a DeleteOrganization that holds the organization
// FOR UPDATE while its cascade waits for the project or the channel this writer holds. Taken first,
// the deletion waits for the writer instead (T2's lockProjectForTelephonyTx does the same). An unknown
// or malformed project locks nothing: the writer's own reads then refuse it.
func keyShareProjectOrgTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id
		 WHERE p.id = $1 FOR KEY SHARE OF o`, projectID).Scan(&one)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: key-share the project's organization: %w", err)
	}
	return nil
}

// keyShareChannelOrgTx is keyShareProjectOrgTx for the project of channel id (a channel's project never
// changes, so the unlocked read is the one the writer then locks). No channel: nothing to lock.
func keyShareChannelOrgTx(ctx context.Context, tx pgx.Tx, id string) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id
		   JOIN notification_channels c ON c.project_id = p.id
		 WHERE c.id = $1 FOR KEY SHARE OF o`, id).Scan(&one)
	if noRows(err) {
		return nil
	}
	if isInvalidTextRepresentation(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: key-share the channel's organization: %w", err)
	}
	return nil
}

// keyShareChannelProjectTx takes FOR KEY SHARE on the project of channel id BEFORE the channel's own
// locks, for a write that names a fallback (PLAN, T1 review: a reproduced deadlock). DeleteProject
// holds the project FOR UPDATE while its cascade deletes the fallback and then sets NULL on the phone
// channel's row; a writer that held that row and then waited for the fallback closed the cycle. With
// the project taken first, the deletion waits for the writer, or the writer for the deletion and then
// finds no channel. No channel: nothing to lock (the caller's lock then answers ErrNotFound).
func keyShareChannelProjectTx(ctx context.Context, tx pgx.Tx, id string) error {
	var projectID string
	err := tx.QueryRow(ctx, `SELECT project_id::text FROM notification_channels WHERE id = $1`, id).Scan(&projectID)
	if noRows(err) {
		return nil
	}
	if isInvalidTextRepresentation(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: read the channel's project: %w", err)
	}
	return keyShareProjectTx(ctx, tx, projectID)
}

// keyShareProjectTx takes a project's row FOR KEY SHARE: what keeps DeleteProject — and so the cascade
// into the project's channels — waiting for this transaction. An unknown project locks nothing.
func keyShareProjectTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR KEY SHARE`, projectID).Scan(&one)
	if isInvalidTextRepresentation(err) {
		return ErrNotFound
	}
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: key-share the project: %w", err)
	}
	return nil
}

// phoneChannelFallbackReference is the tenant reference a phone channel's fallback is
// (cross-contract-conformance §5, `phone-channel-fallback`): the phone channel and the channel it
// names, of one project. The composite key of migration 00122 is the schema's guard;
// lockPhoneFallbackTargetTx is the store's.
type phoneChannelFallbackReference struct {
	ChannelID         string `tenantref:"phone-channel-fallback"`
	FallbackChannelID string `tenantref:"phone-channel-fallback"`
}

// lockPhoneFallbackTargetTx judges and locks the fallback a phone channel of projectID is to name
// (§6.3): an enabled non-phone channel of the same project. It takes the target FOR KEY SHARE — after
// the project's KEY SHARE and the phone channel's row — so the target's DELETE (which locks it FOR
// UPDATE and only then reads who names it) either waits for this write and then answers 409, or
// commits first and this read finds no row. A channel of another project, an unknown or malformed id,
// and one deleted meanwhile are all domain.ErrPhoneFallbackNotFound: an absent or foreign id is no
// existence oracle.
func lockPhoneFallbackTargetTx(ctx context.Context, tx pgx.Tx, ref phoneChannelFallbackReference, projectID string) error {
	if !domain.IsChannelID(ref.FallbackChannelID) {
		return domain.ErrPhoneFallbackNotFound
	}
	var typ domain.ChannelType
	var enabled bool
	err := tx.QueryRow(ctx, `SELECT type, enabled FROM notification_channels
		 WHERE id = $1 AND project_id = $2 FOR KEY SHARE`, ref.FallbackChannelID, projectID).Scan(&typ, &enabled)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return domain.ErrPhoneFallbackNotFound
	}
	if err != nil {
		return fmt.Errorf("store: lock the fallback channel: %w", err)
	}
	if domain.IsPhoneChannelType(typ) {
		return domain.ErrPhoneFallbackIsPhone
	}
	if !enabled {
		return domain.ErrPhoneFallbackDisabled
	}
	return nil
}

// isFallbackFKViolation reports a fallback whose target vanished under the write (23503 on the
// composite key): the channel names no channel of its project. Defence in depth only: the target's
// KEY SHARE (lockPhoneFallbackTargetTx) already serializes the write with the target's deletion.
func isFallbackFKViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503" &&
		pgErr.ConstraintName == "notification_channels_fallback_fkey"
}

// recipientEligibleTx is §4.3's eligibility of userID for projectID — the fragment the route
// predicate embeds (phoneroute.go), evaluated for a row that does not name the user yet.
//
// It locks the user FOR KEY SHARE first, so the write that goes on to name them serializes with
// DeleteUser (which locks the user FOR UPDATE): either the deletion waits for this write to commit
// and then disables the channel, or this lock waits for the deletion and finds no user.
func recipientEligibleTx(ctx context.Context, tx pgx.Tx, projectID, userID string) error {
	if strings.TrimSpace(userID) == "" {
		return domain.ErrPhoneRecipientNotEligible
	}
	var exists bool
	err := tx.QueryRow(ctx, `SELECT true FROM users WHERE id = $1::uuid FOR KEY SHARE`, userID).Scan(&exists)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return domain.ErrPhoneRecipientNotEligible
	}
	if err != nil {
		return fmt.Errorf("store: lock recipient: %w", err)
	}
	var eligible bool
	err = tx.QueryRow(ctx, `SELECT `+phoneRecipientEligibleSQL("x", "$2::uuid")+`
		  FROM (SELECT $1::uuid AS project_id) x`, projectID, userID).Scan(&eligible)
	if isInvalidTextRepresentation(err) {
		return domain.ErrPhoneRecipientNotEligible
	}
	if err != nil {
		return fmt.Errorf("store: recipient eligibility: %w", err)
	}
	if !eligible {
		return domain.ErrPhoneRecipientNotEligible
	}
	return nil
}

// isRecipientUserFKViolation reports a channel naming a user who no longer exists (23503 on
// recipient_user_id): the recipient is not eligible, not a server error.
// Defence in depth only: recipientEligibleTx's KEY SHARE on the user already serializes the writers
// with DeleteUser, so the user cannot vanish under the write.
func isRecipientUserFKViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503" &&
		pgErr.ConstraintName == "notification_channels_recipient_user_id_fkey"
}

// lockPhoneChannelTx takes a phone channel's locks in the shared order — the verification subject,
// then the row — and returns the row as locked, with the hash of its number ("" in `user` mode).
// ErrNotFound for no channel; an error for a channel of another type (the phone writers only).
func (s *Store) lockPhoneChannelTx(ctx context.Context, tx pgx.Tx, id string) (domain.NotificationChannel, string, error) {
	if err := lockPhoneSubjectTx(ctx, tx, domain.PhoneSubjectChannel, id); err != nil {
		return domain.NotificationChannel{}, "", err
	}
	var hash *string
	err := tx.QueryRow(ctx, `SELECT number_hash FROM notification_channels WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&hash)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return domain.NotificationChannel{}, "", ErrNotFound
	}
	if err != nil {
		return domain.NotificationChannel{}, "", fmt.Errorf("store: lock channel: %w", err)
	}
	ch, err := s.readChannelTx(ctx, tx, id)
	if err != nil {
		return domain.NotificationChannel{}, "", err
	}
	if !domain.IsPhoneChannelType(ch.Type) {
		return domain.NotificationChannel{}, "", fmt.Errorf("store: channel %s is not a phone channel", id)
	}
	return ch, deref(hash), nil
}

func (s *Store) readChannelTx(ctx context.Context, tx pgx.Tx, id string) (domain.NotificationChannel, error) {
	ch, err := s.scanChannel(tx.QueryRow(ctx, `SELECT `+channelColumns("c")+` FROM notification_channels c WHERE c.id = $1`, id))
	if noRows(err) {
		return domain.NotificationChannel{}, ErrNotFound
	}
	if err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: read channel: %w", err)
	}
	return ch, nil
}

// CreatePhoneChannel creates an `sms` or `voice` channel and audits it, in one transaction. A
// `user` channel names RecipientUserID, an eligible recipient of the project, and carries no number;
// a `number` channel carries number and is created DISABLED with disabled_reason number_unverified,
// whatever ch.Enabled says (§4.2). The caller has applied D28.
//
// Refusals, none of which writes anything: domain.ErrPhoneKeyMissing (D29), domain.ErrInvalidPhone,
// domain.ErrPhoneRecipientFixed (a number on a `user` channel or a recipient on a `number` one),
// domain.ErrPhoneTelephonyDisabled (D27), domain.ErrPhoneVoiceUnsupported (D3),
// domain.ErrPhoneRecipientNotEligible (no recipient, or one who does not reach the project), and for a
// fallback (FR-041c §6.3, ch.FallbackChannelID) domain.ErrPhoneFallbackNotFound, ErrPhoneFallbackIsPhone
// or ErrPhoneFallbackDisabled.
func (s *Store) CreatePhoneChannel(ctx context.Context, ch domain.NotificationChannel, number string, actor AuditActor) (domain.NotificationChannel, error) {
	if !domain.IsPhoneChannelType(ch.Type) {
		return domain.NotificationChannel{}, fmt.Errorf("store: create phone channel: type %q is not sms or voice", ch.Type)
	}
	ch.Name = strings.TrimSpace(ch.Name)
	if err := ch.Validate(); err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: invalid channel: %w", err)
	}
	if err := actor.valid(); err != nil {
		return domain.NotificationChannel{}, err
	}
	if s.cipher == nil {
		return domain.NotificationChannel{}, domain.ErrPhoneKeyMissing
	}
	var (
		normalized string
		hashes     []string
	)
	switch ch.Recipient {
	case domain.PhoneRecipientUser:
		if number != "" {
			return domain.NotificationChannel{}, domain.ErrPhoneRecipientFixed
		}
	case domain.PhoneRecipientNumber:
		if ch.RecipientUserID != "" {
			return domain.NotificationChannel{}, domain.ErrPhoneRecipientFixed
		}
		var err error
		if normalized, hashes, err = s.phoneNumberHashes(number); err != nil {
			return domain.NotificationChannel{}, err
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: begin create phone channel: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := keyShareProjectOrgTx(ctx, tx, ch.ProjectID); err != nil {
		return domain.NotificationChannel{}, err
	}
	if err := checkTelephonyInEffect(ctx, tx, ch.ProjectID, ch.Type); err != nil {
		return domain.NotificationChannel{}, err
	}
	// The id exists before the ciphertext: the number is bound to it (R2).
	var id string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: channel id: %w", err)
	}
	// The fallback (§6.3): the project is held FOR SHARE by the barrier above, so the target is locked
	// after the project, as every write naming a fallback locks it.
	fallback := ""
	if ch.FallbackChannelID.ID != "" {
		ref := phoneChannelFallbackReference{ChannelID: id, FallbackChannelID: ch.FallbackChannelID.ID}
		if err := lockPhoneFallbackTargetTx(ctx, tx, ref, ch.ProjectID); err != nil {
			return domain.NotificationChannel{}, err
		}
		fallback = ref.FallbackChannelID
	}
	if ch.Recipient == domain.PhoneRecipientUser {
		if err := recipientEligibleTx(ctx, tx, ch.ProjectID, ch.RecipientUserID); err != nil {
			return domain.NotificationChannel{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO notification_channels
			    (id, project_id, type, name, config, enabled, recipient, recipient_user_id, fallback_channel_id)
			VALUES ($1, $2, $3, $4, '{}', $5, 'user', $6, NULLIF($7, '')::uuid)`,
			id, ch.ProjectID, ch.Type, ch.Name, ch.Enabled, ch.RecipientUserID, fallback)
	} else {
		enc, eerr := s.cipher.EncryptBytes([]byte(normalized), channelNumberAAD(id))
		if eerr != nil {
			return domain.NotificationChannel{}, fmt.Errorf("store: encrypt channel number: %w", eerr)
		}
		_, err = tx.Exec(ctx, `INSERT INTO notification_channels
			    (id, project_id, type, name, config, enabled, recipient, number_enc, number_hash, number_masked, disabled_reason,
			     fallback_channel_id)
			VALUES ($1, $2, $3, $4, '{}', false, 'number', $5, $6, $7, 'number_unverified', NULLIF($8, '')::uuid)`,
			id, ch.ProjectID, ch.Type, ch.Name, enc, hashes[0], domain.MaskPhone(normalized), fallback)
	}
	if isRecipientUserFKViolation(err) {
		return domain.NotificationChannel{}, domain.ErrPhoneRecipientNotEligible
	}
	if isFallbackFKViolation(err) {
		return domain.NotificationChannel{}, domain.ErrPhoneFallbackNotFound
	}
	if err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: create phone channel: %w", err)
	}
	if err := phoneChannelAuditTx(ctx, tx, ch.ProjectID, actor, auditPhoneChannelCreate, phoneChannelAuditTarget(id, ch.Type)); err != nil {
		return domain.NotificationChannel{}, err
	}
	created, err := s.readChannelTx(ctx, tx, id)
	if err != nil {
		return domain.NotificationChannel{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: commit create phone channel: %w", err)
	}
	return created, nil
}

// UpdatePhoneChannel applies patch to a phone channel and audits it, in one transaction. authorize,
// when not nil, is the caller's D28 decision about the row as locked; its error is returned as is
// and nothing is written.
//
//   - Every update of a `user` channel but a pure pause needs an eligible recipient (§4.3) — the one
//     it keeps or the one it is retargeted to. A retarget clears disabled_reason recipient_deleted.
//   - A different number (matched under every key, so a respelling is no change) clears the
//     verification, disables the channel, sets number_unverified and ends the codes in flight.
//   - Switching a channel ON is refused while telephony would not phone it (D27, D3) and, for a
//     `number` channel, while its number is unverified; it clears disabled_reason.
//   - A fallback (FR-041c §6.3) is set to an enabled non-phone channel of the project, or cleared;
//     nil keeps it. Setting one needs no telephony — it is not enabling — and takes the project FOR
//     KEY SHARE before the channel's locks, then the target FOR KEY SHARE (lockPhoneFallbackTargetTx).
//     The audit row is the update's, its target the channel's.
func (s *Store) UpdatePhoneChannel(ctx context.Context, id string, patch PhoneChannelPatch, actor AuditActor,
	authorize func(stored domain.NotificationChannel) error) (domain.NotificationChannel, error) {

	if err := actor.valid(); err != nil {
		return domain.NotificationChannel{}, err
	}
	var (
		normalized string
		hashes     []string
	)
	if patch.Number != nil {
		var err error
		if normalized, hashes, err = s.phoneNumberHashes(*patch.Number); err != nil {
			return domain.NotificationChannel{}, err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: begin update phone channel: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := keyShareChannelOrgTx(ctx, tx, id); err != nil {
		return domain.NotificationChannel{}, err
	}
	if patch.Enabled != nil && *patch.Enabled {
		if err := shareChannelProjectTx(ctx, tx, id); err != nil {
			return domain.NotificationChannel{}, err
		}
	}
	if patch.FallbackChannelID != nil && *patch.FallbackChannelID != "" {
		if err := keyShareChannelProjectTx(ctx, tx, id); err != nil {
			return domain.NotificationChannel{}, err
		}
	}
	stored, storedHash, err := s.lockPhoneChannelTx(ctx, tx, id)
	if err != nil {
		return domain.NotificationChannel{}, err
	}
	if authorize != nil {
		if err := authorize(stored); err != nil {
			return domain.NotificationChannel{}, err
		}
	}
	// The fallback as stored, carried back unchanged by a read-modify-write client, is no edit of it: a
	// rename is not refused because the fallback was disabled since, and a pause stays a pure pause.
	if patch.FallbackChannelID != nil && *patch.FallbackChannelID == stored.FallbackChannelID.ID {
		patch.FallbackChannelID = nil
	}
	settingFallback := patch.FallbackChannelID != nil && *patch.FallbackChannelID != ""

	next := stored
	if patch.FallbackChannelID != nil {
		next.FallbackChannelID.ID = *patch.FallbackChannelID
	}
	if settingFallback {
		ref := phoneChannelFallbackReference{ChannelID: id, FallbackChannelID: next.FallbackChannelID.ID}
		if err := lockPhoneFallbackTargetTx(ctx, tx, ref, stored.ProjectID); err != nil {
			return domain.NotificationChannel{}, err
		}
	}
	if patch.Name != nil {
		next.Name = strings.TrimSpace(*patch.Name)
	}
	numberChanged := false
	switch stored.Recipient {
	case domain.PhoneRecipientUser:
		if patch.Number != nil {
			return domain.NotificationChannel{}, domain.ErrPhoneRecipientFixed
		}
		if patch.RecipientUserID != nil {
			next.RecipientUserID = *patch.RecipientUserID
			if next.RecipientUserID != stored.RecipientUserID && next.DisabledReason == domain.DeliverableRecipientDeleted {
				next.DisabledReason = ""
			}
		}
		if !patch.pureDisable() {
			if err := recipientEligibleTx(ctx, tx, stored.ProjectID, next.RecipientUserID); err != nil {
				return domain.NotificationChannel{}, err
			}
		}
	case domain.PhoneRecipientNumber:
		if patch.RecipientUserID != nil {
			return domain.NotificationChannel{}, domain.ErrPhoneRecipientFixed
		}
		if patch.Number != nil && !containsString(hashes, storedHash) {
			numberChanged = true
			verified := false
			next.NumberVerified = &verified
			next.Enabled = false
			next.DisabledReason = domain.DeliverableNumberUnverified
		}
	}
	switch {
	case patch.Enabled == nil: // as stored, unless a number change switched it off above
	case !*patch.Enabled:
		next.Enabled = false
	case numberChanged: // switched on in the write that leaves the number unverified
		return domain.NotificationChannel{}, domain.ErrPhoneNumberUnverified
	case stored.Enabled: // already on
	default:
		if stored.Recipient == domain.PhoneRecipientNumber && (stored.NumberVerified == nil || !*stored.NumberVerified) {
			return domain.NotificationChannel{}, domain.ErrPhoneNumberUnverified
		}
		if err := checkTelephonyInEffect(ctx, tx, stored.ProjectID, stored.Type); err != nil {
			return domain.NotificationChannel{}, err
		}
		next.Enabled = true
		next.DisabledReason = ""
	}
	next.Config = nil
	if err := next.Validate(); err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: invalid channel: %w", err)
	}

	var enc, hash, masked string
	if numberChanged {
		if enc, err = s.cipher.EncryptBytes([]byte(normalized), channelNumberAAD(id)); err != nil {
			return domain.NotificationChannel{}, fmt.Errorf("store: encrypt channel number: %w", err)
		}
		hash, masked = hashes[0], domain.MaskPhone(normalized)
	}
	// One statement: a number change, its cleared verification and the disable land together (§4.2).
	if _, err := tx.Exec(ctx, `UPDATE notification_channels SET
		    name = $2, enabled = $3, disabled_reason = NULLIF($4, ''), recipient_user_id = NULLIF($5, '')::uuid,
		    number_enc         = CASE WHEN $6 THEN $7 ELSE number_enc END,
		    number_hash        = CASE WHEN $6 THEN $8 ELSE number_hash END,
		    number_masked      = CASE WHEN $6 THEN $9 ELSE number_masked END,
		    number_verified_at = CASE WHEN $6 THEN NULL ELSE number_verified_at END,
		    fallback_channel_id = NULLIF($10, '')::uuid
		WHERE id = $1`,
		id, next.Name, next.Enabled, next.DisabledReason, next.RecipientUserID, numberChanged, enc, hash, masked,
		next.FallbackChannelID.ID); err != nil {
		if isRecipientUserFKViolation(err) {
			return domain.NotificationChannel{}, domain.ErrPhoneRecipientNotEligible
		}
		if isFallbackFKViolation(err) {
			return domain.NotificationChannel{}, domain.ErrPhoneFallbackNotFound
		}
		return domain.NotificationChannel{}, fmt.Errorf("store: update phone channel: %w", err)
	}
	if numberChanged {
		if err := expirePhoneCodesTx(ctx, tx, domain.PhoneSubjectChannel, id); err != nil {
			return domain.NotificationChannel{}, err
		}
	}
	if err := phoneChannelAuditTx(ctx, tx, stored.ProjectID, actor, auditPhoneChannelUpdate, phoneChannelAuditTarget(id, stored.Type)); err != nil {
		return domain.NotificationChannel{}, err
	}
	updated, err := s.readChannelTx(ctx, tx, id)
	if err != nil {
		return domain.NotificationChannel{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: commit update phone channel: %w", err)
	}
	return updated, nil
}

// DeletePhoneChannel deletes a phone channel, ends its codes and audits it, in one transaction.
// authorize is as UpdatePhoneChannel's. ErrNotFound for no channel. Locks: the organization and the
// project FOR KEY SHARE (DeleteOrganization and DeleteProject wait, their cascades never meet this
// write halfway), the channel's (lockPhoneChannelTx), then the channel FOR UPDATE — which waits for
// every delivery holding it FOR KEY SHARE — and only then its delivery rows in id order before the
// DELETE cascades into them.
func (s *Store) DeletePhoneChannel(ctx context.Context, id string, actor AuditActor,
	authorize func(stored domain.NotificationChannel) error) error {

	if err := actor.valid(); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin delete phone channel: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := keyShareChannelOrgTx(ctx, tx, id); err != nil {
		return err
	}
	if err := keyShareChannelProjectTx(ctx, tx, id); err != nil {
		return err
	}
	stored, _, err := s.lockPhoneChannelTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if authorize != nil {
		if err := authorize(stored); err != nil {
			return err
		}
	}
	// The channel FOR UPDATE before any of its delivery rows (final review): a delivery — a reservation
	// re-arming its row, RecordUnsentPhoneDelivery settling one — holds the channel FOR KEY SHARE and
	// then locks its row. lockPhoneChannelTx's FOR NO KEY UPDATE does not conflict with that KEY SHARE,
	// so the rows were taken first and the DELETE then waited for the delivery while the delivery waited
	// for its row (40P01). Taken here, the DELETE waits for every such delivery to commit, as
	// DeleteNotificationChannel's FOR UPDATE does for a write naming a fallback.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM notification_channels WHERE id = $1 FOR UPDATE`, id); err != nil {
		return fmt.Errorf("store: lock the phone channel for delete: %w", err)
	}
	// The cascade deletes the channel's delivery rows in scan order; every multi-row writer of
	// phone_deliveries locks them in id order (R15) — closing a block's codes among them — so they are
	// locked here first, in that order (T2 review).
	if _, err := tx.Exec(ctx, `SELECT 1 FROM phone_deliveries WHERE channel_id = $1 ORDER BY id FOR UPDATE`, id); err != nil {
		return fmt.Errorf("store: lock the phone channel's deliveries: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM notification_channels WHERE id = $1`, id); err != nil {
		return fmt.Errorf("store: delete phone channel: %w", err)
	}
	if err := expirePhoneCodesTx(ctx, tx, domain.PhoneSubjectChannel, id); err != nil {
		return err
	}
	if err := phoneChannelAuditTx(ctx, tx, stored.ProjectID, actor, auditPhoneChannelDelete, phoneChannelAuditTarget(id, stored.Type)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit delete phone channel: %w", err)
	}
	return nil
}

// phoneChannelCodeLocked, when set by a test, runs in SendChannelVerificationCode once it holds the
// channel's row, before the code's charge locks the project's block. nil in production; a test that
// sets it must not run in parallel with another that sends a channel code.
var phoneChannelCodeLocked func(ctx context.Context)

// SendChannelVerificationCode issues a code for a `number` channel's stored number (R5; R6 with the
// channel as subject and requester — the principal who asks: a person's user id, an API token's
// "apitoken:<id>" — as the one whose hour it spends, FR-041a review P2-3) and returns the number and
// the code for the caller to send after the commit. The number leaves the store only here, only to
// receive a code (P1). Refusals, none of which writes anything: domain.ErrPhoneKeyMissing,
// ErrNotFound, domain.ErrPhoneChannelNotNumber, domain.ErrPhoneAlreadyVerified (a verified channel is
// sent no code, §4.2), domain.ErrPhoneSendLimited.
func (s *Store) SendChannelVerificationCode(ctx context.Context, id, requester string, charge ...*domain.PhoneQuotaCharge) (number, code string, err error) {
	if s.cipher == nil {
		return "", "", domain.ErrPhoneKeyMissing
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", "", fmt.Errorf("store: begin send channel code: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The project's row FOR KEY SHARE first (FR-041c §14, code review 2): a code of a channel whose
	// project has its own block locks that block FOR SHARE through its charge (lockPhoneQuotaLimitsTx),
	// after the channel's row. DeleteProject and DeleteOrganization lock the project and then cascade
	// into the block and the channel in the order of their foreign-key triggers — the block's first
	// whenever its trigger's name sorts first — so a send holding the channel and waiting for the block
	// met a deletion holding the block and waiting for the channel (40P01). Holding the project, the
	// send makes the deletion wait before its cascade starts.
	if err := keyShareChannelProjectTx(ctx, tx, id); err != nil {
		return "", "", err
	}
	ch, _, err := s.lockPhoneChannelTx(ctx, tx, id)
	if err != nil {
		return "", "", err
	}
	if phoneChannelCodeLocked != nil {
		phoneChannelCodeLocked(ctx)
	}
	if ch.Recipient == domain.PhoneRecipientNumber && ch.NumberVerified != nil && *ch.NumberVerified {
		return "", "", domain.ErrPhoneAlreadyVerified
	}
	number, hashes, err := s.channelNumberTx(ctx, tx, ch)
	if err != nil {
		return "", "", err
	}
	quota := firstCharge(charge)
	if code, err = s.issuePhoneCodeTx(ctx, tx, domain.PhoneSubjectChannel, id, requester, hashes, quota); err != nil {
		return "", "", s.afterPhoneCodeError(ctx, tx, quota, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", fmt.Errorf("store: commit send channel code: %w", err)
	}
	return number, code, nil
}

// channelNumberTx opens a `number` channel's number and returns it with its hashes under every key.
func (s *Store) channelNumberTx(ctx context.Context, tx pgx.Tx, ch domain.NotificationChannel) (string, []string, error) {
	if ch.Recipient != domain.PhoneRecipientNumber {
		return "", nil, domain.ErrPhoneChannelNotNumber
	}
	var enc string
	if err := tx.QueryRow(ctx, `SELECT number_enc FROM notification_channels WHERE id = $1`, ch.ID).Scan(&enc); err != nil {
		return "", nil, fmt.Errorf("store: read channel number: %w", err)
	}
	pt, err := s.cipher.DecryptBytes(enc, channelNumberAAD(ch.ID))
	if err != nil {
		return "", nil, fmt.Errorf("store: decrypt channel number: %w", err)
	}
	hashes, err := s.cipher.KeyedHashes(phoneNumberHashLabel, pt)
	if err != nil {
		return "", nil, fmt.Errorf("store: hash channel number: %w", err)
	}
	return string(pt), hashes, nil
}

// VerifyChannelNumber judges code against the channel's active code (checkPhoneCodeTx's verdicts,
// committed so a wrong attempt counts) and, on a match for the number the channel holds now, marks
// it verified and audits `notification_channel.verify`. The channel stays as enabled as it was: a
// person switches it on (§4.2). Refusals as SendChannelVerificationCode's, plus the code verdicts.
func (s *Store) VerifyChannelNumber(ctx context.Context, id, code string, actor AuditActor) (domain.NotificationChannel, error) {
	if s.cipher == nil {
		return domain.NotificationChannel{}, domain.ErrPhoneKeyMissing
	}
	if err := actor.valid(); err != nil {
		return domain.NotificationChannel{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: begin verify channel: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := keyShareChannelOrgTx(ctx, tx, id); err != nil {
		return domain.NotificationChannel{}, err
	}
	ch, _, err := s.lockPhoneChannelTx(ctx, tx, id)
	if err != nil {
		return domain.NotificationChannel{}, err
	}
	if ch.Recipient != domain.PhoneRecipientNumber {
		return domain.NotificationChannel{}, domain.ErrPhoneChannelNotNumber
	}
	numberHash, err := s.checkPhoneCodeTx(ctx, tx, domain.PhoneSubjectChannel, id, code)
	if isPhoneCodeVerdict(err) {
		if cerr := tx.Commit(ctx); cerr != nil {
			return domain.NotificationChannel{}, fmt.Errorf("store: commit verification attempt: %w", cerr)
		}
		return domain.NotificationChannel{}, err
	}
	if err != nil {
		return domain.NotificationChannel{}, err
	}
	// The code verifies the number it was SENT to: compared under every key, since the stored hash
	// may predate a rotation while the code's row is under the primary.
	_, hashes, err := s.channelNumberTx(ctx, tx, ch)
	if err != nil {
		return domain.NotificationChannel{}, err
	}
	if !containsString(hashes, numberHash) {
		return domain.NotificationChannel{}, domain.ErrPhoneCodeExpired
	}
	if _, err := tx.Exec(ctx, `UPDATE notification_channels SET number_verified_at = now(),
		    disabled_reason = NULLIF(disabled_reason, 'number_unverified') WHERE id = $1`, id); err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: mark channel number verified: %w", err)
	}
	if err := phoneChannelAuditTx(ctx, tx, ch.ProjectID, actor, auditPhoneChannelVerify, phoneChannelAuditTarget(id, ch.Type)); err != nil {
		return domain.NotificationChannel{}, err
	}
	verified, err := s.readChannelTx(ctx, tx, id)
	if err != nil {
		return domain.NotificationChannel{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.NotificationChannel{}, fmt.Errorf("store: commit verify channel: %w", err)
	}
	return verified, nil
}

// ListPhoneRecipients is every eligible recipient of the project's `user` channels (§4.3), with
// whether each has a verified number — never the number, not even masked.
func (s *Store) ListPhoneRecipients(ctx context.Context, projectID string) ([]domain.PhoneRecipient, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT u.id::text, u.display_name, u.email,
		       EXISTS (SELECT 1 FROM user_phones up WHERE up.user_id = u.id AND up.verified_at IS NOT NULL)
		  FROM users u, (SELECT $1::uuid AS project_id) x
		 WHERE `+phoneRecipientEligibleSQL("x", "u.id")+`
		 ORDER BY lower(u.display_name), lower(u.email), u.id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list phone recipients: %w", err)
	}
	defer rows.Close()
	out := []domain.PhoneRecipient{}
	for rows.Next() {
		var r domain.PhoneRecipient
		if err := rows.Scan(&r.UserID, &r.DisplayName, &r.Email, &r.PhoneVerified); err != nil {
			return nil, fmt.Errorf("store: scan phone recipient: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate phone recipients: %w", err)
	}
	return out, nil
}

// reencryptChannelNumbers rewrites every `number` channel's number under the primary key and
// recomputes its hash, as reencryptUserPhones does for people (D35).
func (s *Store) reencryptChannelNumbers(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT id::text, number_enc, number_hash FROM notification_channels WHERE number_enc IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("store: scan channel numbers for reencrypt: %w", err)
	}
	type row struct{ id, enc, hash string }
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.enc, &r.hash); err != nil {
			rows.Close()
			return fmt.Errorf("store: scan channel number: %w", err)
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: iterate channel numbers: %w", err)
	}
	for _, r := range all {
		// No settle: a channel's number_hash is not unique, so the rewrite cannot meet a 23505.
		if _, err := s.reencryptPhoneNumber(ctx, phoneNumberOwner{
			what: "channel " + r.id, aad: channelNumberAAD(r.id), subjectKind: domain.PhoneSubjectChannel,
			rewrite: `UPDATE notification_channels SET number_enc = $2, number_hash = $3 WHERE id = $1 AND number_enc = $4`,
		}, r.id, r.enc, r.hash); err != nil {
			return err
		}
	}
	return nil
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
