package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

// A project's own telephony block (FR-041c §6.5, migration 00122 `project_telephony`): R1's shape — a
// jsonb document with the two secrets sealed inside it, AEAD-bound to the PROJECT and the field (as a
// project secret is bound to its project, secrets.go), plus the typed columns the SQL predicates read
// (`enabled`, `provider`, and `can_place_calls`, generated as the instance's is), written by one
// statement. Its project's route key lives in telephony_routes (scope 'project').
//
// Locks of every writer of a block — save, removal, regenerate of its route key — in this order:
//
//  0. the project's organization FOR KEY SHARE. Every writer audits in its transaction, and the audit
//     row's foreign key takes that same lock; taken only then, it would wait for a DeleteOrganization
//     that holds the organization FOR UPDATE while its cascade waits for the project row the writer
//     holds (40P01). Taken first, the deletion waits for the writer instead;
//  1. the project's row FOR NO KEY UPDATE. A project with no block has no other row to lock, so this
//     is what serializes two first saves, a save with the D27 barrier (which takes it FOR SHARE,
//     telephonyGateTx) and every writer with DeleteProject (whose DELETE takes it FOR UPDATE before
//     its cascade touches a channel, a route key or a delivery row);
//  2. instance_settings FOR UPDATE (a save does not read the instance's group while an instance save
//     holds it: the 409 below is computed against one instance state; and — code review 2, P2-2 — a
//     reservation or a charge holds it FOR KEY SHARE from its read of the quota limits to its commit,
//     which a project's FIRST block must wait for: it replaces the instance's per-project pair, and
//     there is no block row yet that the reservation could hold. Block writers of two projects
//     serialize here, which an admin's save can afford);
//  3. the block's row FOR UPDATE;
//  4. telephony_routes (the project's key: inserted, replaced or deleted);
//  5. the delivery rows whose codes the change closes, in id order (closeProjectAckCodesTx), as every
//     multi-row writer of phone_deliveries locks them (R15);
//  6. after the audit row, the project's quota counters of this month, when the limit in force for
//     the project changed (rejudgePhoneQuotaTx): the counters are the last rows any transaction locks
//     (phone_quota.go).
//
// A delivery's reservation (FR-041c T4) reads its project's block FOR SHARE after the project's KEY
// SHARE (compatible with 1) and before any delivery row, so it either commits before the block's
// writer gets 3 — and the writer then closes the code it issued — or reads the block as written.
//
// The rule every locker of a block keeps (FR-041c §14, code review 2 of the backend): it has the
// project's row first — FOR KEY SHARE is enough — and the project's row before a channel's. The
// writers above take it FOR NO KEY UPDATE (1); the D27 barrier FOR SHARE (telephonyGateStateTx); a
// reservation and a retry claim FOR KEY SHARE (phone_effective.go, lockPhoneReferencesTx); a quota
// charge or a refusal's record FOR KEY SHARE (lockPhoneQuotaLimitsTx), a fixed number's code before
// its channel's row (SendChannelVerificationCode); reencrypt's rewrite FOR KEY SHARE
// (reencryptProjectTelephonyOnce). DeleteProject and DeleteOrganization hold the project and cascade
// into the block and the channels in the order of their foreign-key triggers' names, which nothing
// fixes — so a transaction that held a block, or a channel, without the project could meet a
// deletion holding the other and waiting for it.

// The secret fields' AAD: the project and the field (D29). The table name is the first part, so a
// ciphertext of one table can never open as another's, nor as a project secret's two-part AAD.
func projectTelephonyAAD(projectID, field string) []byte {
	return secret.CanonicalAAD("project_telephony", projectID, field)
}

// Audit actions and targets of a block's writes (§6.5, PLAN L12). The target names the project, never
// a secret, a number or a key.
const (
	auditProjectTelephonyUpdate     = "project.telephony.update"
	auditProjectTelephonyDelete     = "project.telephony.delete"
	auditProjectTelephonyRegenerate = "project.telephony.routes.regenerate"
)

func projectTelephonyAuditTarget(projectName string) string {
	return "telephony · project " + projectName
}

func projectTelephonyRoutesAuditTarget(projectName string) string {
	return "telephony routes · project " + projectName
}

