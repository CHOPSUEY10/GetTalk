-- =============================================================================
-- GetTalk Security — Telemetry & Intrusion Detection System (IDS)
-- Migration: 000002_clear_contaminated_telemetry_events.down.sql
-- Removes the one-time cleanup checkpoint marker (purged rows are not restorable)
-- =============================================================================

BEGIN;

DELETE FROM ingestion_checkpoints
WHERE source_key = 'migration:000002_clear_contaminated_telemetry_events';

COMMIT;
