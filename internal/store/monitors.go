package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// ErrNoAtRestKey is returned when a write carries a value the encrypted-at-rest
// classification covers and no `security.encryption_key` is configured. It is a WRITE
// refusal on purpose (FR-028 §10 rule 2): the alternative shapes were storing the value in
// cleartext behind a warning, or taking instance readiness down — and a monitoring service
// must not go down because of an unset variable.
var ErrNoAtRestKey = errors.New("store: no at-rest encryption key configured")

// SecretRefNotFoundError means a prepared monitor setting references no secret with
// that name in the monitor's project. The name is inventory metadata (never a value),
// safe to return as a bounded 400/bundle diagnostic.
type SecretRefNotFoundError struct {
	Setting string
	Name    string
}

// ErrSecretsFeatureDisabled prevents non-HTTP writers (notably MaC) from
// introducing inventory references while the operator-visible feature is off.
var ErrSecretsFeatureDisabled = errors.New("store: secret inventory is disabled")

func (e SecretRefNotFoundError) Error() string {
	return fmt.Sprintf("store: secret reference %q for setting %q was not found in the project", e.Name, e.Setting)
}

// ErrMonitorSlugImmutable is returned when an update submits a slug different from the
// stored one. The slug is the reference key a service declaration uses; a silently ignored
// change would leave the caller believing a rename happened.
var ErrMonitorSlugImmutable = errors.New("store: monitor slug is immutable")

// revisionFenceSetSQL is the D-0142 fence: bump the config generation and reset the
// freshness watermark, preserving it for push monitors (a push monitor has no scheduled
// out-of-order compare, so nulling it would fall back to created_at and fire a FALSE
// dead-man DOWN). UpdateMonitor and the secret-rotation fence MUST apply it identically —
// a review specifically required the rotation fence to match character for character — so
// it is one constant rather than two copies that can drift.
const revisionFenceSetSQL = `execution_revision = execution_revision + 1,
		        last_result_ts = CASE WHEN type = 'push' THEN last_result_ts ELSE NULL END`

// writeRevisionTimeline records what a monitor's CURRENT configuration generation IS, in the
// transaction that created it (FR-032 phase A, D-0237).
//
// `monitors.execution_revision` is a bare counter: it says a monitor is on generation 7 and nothing
// records what generation 7 WAS. The expected-run ledger must attribute a window's interval, timeout
// and retry count to the configuration in force for THAT window rather than to the monitor's current
// fields, so every bump of the D-0142 fence has to leave a row behind. A generation with no row is a
// window whose configuration cannot be described.
//
// EVERY caller of `revisionFenceSetSQL` must call this in the same transaction — there are four of
// them, not one, and three are outside `updateMonitorTx`: retire, restore and the secret-rotation
// fence. `TestEveryRevisionFenceWritesItsTimelineRow` parses this package and fails when a fifth
// appears without it. Migration 00128 raises the generation too, with its own copy of the fence and
// of this statement frozen at schema 128 (iter-0232 round 8), and its tests hold that pairing.
//
// Variadic and set-based because the rotation fence is a BULK bump: one statement raises the
// generation of every monitor referencing a rotated secret, and each of them needs its own row.
//
// `projectID` is required rather than derived, so this statement's SCOPE matches the bump's. I first
// argued the predicate was unnecessary — the ids all come from project-scoped queries, and a stray
// id could only ever record a generation that genuinely is in force — and a reviewer pointed out
// that the AST guard protects against a fifth SITE, not against a future CALLER handing this helper
// a list it did not scope. The guard cannot see that, so the SQL does.
//
// `effective_from` is `statement_timestamp()` rather than `monitors.updated_at`, and the difference
// matters: the rotation fence does NOT touch `updated_at` (it sets only the two fence columns), so
// reading it back would date a brand-new generation to the previous write — potentially days early.
// The generation becomes effective when the bump commits. The MIGRATION's backfill uses `updated_at`
// instead, because for a generation that already existed that is the only instant it can honestly
// claim.
func writeRevisionTimeline(ctx context.Context, tx pgx.Tx, projectID string, monitorIDs ...string) error {
	if len(monitorIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO monitor_execution_revisions
		     (project_id, monitor_id, execution_revision,
		      interval_seconds, confirm_interval_seconds, timeout_seconds, retries, effective_from)
		 SELECT m.project_id, m.id, m.execution_revision,
		        m.interval_seconds, m.confirm_interval_seconds, m.timeout_seconds, m.retries,
		        statement_timestamp()
		   FROM monitors m
		  WHERE m.id = ANY($1::uuid[]) AND m.project_id = $2
		 ON CONFLICT (monitor_id, execution_revision) DO NOTHING`,
		monitorIDs, projectID); err != nil {
		return fmt.Errorf("store: write revision timeline: %w", err)
	}
	return nil
}

// monitorRefSettings is the ONE place that decides which config keys are inventory
// references. A credentialed type contributes `password_ref` as it always has; a synthetic
// monitor contributes one `scenario_secret_<binding>_ref` per binding (FR-028 stage 2).
// Keeping both in one function is what lets normalization, rename, rotation and deletion
// treat a scenario binding as an ordinary reference — the reason the ref NAME lives in a
// flat key rather than inside the scenario JSON.
func monitorRefSettings(m domain.Monitor) map[string]string {
	refs := map[string]string{}
	if domain.CredentialedType(m.Type) {
		for _, setting := range []string{"password_ref"} {
			if name := m.Config[setting]; name != "" {
				refs[setting] = name
			}
		}
	}
	// Synthetic only: the key means "scenario binding", and on any other type it means
	// nothing at all. Domain validation refuses it there, and this gate stops a stored key
	// from being written back as a reference — which is also what makes the repair an
	// ordinary edit: drop the key, and the next update clears the ref row with it.
	if m.Type == domain.MonitorSynthetic {
		for _, key := range domain.ScenarioSecretRefKeys(m.Config) {
			if name := strings.TrimSpace(m.Config[key]); name != "" {
				refs[key] = name
			}
		}
	}
	// FR-029, and type-scoped for the same reason: a `canary_secret_*` key means nothing on any
	// other type, and contributing it there would write a ref row for a monitor that can never
	// consume it.
	if m.Type == domain.MonitorAsyncCanary {
		for _, key := range domain.CanarySecretRefKeys(m.Config) {
			if name := strings.TrimSpace(m.Config[key]); name != "" {
				refs[key] = name
			}
		}
	}
	return refs
}

// monitorSecretBindings resolves every prepared *_ref setting under FOR KEY SHARE.
// Callers MUST invoke it before locking/writing monitor rows: secret rows by id, then
// monitor rows is the fixed §4.3 lock order shared with rename/rotation. The query carries
// project_id in every predicate, so a same-named secret in another tenant is invisible.
func (s *Store) monitorSecretBindings(ctx context.Context, tx pgx.Tx, projectID string, m domain.Monitor) (map[string]string, error) {
	refs := monitorRefSettings(m)
	if len(refs) == 0 {
		return map[string]string{}, nil
	}
	if !s.secretsEnabled {
		return nil, ErrSecretsFeatureDisabled
	}
	names := make([]string, 0, len(refs))
	for _, name := range refs {
		names = append(names, name)
	}
	sort.Strings(names)
	rows, err := tx.Query(ctx,
		`SELECT id::text, name FROM project_secrets
		  WHERE project_id = $1 AND name = ANY($2::text[])
		  ORDER BY id FOR KEY SHARE`, projectID, names)
	if err != nil {
		return nil, fmt.Errorf("store: resolve monitor secret refs: %w", err)
	}
	defer rows.Close()
	idByName := make(map[string]string, len(names))
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("store: scan monitor secret ref: %w", err)
		}
		idByName[name] = id
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate monitor secret refs: %w", err)
	}
	bindings := make(map[string]string, len(refs))
	for setting, name := range refs {
		id, ok := idByName[name]
		if !ok {
			return nil, SecretRefNotFoundError{Setting: setting, Name: name}
		}
		bindings[setting] = id
	}
	return bindings, nil
}

// planSecretBindings resolves the *_ref settings of MANY monitors in ONE id-ordered lock
// step, and is what an APPLY must use instead of calling monitorSecretBindings per entry.
//
// The fixed §4.3 order is "secret rows by id asc, then monitor rows". Resolving per entry
// satisfies that order within one entry and violates it across a bundle: the transaction
// takes S1, M1, S2, M2 …, so a concurrent rotate or rename — which takes ALL its secret
// rows in id order first — can hold S2 while waiting for M1, and deadlock. The outcome is
// fail-safe (both sides abort, the bundle keeps its last-known-good, `lock_timeout`
// bounds the wait), but a deadlock under normal operation is not a design, and a bundle
// large enough makes it likely rather than theoretical.
//
// It returns the UID that failed alongside the error so the caller can still attribute a
// missing reference to the entry that declared it.
func (s *Store) planSecretBindings(ctx context.Context, tx pgx.Tx, projectID string, byUID map[string]domain.Monitor) (map[string]map[string]string, string, error) {
	refsByUID := make(map[string]map[string]string, len(byUID))
	uids := make([]string, 0, len(byUID))
	names := map[string]bool{}
	for uid, m := range byUID {
		refs := monitorRefSettings(m)
		if len(refs) == 0 {
			continue
		}
		for _, name := range refs {
			names[name] = true
		}
		refsByUID[uid] = refs
		uids = append(uids, uid)
	}
	if len(refsByUID) == 0 {
		return map[string]map[string]string{}, "", nil
	}
	sort.Strings(uids) // deterministic attribution when several entries are affected
	if !s.secretsEnabled {
		return nil, uids[0], ErrSecretsFeatureDisabled
	}
	wanted := make([]string, 0, len(names))
	for name := range names {
		wanted = append(wanted, name)
	}
	sort.Strings(wanted)
	rows, err := tx.Query(ctx,
		`SELECT id::text, name FROM project_secrets
		  WHERE project_id = $1 AND name = ANY($2::text[])
		  ORDER BY id FOR KEY SHARE`, projectID, wanted)
	if err != nil {
		return nil, "", fmt.Errorf("store: resolve plan secret refs: %w", err)
	}
	defer rows.Close()
	idByName := make(map[string]string, len(wanted))
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, "", fmt.Errorf("store: scan plan secret ref: %w", err)
		}
		idByName[name] = id
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("store: iterate plan secret refs: %w", err)
	}
	out := make(map[string]map[string]string, len(refsByUID))
	for _, uid := range uids {
		bindings := make(map[string]string, len(refsByUID[uid]))
		settings := make([]string, 0, len(refsByUID[uid]))
		for setting := range refsByUID[uid] {
			settings = append(settings, setting)
		}
		sort.Strings(settings)
		for _, setting := range settings {
			name := refsByUID[uid][setting]
			id, ok := idByName[name]
			if !ok {
				return nil, uid, SecretRefNotFoundError{Setting: setting, Name: name}
			}
			bindings[setting] = id
		}
		out[uid] = bindings
	}
	return out, "", nil
}

// replaceMonitorSecretRefsTx makes the normalized ref table exactly match the
// already-prepared config. The referenced secret rows remain key-share locked until commit.
func replaceMonitorSecretRefsTx(ctx context.Context, tx pgx.Tx, monitorID, projectID string, bindings map[string]string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM monitor_secret_refs WHERE monitor_id = $1 AND project_id = $2`, monitorID, projectID); err != nil {
		return fmt.Errorf("store: clear monitor secret refs: %w", err)
	}
	keys := make([]string, 0, len(bindings))
	for setting := range bindings {
		keys = append(keys, setting)
	}
	sort.Strings(keys)
	for _, setting := range keys {
		if _, err := tx.Exec(ctx,
			`INSERT INTO monitor_secret_refs (monitor_id, project_id, setting_key, secret_id)
			 VALUES ($1,$2,$3,$4)`, monitorID, projectID, setting, bindings[setting]); err != nil {
			return fmt.Errorf("store: insert monitor secret ref %q: %w", setting, err)
		}
	}
	return nil
}