// projectTelephonyRecord is the stored document: the block's non-secret fields and the two ciphertexts
// (the keys the instance's document uses).
type projectTelephonyRecord struct {
	domain.ProjectTelephony
	AuthTokenEnc string `json:"twilio_auth_token_enc,omitempty"`
	HeadersEnc   string `json:"generic_http_headers_enc,omitempty"`
}

// projectTelephonyBeforeAfter, when set by a test, runs in a block writer's transaction after its
// write: in a save or a removal before the routability is read again, in a regenerate before its
// audit row.
var projectTelephonyBeforeAfter func(ctx context.Context, tx pgx.Tx) error

// GetProjectTelephony reads a project's block with its secrets opened; ok is false when the project
// has none (an unknown or malformed id included). A secret no configured key opens is left empty
// with its own *Unreadable flag; the rest of the block still loads. It is telephony.ProjectSource.
func (s *Store) GetProjectTelephony(ctx context.Context, projectID string) (domain.ProjectTelephony, bool, error) {
	var raw []byte
	var at time.Time
	err := s.pool.QueryRow(ctx, `SELECT telephony, updated_at FROM project_telephony WHERE project_id = $1`, projectID).Scan(&raw, &at)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return domain.ProjectTelephony{}, false, nil
	}
	if err != nil {
		return domain.ProjectTelephony{}, false, fmt.Errorf("store: get project telephony: %w", err)
	}
	pt, err := s.decodeProjectTelephony(projectID, raw)
	if err != nil {
		return domain.ProjectTelephony{}, false, err
	}
	pt.UpdatedAt = at
	return pt, true, nil
}

// decodeProjectTelephony is decodeTelephony for a project's document.
func (s *Store) decodeProjectTelephony(projectID string, raw []byte) (domain.ProjectTelephony, error) {
	var rec projectTelephonyRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return domain.ProjectTelephony{}, fmt.Errorf("store: decode project telephony: %w", err)
	}
	pt := rec.ProjectTelephony
	if rec.AuthTokenEnc != "" {
		if plain, err := s.cipher.DecryptBytes(rec.AuthTokenEnc, projectTelephonyAAD(projectID, telephonyFieldAuthToken)); err != nil {
			pt.AuthTokenUnreadable = true
		} else {
			pt.Twilio.AuthToken = string(plain)
			wipe(plain)
		}
	}
	if rec.HeadersEnc != "" {
		var headers map[string]string
		plain, err := s.cipher.DecryptBytes(rec.HeadersEnc, projectTelephonyAAD(projectID, telephonyFieldHeaders))
		if err == nil {
			err = json.Unmarshal(plain, &headers)
			wipe(plain)
		}
		if err != nil {
			pt.HeadersUnreadable = true
		} else {
			pt.GenericHTTP.Headers = headers
		}
	}
	return pt, nil
}

