#!/usr/bin/env bash
# ==============================================================================
# GetTalk Security — Safe Database Migration & Seed Script
# Requires explicit TELEMETRY_DATABASE_URL pointing to the dedicated security DB.
# ==============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DB_DIR="$(cd "${SCRIPT_DIR}/../database" && pwd)"

if [[ -z "${TELEMETRY_DATABASE_URL:-}" ]]; then
    echo "ERROR: TELEMETRY_DATABASE_URL is not set." >&2
    echo "Never reuse the main GetTalk application DATABASE_URL." >&2
    exit 1
fi

ACTION="${1:-up}"

case "${ACTION}" in
    up)
        echo "[GetTalk Security] Applying migration 000001_init_telemetry_schema.up.sql..."
        psql "${TELEMETRY_DATABASE_URL}" -v ON_ERROR_STOP=1 -f "${DB_DIR}/migrations/000001_init_telemetry_schema.up.sql"
        echo "[GetTalk Security] Applying migration 000002_clear_contaminated_telemetry_events.up.sql..."
        psql "${TELEMETRY_DATABASE_URL}" -v ON_ERROR_STOP=1 -f "${DB_DIR}/migrations/000002_clear_contaminated_telemetry_events.up.sql"
        echo "[GetTalk Security] Seeding default IDS detection rules..."
        psql "${TELEMETRY_DATABASE_URL}" -v ON_ERROR_STOP=1 -f "${DB_DIR}/seeds/default_detection_rules.sql"
        echo "[GetTalk Security] Migration and seed completed successfully."
        ;;
    clear-events)
        echo "[GetTalk Security] Clearing all records from telemetry_events..."
        psql "${TELEMETRY_DATABASE_URL}" -v ON_ERROR_STOP=1 -c "DELETE FROM telemetry_events;"
        echo "[GetTalk Security] telemetry_events cleared successfully."
        ;;
    purge-misparsed)
        echo "[GetTalk Security] Purging misparsed nginx_error and future-shifted telemetry_events..."
        psql "${TELEMETRY_DATABASE_URL}" -v ON_ERROR_STOP=1 -c "DELETE FROM telemetry_events WHERE (source = 'nginx' AND event_type = 'nginx_error') OR occurred_at > NOW() + INTERVAL '1 minute';"
        echo "[GetTalk Security] Misparsed telemetry_events purged successfully."
        ;;
    down)
        echo "[GetTalk Security] Rolling back migration 000002_clear_contaminated_telemetry_events.down.sql..."
        psql "${TELEMETRY_DATABASE_URL}" -v ON_ERROR_STOP=1 -f "${DB_DIR}/migrations/000002_clear_contaminated_telemetry_events.down.sql"
        echo "[GetTalk Security] Rolling back migration 000001_init_telemetry_schema.down.sql..."
        psql "${TELEMETRY_DATABASE_URL}" -v ON_ERROR_STOP=1 -f "${DB_DIR}/migrations/000001_init_telemetry_schema.down.sql"
        echo "[GetTalk Security] Rollback completed."
        ;;
    *)
        echo "Usage: $0 [up|down|clear-events|purge-misparsed]" >&2
        exit 1
        ;;
esac