// monitorSecretRefsTx reads a monitor's CURRENT normalized credential references, so a caller
// whose write touches no credential can carry them forward instead of rewriting them to empty.
func monitorSecretRefsTx(ctx context.Context, tx pgx.Tx, monitorID string) (map[string]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT setting_key, secret_id::text FROM monitor_secret_refs WHERE monitor_id = $1`, monitorID)
	if err != nil {
		return nil, fmt.Errorf("store: read monitor secret refs: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, id string
		if err := rows.Scan(&key, &id); err != nil {
			return nil, fmt.Errorf("store: scan monitor secret ref: %w", err)
		}
		out[key] = id
	}
	return out, rows.Err()
}

// monitorColumns includes a correlated aggregate for depends_on; the bare `id`
// inside it resolves to the outer monitors row under any table alias.
const monitorColumns = "id, project_id, name, type, target, interval_seconds, timeout_seconds, retries, conditions, enabled, status, created_at, updated_at, push_token_enc, method, grace_seconds, config, auto_incident, failure_threshold, renotify_seconds, tags, region, escalation_policy_id, confirm_interval_seconds, consecutive_failures, execution_revision, state_sequence, last_probe_error_reason, last_probe_error_at, last_probe_error_job_id, " +
	"(SELECT COALESCE(array_agg(d.depends_on_id::text ORDER BY d.created_at), '{}') FROM monitor_dependencies d WHERE d.monitor_id = id) AS depends_on, slug, " +
	// FR-021 §15.5: the composite lifecycle. `superseded_by_service_id` is the two-ended link a
	// service's page renders from; `retired_at` is the lifecycle statement, while `enabled`
	// stays the execution switch. New columns append at the END, here and in scanMonitorMode.
	"COALESCE(superseded_by_service_id::text,''), retired_at, " +
	// FR-030: appended at the END, here and in the scan below, as every column before it was.
	"description, " +
	// FR-043 §5: appended at the END, here and in scanMonitorAs, in this order.
	"recovery_threshold, consecutive_successes, recovery_started_at"

// methodOrGet keeps the NOT NULL method column concrete; the prober ignores it
// for non-HTTP monitors.
func methodOrGet(m domain.Monitor) string {
	if m.Method == "" {
		return "GET"
	}
	return m.Method
}

// nullableID maps an empty id to SQL NULL (empty string is not a valid uuid) and a
// set id to itself, for nullable-fk columns like monitors.escalation_policy_id.
func nullableID(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

// readMode is what a caller has been AUTHORIZED to receive, named at the call site instead
// of passed as a boolean (FR-028 D4). The boolean it replaced had two values for three
// needs, which is how the scenario had no place to live.
type readMode int

const (
	// readSafe decrypts nothing: display lists, scheduler snapshots, everything that must
	// never hold credential plaintext even transiently.
	readSafe readMode = iota
	// readWriterOnly decrypts the writer-only keys (the scenario) and never the write-only
	// ones (the password). Two callers, and they are the same question: a principal already
	// authorized to WRITE the monitor, and the MATERIALIZER that builds a job — because a
	// scenario is execution input while a credential is not, the credential travelling as an
	// envelope under a per-region key instead.
	readWriterOnly
	// readAll decrypts everything, including the write-only credential. Reached only by
	// internal write paths that must round-trip what is stored; never by a client response
	// and never by a job payload.
	readAll
	// readSemantics is readSafe without the push token: the evaluation-epoch snapshot's reader.
	// The token is secret material, never part of a monitor's evaluation semantics
	// (domain.ClassifyMonitorField), so the snapshot never decrypts it — and it is written the same
	// with and without the at-rest key (iter-0232 round 7).
	readSemantics
)

// scanMonitor scans monitorColumns into a Monitor with FULL decryption. It is the execution
// and internal-write reader; a handler serving a client picks a narrower mode.
func (s *Store) scanMonitor(row pgx.Row, extra ...any) (domain.Monitor, error) {
	return s.scanMonitorAs(row, readAll, extra...)
}

// scanMonitorForWriter decrypts the scenario for a principal who may write the monitor, and
// never the password (FR-028 invariant 6/7).
func (s *Store) scanMonitorForWriter(row pgx.Row, extra ...any) (domain.Monitor, error) {
	return s.scanMonitorAs(row, readWriterOnly, extra...)
}

// scanMonitorForExecution is the materializer's reader: the scenario a job needs to run,
// never the credential a job receives as an envelope. It is deliberately the SAME mode as the
// writer's — the distinction that matters is what is decrypted, not who asked.
func (s *Store) scanMonitorForExecution(row pgx.Row, extra ...any) (domain.Monitor, error) {
	return s.scanMonitorAs(row, readWriterOnly, extra...)
}

// scanMonitorNoSecrets is the display/snapshot read boundary (§4.4.2). Secret config
// keys are omitted from the decoded schema without ever invoking Decrypt; references
// remain visible metadata. This is intentionally a separate scanner, not post-decrypt
// redaction, so APIs and scheduler snapshots cannot transiently hold credential plaintext.
func (s *Store) scanMonitorNoSecrets(row pgx.Row, extra ...any) (domain.Monitor, error) {
	return s.scanMonitorAs(row, readSafe, extra...)
}

func (s *Store) scanMonitorAs(row pgx.Row, mode readMode, extra ...any) (domain.Monitor, error) {
	var (
		m                       domain.Monitor
		typ                     string
		stat                    string
		pushToken               *string
		escPolicy               *string
		probeReason, probeJobID *string
	)
	var config []byte
	dests := []any{&m.ID, &m.ProjectID, &m.Name, &typ, &m.Target,
		&m.IntervalSeconds, &m.TimeoutSeconds, &m.Retries, &m.Conditions,
		&m.Enabled, &stat, &m.CreatedAt, &m.UpdatedAt, &pushToken, &m.Method, &m.GraceSeconds, &config, &m.AutoIncident, &m.FailureThreshold, &m.RenotifySeconds, &m.Tags, &m.Region, &escPolicy, &m.ConfirmIntervalSeconds, &m.ConsecutiveFailures, &m.ExecutionRevision, &m.StateSequence, &probeReason, &m.LastProbeErrorAt, &probeJobID, &m.DependsOn, &m.Slug,
		&m.SupersededByServiceID, &m.RetiredAt, &m.Description,
		&m.RecoveryThreshold, &m.ConsecutiveSuccesses, &m.RecoveryStartedAt}
	dests = append(dests, extra...)
	err := row.Scan(dests...)
	if err != nil {
		return domain.Monitor{}, err
	}
	m.Type = domain.MonitorType(typ)
	m.Status = domain.MonitorStatus(stat)
	if pushToken != nil && mode != readSemantics {
		// push_token_enc holds the secret at rest (cipher-prefixed ciphertext when a key
		// is configured, otherwise plaintext). Decrypt is nil- and plaintext-tolerant.
		plain, derr := s.cipher.Decrypt(*pushToken)
		if derr != nil {
			return domain.Monitor{}, fmt.Errorf("store: decrypt push token: %w", derr)
		}
		m.PushToken = plain
	}
	if escPolicy != nil {
		m.EscalationPolicyID = *escPolicy
	}
	if probeReason != nil {
		m.LastProbeErrorReason = *probeReason
	}
	if probeJobID != nil {
		m.LastProbeErrorJobID = *probeJobID
	}
	if len(config) > 0 {
		if err := json.Unmarshal(config, &m.Config); err != nil {
			return domain.Monitor{}, fmt.Errorf("store: decode monitor config: %w", err)
		}
		// One rule per classification, resolved against the mode the caller was authorized
		// for. Omission happens WITHOUT calling Decrypt, so a reader that must not hand a
		// value out never holds its plaintext even transiently (FR-028 NFR-023).
		for k, v := range m.Config {
			encrypted := domain.EncryptedMonitorConfigKeys[k]
			if !encrypted {
				continue
			}
			var allowed bool
			switch {
			case domain.WriteOnlyMonitorConfigKeys[k]:
				allowed = mode == readAll
			case domain.WriterOnlyMonitorConfigKeys[k]:
				allowed = mode == readWriterOnly || mode == readAll
			default:
				allowed = mode == readAll
			}
			if !allowed {
				delete(m.Config, k)
				continue
			}
			plain, err := s.cipher.Decrypt(v)
			if err != nil {
				return domain.Monitor{}, fmt.Errorf("store: decrypt monitor config %q: %w", k, err)
			}
			m.Config[k] = plain
		}
	}
	return m, nil
}

// prepareCredentialUpdate validates a full safe-read config while allowing an omitted
// write-only inline password to mean "preserve the current ciphertext". The placeholder
// exists only to traverse the single domain validator; it is removed before persistence.
// A password_ref is never implicit and therefore never uses this path.
func prepareCredentialUpdate(typ domain.MonitorType, input map[string]string) (map[string]string, bool, error) {
	// One rule, owned by the domain. This used to validate through SurfaceAPI with a
	// placeholder password stuffed in and stripped out again — a workaround for a rule the
	// domain did not express, which meant the API and the store could (and did) disagree
	// about whether an omitted slot was legal.
	preserve := domain.CredentialUpdateOmitsSlot(typ, input)
	prepared, err := domain.PrepareCredentialSettings(typ, input, domain.SurfaceAPIUpdate)
	if err != nil {
		return nil, false, err
	}
	return prepared, preserve, nil
}

// storedCredentialTx reports which KIND of credential the stored row carries: a reference
// name, or an inline write-only value. A safe reader sees neither, so a partial update has
// to ask the row rather than the request.
func (s *Store) storedCredentialTx(ctx context.Context, tx pgx.Tx, m domain.Monitor) (ref string, inline bool, err error) {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT config FROM monitors WHERE id=$1 AND project_id=$2`, m.ID, m.ProjectID).Scan(&raw); err != nil {
		if noRows(err) {
			return "", false, ErrNotFound
		}
		return "", false, fmt.Errorf("store: read stored monitor credential: %w", err)
	}
	stored := map[string]string{}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return "", false, fmt.Errorf("store: decode stored monitor config: %w", err)
	}
	return stored["password_ref"], stored["password"] != "", nil
}

// marshalConfigForUpdateTx preserves the exact old ciphertext for a write-only inline
// password omitted by a safe reader. It never decrypts that value. An explicit password
// or password_ref replaces the old credential normally.
func (s *Store) marshalConfigForUpdateTx(ctx context.Context, tx pgx.Tx, m domain.Monitor, preserveInline bool) ([]byte, error) {
	config, err := s.marshalConfig(m)
	if err != nil {
		return nil, err
	}
	// A writer-only value the submission did not carry keeps what is stored (FR-028
	// invariant 6). The scenario is the case: a writer DOES receive it, so a full edit can
	// resend it, but a partial update that touches another field must not wipe the check's
	// own definition. Carried as CIPHERTEXT — this path never decrypts.
	config, err = s.carryWriterOnlyConfigTx(ctx, tx, m, config)
	if err != nil || !preserveInline {
		return config, err
	}
	var oldRaw []byte
	if err := tx.QueryRow(ctx, `SELECT config FROM monitors WHERE id=$1 AND project_id=$2`, m.ID, m.ProjectID).Scan(&oldRaw); err != nil {
		return nil, fmt.Errorf("store: read write-only monitor config: %w", err)
	}
	oldConfig := map[string]string{}
	if err := json.Unmarshal(oldRaw, &oldConfig); err != nil {
		return nil, fmt.Errorf("store: decode write-only monitor config: %w", err)
	}
	oldPassword, ok := oldConfig["password"]
	if !ok || oldPassword == "" {
		return nil, fmt.Errorf("store: credential settings require an existing write-only password to preserve")
	}
	encoded := map[string]string{}
	if err := json.Unmarshal(config, &encoded); err != nil {
		return nil, fmt.Errorf("store: decode prepared monitor config: %w", err)
	}
	encoded["password"] = oldPassword
	return json.Marshal(encoded)
}

// carryWriterOnlyConfigTx copies a stored writer-only value forward when the submitted
// config does not carry it. It reads the old row without a lock, exactly as the credential
// preservation above does, and never decrypts: the ciphertext moves as bytes.
func (s *Store) carryWriterOnlyConfigTx(ctx context.Context, tx pgx.Tx, m domain.Monitor, config []byte) ([]byte, error) {
	submitted := map[string]string{}
	if err := json.Unmarshal(config, &submitted); err != nil {
		return nil, fmt.Errorf("store: decode prepared monitor config: %w", err)
	}
	missing := false
	for k := range domain.WriterOnlyMonitorConfigKeys {
		if strings.TrimSpace(submitted[k]) == "" {
			missing = true
		}
	}
	if !missing {
		return config, nil
	}
	var oldRaw []byte
	if err := tx.QueryRow(ctx, `SELECT config FROM monitors WHERE id=$1 AND project_id=$2`, m.ID, m.ProjectID).Scan(&oldRaw); err != nil {
		return nil, fmt.Errorf("store: read writer-only monitor config: %w", err)
	}
	oldConfig := map[string]string{}
	if len(oldRaw) > 0 {
		if err := json.Unmarshal(oldRaw, &oldConfig); err != nil {
			return nil, fmt.Errorf("store: decode writer-only monitor config: %w", err)
		}
	}
	changed := false
	for k := range domain.WriterOnlyMonitorConfigKeys {
		if strings.TrimSpace(submitted[k]) != "" {
			continue
		}
		if stored := oldConfig[k]; stored != "" {
			submitted[k] = stored
			changed = true
		}
	}
	if !changed {
		return config, nil
	}
	return json.Marshal(submitted)
}

// marshalConfig encrypts every value in the encrypted-at-rest classification (when a cipher
// is set) and encodes the config map to JSON for storage ('{}' when empty). The set is wider
// than the write-only one since FR-028: a scenario is encrypted and still readable by a
// writer.
func (s *Store) marshalConfig(m domain.Monitor) ([]byte, error) {
	if len(m.Config) == 0 {
		return []byte("{}"), nil
	}
	// §10 rule 2: a secret-bearing value cerbix cannot protect is refused at WRITE time, with
	// a typed reason. One monitor's write fails; nothing that already runs is touched, and
	// readiness is never involved — a service must not go down for an unset variable.
	if s.cipher == nil {
		for k := range domain.WriterOnlyMonitorConfigKeys {
			if strings.TrimSpace(m.Config[k]) != "" {
				return nil, fmt.Errorf("%w: %q needs security.encryption_key to be stored", ErrNoAtRestKey, k)
			}
		}
	}
	enc := make(map[string]string, len(m.Config))
	for k, v := range m.Config {
		if domain.EncryptedMonitorConfigKeys[k] {
			ev, err := s.cipher.Encrypt(v)
			if err != nil {
				return nil, fmt.Errorf("store: encrypt monitor config %q: %w", k, err)
			}
			enc[k] = ev
		} else {
			enc[k] = v
		}
	}
	b, err := json.Marshal(enc)
	if err != nil {
		return nil, fmt.Errorf("store: encode monitor config: %w", err)
	}
	return b, nil
}