// ProjectTelephonyEffective is a project's effective configuration (§6.5, D31 rule 1) over the
// instance's group and the project's block as stored now, read in one statement.
// ErrNotFound for an unknown project.
func (s *Store) ProjectTelephonyEffective(ctx context.Context, projectID string) (domain.EffectiveTelephony, error) {
	var instRaw, blockRaw []byte
	var at *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT (SELECT telephony FROM instance_settings WHERE id = true), pt.telephony, pt.updated_at
		  FROM projects p LEFT JOIN project_telephony pt ON pt.project_id = p.id
		 WHERE p.id = $1`, projectID).Scan(&instRaw, &blockRaw, &at)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return domain.EffectiveTelephony{}, ErrNotFound
	}
	if err != nil {
		return domain.EffectiveTelephony{}, fmt.Errorf("store: project telephony effective: %w", err)
	}
	inst, err := s.decodeTelephony(instRaw)
	if err != nil {
		return domain.EffectiveTelephony{}, err
	}
	if blockRaw == nil {
		return domain.EffectiveTelephonyFor(inst, nil), nil
	}
	block, err := s.decodeProjectTelephony(projectID, blockRaw)
	if err != nil {
		return domain.EffectiveTelephony{}, err
	}
	if at != nil {
		block.UpdatedAt = *at
	}
	return domain.EffectiveTelephonyFor(inst, &block), nil
}

// ProjectTelephonyInbound is the `inbound` object of a project's own block (§5.1, §6.5): the state of
// its effective configuration and the three URLs under the project's route key (none while the
// block's provider has no inbound). ErrNotFound when the project has no block.
func (s *Store) ProjectTelephonyInbound(ctx context.Context, projectID string) (domain.TelephonyInbound, error) {
	eff, err := s.ProjectTelephonyEffective(ctx, projectID)
	if err != nil {
		return domain.TelephonyInbound{}, err
	}
	if !eff.OwnBlock {
		return domain.TelephonyInbound{}, ErrNotFound
	}
	key, err := projectRouteKeyTx(ctx, s.pool, projectID)
	if err != nil {
		return domain.TelephonyInbound{}, err
	}
	return domain.NewTelephonyInbound(eff.Settings, key), nil
}

// lockProjectForTelephonyTx is locks 0 and 1 of a block's writers: the project's organization FOR KEY
// SHARE, then the project's row FOR NO KEY UPDATE and its name for the audit target. ErrNotFound for
// an unknown or malformed id.
func lockProjectForTelephonyTx(ctx context.Context, tx pgx.Tx, projectID string) (string, error) {
	var one int
	// lock-order: one row, the organization of one project.
	err := tx.QueryRow(ctx, `SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id
		 WHERE p.id = $1 FOR KEY SHARE OF o`, projectID).Scan(&one)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: lock the project's organization for telephony: %w", err)
	}
	var name string
	err = tx.QueryRow(ctx, `SELECT name FROM projects WHERE id = $1 FOR NO KEY UPDATE`, projectID).Scan(&name)
	if noRows(err) || isInvalidTextRepresentation(err) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: lock project for telephony: %w", err)
	}
	return name, nil
}

// lockInstanceTelephonyTx is lock 2: the instance's settings row FOR UPDATE (none stored: nothing to
// lock — telephony was never saved, and nothing can be reserved through it).
func lockInstanceTelephonyTx(ctx context.Context, tx pgx.Tx) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM instance_settings WHERE id = true FOR UPDATE`).Scan(&one)
	if err != nil && !noRows(err) {
		return fmt.Errorf("store: lock the instance's telephony: %w", err)
	}
	return nil
}

