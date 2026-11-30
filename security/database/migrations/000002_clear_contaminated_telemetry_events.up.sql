-- =============================================================================
-- GetTalk Security — Telemetry & Intrusion Detection System (IDS)
-- Migration: 000002_clear_contaminated_telemetry_events.up.sql
-- Purges contaminated telemetry_events once (idempotent via ingestion_checkpoints)
-- =============================================================================

BEGIN;

WITH marker AS (
    INSERT INTO ingestion_checkpoints (source_key, inode, byte_offset, last_timestamp, metadata, updated_at)
    VALUES (
        'migration:000002_clear_contaminated_telemetry_events',
        0,
        0,
        NOW(),
        '{"reason": "purge_contaminated_siem_nginx_telemetry"}'::jsonb,
        NOW()
    )
    ON CONFLICT (source_key) DO NOTHING
    RETURNING source_key
)
DELETE FROM telemetry_events
WHERE EXISTS (SELECT 1 FROM marker);

COMMIT;