// MonitorStatuses returns the current status of each given monitor id (missing
// ids are simply absent from the map) — used by composite evaluation.
//
// The ids are a composite's STORED children. An element PostgreSQL's uuid would refuse names no
// monitor, so it is a missing child like a deleted one — absent from the answer — and it never reaches
// the statement, whose refusal would fail the whole evaluation and carry the database's text, with the
// value, into the check result (item 22, iter-0232; the conversion's path closed the same way in
// iter-0230 P3-2(b)).
func (s *Store) MonitorStatuses(ctx context.Context, ids []string) (map[string]domain.MonitorStatus, error) {
	wellFormed := make([]string, 0, len(ids))
	for _, id := range ids {
		if pgUUIDText(id) {
			wellFormed = append(wellFormed, id)
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT id, status FROM monitors WHERE id = ANY($1)`, wellFormed)
	if err != nil {
		return nil, fmt.Errorf("store: monitor statuses: %w", err)
	}
	defer rows.Close()
	out := make(map[string]domain.MonitorStatus, len(ids))
	for rows.Next() {
		var id, st string
		if err := rows.Scan(&id, &st); err != nil {
			return nil, fmt.Errorf("store: scan monitor status: %w", err)
		}
		out[id] = domain.MonitorStatus(st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate monitor statuses: %w", err)
	}
	return out, nil
}

// MonitorLinks is what a monitor's create writes beside the monitor, in the same transaction: its
// dependency parents and its notification channels (iter-0232 round 4, item 7). Empty links none.
type MonitorLinks struct {
	// DependsOn: parent monitors of the same project. A parent that is no monitor of the project —
	// one deleted meanwhile included — is ErrDependencyForeign, and nothing is created.
	DependsOn []string
	// NotificationChannelIDs: channels of the same project, compared in lower case; one channel named
	// twice is one link. An id that is not a uuid, or no channel of the project, is
	// ErrRoutingReferenceNotInProject, and nothing is created.
	NotificationChannelIDs []string
}

// CreateMonitor inserts a monitor. The caller validates via domain first.
// createMonitor is the unexported writer: it owns the transaction and calls `audit` inside it, just
// before the commit, when the caller is a principal door. There is deliberately NO exported form of
// it in the product (FR-026 §10, D11): the tests reach it through export_test.go, and a handler can
// only reach CreateMonitorWithLinksByPrincipal (or CreateMonitorSetByPrincipal), whose signature
// demands an actor.
//
// The monitor, its dependency edges, its channel links and its audit record are ONE transaction
// (iter-0232 round 4, item 7): a refused parent or channel rolls the monitor back, so a refused create
// leaves no monitor and no audit record — before, the handler wrote the edges in a second transaction
// and deleted the committed monitor again on a refusal, auditing a create and a delete. The lock order
// is lockMonitorCreatesTx's, then createMonitorTx's.
//
// A deadlock victim (40P01) is run again from Begin, at most deadlockAttempts times in all
// (deadlock_retry.go; iter-0232 round 5): createMonitorOnce is one whole transaction, and a set's
// create (CreateMonitorSetByPrincipal) is retried the same way.
func (s *Store) createMonitor(ctx context.Context, m domain.Monitor, links MonitorLinks, audit monitorAuditHook) (domain.Monitor, error) {
	m, err := prepareMonitorCreate(m)
	if err != nil {
		return domain.Monitor{}, err
	}
	return retryOnDeadlockValue(ctx, s, func() (domain.Monitor, error) { return s.createMonitorOnce(ctx, m, links, audit) })
}

// prepareMonitorCreate is what a create does to the monitor before its transaction: a credentialed
// type's settings are put in their stored form. It runs once, not once per attempt.
func prepareMonitorCreate(m domain.Monitor) (domain.Monitor, error) {
	if domain.CredentialedType(m.Type) {
		prepared, err := domain.PrepareCredentialSettings(m.Type, m.Config, domain.SurfaceAPI)
		if err != nil {
			return domain.Monitor{}, err
		}
		m.Config = prepared
	}
	return m, nil
}

// createMonitorOnce is one attempt of createMonitor: its whole transaction.
func (s *Store) createMonitorOnce(ctx context.Context, m domain.Monitor, links MonitorLinks, audit monitorAuditHook) (domain.Monitor, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Monitor{}, fmt.Errorf("store: begin create monitor: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	bindings, _, err := s.lockMonitorCreatesTx(ctx, tx, []MonitorDraft{{Monitor: m, Links: links}})
	if err != nil {
		return domain.Monitor{}, err
	}
	created, err := s.createMonitorTx(ctx, tx, m, links, bindings[0], audit)
	if err != nil {
		return domain.Monitor{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Monitor{}, fmt.Errorf("store: commit create monitor: %w", err)
	}
	return created, nil
}

// ErrMonitorTenantGone is a create whose project, or the project's organization, no longer exists
// when its transaction locks them: deleted after the caller's access check (iter-0232 round 5). The
// API answers it as that check answers a project it cannot see: 404.
var ErrMonitorTenantGone = errors.New("store: the monitor's project no longer exists")

// keyShareCreateTenantTx is keyShareTenantTx — the organization, then the project, FOR KEY SHARE in
// one statement — for a create, which must not go on without them: no row is ErrMonitorTenantGone.
// Before, the lock found nothing to lock and the INSERT met the missing project (23503), a 500. Held,
// the two rows cannot be deleted before the create commits. An id that is not a uuid locks nothing, as
// keyShareTenantTx: the statements after it refuse it as they did.
func keyShareCreateTenantTx(ctx context.Context, tx pgx.Tx, projectID string) error {
	if !pgUUIDText(projectID) {
		return nil
	}
	var one int
	// lock-order: one row of each table, the organization and then the project — the order of the
	// FOR … OF list (step 2 of "Rows of monitors").
	err := tx.QueryRow(ctx, `SELECT 1 FROM organizations o JOIN projects p ON p.org_id = o.id
		 WHERE p.id = $1 FOR KEY SHARE OF o, p`, projectID).Scan(&one)
	if noRows(err) {
		return ErrMonitorTenantGone
	}
	if err != nil {
		return fmt.Errorf("store: key-share the tenant: %w", err)
	}
	return nil
}

// lockMonitorCreatesTx takes, before the first insert, the locks of monitors created in one
// transaction — one monitor, or every monitor of a set — once for all of them, in steps 1–4 of
// lock_order.go's "Rows of monitors" (iter-0232 round 5): the dependency graph's advisory lock of each
// project where a monitor names parents, then each project's tenant (ErrMonitorTenantGone when it is
// gone), then every secret row the monitors reference (planSecretBindings: one statement in id order),
// then every parent of every monitor in ONE pass (lockMonitorRowsTx, FOR KEY SHARE). Taken monitor
// after monitor, a set's second monitor asked for its secret rows and parents after the first one's
// parents — a secret row after a monitor row, and parents out of id order. It returns each draft's
// secret bindings, in the drafts' order; a refusal comes with the index of the draft it is about.
func (s *Store) lockMonitorCreatesTx(ctx context.Context, tx pgx.Tx, drafts []MonitorDraft) ([]map[string]string, int, error) {
	byProject := map[string][]int{}
	for i, d := range drafts {
		byProject[d.Monitor.ProjectID] = append(byProject[d.Monitor.ProjectID], i)
	}
	projects := make([]string, 0, len(byProject))
	for p := range byProject {
		projects = append(projects, p)
	}
	sort.Strings(projects)
	parentsOf := func(p string) []string {
		var out []string
		for _, i := range byProject[p] {
			out = append(out, dedupe(drafts[i].Links.DependsOn)...)
		}
		return out
	}
	// The dependency graph's advisory lock where a monitor names parents: before every row lock, as
	// every dependency write takes it.
	for _, p := range projects {
		if len(parentsOf(p)) > 0 {
			if err := lockDependencyGraphTx(ctx, tx, p); err != nil {
				return nil, byProject[p][0], err
			}
		}
	}
	// The tenant before the secret rows and the inserts, the audit row's organization among them
	// (lock_order.go) — and it must still be there.
	for _, p := range projects {
		if err := keyShareCreateTenantTx(ctx, tx, p); err != nil {
			return nil, byProject[p][0], err
		}
	}
	bindings := make([]map[string]string, len(drafts))
	for _, p := range projects {
		byKey := make(map[string]domain.Monitor, len(byProject[p]))
		for _, i := range byProject[p] {
			byKey[fmt.Sprintf("%09d", i)] = drafts[i].Monitor
		}
		planned, failed, err := s.planSecretBindings(ctx, tx, p, byKey)
		if err != nil {
			at := byProject[p][0]
			if failed != "" {
				_, _ = fmt.Sscanf(failed, "%d", &at)
			}
			return nil, at, err
		}
		for _, i := range byProject[p] {
			bindings[i] = planned[fmt.Sprintf("%09d", i)]
			if bindings[i] == nil {
				bindings[i] = map[string]string{}
			}
		}
	}
	for _, p := range projects {
		if parents := parentsOf(p); len(parents) > 0 {
			if _, err := lockMonitorRowsTx(ctx, tx, p, nil, parents); err != nil {
				return nil, byProject[p][0], err
			}
		}
	}
	return bindings, 0, nil
}

// createMonitorTx writes one prepared monitor, its links and its audit record inside the caller's
// transaction — the single create's and every monitor of a set's (iter-0232 round 5) — after
// lockMonitorCreatesTx took their locks: bindings are its secret bindings from there. Its own lock
// statements (the parents' and the channels' FOR KEY SHARE) take nothing new but the channels, rows of
// step 5.
func (s *Store) createMonitorTx(ctx context.Context, tx pgx.Tx, m domain.Monitor, links MonitorLinks, bindings map[string]string, audit monitorAuditHook) (domain.Monitor, error) {
	created, err := insertMonitorTx(ctx, tx, s, m)
	if err != nil {
		return domain.Monitor{}, err
	}
	if err := replaceMonitorSecretRefsTx(ctx, tx, created.ID, m.ProjectID, bindings); err != nil {
		return domain.Monitor{}, err
	}
	if parents := dedupe(links.DependsOn); len(parents) > 0 {
		if err := replaceMonitorDependenciesTx(ctx, tx, created.ID, m.ProjectID, parents); err != nil {
			return domain.Monitor{}, err
		}
		created.DependsOn = parents // the row was read back before its edges existed
	}
	if err := linkMonitorChannelsTx(ctx, tx, created.ID, m.ProjectID, links.NotificationChannelIDs); err != nil {
		return domain.Monitor{}, err
	}
	if audit != nil {
		if err := audit(ctx, tx, created, false); err != nil {
			return domain.Monitor{}, err
		}
	}
	return created, nil
}

// GetMonitorByPushToken returns the push monitor with the given token, or ErrNotFound.
// Lookup is by the blind index (hash of the presented token), so the plaintext never
// needs to be stored or compared. It also returns statement_timestamp() from the SAME
// query — the trusted ingress received_at the push handler passes to RecordPushResult, so
// ordering never degrades into processed_at under later queue/handler delay (spec §4).
func (s *Store) GetMonitorByPushToken(ctx context.Context, token string) (domain.Monitor, time.Time, error) {
	var receivedAt time.Time
	row := s.pool.QueryRow(ctx,
		`SELECT `+monitorColumns+`, statement_timestamp() FROM monitors WHERE push_token_hash = $1`,
		HashToken(token))
	m, err := s.scanMonitor(row, &receivedAt)
	if noRows(err) {
		return domain.Monitor{}, time.Time{}, ErrNotFound
	}
	if err != nil {
		return domain.Monitor{}, time.Time{}, fmt.Errorf("store: get monitor by push token: %w", err)
	}
	return m, receivedAt, nil
}

// RecordPushResult applies a push (dead-man's-switch) heartbeat via its own trusted
// entrypoint (spec func-result-protocol §4): revision-exempt, ordered by the server
// receivedAt captured at ingress. In one transaction it locks the monitor, RE-CHECKS
// type='push' AND enabled (a ping accepted just before a disable must not mutate a
// now-disabled monitor), inserts the heartbeat (ts = receivedAt, observed_at = client ts
// or NULL), advances last_result_ts = receivedAt (so the dead-man CAS sees fresh pings),
// and applies the status change. A bad client clock never rejects a push — the heartbeat
// IS the liveness signal. observedAt is the optional raw client timestamp (zero = absent).
//
// A deadlock victim (40P01) is run again from Begin, at most deadlockAttempts times in all
// (deadlock_retry.go; iter-0220): recordPushResultOnce is one whole transaction, every write it
// makes — heartbeat, ingest mark, status, outbox event, the confirm NOTIFY — is inside it, and
// receivedAt is the ingress instant captured before the store, the same on every run.
func (s *Store) RecordPushResult(ctx context.Context, monitorID string, up bool, msg string, receivedAt time.Time, observedAt time.Time) (ResultOutcome, error) {
	return retryOnDeadlockValue(ctx, s, func() (ResultOutcome, error) {
		return s.recordPushResultOnce(ctx, monitorID, up, msg, receivedAt, observedAt)
	})
}

// recordPushResultOnce is one attempt of RecordPushResult: its whole transaction.
func (s *Store) recordPushResultOnce(ctx context.Context, monitorID string, up bool, msg string, receivedAt time.Time, observedAt time.Time) (ResultOutcome, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ResultOutcome{}, fmt.Errorf("store: begin push result: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	var typ string
	var enabled bool
	err = tx.QueryRow(ctx, `SELECT type, enabled FROM monitors WHERE id = $1 FOR UPDATE`, monitorID).Scan(&typ, &enabled)
	if noRows(err) {
		return ResultOutcome{}, ErrNotFound
	}
	if err != nil {
		return ResultOutcome{}, fmt.Errorf("store: push result lock: %w", err)
	}
	// Current-state re-check: dropped if it is no longer an enabled push monitor.
	if domain.MonitorType(typ) != domain.MonitorPush || !enabled {
		return s.commitOutcome(ctx, tx, ResultOutcome{})
	}

	var obs *time.Time
	if !observedAt.IsZero() {
		obs = &observedAt
	}
	pushInsert, err := tx.Exec(ctx,
		`INSERT INTO heartbeats (monitor_id, ts, up, msg, observed_at)
		 VALUES ($1,$2,$3,$4,$5) ON CONFLICT (monitor_id, ts) DO NOTHING`,
		monitorID, receivedAt, up, domain.CutCheckMessage(msg), obs) // FR-046 D2
	if err != nil {
		return ResultOutcome{}, fmt.Errorf("store: push result insert: %w", err)
	}
	// Service reliability marks the bucket only for a row that was ACTUALLY inserted. Two
	// pings at the same instant are one observation, and treating the second as arriving
	// data would let a duplicate be filed as evidence the seal excluded.
	if pushInsert.RowsAffected() > 0 {
		if err := s.noteHeartbeatForServices(ctx, tx, monitorID, receivedAt); err != nil {
			return ResultOutcome{}, err
		}
	}
	sc, err := recordCheckStatusTx(ctx, tx, monitorID, up)
	if err != nil {
		return ResultOutcome{}, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE monitors
		    SET last_result_ts = $2,
		        last_probe_error_reason = CASE WHEN last_probe_error_at <= $2 THEN NULL ELSE last_probe_error_reason END,
		        last_probe_error_at = CASE WHEN last_probe_error_at <= $2 THEN NULL ELSE last_probe_error_at END,
		        last_probe_error_job_id = CASE WHEN last_probe_error_at <= $2 THEN NULL ELSE last_probe_error_job_id END
		  WHERE id = $1`, monitorID, receivedAt); err != nil {
		return ResultOutcome{}, fmt.Errorf("store: advance last_result_ts: %w", err)
	}
	return s.commitOutcome(ctx, tx, ResultOutcome{
		Applied: true, Inserted: true, Prev: sc.Prev, Cur: sc.Cur, Suppressed: sc.Suppressed, Recovery: sc.Recovery, Seq: sc.Seq,
	})
}

// UpdateMonitor is the USER-managed (API/UI) config-write path. It rejects a monitor owned
// by a file provider with ErrManagedByFile — the ownership check runs inside the same
// transaction as the write (under the monitor's row lock), so a concurrent file apply that
// claims ownership cannot slip past a stale handler-level check (spec §8/§9.2). Type and
// push_token are immutable. ErrNotFound if the monitor is gone. Caller validates via domain.
// updateMonitor: the unexported writer behind UpdateMonitorByPrincipal — see createMonitor.
//
// configSubmitted says whether the caller's request carried a `config` at all (sec-hardening-3 T-1d,
// S20). When it did not, the stored config is not this write's business: it is neither re-prepared
// nor rewritten, and monitor_secret_refs are left as they are. Re-preparing it used to write
// `sslmode: require` into a beta row that had none and refuse a row holding `prefer`, both on a
// request that only toggled `enabled`. The caller says so explicitly rather than the store comparing
// configs, because the safe reader the handler starts from never has the write-only password.
//
// dependsOn, when not nil, is the monitor's new dependency parent set, written in this transaction
// after the ownership check under the monitor's row lock — so a refused update, a file-managed
// monitor's above all, changes no dependency (iter-0232 round 3, P1-3). Its graph errors
// (ErrDependencyForeign, ErrDependencyCycle) roll the whole update back. nil leaves the stored set as
// it is.
func (s *Store) updateMonitor(ctx context.Context, m domain.Monitor, audit monitorAuditHook, configSubmitted bool, dependsOn *[]string) (domain.Monitor, error) {
	preserveInline := false
	if configSubmitted && domain.CredentialedType(m.Type) {
		prepared, preserve, err := prepareCredentialUpdate(m.Type, m.Config)
		if err != nil {
			return domain.Monitor{}, err
		}
		m.Config = prepared
		preserveInline = preserve
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Monitor{}, fmt.Errorf("store: begin update monitor: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// The dependency graph's advisory lock, when this update writes the graph: before every row
	// lock, as a create with parents, the file apply and a monitor's deletion take it.
	if dependsOn != nil {
		if err := lockDependencyGraphTx(ctx, tx, m.ProjectID); err != nil {
			return domain.Monitor{}, err
		}
	}
	// The tenant before the secret rows and the monitor's row (lock_order.go).
	if err := keyShareTenantTx(ctx, tx, m.ProjectID); err != nil {
		return domain.Monitor{}, err
	}
	// A partial update that omitted the credential slot keeps whatever the row already has,
	// and that may be a REFERENCE rather than an inline value. The reference has to be
	// restored HERE — before the bindings are resolved — or the stored config would keep a
	// ref the normalized `monitor_secret_refs` table no longer has, which is the divergence
	// §4.3 exists to prevent. Reading the old config takes no row lock, so the fixed order
	// (secret rows, then the monitor row) is unaffected.
	if configSubmitted && preserveInline {
		storedRef, storedInline, rerr := s.storedCredentialTx(ctx, tx, m)
		if rerr != nil {
			return domain.Monitor{}, rerr
		}
		switch {
		case storedRef != "":
			m.Config["password_ref"] = storedRef
			preserveInline = false // the credential is a reference; nothing inline to carry
		case storedInline:
			// keep preserveInline: marshalConfigForUpdateTx carries the ciphertext forward
		default:
			return domain.Monitor{}, fmt.Errorf("store: credential settings require an existing credential to preserve")
		}
	}
	// Fixed §4.3 order: referenced secret rows first, monitor row second. Without a submitted config
	// the references are not resolved at all: they stay exactly as stored.
	var bindings map[string]string
	if configSubmitted {
		var err error
		bindings, err = s.monitorSecretBindings(ctx, tx, m.ProjectID, m)
		if err != nil {
			return domain.Monitor{}, err
		}
	}
	// With depends_on, the monitor and its new parents in ONE pass in id order, the monitor FOR UPDATE
	// and the parents FOR KEY SHARE (lock_order.go, "Rows of monitors"). Locking the monitor first and
	// its parents after closed a cycle with a secret's rotation or rename, which locks the same rows in
	// id order, and with a composite's conversion (iter-0232 round 5). The statement below then reads
	// a row this transaction holds.
	if dependsOn != nil {
		if _, err := lockMonitorRowsTx(ctx, tx, m.ProjectID, []string{m.ID}, *dependsOn); err != nil {
			return domain.Monitor{}, err
		}
	}
	var exists int
	var prevEnabled bool
	if err := tx.QueryRow(ctx, `SELECT 1, enabled FROM monitors WHERE id = $1 AND project_id = $2 FOR UPDATE`, m.ID, m.ProjectID).Scan(&exists, &prevEnabled); noRows(err) {
		return domain.Monitor{}, ErrNotFound
	} else if err != nil {
		return domain.Monitor{}, fmt.Errorf("store: lock monitor: %w", err)
	}
	if !configSubmitted && !s.secretsEnabled {
		if err := refuseIfLockedRowReferencesTx(ctx, tx, m); err != nil {
			return domain.Monitor{}, err
		}
	}
	if err := assertNotFileManagedTx(ctx, tx, m.ID); err != nil {
		return domain.Monitor{}, err
	}
	// The slug is IMMUTABLE. A caller that submits a different one gets told rather than
	// silently ignored: it is the key a service declaration names this monitor by, and
	// letting it move would turn a rename into a guarded declaration mutation across every
	// referencing service.
	if m.Slug != "" {
		var stored string
		if err := tx.QueryRow(ctx, `SELECT slug FROM monitors WHERE id = $1`, m.ID).Scan(&stored); err != nil {
			return domain.Monitor{}, fmt.Errorf("store: read monitor slug: %w", err)
		}
		if m.Slug != stored {
			return domain.Monitor{}, fmt.Errorf("%w: %q is stored, %q was submitted", ErrMonitorSlugImmutable, stored, m.Slug)
		}
	}
	// The dependencies before the row, so the row the UPDATE returns carries them.
	if dependsOn != nil {
		if err := replaceMonitorDependenciesTx(ctx, tx, m.ID, m.ProjectID, *dependsOn); err != nil {
			return domain.Monitor{}, err
		}
	}
	var updated domain.Monitor
	if configSubmitted {
		updated, err = updateMonitorTxPreparedWithRefs(ctx, tx, s, m, preserveInline, bindings)
	} else {
		updated, err = updateMonitorTxKeepingConfig(ctx, tx, s, m)
	}
	if err != nil {
		return domain.Monitor{}, err
	}
	if audit != nil {
		if err := audit(ctx, tx, updated, prevEnabled); err != nil {
			return domain.Monitor{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Monitor{}, fmt.Errorf("store: commit update monitor: %w", err)
	}
	return updated, nil
}

// updateMonitorTx is the shared config-write contract (D-0142): it bumps execution_revision,
// applies the freshness-watermark / push re-arm rules, normalizes the monitor's credential
// references, opens evaluation epochs, and returns the updated row. Both the user path
// (UpdateMonitor, after its ownership guard) and the file-apply path (which owns the row and
// must NOT be blocked by the guard) call it inside their own transaction.
//
// The ORDER is the contract, and it is here so no caller can get it wrong: row, then refs,
// then epochs.
//
// An earlier attempt put the epoch bump inside the row-write helper. That is one statement
// too early: every caller replaces `monitor_secret_refs` AFTER the row is written, and the
// epoch snapshot reads credential generations from exactly those refs. Changing a monitor's
// `*_ref` therefore produced an epoch describing the OLD credential identity while execution
// already used the new one — the two axes disagreeing about the same write, which is the
// failure the epoch axis exists to prevent. Moving the defect one level down is not fixing it.
func updateMonitorTx(ctx context.Context, tx pgx.Tx, s *Store, m domain.Monitor, bindings map[string]string) (domain.Monitor, error) {
	preserveInline := false
	if domain.CredentialedType(m.Type) {
		prepared, preserve, err := prepareCredentialUpdate(m.Type, m.Config)
		if err != nil {
			return domain.Monitor{}, err
		}
		m.Config = prepared
		preserveInline = preserve
	}
	updated, err := updateMonitorTxPrepared(ctx, tx, s, m, preserveInline)
	if err != nil {
		return domain.Monitor{}, err
	}
	if err := replaceMonitorSecretRefsTx(ctx, tx, updated.ID, updated.ProjectID, bindings); err != nil {
		return domain.Monitor{}, err
	}
	if err := s.BumpEpochsForMonitor(ctx, tx, updated.ProjectID, updated.ID); err != nil {
		return domain.Monitor{}, err
	}
	return updated, nil
}

// updateMonitorTxPreparedWithRefs is updateMonitorTx for a caller that has already prepared
// the credential config. Same sequence, same reason: row, refs, epochs.
func updateMonitorTxPreparedWithRefs(
	ctx context.Context, tx pgx.Tx, s *Store, m domain.Monitor, preserveInline bool, bindings map[string]string,
) (domain.Monitor, error) {
	updated, err := updateMonitorTxPrepared(ctx, tx, s, m, preserveInline)
	if err != nil {
		return domain.Monitor{}, err
	}
	if err := replaceMonitorSecretRefsTx(ctx, tx, updated.ID, updated.ProjectID, bindings); err != nil {
		return domain.Monitor{}, err
	}
	if err := s.BumpEpochsForMonitor(ctx, tx, updated.ProjectID, updated.ID); err != nil {
		return domain.Monitor{}, err
	}
	return updated, nil
}

// refuseIfLockedRowReferencesTx keeps the inventory's feature switch over an update that carries no
// `config` (code review of sec-hardening-3, P1-1 and its second pass, P2-1). With `secrets.enabled:
// false` such an update of a monitor that references the inventory is refused, the pause included, as it
// was when every update resolved its references; otherwise the monitor could be enabled and re-targeted,
// and under an enforced dispatch envelope its secret would be sealed for the new target.
//
// The decision is made on the LOCKED row and nothing else: a row in monitor_secret_refs, or a reference
// in the stored config. The caller's m.Config is not consulted, because it was read before this
// transaction and the write keeps the stored config (COALESCE), so what is checked must be what is kept.
// It takes no lock on project_secrets, so the §4.3 order is unchanged; a refusal rolls the transaction
// back.
func refuseIfLockedRowReferencesTx(ctx context.Context, tx pgx.Tx, m domain.Monitor) error {
	var typ string
	var rawConfig []byte
	var hasRefs bool
	if err := tx.QueryRow(ctx,
		`SELECT m.type, m.config,
		        EXISTS (SELECT 1 FROM monitor_secret_refs r WHERE r.monitor_id = m.id AND r.project_id = m.project_id)
		   FROM monitors m WHERE m.id = $1 AND m.project_id = $2`, m.ID, m.ProjectID).Scan(&typ, &rawConfig, &hasRefs); err != nil {
		return fmt.Errorf("store: read the locked monitor's references: %w", err)
	}
	if hasRefs {
		return ErrSecretsFeatureDisabled
	}
	stored := map[string]string{}
	if err := json.Unmarshal(rawConfig, &stored); err != nil {
		return fmt.Errorf("store: decode the locked monitor's config: %w", err)
	}
	if len(monitorRefSettings(domain.Monitor{Type: domain.MonitorType(typ), Config: stored})) > 0 {
		return ErrSecretsFeatureDisabled
	}
	return nil
}

// updateMonitorTxKeepingConfig is the write of an update that carried no `config` (S20): every other
// field as updateMonitorTxPrepared writes it, the config column untouched, the references untouched,
// and the epoch bump every update gets.
func updateMonitorTxKeepingConfig(ctx context.Context, tx pgx.Tx, s *Store, m domain.Monitor) (domain.Monitor, error) {
	updated, err := updateMonitorTxRow(ctx, tx, s, m, nil)
	if err != nil {
		return domain.Monitor{}, err
	}
	if err := s.BumpEpochsForMonitor(ctx, tx, updated.ProjectID, updated.ID); err != nil {
		return domain.Monitor{}, err
	}
	return updated, nil
}

func updateMonitorTxPrepared(ctx context.Context, tx pgx.Tx, s *Store, m domain.Monitor, preserveInline bool) (domain.Monitor, error) {
	config, err := s.marshalConfigForUpdateTx(ctx, tx, m, preserveInline)
	if err != nil {
		return domain.Monitor{}, err
	}
	return updateMonitorTxRow(ctx, tx, s, m, config)
}

// updateMonitorTxRow writes the row. A nil config keeps the stored column as it is (COALESCE), which
// is how an update without a submitted config leaves it byte for byte unchanged.
func updateMonitorTxRow(ctx context.Context, tx pgx.Tx, s *Store, m domain.Monitor, config []byte) (domain.Monitor, error) {
	conditions := m.Conditions
	if conditions == nil {
		conditions = []string{}
	}
	tags := m.Tags
	if tags == nil {
		tags = []string{}
	}
	region := m.Region
	if region == "" {
		region = domain.DefaultRegion
	}
	// The services this write's epochs lock, before the write (lock_order.go, "Rows of escalation
	// policies and on-call rotations"; iter-0232 round 8, step 3): the write's foreign key key-shares the
	// escalation policy it sets, and a deletion of that policy holds those services before it asks for
	// the policy. Taken after the write, by the fan-out, they closed a cycle with it (40P01).
	if err := lockEpochServicesTx(ctx, tx, m.ProjectID, m.ID); err != nil {
		return domain.Monitor{}, err
	}
	// lock-order: one monitor row, which the caller holds FOR UPDATE, and the escalation policy it sets,
	// FOR KEY SHARE through the foreign key, after the monitor and its epochs' services (lock_order.go,
	// "Rows of escalation policies and on-call rotations").
	row := tx.QueryRow(ctx,
		`UPDATE monitors
		    SET name = $2, target = $3, interval_seconds = $4, timeout_seconds = $5,
		        retries = $6, conditions = $7, enabled = $8, method = $9, grace_seconds = $10, config = COALESCE($11::jsonb, config), auto_incident = $12, failure_threshold = $13, renotify_seconds = $14, tags = $15, region = $16, escalation_policy_id = $17, confirm_interval_seconds = $18, description = $19, recovery_threshold = $20, updated_at = now(),
		        -- Config generation + freshness watermark, shared verbatim with the rotation
		        -- fence (see revisionFenceSetSQL): bump on ANY UpdateMonitor, because a missed
		        -- bump reopens the stale-config vulnerability while an extra one costs a single
		        -- re-probe. Status/counter/reencrypt writes use different statements and do not
		        -- touch either column.
		        `+revisionFenceSetSQL+`,
		        -- Re-arm: a disabled→enabled transition (RHS sees the pre-update row) starts a new
		        -- liveness epoch. For push the dead-man window restarts from the enable moment via
		        -- push_armed_at; the pre-disable ping is not proof of liveness after re-enable, and
		        -- we never fabricate a last_result_ts. All types reset live state to pending + clear
		        -- the confirmation counter and bump state_sequence WITHOUT enqueuing an outbox event,
		        -- so an undelivered pre-disable DOWN is dropped as superseded at delivery (#2).
		        push_armed_at = CASE WHEN type = 'push' AND NOT enabled AND $8 THEN statement_timestamp() ELSE push_armed_at END,
		        status = CASE WHEN NOT enabled AND $8 THEN 'pending' ELSE status END,
		        consecutive_failures = CASE WHEN NOT enabled AND $8 THEN 0 ELSE consecutive_failures END,
		        -- FR-043 §4.1, I12: the re-arm ends a recovery run as well. Disabling does not (it writes
		        -- no status); the run is reset when the monitor is enabled again. A threshold change
		        -- alone touches neither the run nor the status (D10).
		        consecutive_successes = CASE WHEN NOT enabled AND $8 THEN 0 ELSE consecutive_successes END,
		        recovery_started_at = CASE WHEN NOT enabled AND $8 THEN NULL ELSE recovery_started_at END,
		        state_sequence = CASE WHEN NOT enabled AND $8 THEN state_sequence + 1 ELSE state_sequence END
		  WHERE id = $1 RETURNING `+monitorColumns,
		m.ID, m.Name, m.Target, m.IntervalSeconds, m.TimeoutSeconds, m.Retries, conditions, m.Enabled, methodOrGet(m), m.GraceSeconds, config, m.AutoIncident, m.FailureThreshold, m.RenotifySeconds, tags, region, nullableID(m.EscalationPolicyID), m.ConfirmIntervalSeconds, m.Description, m.RecoveryThreshold)
	updated, err := s.scanMonitorNoSecrets(row)
	if noRows(err) {
		return domain.Monitor{}, ErrNotFound
	}
	if gone := escalationPolicyGone(err, m.EscalationPolicyID); gone != nil {
		return domain.Monitor{}, gone
	}
	if err != nil {
		return domain.Monitor{}, fmt.Errorf("store: update monitor: %w", err)
	}
	// The generation this write just created, recorded before the caller's transaction commits.
	if err := writeRevisionTimeline(ctx, tx, updated.ProjectID, updated.ID); err != nil {
		return domain.Monitor{}, err
	}
	// FR-032 §10: close the window segment this write ends at the OLD interval, then record the
	// new configuration on the schedule row — leaving `next_due_at` untouched, so the pending
	// probe fires when it was already going to (invariants 14, 14a, 14b).
	if err := syncMonitorScheduleTx(ctx, tx, s, updated.ProjectID, updated.ID); err != nil {
		return domain.Monitor{}, err
	}
	return updated, nil
}

// GetMonitor returns a monitor by id.
func (s *Store) GetMonitor(ctx context.Context, id string) (domain.Monitor, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+monitorColumns+` FROM monitors WHERE id = $1`, id)
	m, err := s.scanMonitorNoSecrets(row)
	if noRows(err) {
		return domain.Monitor{}, ErrNotFound
	}
	if err != nil {
		return domain.Monitor{}, fmt.Errorf("store: get monitor: %w", err)
	}
	return m, nil
}

// ListMonitorsByProject returns all monitors in a project.
func (s *Store) ListMonitorsByProject(ctx context.Context, projectID string) ([]domain.Monitor, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+monitorColumns+` FROM monitors WHERE project_id = $1 ORDER BY name`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list monitors by project: %w", err)
	}
	return s.collectMonitorsNoSecrets(rows)
}

// MonitorRegions returns the region of each given monitor id (missing/deleted ids are
// absent). Used to verify a pull agent only posts results for its own region.
func (s *Store) MonitorRegions(ctx context.Context, ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return map[string]string{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT id, region FROM monitors WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("store: monitor regions: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, region string
		if err := rows.Scan(&id, &region); err != nil {
			return nil, fmt.Errorf("store: scan monitor region: %w", err)
		}
		out[id] = region
	}
	return out, rows.Err()
}

// ListEnabledMonitors returns all enabled monitors (for the scheduler).
func (s *Store) ListEnabledMonitors(ctx context.Context) ([]domain.Monitor, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+monitorColumns+` FROM monitors WHERE enabled ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list enabled monitors: %w", err)
	}
	return s.collectMonitors(rows)
}

// GetMonitorForWriter reads a monitor for a principal that has ALREADY been authorized to
// write it: the scenario is decrypted, the credential is not. The mode is a parameter of the
// call rather than something the store infers, because inferring it from the request would
// be an authorization decision taken in the wrong place (FR-028 D4).
func (s *Store) GetMonitorForWriter(ctx context.Context, id string) (domain.Monitor, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+monitorColumns+` FROM monitors WHERE id = $1`, id)
	m, err := s.scanMonitorForWriter(row)
	if noRows(err) {
		return domain.Monitor{}, ErrNotFound
	}
	if err != nil {
		return domain.Monitor{}, fmt.Errorf("store: get monitor for writer: %w", err)
	}
	return m, nil
}

// ListMonitorsByProjectForWriter is the writer's list: same query and order as the safe one,
// the scenario decrypted, the credential still never returned.
func (s *Store) ListMonitorsByProjectForWriter(ctx context.Context, projectID string) ([]domain.Monitor, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+monitorColumns+` FROM monitors WHERE project_id = $1 ORDER BY name`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list monitors for writer: %w", err)
	}
	defer rows.Close()
	var out []domain.Monitor
	for rows.Next() {
		m, err := s.scanMonitorForWriter(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan monitor for writer: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate monitors for writer: %w", err)
	}
	return out, nil
}

// ListEnabledMonitorSnapshots is the ciphertext/plaintext-free scheduler surface used
// when credential envelopes are enforced. Legacy mode retains ListEnabledMonitors until
// the rollout flips, so existing inline monitors keep their current transport semantics.
func (s *Store) ListEnabledMonitorSnapshots(ctx context.Context) ([]domain.Monitor, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+monitorColumns+` FROM monitors WHERE enabled ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list enabled monitor snapshots: %w", err)
	}
	return s.collectMonitorsNoSecrets(rows)
}

// StalePushMonitors returns enabled push monitors whose dead-man's switch has
// tripped: no liveness within their interval+grace. One query with an
// index-backed watermark replaces a per-monitor latest-heartbeat lookup.
func (s *Store) StalePushMonitors(ctx context.Context) ([]domain.Monitor, error) {
	// No `status <> 'down'` filter: a down push monitor STAYS in the stale set so the
	// dead-man re-samples DOWN each idle tick (sample-based SLA reflects a sustained
	// outage). The scheduler throttles re-fires via nextRun; RecordDeadmanResult only
	// transitions on the first (its recordCheckStatusTx prev!=cur guard). Freshness is
	// max(push_armed_at, last_result_ts) — REAL observations plus the re-arm epoch (a
	// dead-man DOWN heartbeat advances neither) — with created_at as the floor for a
	// never-armed, never-reported monitor. Identical to the dead-man CAS cutoff, so the
	// monitor's own synthetic samples don't make it look fresh, and a real ping (or a
	// re-enable stamping push_armed_at) removes it.
	rows, err := s.pool.Query(ctx, `
		SELECT `+monitorColumns+` FROM monitors m
		 WHERE m.type = 'push' AND m.enabled
		   AND COALESCE(GREATEST(m.push_armed_at, m.last_result_ts), m.created_at)
		       < now() - make_interval(secs => m.interval_seconds + m.grace_seconds)`)
	if err != nil {
		return nil, fmt.Errorf("store: stale push monitors: %w", err)
	}
	return s.collectMonitors(rows)
}

// SetMonitorStatus updates a monitor's last-known status and returns the previous
// status, so callers can detect up/down transitions. ErrNotFound if the monitor
// is gone. Test support: production writes status through RecordCheckStatus
// (ingest); integration tests use this to arrange transition scenarios.
func (s *Store) SetMonitorStatus(ctx context.Context, id string, status domain.MonitorStatus) (domain.MonitorStatus, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("store: begin set monitor status: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	var prev domain.MonitorStatus
	err = tx.QueryRow(ctx,
		`WITH prev AS (SELECT id, status AS old FROM monitors WHERE id = $1)
		 UPDATE monitors m SET status = $2, updated_at = now(),
		        -- FR-043 §4.1: a run lives only on a down monitor, so any other status ends it.
		        consecutive_successes = CASE WHEN $2 = 'down' THEN m.consecutive_successes ELSE 0 END,
		        recovery_started_at = CASE WHEN $2 = 'down' THEN m.recovery_started_at ELSE NULL END
		 FROM prev WHERE m.id = prev.id
		 RETURNING prev.old`,
		id, string(status)).Scan(&prev)
	if noRows(err) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: set monitor status: %w", err)
	}
	// On a real transition, enqueue the raw fact in the same transaction; the
	// outbox worker applies the notification policy. No dual-write.
	if prev != status {
		seq, err := bumpStateSequenceTx(ctx, tx, id, false)
		if err != nil {
			return "", err
		}
		payload, err := json.Marshal(domain.MonitorTransition{MonitorID: id, Prev: prev, Cur: status, Seq: seq})
		if err != nil {
			return "", fmt.Errorf("store: marshal transition: %w", err)
		}
		if err := enqueueOutboxTx(ctx, tx, domain.TopicMonitorTransition, payload); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("store: commit set monitor status: %w", err)
	}
	return prev, nil
}

// RecordCheckStatus applies one check result to a monitor's status atomically,
// with alert confirmations, recovery confirmations and maintenance suppression:
//   - a down flip happens only after failure_threshold consecutive failures
//     (the live consecutive_failures counter);
//   - the way back from down waits for recovery_threshold consecutive successes
//     (the live consecutive_successes run, FR-043); pending → up is immediate (D7);
//   - when the flip occurs inside an active maintenance window it is suppressed:
//     the status still changes (accuracy + SLA) but no transition notification is
//     enqueued and suppressed=true tells the caller not to open an incident.
//
// It returns the previous and new status plus whether the change was suppressed. It keeps
// that signature and drops the recovery snapshot (FR-043 §7): its callers are integration
// tests and none of them renders a recovery. The ingest paths reach the snapshot through
// ResultOutcome.
func (s *Store) RecordCheckStatus(ctx context.Context, monitorID string, up bool) (prev, cur domain.MonitorStatus, suppressed bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", "", false, fmt.Errorf("store: begin record status: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// FR-043 D6: take the row lock in a statement of its own, as the ingest entry points already
	// do, so that the statement recordCheckStatusTx reads the clock in starts AFTER the wait.
	// Without it the UPDATE below would acquire the lock itself, and its statement_timestamp() —
	// the first-OK of a run — would be taken before the wait for a concurrent writer.
	var exists int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM monitors WHERE id = $1 FOR UPDATE`, monitorID).Scan(&exists); noRows(err) {
		return "", "", false, ErrNotFound
	} else if err != nil {
		return "", "", false, fmt.Errorf("store: record status lock: %w", err)
	}
	sc, err := recordCheckStatusTx(ctx, tx, monitorID, up)
	if err != nil {
		return "", "", false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", false, fmt.Errorf("store: commit record status: %w", err)
	}
	return sc.Prev, sc.Cur, sc.Suppressed, nil
}

// statusChange is what recordCheckStatusTx did: the old and new status, whether the change fell
// inside maintenance, and the recovery snapshot of a confirmed down→up (nil otherwise).
type statusChange struct {
	Prev, Cur  domain.MonitorStatus
	Suppressed bool
	Recovery   *domain.RecoverySnapshot
	// Seq is the monitor's state_sequence after a real flip (0 when the status did not change).
	Seq int64
}

// recordCheckStatusTx applies one check result to a monitor's live status inside an
// existing transaction (see RecordCheckStatus for the confirmation/suppression
// semantics). It does NOT commit — the caller owns the transaction, which lets the
// heartbeat insert, the status flip and the transition-outbox event all land in one
// atomic unit (RecordResult).
//
// The CALLER holds the monitor's row lock before this runs (RecordScheduledResult,
// RecordPushResult, RecordDeadmanResult and RecordCheckStatus each take it in a statement of
// their own). That is what makes statement_timestamp() below the clock AFTER the lock — the
// first-OK of a recovery run (FR-043 D6, I17), and the instant maintenance is judged at: a window
// archived, or one that started, while the result waited for the lock is judged as it stands
// when the flip is written (iter-0232 round 5). Not now(): that is the transaction's start,
// taken before any wait.
//
// The recovery run (FR-043 §4.1). `continuing` is a success on a down monitor that does not yet
// complete the run: the monitor stays down, the run grows, its first-OK is stamped once and kept,
// and last_notified_at is KEPT (§4.2 — clearing it here would silence the reminders of an outage
// whose run then breaks). Every other result leaves the run at 0 / NULL: a failure ends it, and
// the success that completes it confirms the recovery. With recovery_threshold = 1 `continuing`
// can never hold and the statement is today's (I1).
func recordCheckStatusTx(ctx context.Context, tx pgx.Tx, monitorID string, up bool) (statusChange, error) {
	var prevS, curS string
	var inMaint bool
	var fails, threshold, confirmSec int
	var run, recThreshold int
	var firstOK time.Time
	err := tx.QueryRow(ctx,
		`WITH cur AS (
		   SELECT id, project_id, status AS old_status, consecutive_failures, failure_threshold,
		          recovery_threshold, consecutive_successes, recovery_started_at,
		          ($2 AND status = 'down' AND consecutive_successes + 1 < recovery_threshold) AS continuing
		   FROM monitors WHERE id = $1 FOR UPDATE
		 ),
		 -- Maintenance is judged at this statement's clock, read after the caller's row lock: now()
		 -- is the transaction's start, before any wait for that lock (iter-0232 round 5).
		 maint AS (
		   SELECT EXISTS(
		     SELECT 1 FROM maintenance_windows mw, cur
		     WHERE mw.starts_at <= statement_timestamp() AND `+maintEffectiveEnd+` > statement_timestamp()
		       AND (mw.monitor_id = cur.id OR (mw.monitor_id IS NULL AND mw.project_id = cur.project_id))
		   ) AS in_maint
		 )
		 UPDATE monitors m SET
		   consecutive_failures = CASE WHEN $2 THEN 0 ELSE cur.consecutive_failures + 1 END,
		   status = CASE
		     WHEN cur.continuing THEN 'down'
		     WHEN $2 THEN 'up'
		     WHEN cur.consecutive_failures + 1 >= cur.failure_threshold THEN 'down'
		     ELSE m.status
		   END,
		   consecutive_successes = CASE WHEN cur.continuing THEN cur.consecutive_successes + 1 ELSE 0 END,
		   recovery_started_at = CASE
		     WHEN cur.continuing THEN COALESCE(cur.recovery_started_at, statement_timestamp())
		     ELSE NULL
		   END,
		   -- last_notified_at drives re-notify: stamped on a fresh down (including a
		   -- down that starts during maintenance, so the renotify job re-enqueues it
		   -- and it delivers once the window ends — the initial notify is muted at
		   -- DELIVERY, not dropped here), cleared on a transition into up and on a
		   -- success while up, KEPT by a success that leaves the monitor down (FR-043
		   -- §4.2), else left for the reminder job to bump.
		   last_notified_at = CASE
		     WHEN cur.continuing THEN m.last_notified_at
		     WHEN $2 THEN NULL
		     WHEN cur.consecutive_failures + 1 >= cur.failure_threshold AND cur.old_status <> 'down' THEN now()
		     ELSE m.last_notified_at
		   END,
		   updated_at = now()
		 FROM cur, maint
		 WHERE m.id = cur.id
		 RETURNING cur.old_status, m.status, maint.in_maint, m.consecutive_failures, m.failure_threshold, m.confirm_interval_seconds,
		           -- The recovery snapshot (§4.6), read from the PRE-update row before the reset: the
		           -- run this result completes, the threshold it was compared against, and its first
		           -- OK (this statement's clock for a run of one). Meaningful only on down → up.
		           cur.consecutive_successes + 1, cur.recovery_threshold,
		           COALESCE(cur.recovery_started_at, statement_timestamp())`,
		monitorID, up).Scan(&prevS, &curS, &inMaint, &fails, &threshold, &confirmSec, &run, &recThreshold, &firstOK)
	if noRows(err) {
		return statusChange{}, ErrNotFound
	}
	if err != nil {
		return statusChange{}, fmt.Errorf("store: record check status: %w", err)
	}
	out := statusChange{Prev: domain.MonitorStatus(prevS), Cur: domain.MonitorStatus(curS), Suppressed: inMaint}
	if up && out.Prev == domain.StatusDown && out.Cur == domain.StatusUp {
		out.Recovery = &domain.RecoverySnapshot{Run: run, Threshold: recThreshold, FirstOK: firstOK}
	}
	// Confirmation phase entered/continuing (a failure counted, no verdict yet):
	// wake the scheduler leader so the next probe comes at the confirm interval
	// instead of the main one. Same-transaction NOTIFY — delivered on commit; a
	// missed signal is harmless (the snapshot refresh path catches up). A recovery
	// run sends nothing: the way up is never accelerated (FR-043 D4).
	if !up && out.Cur != domain.StatusDown && fails > 0 && fails < threshold && confirmSec > 0 {
		if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, ConfirmChannel, monitorID); err != nil {
			return statusChange{}, fmt.Errorf("store: notify confirm phase: %w", err)
		}
	}
	// Enqueue the transition on every real flip, INCLUDING one during maintenance:
	// the fact and its event are always recorded, and the outbox worker mutes the
	// down-notify DELIVERY while the window is active. Suppressing here (as before)
	// meant a monitor that went down mid-window and stayed down was never alerted
	// even after the window closed. (Incident opening is still gated on !inMaint in
	// ingest via the returned suppressed flag — maintenance shouldn't spawn incidents.)
	// A run in progress, or one that breaks, changes no status and so enqueues nothing (§4.2).
	if out.Prev != out.Cur {
		// iter-0232 round 2 (defect 14): the flip owes the reconciler's work (an automatic incident
		// opened or resolved) and records that debt in this transaction — except a DOWN that began
		// in maintenance, which opens nothing. The reconciler settles it; the leader repairs one a
		// stop or a failure left (ingest.Reconciler.RepairDue).
		seq, err := bumpStateSequenceTx(ctx, tx, monitorID, !(out.Cur == domain.StatusDown && inMaint))
		if err != nil {
			return statusChange{}, err
		}
		out.Seq = seq
		mt := domain.MonitorTransition{MonitorID: monitorID, Prev: out.Prev, Cur: out.Cur, Seq: seq}
		// The worker renders the recovery sentence from the event, never from the row, which this
		// statement has just reset (§4.6). Only a run of more than one carries a sentence, so a
		// threshold-1 recovery enqueues the payload it always did, byte for byte (I1).
		if out.Recovery != nil && out.Recovery.Run > 1 {
			first := out.Recovery.FirstOK
			mt.RecoveryRun, mt.RecoveryThreshold, mt.RecoveryFirstOK = out.Recovery.Run, out.Recovery.Threshold, &first
		}
		payload, err := json.Marshal(mt)
		if err != nil {
			return statusChange{}, fmt.Errorf("store: marshal transition: %w", err)
		}
		if err := enqueueOutboxTx(ctx, tx, domain.TopicMonitorTransition, payload); err != nil {
			return statusChange{}, err
		}
	}
	return out, nil
}

// bumpStateSequenceTx increments the monitor's monotonic transition counter and
// returns the new value, inside the caller's transaction. Callers invoke it only
// on a real status flip (the row is already row-locked in the same tx), so the
// counter advances exactly once per applied transition and the returned value is
// stamped into the transition outbox event for the delivery-time staleness check.
//
// incidentDue records, in the same statement, that the reconciler owes this transition its work
// (incident_due_seq is the new state_sequence, incident_due_at the statement's clock); false clears
// any earlier debt, which this flip supersedes (migration 00127).
func bumpStateSequenceTx(ctx context.Context, tx pgx.Tx, monitorID string, incidentDue bool) (int64, error) {
	var seq int64
	if err := tx.QueryRow(ctx,
		`UPDATE monitors SET state_sequence = state_sequence + 1,
		        incident_due_seq = CASE WHEN $2 THEN state_sequence + 1 END,
		        incident_due_at = CASE WHEN $2 THEN statement_timestamp() END
		  WHERE id = $1 RETURNING state_sequence`,
		monitorID, incidentDue).Scan(&seq); err != nil {
		return 0, fmt.Errorf("store: bump state sequence: %w", err)
	}
	return seq, nil
}

// Result-ingest outcome reasons (spec func-result-protocol §4/§5). Low-cardinality; the
// caller maps them to the result_* metric families.
const (
	ReasonMissingTimestamp = "missing_timestamp"
	ReasonFutureTimestamp  = "future_timestamp"
	ReasonOutsideRetention = "outside_retention"
	// ReasonObservedBeforeIssue rejects a scheduled result whose observation instant precedes the
	// instant the core issued its job by more than `result.allowed_skew`. Inside the tolerance the
	// result is ACCEPTED and counted: a region's clock trailing the core's by seconds is ordinary,
	// and dropping those results would lose real measurements to fix a bookkeeping detail. Beyond it
	// the result cannot be about the job it claims to answer.
	ReasonObservedBeforeIssue = "observed_before_issue"
	ReasonOutOfOrder          = "out_of_order"
	ReasonDuplicate           = "duplicate"
	ReasonStaleRevision       = "stale_revision"
	ReasonMissingRevision     = "missing_revision"
)

// ResultOutcome is what a scheduled/push result did. Applied = live status/counters/outbox
// ran (a fresh result); Inserted = a heartbeat row was written (SLA). Reason is "" when
// Applied, else the outcome the caller reports as a metric.
type ResultOutcome struct {
	Applied    bool
	Inserted   bool
	Prev, Cur  domain.MonitorStatus
	Suppressed bool
	Reason     string
	// Recovery is the snapshot of a confirmed down→up (FR-043 §4.6), nil on every other outcome.
	Recovery *domain.RecoverySnapshot
	// Seq is the monitor's state_sequence after an applied flip (Prev != Cur), 0 otherwise: the
	// transition the reconciler settles (SettleIncidentDue) once it has done its work.
	Seq int64
	// MissingRevisionObserved is set when a scheduled result carried no revision and was
	// accepted under observe mode (the migration counter watched before switching to
	// enforce). Orthogonal to Reason (the result is still applied/inserted normally).
	MissingRevisionObserved bool
}

// ProbeErrorOutcome reports whether an executor diagnostic was recorded. It is separate
// from ResultOutcome so callers cannot accidentally interpret diagnostics as live checks.
type ProbeErrorOutcome struct {
	Recorded bool
	Reason   string
}

// RecordProbeError stores a revision-fenced executor diagnostic without touching the
// heartbeat/SLA/status/counter/incident/outbox paths. The UPDATE is the CAS/linearization
// point; a stale revision is rejected exactly like a stale normal result.
func (s *Store) RecordProbeError(ctx context.Context, hb domain.Heartbeat) (ProbeErrorOutcome, error) {
	if hb.ProbeError == nil {
		return ProbeErrorOutcome{}, errors.New("store: probe_error result carries no diagnostic")
	}
	probeErr := *hb.ProbeError
	if hb.MonitorID == "" || hb.ExecutionRevision < 1 || !domain.ValidProbeErrorReason(probeErr.Reason) {
		return ProbeErrorOutcome{}, errors.New("store: invalid probe_error result")
	}
	// ONE transaction, and the reason is FR-032. A probe_error is a TERMINAL outcome — §6.1's
	// CHECK admits it beside 'result' — so the diagnostic and the window it closes must land
	// together or not at all. The shipped code was a bare Exec; adding the ledger fill beside it
	// as a second statement would have left a crash between them recording a run cerbix could no
	// longer say had finished, which reads as `issued_never_claimed` forever.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ProbeErrorOutcome{}, fmt.Errorf("store: begin record probe error: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	var dbNow time.Time
	if err := tx.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&dbNow); err != nil {
		return ProbeErrorOutcome{}, fmt.Errorf("store: probe error clock: %w", err)
	}
	ct, err := tx.Exec(ctx,
		`UPDATE monitors
		    SET last_probe_error_reason=$3,
		        last_probe_error_at=statement_timestamp(),
		        last_probe_error_job_id=NULLIF($4,'')
		  WHERE id=$1 AND execution_revision=$2 AND enabled`,
		hb.MonitorID, hb.ExecutionRevision, probeErr.Reason, probeErr.JobID)
	if err != nil {
		return ProbeErrorOutcome{}, fmt.Errorf("store: record probe error: %w", err)
	}
	// Which window this diagnostic answers, resolved ONCE for both branches below.
	ref := s.correlateExpectedRun(hb, dbNow)
	if ct.RowsAffected() == 1 {
		// The gate passed, so the window this diagnostic answers has an ADMISSIBLE outcome: the
		// run happened and it produced a typed non-liveness result. That is coverage — the
		// requirement is that a run FINISHED, not that it was up (§6.1's outcome vocabulary).
		if ref.OK {
			if err := fillExpectedRunTerminalTx(ctx, tx, expectedRunTerminal{
				MonitorID: hb.MonitorID, DueAt: ref.DueAt, JobID: ref.JobID,
				Revision: hb.ExecutionRevision, TerminalAt: dbNow, IssuedAt: ref.IssuedAt,
				Outcome: ExpectedRunOutcomeProbeError,
			}); err != nil {
				return ProbeErrorOutcome{}, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return ProbeErrorOutcome{}, fmt.Errorf("store: commit probe error: %w", err)
		}
		return ProbeErrorOutcome{Recorded: true}, nil
	}
	var currentRevision int64
	if err := tx.QueryRow(ctx, `SELECT execution_revision FROM monitors WHERE id=$1`, hb.MonitorID).Scan(&currentRevision); noRows(err) {
		return ProbeErrorOutcome{}, ErrNotFound
	} else if err != nil {
		return ProbeErrorOutcome{}, fmt.Errorf("store: classify rejected probe error: %w", err)
	}
	out := ProbeErrorOutcome{Reason: MaterializeSkippedCurrentState}
	if currentRevision != hb.ExecutionRevision {
		out = ProbeErrorOutcome{Reason: ReasonStaleRevision}
	}
	// A refused diagnostic annotates its own run's row and never inserts (invariant 10f): "a
	// result arrived and was inadmissible" is a different fact from silence, and it is recorded in
	// refused_at/refused_reason rather than in terminal_at, so coverage stays the single test
	// `terminal_at IS NOT NULL`.
	if ref.OK {
		if err := noteExpectedRunRefusalTx(ctx, tx, hb.MonitorID, ref.DueAt, ref.JobID,
			hb.ExecutionRevision, dbNow, out.Reason); err != nil {
			return ProbeErrorOutcome{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ProbeErrorOutcome{}, fmt.Errorf("store: commit rejected probe error: %w", err)
	}
	return out, nil
}

// withMissing tags the outcome as an observe-mode missing-revision acceptance.
func (o ResultOutcome) withMissing(b bool) ResultOutcome { o.MissingRevisionObserved = b; return o }

// RecordScheduledResult records a worker/agent (scheduled) probe result following the
// ordered pipeline in spec func-result-protocol §4, in ONE transaction:
//
//	missing ts → SELECT … FOR UPDATE (lock + DB clock + watermark) → revision gate
//	(enforce|observe) → timestamp bounds (BEFORE insert) → INSERT ON CONFLICT →
//	0 rows = duplicate → watermark compare (out-of-order = SLA-only | fresh = apply).
//
// This ordering is what simultaneously gives gate-before-insert, redelivery idempotency,
// and the guarantee that a future- or out-of-window row is never persisted. now is the DB
// statement_timestamp() (statement-scope, current even after the FOR UPDATE wait).
//
// A deadlock victim (40P01) is run again from Begin, at most deadlockAttempts times in all
// (deadlock_retry.go; iter-0220). recordScheduledResultOnce is one whole transaction: the canary
// release, the ledger fill or refusal, the metric event, the heartbeat, the ingest mark, the status
// change with its outbox event and confirm NOTIFY all commit or roll back together, and hb is a copy
// the body only reads. A re-run reads a fresh statement_timestamp(), which is correct: the clock
// stands for the instant of the run that commits, and the failed run left nothing behind.
func (s *Store) RecordScheduledResult(ctx context.Context, hb domain.Heartbeat) (ResultOutcome, error) {
	return retryOnDeadlockValue(ctx, s, func() (ResultOutcome, error) { return s.recordScheduledResultOnce(ctx, hb) })
}

// recordScheduledResultOnce is one attempt of RecordScheduledResult: its whole transaction.
func (s *Store) recordScheduledResultOnce(ctx context.Context, hb domain.Heartbeat) (ResultOutcome, error) {
	// Step 1 — a scheduled result MUST carry a timestamp; a zero wire ts is fail-closed.
	if hb.Ts.IsZero() {
		return ResultOutcome{Reason: ReasonMissingTimestamp}, nil
	}
	ts := hb.Ts

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ResultOutcome{}, fmt.Errorf("store: begin record result: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// FR-029 D9: a RESULT frees the canary in-flight slot, inside the same transaction that records
	// it, so the monitor's next scheduled run is not blocked by its own finished journey. Expiry
	// stays the fallback for an executor that never answers; without this release, a canary whose
	// interval equals its timeout would skip every other run waiting for its own lease to lapse.
	// Keyed by (monitor, RUN) and not by monitor alone (reviewer P0-3): a late result from a run
	// whose lease already expired must not delete the row a NEWER run is holding, because the next
	// tick would then start a third run beside the second. A result carrying no run key — any other
	// monitor type, or an executor older than this release — matches nothing and releases nothing,
	// and the TTL remains the backstop it always was.
	//
	// A release takes the monitor's tenant first (iter-0220, lock_order.go): the slot is the
	// monitor's child, and a deletion of the project or the organization holds the monitor while its
	// cascade deletes the slot — released first and then waiting for the monitor below, this closed
	// the cycle. The slot still comes before the monitor, the order ClaimCanaryInflight's sweep
	// takes them in. A result without a run key takes no extra lock.
	if hb.CanaryRunKey != "" {
		if err := keyShareMonitorTenantTx(ctx, tx, hb.MonitorID); err != nil {
			return ResultOutcome{}, err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM canary_inflight WHERE monitor_id = $1 AND run_key = $2`,
			hb.MonitorID, hb.CanaryRunKey); err != nil {
			return ResultOutcome{}, fmt.Errorf("store: release canary in-flight: %w", err)
		}
	}

	// Step 2 — lock the monitor (existence + serialise vs config writes), read the DB clock,
	// the freshness watermark and the current config generation in one statement.
	var lastTs *time.Time
	var dbNow time.Time
	var curRev int64
	var enabled bool
	err = tx.QueryRow(ctx,
		`SELECT last_result_ts, statement_timestamp(), execution_revision, enabled FROM monitors WHERE id = $1 FOR UPDATE`,
		hb.MonitorID).Scan(&lastTs, &dbNow, &curRev, &enabled)
	if noRows(err) {
		return ResultOutcome{}, ErrNotFound
	}
	if err != nil {
		return ResultOutcome{}, fmt.Errorf("store: record result lock: %w", err)
	}
	// FR-032 §13.1: which due window, if any, this result answers. Resolved ONCE and BEFORE every
	// gate, so each path below reads one answer rather than re-deriving it — the shape that has
	// diverged three times in this design. `ledger.OK` false means the result correlates to no
	// window: it is still recorded as a heartbeat exactly as today, and the ledger is untouched
	// (invariant 25).
	ledger := s.correlateExpectedRun(hb, dbNow)

	// A disable committed before this authoritative ingest lock invalidates the
	// in-flight probe. It must not add an SLA row or mutate liveness.
	//
	// It IS a refusal, so it annotates the window whose job it answers: a run that was issued and
	// then invalidated by a disable is a different fact from silence, and the disable's own segment
	// close (§10) has already recorded the windows after it. The annotation reaches only a row
	// carrying this job's id — a refusal never adopts a window (invariant 10f) — so a monitor
	// disabled before it was ever dispatched has nothing here to annotate.
	if !enabled {
		return s.refuseWithLedger(ctx, tx, hb, ledger, dbNow, ResultOutcome{Reason: MaterializeSkippedCurrentState})
	}

	// Step 3 — revision gate (BEFORE any insert): a result produced under a stale config
	// must not mutate the new one, and (in enforce) a result with no revision is a bug/old
	// binary. Present-but-mismatched → reject ALWAYS; missing → reject in enforce, tolerated
	// + counted in observe (rolling-upgrade window). A reject inserts nothing.
	missingObserved := false
	if hb.ExecutionRevision == 0 {
		if s.resultRevisionMode != "observe" {
			return s.refuseWithLedger(ctx, tx, hb, ledger, dbNow, ResultOutcome{Reason: ReasonMissingRevision})
		}
		missingObserved = true
	} else if hb.ExecutionRevision != curRev {
		return s.refuseWithLedger(ctx, tx, hb, ledger, dbNow, ResultOutcome{Reason: ReasonStaleRevision})
	}

	// Step 4 — timestamp bounds, BEFORE the insert so a bad row never lands.
	skew := s.resultSkew
	if skew <= 0 {
		skew = 5 * time.Minute
	}
	if ts.After(dbNow.Add(skew)) {
		return s.refuseWithLedger(ctx, tx, hb, ledger, dbNow, ResultOutcome{Reason: ReasonFutureTimestamp}.withMissing(missingObserved))
	}
	if s.resultRetention > 0 && ts.Before(dbNow.Add(-s.resultRetention)) {
		return s.refuseWithLedger(ctx, tx, hb, ledger, dbNow, ResultOutcome{Reason: ReasonOutsideRetention}.withMissing(missingObserved))
	}
	// Step 4b — a result cannot have been observed before the job that asked for it was issued
	// (func-result-protocol §9, deferred there with "not here"). `job_issued_at` comes from the
	// core's own clock at materialization, so this compares an executor's clock against the core's.
	// The owner's decision for the boundary: reject beyond `result.allowed_skew`, and inside it
	// ACCEPT and COUNT — a region trailing the core by seconds is ordinary, and dropping those
	// results would lose real measurements to fix a bookkeeping detail. Zero means the executor
	// carried no job identity (push, or a fleet older than this field), and then nothing is checked
	// rather than everything being rejected.
	if !hb.JobIssuedAt.IsZero() && ts.Before(hb.JobIssuedAt) {
		if ts.Before(hb.JobIssuedAt.Add(-skew)) {
			return s.refuseWithLedger(ctx, tx, hb, ledger, dbNow, ResultOutcome{Reason: ReasonObservedBeforeIssue}.withMissing(missingObserved))
		}
		if err := bumpMetricEventTx(ctx, tx, metricEventObservedBeforeIssue, 1); err != nil {
			return ResultOutcome{}, err
		}
	}

	// Step 4c — FR-032 §8.3: the window this result answers becomes COVERED, in this same
	// transaction and BEHIND THE SAME GATE as the heartbeat. Every refusing path above returned
	// already, so the statement is UNREACHABLE for a refused result — which is stronger than
	// remembering a condition, and is what invariant 10a actually asks for: a result refused as
	// evidence for a heartbeat must never become evidence for a stroke.
	//
	// It runs BEFORE the duplicate short-circuit deliberately. A re-delivery converges on the
	// same row by §8.1's merge rule, so letting it through costs one idempotent update and keeps
	// the ledger correct when the heartbeat was inserted by a delivery whose transaction died
	// after step 5 and before commit.
	if ledger.OK {
		if err := fillExpectedRunTerminalTx(ctx, tx, expectedRunTerminal{
			MonitorID: hb.MonitorID, DueAt: ledger.DueAt, JobID: ledger.JobID,
			Revision: hb.ExecutionRevision, TerminalAt: dbNow, IssuedAt: ledger.IssuedAt,
			Outcome: ExpectedRunOutcomeResult,
		}); err != nil {
			return ResultOutcome{}, err
		}
	}

	// Step 5 — insert; observed_at == ts for a scheduled result.
	ct, err := tx.Exec(ctx,
		`INSERT INTO heartbeats (monitor_id, ts, up, latency_ms, code, msg, observed_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$2) ON CONFLICT (monitor_id, ts) DO NOTHING`,
		hb.MonitorID, ts, hb.Up, hb.LatencyMS, hb.Code, domain.CutCheckMessage(hb.Msg)) // FR-046 D2
	if err != nil {
		return ResultOutcome{}, fmt.Errorf("store: record result insert: %w", err)
	}
	// Step 6 — duplicate re-delivery: the fact is already recorded, apply nothing.
	if ct.RowsAffected() == 0 {
		return s.commitOutcome(ctx, tx, ResultOutcome{Reason: ReasonDuplicate}.withMissing(missingObserved))
	}
	// Step 6a — service reliability: mark the bucket this heartbeat belongs to. Reached only
	// past the duplicate short-circuit above, so a redelivery never marks anything.
	if err := s.noteHeartbeatForServices(ctx, tx, hb.MonitorID, ts); err != nil {
		return ResultOutcome{}, err
	}

	// Step 7 — watermark compare.
	if lastTs != nil && !ts.After(*lastTs) {
		// Out-of-order: heartbeat kept for SLA, live state untouched.
		return s.commitOutcome(ctx, tx, ResultOutcome{Inserted: true, Reason: ReasonOutOfOrder}.withMissing(missingObserved))
	}
	sc, err := recordCheckStatusTx(ctx, tx, hb.MonitorID, hb.Up)
	if err != nil {
		return ResultOutcome{}, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE monitors
		    SET last_result_ts = $2,
		        last_probe_error_reason = CASE WHEN last_probe_error_at <= $3 THEN NULL ELSE last_probe_error_reason END,
		        last_probe_error_at = CASE WHEN last_probe_error_at <= $3 THEN NULL ELSE last_probe_error_at END,
		        last_probe_error_job_id = CASE WHEN last_probe_error_at <= $3 THEN NULL ELSE last_probe_error_job_id END
		  WHERE id = $1`, hb.MonitorID, ts, dbNow); err != nil {
		return ResultOutcome{}, fmt.Errorf("store: advance last_result_ts: %w", err)
	}
	return s.commitOutcome(ctx, tx, ResultOutcome{
		Applied: true, Inserted: true, Prev: sc.Prev, Cur: sc.Cur, Suppressed: sc.Suppressed, Recovery: sc.Recovery, Seq: sc.Seq,
	}.withMissing(missingObserved))
}

// RecordDeadmanResult applies a push-timeout DOWN from the scheduler leader directly (no
// synthetic heartbeat through the dispatcher — origin stays a trusted server-side call).
// In ONE transaction it re-checks staleness ATOMICALLY under the monitor's lock — still an
// enabled push monitor, same config generation, and no result since the scheduler's
// evaluation cutoff — so a real ping (or a config change / disable) that landed since the
// staleness snapshot causes the synthetic DOWN to be dropped, closing the dead-man race.
// On pass it inserts a DOWN heartbeat (SLA sample; sample-based SLA would otherwise stay
// 100% on stale UP samples) and applies the status transition through the SAME
// recordCheckStatusTx as a real result (confirmation/maintenance/transition-outbox
// preserved). It does NOT advance last_result_ts — only a real observation does — so the
// scheduler re-samples DOWN each idle tick (throttled by nextRun) until a real ping
// advances the watermark. cutoff is now - (interval + grace), computed by the scheduler.
func (s *Store) RecordDeadmanResult(ctx context.Context, monitorID string, revision int64, cutoff time.Time) (ResultOutcome, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ResultOutcome{}, fmt.Errorf("store: begin deadman: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	var typ, status string
	var enabled bool
	var curRev int64
	var lastOrCreated time.Time
	err = tx.QueryRow(ctx,
		`SELECT type, enabled, status, execution_revision, COALESCE(GREATEST(push_armed_at, last_result_ts), created_at)
		   FROM monitors WHERE id = $1 FOR UPDATE`,
		monitorID).Scan(&typ, &enabled, &status, &curRev, &lastOrCreated)
	if noRows(err) {
		return ResultOutcome{}, ErrNotFound
	}
	if err != nil {
		return ResultOutcome{}, fmt.Errorf("store: deadman lock: %w", err)
	}
	// Atomic staleness re-check. Any failure drops the synthetic DOWN.
	if domain.MonitorType(typ) != domain.MonitorPush || !enabled || curRev != revision || !lastOrCreated.Before(cutoff) {
		return s.commitOutcome(ctx, tx, ResultOutcome{})
	}

	// DOWN heartbeat for SLA continuity (statement_timestamp() → distinct ts per tick). Does
	// NOT touch last_result_ts (that watermark tracks real observations, driving this CAS).
	var deadmanTs *time.Time
	err = tx.QueryRow(ctx,
		`INSERT INTO heartbeats (monitor_id, ts, up, msg, observed_at)
		 VALUES ($1, statement_timestamp(), false, $2, NULL) ON CONFLICT (monitor_id, ts) DO NOTHING
		 RETURNING ts`,
		monitorID, "push timeout: no heartbeat within interval").Scan(&deadmanTs)
	if err != nil && !noRows(err) {
		return ResultOutcome{}, fmt.Errorf("store: deadman insert: %w", err)
	}
	// noRows means ON CONFLICT swallowed it — a synthetic DOWN already exists for this
	// instant. Rare, but gated for the same reason as every other path: only a row that was
	// really inserted is arriving data.
	if deadmanTs != nil {
		if err := s.noteHeartbeatForServices(ctx, tx, monitorID, *deadmanTs); err != nil {
			return ResultOutcome{}, err
		}
	}
	sc, err := recordCheckStatusTx(ctx, tx, monitorID, false)
	if err != nil {
		return ResultOutcome{}, err
	}
	return s.commitOutcome(ctx, tx, ResultOutcome{
		Applied: true, Inserted: true, Prev: sc.Prev, Cur: sc.Cur, Suppressed: sc.Suppressed, Recovery: sc.Recovery, Seq: sc.Seq,
	})
}

// commitOutcome commits tx and returns the outcome (or a wrapped commit error).
func (s *Store) commitOutcome(ctx context.Context, tx pgx.Tx, o ResultOutcome) (ResultOutcome, error) {
	if err := tx.Commit(ctx); err != nil {
		return ResultOutcome{}, fmt.Errorf("store: commit result: %w", err)
	}
	return o, nil
}

// EnqueueRenotifyReminders re-sends the down alert for monitors that have stayed
// down longer than their renotify_seconds since the last notification. It claims
// the due monitors, enqueues one reminder transition each, and bumps
// last_notified_at so the next reminder waits another interval — all in one
// transaction. Returns the number of reminders enqueued. Leader-only.
func (s *Store) EnqueueRenotifyReminders(ctx context.Context) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("store: begin renotify: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The due monitors read unlocked, their tenants FOR KEY SHARE (lock_order.go, step 2), then the monitors
	// themselves in one pass in id order (step 4), their predicate checked again under the lock. A
	// deletion of a project or an organization holds its tenant's row before its cascade takes the
	// monitors in its own order: met at the tenant, neither holds a monitor (iter-0232 round 6,
	// follow-up 1). A monitor due after the read waits for the next pass.
	cand, err := tx.Query(ctx, `SELECT id::text, project_id::text FROM monitors
		  WHERE status = 'down' AND renotify_seconds > 0 AND last_notified_at IS NOT NULL
		    AND escalation_policy_id IS NULL
		    -- FR-043 D1: no "still DOWN" while a recovery run is in progress — it would be the same
		    -- false statement as a premature "recovered", in the other direction. When the run breaks
		    -- the reminder is due on the schedule it already had (last_notified_at is kept by a
		    -- success that leaves the monitor down, §4.2).
		    AND consecutive_successes = 0
		    AND last_notified_at <= now() - make_interval(secs => renotify_seconds)`)
	if err != nil {
		return 0, fmt.Errorf("store: read renotify due: %w", err)
	}
	var dueIDs, projectIDs []string
	for cand.Next() {
		var id, projectID string
		if err := cand.Scan(&id, &projectID); err != nil {
			cand.Close()
			return 0, fmt.Errorf("store: read renotify due: %w", err)
		}
		dueIDs, projectIDs = append(dueIDs, id), append(projectIDs, projectID)
	}
	cand.Close()
	if err := cand.Err(); err != nil {
		return 0, fmt.Errorf("store: read renotify due: %w", err)
	}
	if len(dueIDs) == 0 {
		return 0, tx.Commit(ctx)
	}
	if err := keyShareTenantsTx(ctx, tx, projectIDs); err != nil {
		return 0, err
	}

	rows, err := tx.Query(ctx,
		`SELECT id, state_sequence FROM monitors
		  WHERE id = ANY($1::uuid[]) AND status = 'down' AND renotify_seconds > 0 AND last_notified_at IS NOT NULL
		    AND escalation_policy_id IS NULL
		    AND consecutive_successes = 0 -- the read's predicate, again under the lock
		    AND last_notified_at <= now() - make_interval(secs => renotify_seconds)
		  -- Step 4 of lock_order.go: one pass in ascending id order. In the heap's order the pass
		  -- closed a cycle with a secret's rotation, its rename and a conversion (iter-0232 round 6).
		  ORDER BY id
		  FOR UPDATE`, dueIDs)
	if err != nil {
		return 0, fmt.Errorf("store: select renotify due: %w", err)
	}
	type reminderDue struct {
		id  string
		seq int64
	}
	var due []reminderDue
	for rows.Next() {
		var d reminderDue
		if err := rows.Scan(&d.id, &d.seq); err != nil {
			rows.Close()
			return 0, fmt.Errorf("store: scan renotify id: %w", err)
		}
		due = append(due, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("store: iterate renotify due: %w", err)
	}
	for _, d := range due {
		// Carry the current state_sequence (no bump — a reminder isn't a transition).
		// If the monitor recovers before this reminder is delivered, its sequence has
		// advanced past d.seq and the delivery worker drops the reminder as stale.
		payload, err := json.Marshal(domain.MonitorTransition{MonitorID: d.id, Prev: domain.StatusDown, Cur: domain.StatusDown, Reminder: true, Seq: d.seq})
		if err != nil {
			return 0, fmt.Errorf("store: marshal reminder: %w", err)
		}
		if err := enqueueOutboxTx(ctx, tx, domain.TopicMonitorTransition, payload); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE monitors SET last_notified_at = now() WHERE id = $1`, d.id); err != nil {
			return 0, fmt.Errorf("store: bump last_notified_at: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("store: commit renotify: %w", err)
	}
	return len(due), nil
}

// DeleteMonitor removes a monitor (and its heartbeats via cascade).
// DeleteMonitor is a USER-managed (API/UI) op: it rejects a file-owned monitor with
// ErrManagedByFile (checked under the row lock, atomic against a concurrent file apply —
// spec §8). The file provider never physically deletes; it orphans/disables instead (§10).
// deleteMonitor: the unexported writer behind DeleteMonitorByPrincipal — see createMonitor.
func (s *Store) deleteMonitor(ctx context.Context, id string, actor AuditActor, audit monitorAuditHook) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin delete monitor: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The monitor's project has to be known BEFORE the membership lock, because the lock is
	// per project — and the lock has to come before the monitor row, per §15.4.
	var projectID string
	if err := tx.QueryRow(ctx, `SELECT project_id::text FROM monitors WHERE id = $1`, id).Scan(&projectID); err != nil {
		if noRows(err) {
			return ErrNotFound
		}
		return fmt.Errorf("store: read monitor project: %w", err)
	}
	if err := lockServiceMembership(ctx, tx, projectID); err != nil {
		return err
	}
	// Then the dependency graph's advisory lock, in the order a file apply takes the two (iter-0232
	// round 4, P1-1). This deletion holds the monitor FOR UPDATE and cascades into its edge rows, and
	// with a service declaring it, key-shares the service's remaining members first; an update
	// replacing a child's edges holds the child, deletes its edge rows and key-shares the parents.
	// Without this lock the two waited for each other (40P01), or the update's INSERT met the parent
	// this deletion had just removed (23503). With it, a dependency write and a monitor deletion of
	// the project never overlap, whichever comes first.
	if err := lockDependencyGraphTx(ctx, tx, projectID); err != nil {
		return err
	}
	// The tenant after the advisory locks and before the monitor's row (lock_order.go).
	if err := keyShareTenantTx(ctx, tx, projectID); err != nil {
		return err
	}
	// What retiring the monitor from the services that declare it will lock, read before any row lock
	// (the membership lock keeps every declaration writer out), so the monitor and those members are
	// taken in ONE pass in id order (lock_order.go, "Rows of monitors"). Locking the monitor first and
	// the members after closed a cycle with a secret's rotation or rename, which locks the same rows in
	// id order (iter-0232 round 5).
	retirement, err := planMonitorRetirementTx(ctx, tx, projectID, id)
	if err != nil {
		return err
	}
	if _, err := lockMonitorRowsTx(ctx, tx, projectID, []string{id}, retirement.remaining); err != nil {
		return err
	}
	// Then every service the retirement rewrites, FOR UPDATE in ONE pass in id order (lock_order.go,
	// "Rows of services"), before the first declaration: each declaration took its service in turn,
	// with the previous one's revision, epoch and epoch counter between them, and closed a cycle with a
	// path that holds a later service and bumps the counter (iter-0232 round 7). The membership lock
	// keeps the set read above true.
	if retirement.refusal == nil && len(retirement.serviceIDs) > 0 {
		locks := serviceLocks{}
		locks.add(serviceUpdate, retirement.serviceIDs...)
		if _, err := lockServiceRowsTx(ctx, tx, projectID, locks); err != nil {
			return err
		}
	}

	// The row is locked AND read in one statement: what the audit names — tenant, slug, type,
	// region — comes from the row being deleted, under its lock, never from a caller's copy of it
	// (reviewer P1 [112]: a stale or forged struct would otherwise attribute the delete to another
	// project's organization or name a region the monitor no longer had).
	locked := domain.Monitor{ID: id}
	var typ string
	if err := tx.QueryRow(ctx, `SELECT project_id::text, slug, type, region FROM monitors WHERE id = $1 FOR UPDATE`, id).
		Scan(&locked.ProjectID, &locked.Slug, &typ, &locked.Region); noRows(err) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("store: lock monitor: %w", err)
	}
	locked.Type = domain.MonitorType(typ)
	if err := assertNotFileManagedTx(ctx, tx, id); err != nil {
		return err
	}

	// Deleting a monitor that a service still declares has to REMOVE ITS REACH, in this
	// transaction, as a declaration in its own right (§15.1).
	//
	// The deferred FK on service_member_refs otherwise fired at COMMIT and rejected the
	// delete outright — including the ordinary UI-monitor-in-a-UI-service case, which is not
	// a conflict at all, just an operator removing a check. Nor may the reference simply be
	// dropped: what a service measures is a DECLARED thing, and changing it silently would
	// move the meaning of that service's availability with nobody having said so.
	if err := s.retireMonitorFromServicesTx(ctx, tx, projectID, id, retirement, actor); err != nil {
		return err
	}

	// The monitor's SLA targets, FOR UPDATE in id order, before the cascade (lock_order.go, "Rows of
	// sla_targets"). The cascade takes them in the order of its own scan — by window, or by the heap —
	// and against a burn evaluation, which takes them in id order, it held the higher of two while it
	// waited for the lower (iter-0232 round 6, follow-up 1).
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sla_targets WHERE monitor_id = $1 ORDER BY id FOR UPDATE`, id); err != nil {
		return fmt.Errorf("store: lock the monitor's SLA targets: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM monitors WHERE id = $1`, id); err != nil {
		return fmt.Errorf("store: delete monitor: %w", err)
	}
	if audit != nil {
		if err := audit(ctx, tx, locked, false); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit delete monitor: %w", err)
	}
	return nil
}