// SaveProjectTelephony writes a project's block (§6.5). The caller has normalized the block and run
// telephony.ValidateProjectSettings; the store judges the domain rules again (a 0 quota is never
// written) and the credential's presence after the stored secret is merged in.
//
//   - Refused without the at-rest key (D29: domain.ErrEncryptionKeyMissing) and for headers_clear
//     together with new headers (domain.ErrTelephonyHeadersConflict); ErrNotFound for no project.
//   - A blank auth token or an empty headers map keeps what is stored (re-encrypted under the primary
//     key, as the instance's save does); HeadersClear removes the map.
//   - A block whose provider has inbound (Twilio) gets the project's route key on its first such save,
//     and keeps it; a block saved with a provider without inbound loses it, and the open codes issued
//     through it (`provider_scope = 'project'` rows of the project) close in the same transaction.
//   - The paging services OF THIS PROJECT that are routable before the write and are not after it are
//     computed in its transaction; unless opts.ConfirmUnroutable, a non-empty list rolls everything
//     back and is returned as *domain.ServicesWithoutRouteError.
//   - Audited `project.telephony.update`, target `telephony · project <name>`, in the same transaction.
//   - A limit in force for the project that the save changes — the block's own pair, or the instance's
//     per-project pair it replaces on a first save — judges this month's counter of the project and
//     that kind anew in the same transaction (§6.1, rejudgePhoneQuotaTx); no other project's.
func (s *Store) SaveProjectTelephony(ctx context.Context, projectID string, pt domain.ProjectTelephony,
	opts domain.TelephonySaveOptions, actor AuditActor) error {

	if err := actor.valid(); err != nil {
		return err
	}
	if s.cipher == nil {
		return domain.ErrEncryptionKeyMissing
	}
	if opts.HeadersClear && len(pt.GenericHTTP.Headers) > 0 {
		return domain.ErrTelephonyHeadersConflict
	}
	if err := pt.Validate(); err != nil {
		return err
	}
	pt.AuthTokenUnreadable, pt.HeadersUnreadable = false, false

	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		name, err := lockProjectForTelephonyTx(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if err := lockInstanceTelephonyTx(ctx, tx); err != nil {
			return err
		}
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT telephony FROM project_telephony WHERE project_id = $1 FOR UPDATE`, projectID).Scan(&raw)
		if err != nil && !noRows(err) {
			return fmt.Errorf("store: lock project telephony: %w", err)
		}
		var stored projectTelephonyRecord
		var storedBlock *domain.ProjectTelephony
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &stored); err != nil {
				return fmt.Errorf("store: decode stored project telephony: %w", err)
			}
			storedBlock = &stored.ProjectTelephony
		}
		wasQuota, err := projectQuotaInForceTx(ctx, tx, storedBlock)
		if err != nil {
			return err
		}

		// PLAN L14: a limit the request did not name keeps what this transaction locked.
		if opts.KeepQuota.SMSSegments {
			pt.QuotaSMSSegments = stored.QuotaSMSSegments
		}
		if opts.KeepQuota.CallMinutes {
			pt.QuotaCallMinutes = stored.QuotaCallMinutes
		}
		rec := projectTelephonyRecord{ProjectTelephony: pt}
		tokenAAD := projectTelephonyAAD(projectID, telephonyFieldAuthToken)
		headersAAD := projectTelephonyAAD(projectID, telephonyFieldHeaders)
		if rec.AuthTokenEnc, err = s.reencryptKeptSecretAAD(stored.AuthTokenEnc, tokenAAD, telephonyFieldAuthToken); err != nil {
			return err
		}
		if rec.HeadersEnc, err = s.reencryptKeptSecretAAD(stored.HeadersEnc, headersAAD, telephonyFieldHeaders); err != nil {
			return err
		}
		if token := strings.TrimSpace(pt.Twilio.AuthToken); token != "" {
			if rec.AuthTokenEnc, err = s.cipher.EncryptBytes([]byte(token), tokenAAD); err != nil {
				return fmt.Errorf("store: encrypt project telephony auth token: %w", err)
			}
		}
		switch {
		case opts.HeadersClear:
			rec.HeadersEnc = ""
		case len(pt.GenericHTTP.Headers) > 0:
			plain, merr := json.Marshal(pt.GenericHTTP.Headers)
			if merr != nil {
				return fmt.Errorf("store: encode project telephony headers: %w", merr)
			}
			rec.HeadersEnc, err = s.cipher.EncryptBytes(plain, headersAAD)
			wipe(plain)
			if err != nil {
				return fmt.Errorf("store: encrypt project telephony headers: %w", err)
			}
		}
		if err := pt.ValidateCredentials(rec.AuthTokenEnc != ""); err != nil {
			return err
		}

		before, err := ownsPagingRoutableProjectTx(ctx, tx, projectID)
		if err != nil {
			return err
		}
		doc, err := json.Marshal(rec)
		if err != nil {
			return fmt.Errorf("store: encode project telephony: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO project_telephony (project_id, telephony, enabled, provider, updated_at)
			VALUES ($1, $2, $3, NULLIF($4, ''), now())
			ON CONFLICT (project_id) DO UPDATE
			   SET telephony = EXCLUDED.telephony, enabled = EXCLUDED.enabled, provider = EXCLUDED.provider,
			       updated_at = now()`, projectID, doc, pt.Enabled, pt.Provider); err != nil {
			return fmt.Errorf("store: write project telephony: %w", err)
		}
		if domain.TelephonyProviderSupportsInbound(pt.Provider) {
			if err := ensureProjectRouteKeyTx(ctx, tx, projectID); err != nil {
				return err
			}
		} else if err := dropProjectRouteTx(ctx, tx, projectID); err != nil {
			return err
		}
		if err := projectRouteCheckTx(ctx, tx, projectID, before, opts); err != nil {
			return err
		}
		if err := insertProjectAudit(ctx, tx, projectID, actor, auditProjectTelephonyUpdate, projectTelephonyAuditTarget(name)); err != nil {
			return err
		}
		return rejudgeChangedPhoneQuotaTx(ctx, tx, rejudgeProject, projectID, wasQuota,
			domain.TelephonyQuotaLimits{SMSSegments: pt.QuotaSMSSegments, CallMinutes: pt.QuotaCallMinutes})
	})
}

