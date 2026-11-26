-- FR-045 (func-outbox-per-target §4.1): one record per outbox event and text target that accepted it,
-- so a retried event is sent only to the targets that have not.
--
--   outbox_deliveries  (event, target kind, target key): a notification channel's id, a webhook's id,
--                      or the SHA-256 hex of a subscriber's address as the fan-out iterates it (D2)
--
-- No other index: every read and the cascade go through the primary key's first column. No tenant
-- column and no key to a channel, a webhook or a subscriber — a record outlives a deleted target
-- (D5, D6). The record's write takes outbox_events(id) FOR KEY SHARE through the foreign key and
-- nothing else. Nothing here touches `heartbeats`: an ordinary table in both storage modes.
--
-- The whole file runs in goose's transaction.

-- +goose Up
CREATE TABLE outbox_deliveries (
    outbox_event_id uuid        NOT NULL,
    target_kind     text        NOT NULL,
    target_key      text        NOT NULL,
    delivered_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (outbox_event_id, target_kind, target_key),
    CONSTRAINT outbox_deliveries_event_fkey FOREIGN KEY (outbox_event_id)
        REFERENCES outbox_events(id) ON DELETE CASCADE,
    CONSTRAINT outbox_deliveries_kind_check CHECK (target_kind IN ('channel','webhook','subscriber'))
);

-- +goose Down
-- Roll the outbox-delivering roles back FIRST (§4.6): a process of this release reading records from
-- a dropped table fails every text fan-out until its events die.
DROP TABLE IF EXISTS outbox_deliveries;