// monitorRetirement is what retiring a monitor from the services that declare it takes: the services,
// in id order; each one's declaration without the monitor; every remaining member of them, which the
// deletion locks FOR KEY SHARE in its pass; and the refusal when one of them is file-owned.
type monitorRetirement struct {
	serviceIDs []string
	decls      []retiredDeclaration
	remaining  []string
	refusal    *ServiceDeclaresMonitorError
}

type retiredDeclaration struct {
	monitors, sli []string
	policies      domain.ServicePolicies
	revision      int64
}

// planMonitorRetirementTx reads, unlocked, what retireMonitorFromServicesTx will write. The caller
// holds the project's membership lock, which keeps every declaration writer out until it commits, so
// what is read here stays true.
func planMonitorRetirementTx(ctx context.Context, tx pgx.Tx, projectID, monitorID string) (monitorRetirement, error) {
	var plan monitorRetirement
	rows, err := tx.Query(ctx,
		`SELECT DISTINCT service_id::text FROM service_member_refs
		  WHERE project_id = $1 AND monitor_id = $2 ORDER BY 1`,
		projectID, monitorID)
	if err != nil {
		return plan, fmt.Errorf("store: find services declaring monitor: %w", err)
	}
	if plan.serviceIDs, err = collectIDs(rows); err != nil {
		return plan, err
	}
	if len(plan.serviceIDs) == 0 {
		return plan, nil
	}

	// §15.1, the UI→file cell. A system-authored revision is permitted only when the mutating
	// authority may also mutate every affected service. This is a UI delete, so a file-owned
	// declaration is out of its reach: the reference has to leave the bundle first.
	//
	// The first implementation checked no ownership at all and rewrote file-owned
	// declarations with a system revision — a UI action forcing a change to a resource the
	// UI does not own, which is the whole thing the matrix exists to prevent. Its test only
	// ever built a UI-owned service, so the matrix was never exercised.
	refusal := &ServiceDeclaresMonitorError{}
	var orphAt *string
	err = tx.QueryRow(ctx,
		`SELECT service_id::text, provider_id, source_uid, source_path, orphaned_at::text FROM managed_services
		  WHERE service_id = ANY($1) ORDER BY service_id LIMIT 1`, plan.serviceIDs).
		Scan(&refusal.ServiceID, &refusal.Service.Provider, &refusal.Service.UID, &refusal.Service.SourcePath, &orphAt)
	switch {
	case noRows(err):
		// Every affected service is UI-owned: the delete may proceed.
	case err != nil:
		return plan, fmt.Errorf("store: check service ownership: %w", err)
	default:
		refusal.Service.Orphaned = orphAt != nil
		plan.refusal = refusal
		return plan, nil
	}

	plan.decls = make([]retiredDeclaration, 0, len(plan.serviceIDs))
	for _, serviceID := range plan.serviceIDs {
		monitors, sli, policies, revision, err := currentDeclarationTx(ctx, tx, serviceID)
		if err != nil {
			return plan, err
		}
		d := retiredDeclaration{without(monitors, monitorID), without(sli, monitorID), policies, revision}
		plan.decls = append(plan.decls, d)
		plan.remaining = append(plan.remaining, d.monitors...)
		plan.remaining = append(plan.remaining, d.sli...)
	}
	plan.remaining = dedupeIDs(plan.remaining)
	return plan, nil
}