// projectQuotaInForceTx is the project's pair of limits in force (§6.1, §6.5) with block as its block
// (nil: none) — the block's own pair, or the instance's per-project pair read in tx — what a block's
// save or removal compares the pair it leaves in force with (rejudgeChangedPhoneQuotaTx): a block that
// comes or goes changes the limit in force as a changed pair does.
func projectQuotaInForceTx(ctx context.Context, tx pgx.Tx, block *domain.ProjectTelephony) (domain.TelephonyQuotaLimits, error) {
	if block != nil {
		return domain.TelephonyQuotaLimits{SMSSegments: block.QuotaSMSSegments, CallMinutes: block.QuotaCallMinutes}, nil
	}
	inst, err := readInstanceTelephonyDoc(ctx, tx)
	if err != nil {
		return domain.TelephonyQuotaLimits{}, err
	}
	return quotaLimitsFor(inst, nil).project, nil
}

// DeleteProjectTelephony removes a project's block (§6.5): the project returns to the instance's
// configuration. Its route key goes with it and the open codes issued through it close, in the same
// transaction; the 409 of §4.1 and the audit row `project.telephony.delete` are SaveProjectTelephony's,
// and so is the judging anew of the project's counters when the instance's per-project pair, now in
// force, differs from the block's.
// ErrNotFound when the project has no block. No key is needed: nothing is stored.
func (s *Store) DeleteProjectTelephony(ctx context.Context, projectID string, opts domain.TelephonySaveOptions,
	actor AuditActor) error {

	if err := actor.valid(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		name, err := lockProjectForTelephonyTx(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if err := lockInstanceTelephonyTx(ctx, tx); err != nil {
			return err
		}
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT telephony FROM project_telephony WHERE project_id = $1 FOR UPDATE`, projectID).Scan(&raw)
		if noRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock project telephony: %w", err)
		}
		block, err := decodeProjectBlockDoc(raw)
		if err != nil {
			return err
		}
		wasQuota, err := projectQuotaInForceTx(ctx, tx, block)
		if err != nil {
			return err
		}
		nowQuota, err := projectQuotaInForceTx(ctx, tx, nil)
		if err != nil {
			return err
		}
		before, err := ownsPagingRoutableProjectTx(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM project_telephony WHERE project_id = $1`, projectID); err != nil {
			return fmt.Errorf("store: delete project telephony: %w", err)
		}
		if err := dropProjectRouteTx(ctx, tx, projectID); err != nil {
			return err
		}
		if err := projectRouteCheckTx(ctx, tx, projectID, before, opts); err != nil {
			return err
		}
		if err := insertProjectAudit(ctx, tx, projectID, actor, auditProjectTelephonyDelete, projectTelephonyAuditTarget(name)); err != nil {
			return err
		}
		return rejudgeChangedPhoneQuotaTx(ctx, tx, rejudgeProject, projectID, wasQuota, nowQuota)
	})
}

// projectRouteCheckTx is the after-half of §4.1's 409 for a project's write: the project's paging
// services routable before and not now, refused unless confirmed.
func projectRouteCheckTx(ctx context.Context, tx pgx.Tx, projectID string,
	before map[string]domain.ServiceWithoutRoute, opts domain.TelephonySaveOptions) error {
	if projectTelephonyBeforeAfter != nil {
		if err := projectTelephonyBeforeAfter(ctx, tx); err != nil {
			return err
		}
	}
	after, err := ownsPagingRoutableProjectTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if list, total := servicesLosingRoute(before, after); total > 0 && !opts.ConfirmUnroutable {
		return &domain.ServicesWithoutRouteError{Services: list, Total: total}
	}
	return nil
}

