package store

import (
	"crypto/rand"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
)

func TestSecretsEncryptedAtRest(t *testing.T) {
	st, ctx := outboxTestStore(t)
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.New(key)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st.WithCipher(cipher)

	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Webhook signing secret: plaintext to callers, ciphertext in the column.
	wh, err := st.CreateWebhook(ctx, domain.Webhook{OrgID: org.ID, URL: "https://hook.example", Secret: "topsecret", Enabled: true}, fixtureActor)
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	if wh.Secret != "topsecret" {
		t.Fatalf("create returned secret %q, want plaintext", wh.Secret)
	}
	var rawSecret string
	if err := st.pool.QueryRow(ctx, `SELECT secret FROM webhooks WHERE id = $1`, wh.ID).Scan(&rawSecret); err != nil {
		t.Fatalf("read raw secret: %v", err)
	}
	if rawSecret == "topsecret" || !strings.HasPrefix(rawSecret, "enc:v1:") {
		t.Fatalf("webhook secret not encrypted at rest: %q", rawSecret)
	}
	if got, err := st.GetWebhook(ctx, wh.ID); err != nil {
		t.Fatalf("GetWebhook: %v", err)
	} else if got.Secret != "topsecret" {
		t.Fatalf("GetWebhook secret = %q, want decrypted plaintext", got.Secret)
	}

	// Notification-channel credentials: encrypted per value.
	ch, err := st.CreateNotificationChannel(ctx, domain.NotificationChannel{
		ProjectID: proj.ID, Type: domain.ChannelTelegram, Name: "tg", Enabled: true,
		Config: map[string]string{"bot_token": "SECRETTOKEN", "chat_id": "42"},
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if ch.Config["bot_token"] != "SECRETTOKEN" {
		t.Fatalf("create returned bot_token %q, want plaintext", ch.Config["bot_token"])
	}
	var rawCfg string
	if err := st.pool.QueryRow(ctx, `SELECT config::text FROM notification_channels WHERE id = $1`, ch.ID).Scan(&rawCfg); err != nil {
		t.Fatalf("read raw config: %v", err)
	}
	if strings.Contains(rawCfg, "SECRETTOKEN") || !strings.Contains(rawCfg, "enc:v1:") {
		t.Fatalf("channel config not encrypted at rest: %q", rawCfg)
	}
	if got, err := st.GetNotificationChannel(ctx, ch.ID); err != nil {
		t.Fatalf("GetNotificationChannel: %v", err)
	} else if got.Config["bot_token"] != "SECRETTOKEN" {
		t.Fatalf("GetNotificationChannel bot_token = %q, want decrypted", got.Config["bot_token"])
	}

	// A legacy plaintext row (written before encryption was enabled) still reads.
	var legacyID string
	if err := st.pool.QueryRow(ctx,
		`INSERT INTO webhooks (org_id, url, secret, enabled) VALUES ($1, 'https://legacy', 'plainlegacy', true) RETURNING id`,
		org.ID).Scan(&legacyID); err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	if got, err := st.GetWebhook(ctx, legacyID); err != nil {
		t.Fatalf("GetWebhook: %v", err)
	} else if got.Secret != "plainlegacy" {
		t.Fatalf("legacy plaintext secret = %q, want passthrough", got.Secret)
	}
}

func TestMonitorConfigPasswordEncrypted(t *testing.T) {
	st, ctx := outboxTestStore(t)
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	cipher, _ := secret.New(key)
	st.WithCipher(cipher)

	org, err := st.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	proj, err := st.CreateProject(ctx, org.ID, "api", "API")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	m, err := st.CreateMonitor(ctx, domain.Monitor{
		RecoveryThreshold: 1,
		ProjectID:         proj.ID, Name: "db", Type: domain.MonitorPostgres, Target: "db:5432", IntervalSeconds: 60, TimeoutSeconds: 5,
		Config: map[string]string{"username": "cerbix", "password": "topsecret", "database": "app"},
	})
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	// Store responses are decrypt-free by construction: even the create RETURNING path
	// omits the write-only credential. The prober receives it only via the materializer.
	if _, ok := m.Config["password"]; ok {
		t.Fatalf("create returned write-only password: %#v", m.Config)
	}
	// Encrypted in the column; username stays plaintext (not a secret key).
	var raw string
	if err := st.pool.QueryRow(ctx, `SELECT config->>'password' FROM monitors WHERE id = $1`, m.ID).Scan(&raw); err != nil {
		t.Fatalf("read raw config: %v", err)
	}
	if raw == "topsecret" || !strings.HasPrefix(raw, "enc:v1:") {
		t.Fatalf("password not encrypted at rest: %q", raw)
	}
	var user string
	_ = st.pool.QueryRow(ctx, `SELECT config->>'username' FROM monitors WHERE id = $1`, m.ID).Scan(&user)
	if user != "cerbix" {
		t.Fatalf("username should be plaintext, got %q", user)
	}
	// Display/detail reads never decrypt and omit the key entirely (not blank redaction).
	got, err := st.GetMonitor(ctx, m.ID)
	if err != nil {
		t.Fatalf("GetMonitor: %v", err)
	}
	if _, ok := got.Config["password"]; ok {
		t.Fatalf("get returned write-only password: %#v", got.Config)
	}
	// An unrelated safe-read update preserves the exact ciphertext without decrypting or
	// re-encrypting it.
	got.Name = "db-renamed"
	if _, err := st.UpdateMonitor(ctx, got); err != nil {
		t.Fatalf("safe update preserving password: %v", err)
	}
	var after string
	if err := st.pool.QueryRow(ctx, `SELECT config->>'password' FROM monitors WHERE id=$1`, m.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != raw {
		t.Fatalf("write-only password ciphertext changed on unrelated update")
	}
}