// retireMonitorFromServicesTx writes a SYSTEM definition revision for every service that
// declares the monitor, with that monitor removed from both lists.
//
// It is a revision rather than a quiet DELETE of the refs because the two lists are the
// declaration: a service whose SLI shrank has had the meaning of its availability changed,
// and that belongs on the record with an author, an effective boundary and an epoch — the
// same treatment a human making the same change would get. The author says `system:` so a
// reader can tell it was a consequence rather than an intent.
//
// plan is planMonitorRetirementTx's, read before the deletion's pass. Every remaining member of every
// affected service is already held FOR KEY SHARE by that pass, before the first service row is locked
// (iter-0220, as applyBundleServicesTx does): each putServiceDeclarationTx below takes its own service
// FOR UPDATE and only its own members, so the second service's members used to be asked for while the
// first service was held — and recording a result holds its monitor FOR UPDATE and then key-shares
// every service whose SLI governing the heartbeat's minute names it, which for a minute after an edit
// can be a revision that no longer names the monitor as current.
//
// actor is the principal deleting the monitor: each `service.member_retired` row names it (FR-026 §2),
// while the revision's own `created_by` keeps saying the system wrote it on the deletion's behalf.
func (s *Store) retireMonitorFromServicesTx(ctx context.Context, tx pgx.Tx, projectID, monitorID string, plan monitorRetirement, actor AuditActor) error {
	if plan.refusal != nil {
		return plan.refusal
	}
	for i, serviceID := range plan.serviceIDs {
		d := plan.decls[i]
		if _, _, err := s.putServiceDeclarationTx(ctx, tx, projectID, serviceID,
			d.monitors, d.sli, d.policies, d.revision,
			DeclarationOptions{CreatedBy: "system:monitor-deleted"}); err != nil {
			return err
		}
		if err := insertProjectAudit(ctx, tx, projectID, actor, "service.member_retired",
			fmt.Sprintf("service=%s monitor=%s", serviceID, monitorID)); err != nil {
			return err
		}
	}
	return nil
}