// ensureProjectRouteKeyTx creates the project's route key when it has none and never changes one.
func ensureProjectRouteKeyTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	key, err := newTelephonyRouteKey()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO telephony_routes (route_key, scope, project_id) VALUES ($1, 'project', $2)
		ON CONFLICT DO NOTHING`, key, projectID); err != nil {
		return fmt.Errorf("store: create the project's route key: %w", err)
	}
	return nil
}

// dropProjectRouteTx deletes the project's route key — a request on it then meets the 403 of an
// unknown key (§6.5) — and closes the open codes issued through the block (closeProjectAckCodesTx).
func dropProjectRouteTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM telephony_routes WHERE scope = 'project' AND project_id = $1`, projectID); err != nil {
		return fmt.Errorf("store: delete the project's route key: %w", err)
	}
	return closeProjectAckCodesTx(ctx, tx, projectID)
}

// closeProjectAckCodesTx closes the open ACK codes issued through a project's own account — its rows
// with provider_scope 'project' (PLAN L1) — locking them in id order (R15) as every multi-row writer
// of phone_deliveries does. A code issued through the instance's provider stays open: its replies
// arrive on the instance's route, which this change does not touch.
func closeProjectAckCodesTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	if _, err := tx.Exec(ctx, `WITH c AS (
		    SELECT id FROM phone_deliveries
		     WHERE project_id = $1 AND provider_scope = 'project' AND ack_open
		     ORDER BY id FOR UPDATE)
		UPDATE phone_deliveries d SET ack_open = false
		  FROM c WHERE d.id = c.id`, projectID); err != nil {
		return fmt.Errorf("store: close the codes issued through the project's block: %w", err)
	}
	return nil
}

// RegenerateProjectTelephonyRoutes replaces a project's route key (§6.5) and audits it
// (`project.telephony.routes.regenerate`, target `telephony routes · project <name>`, PLAN L12) in ONE
// transaction, under the block writers' lock order; the answer is the project's `inbound` object under
// the key this call wrote. ErrNotFound for no project; ErrTelephonyNotConfigured when the project has
// no key — no block, or a block whose provider has no inbound — with nothing written.
func (s *Store) RegenerateProjectTelephonyRoutes(ctx context.Context, projectID string, actor AuditActor) (domain.TelephonyInbound, error) {
	if err := actor.valid(); err != nil {
		return domain.TelephonyInbound{}, err
	}
	key, err := newTelephonyRouteKey()
	if err != nil {
		return domain.TelephonyInbound{}, err
	}
	var in domain.TelephonyInbound
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		name, err := lockProjectForTelephonyTx(ctx, tx, projectID)
		if err != nil {
			return err
		}
		var written string
		err = tx.QueryRow(ctx, `UPDATE telephony_routes SET route_key = $1
			 WHERE scope = 'project' AND project_id = $2 RETURNING route_key`, key, projectID).Scan(&written)
		if noRows(err) {
			return ErrTelephonyNotConfigured
		}
		if err != nil {
			return fmt.Errorf("store: regenerate the project's route key: %w", err)
		}
		if projectTelephonyBeforeAfter != nil {
			if err := projectTelephonyBeforeAfter(ctx, tx); err != nil {
				return err
			}
		}
		var instRaw, blockRaw []byte
		if err := tx.QueryRow(ctx, `
			SELECT (SELECT telephony FROM instance_settings WHERE id = true),
			       (SELECT telephony FROM project_telephony WHERE project_id = $1)`, projectID).Scan(&instRaw, &blockRaw); err != nil {
			return fmt.Errorf("store: read the project's telephony: %w", err)
		}
		inst, err := s.decodeTelephony(instRaw)
		if err != nil {
			return err
		}
		var block *domain.ProjectTelephony
		if blockRaw != nil {
			b, err := s.decodeProjectTelephony(projectID, blockRaw)
			if err != nil {
				return err
			}
			block = &b
		}
		if err := insertProjectAudit(ctx, tx, projectID, actor, auditProjectTelephonyRegenerate,
			projectTelephonyRoutesAuditTarget(name)); err != nil {
			return err
		}
		in = domain.NewTelephonyInbound(domain.EffectiveTelephonyFor(inst, block).Settings, written)
		return nil
	})
	if err != nil {
		return domain.TelephonyInbound{}, err
	}
	return in, nil
}