func without(ids []string, drop string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != drop {
			out = append(out, id)
		}
	}
	return out
}

// currentDeclarationTx reads the revision in force, so a system rewrite changes exactly one
// thing and carries everything else forward untouched.
func currentDeclarationTx(ctx context.Context, tx pgx.Tx, serviceID string) (
	monitors, sli []string, policies domain.ServicePolicies, revision int64, err error,
) {
	var revisionID string
	var policyJSON []byte
	err = tx.QueryRow(ctx,
		`SELECT id, revision, policies FROM service_definition_revisions
		  WHERE service_id = $1 AND state = 'effective'
		  ORDER BY effective_at DESC, revision DESC LIMIT 1`, serviceID).
		Scan(&revisionID, &revision, &policyJSON)
	if noRows(err) {
		return nil, nil, domain.ServicePolicies{}, 0, nil
	}
	if err != nil {
		return nil, nil, domain.ServicePolicies{}, 0, fmt.Errorf("store: read current declaration: %w", err)
	}
	if err := json.Unmarshal(policyJSON, &policies); err != nil {
		return nil, nil, domain.ServicePolicies{}, 0, fmt.Errorf("store: decode policies: %w", err)
	}
	monitors, sli, err = revisionMembers(ctx, tx, revisionID)
	return monitors, sli, policies, revision, err
}

func (s *Store) collectMonitors(rows pgx.Rows) ([]domain.Monitor, error) {
	defer rows.Close()
	var out []domain.Monitor
	for rows.Next() {
		m, err := s.scanMonitor(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan monitor: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate monitors: %w", err)
	}
	return out, nil
}

func (s *Store) collectMonitorsNoSecrets(rows pgx.Rows) ([]domain.Monitor, error) {
	defer rows.Close()
	var out []domain.Monitor
	for rows.Next() {
		m, err := s.scanMonitorNoSecrets(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan monitor: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate monitors: %w", err)
	}
	return out, nil
}

// ListRegions returns the distinct worker-pool regions in use across all monitors,
// always including the default (core), sorted. Powers the region picker in the UI.
func (s *Store) ListRegions(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT region FROM monitors WHERE region <> '' ORDER BY region`)
	if err != nil {
		return nil, fmt.Errorf("store: list regions: %w", err)
	}
	defer rows.Close()
	seen := map[string]bool{domain.DefaultRegion: true}
	out := []string{domain.DefaultRegion}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, fmt.Errorf("store: scan region: %w", err)
		}
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate regions: %w", err)
	}
	return out, nil
}