// projectRouteKeyTx is a project's route key, or "" when it has none.
func projectRouteKeyTx(ctx context.Context, q dbConn, projectID string) (string, error) {
	var key string
	err := q.QueryRow(ctx, `SELECT route_key FROM telephony_routes WHERE scope = 'project' AND project_id = $1`,
		projectID).Scan(&key)
	if noRows(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: project route key: %w", err)
	}
	return key, nil
}

// reencryptProjectTelephonyBeforeWrite, when set by a test, runs between reencrypt's read of a block's
// document and its compare-and-set write.
var reencryptProjectTelephonyBeforeWrite func(ctx context.Context, projectID string)

// reencryptProjectTelephonySecrets rewrites every project block's two ciphertexts under the primary
// key (§6.5: "covered by cerbix reencrypt"), each block with its document as the compare-and-set and
// reencryptTelephonyAttempts attempts, as reencryptTelephonySecrets does for the instance's. A block
// deleted meanwhile is done; a secret that is not a string, or that no configured key opens, is an
// error naming the field and the project, never skipped.
func (s *Store) reencryptProjectTelephonySecrets(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT project_id::text FROM project_telephony ORDER BY project_id`)
	if err != nil {
		return fmt.Errorf("store: scan project telephony for reencrypt: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("store: scan project telephony for reencrypt: %w", err)
	}
	for _, id := range ids {
		done := false
		for attempt := 0; attempt < reencryptTelephonyAttempts && !done; attempt++ {
			if done, err = s.reencryptProjectTelephonyOnce(ctx, id); err != nil {
				return err
			}
		}
		if !done {
			return fmt.Errorf("store: rewrite the telephony secrets of project %s: the block changed under each of %d attempts; run cerbix reencrypt again",
				id, reencryptTelephonyAttempts)
		}
	}
	return nil
}

// reencryptProjectTelephonyOnce is one read-and-CAS of one block; done is false only when the CAS
// changed nothing because the document changed after the read.
func (s *Store) reencryptProjectTelephonyOnce(ctx context.Context, projectID string) (done bool, err error) {
	var raw []byte
	err = s.pool.QueryRow(ctx, `SELECT telephony FROM project_telephony WHERE project_id = $1`, projectID).Scan(&raw)
	if noRows(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: read project telephony for reencrypt: %w", err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, fmt.Errorf("store: decode project telephony for reencrypt: %w", err)
	}
	changed := false
	for _, f := range telephonySecretFields {
		v, ok := doc[f.key]
		if !ok || string(v) == "null" {
			continue
		}
		var token string
		if err := json.Unmarshal(v, &token); err != nil {
			return false, fmt.Errorf("store: project %s telephony %s is not a stored ciphertext", projectID, f.field)
		}
		if token == "" {
			continue
		}
		aad := projectTelephonyAAD(projectID, f.field)
		plain, err := s.cipher.DecryptBytes(token, aad)
		if err != nil {
			return false, fmt.Errorf("store: decrypt project %s telephony %s: %w", projectID, f.field, err)
		}
		next, err := s.cipher.EncryptBytes(plain, aad)
		wipe(plain)
		if err != nil {
			return false, fmt.Errorf("store: encrypt project %s telephony %s: %w", projectID, f.field, err)
		}
		enc, _ := json.Marshal(next)
		doc[f.key] = enc
		changed = true
	}
	if !changed {
		return true, nil
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return false, fmt.Errorf("store: encode project telephony for reencrypt: %w", err)
	}
	if reencryptProjectTelephonyBeforeWrite != nil {
		reencryptProjectTelephonyBeforeWrite(ctx, projectID)
	}
	// The write locks the block, so it takes the project's row FOR KEY SHARE first, as every locker of a
	// block does (the file's header). It holds nothing else, so it could close no cycle; the rule is kept
	// so that it holds without exceptions to reason about.
	var rewritten bool
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := keyShareProjectTx(ctx, tx, projectID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE project_telephony SET telephony = $1::jsonb
			 WHERE project_id = $2 AND telephony = $3::jsonb`, string(out), projectID, string(raw))
		if err != nil {
			return fmt.Errorf("store: rewrite project telephony secrets: %w", err)
		}
		rewritten = tag.RowsAffected() == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	return rewritten, nil
}
