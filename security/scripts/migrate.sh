#!/usr/bin/env bash
# ==============================================================================
# GetTalk Security — Safe Database Migration & Seed Script
# Resolves TELEMETRY_DATABASE_URL from environment or /etc/gettalk-security/api.env
# (verifying/enrolling secadmin into the gettalk-sec-api group when applicable).
# ==============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DB_DIR="$(cd "${SCRIPT_DIR}/../database" && pwd)"
API_ENV_FILE="${TELEMETRY_API_ENV_FILE:-/etc/gettalk-security/api.env}"
API_SERVICE_GROUP="${TELEMETRY_API_GROUP:-gettalk-sec-api}"
SECADMIN_USER="${TELEMETRY_SECADMIN_USER:-secadmin}"

extract_telemetry_db_url_from_stream() {
    local raw_line
    raw_line="$(grep -E '^[[:space:]]*(export[[:space:]]+)?TELEMETRY_DATABASE_URL=' | tail -n 1 || true)"
    if [[ -z "${raw_line}" ]]; then
        return 0
    fi

    local val
    val="$(printf '%s' "${raw_line}" | sed -E 's/^[[:space:]]*(export[[:space:]]+)?TELEMETRY_DATABASE_URL=[[:space:]]*//')"
    val="${val%$'\r'}"

    if [[ "${val}" =~ ^\"(.*)\"$ ]]; then
        val="${BASH_REMATCH[1]}"
    elif [[ "${val}" =~ ^\'(.*)\'$ ]]; then
        val="${BASH_REMATCH[1]}"
    fi

    printf '%s' "${val}"
}

ensure_secadmin_group_and_load_env() {
    if [[ -n "${TELEMETRY_DATABASE_URL:-}" ]]; then
        return 0
    fi

    # 1. Verify whether secadmin belongs to gettalk-sec-api; enroll if missing
    if command -v getent >/dev/null 2>&1 \
        && getent group "${API_SERVICE_GROUP}" >/dev/null 2>&1 \
        && id "${SECADMIN_USER}" >/dev/null 2>&1; then
        if id -nG "${SECADMIN_USER}" | tr ' ' '\n' | grep -qx "${API_SERVICE_GROUP}"; then
            echo "[GetTalk Security] User '${SECADMIN_USER}' sudah termasuk dalam grup '${API_SERVICE_GROUP}'."
        else
            echo "[GetTalk Security] User '${SECADMIN_USER}' belum termasuk dalam grup '${API_SERVICE_GROUP}'. Menambahkan ke grup..."
            sudo usermod -aG "${API_SERVICE_GROUP}" "${SECADMIN_USER}"
            echo "[GetTalk Security] User '${SECADMIN_USER}' berhasil dimasukkan ke grup '${API_SERVICE_GROUP}'."
        fi
    fi

    # 2. Read TELEMETRY_DATABASE_URL directly if api.env is already readable
    if [[ -r "${API_ENV_FILE}" ]]; then
        TELEMETRY_DATABASE_URL="$(extract_telemetry_db_url_from_stream < "${API_ENV_FILE}")"
        if [[ -n "${TELEMETRY_DATABASE_URL}" ]]; then
            export TELEMETRY_DATABASE_URL
            echo "[GetTalk Security] Loaded TELEMETRY_DATABASE_URL from ${API_ENV_FILE}."
        fi
        return 0
    fi

    # 3. Fallback when /etc/gettalk-security exists on host but current session
    #    has not refreshed group membership yet or api.env still has mode 600
    local api_env_dir
    api_env_dir="$(dirname "${API_ENV_FILE}")"
    if [[ -e "${API_ENV_FILE}" || -d "${api_env_dir}" ]] && command -v sudo >/dev/null 2>&1; then
        if sudo test -f "${API_ENV_FILE}" 2>/dev/null; then
            if command -v getent >/dev/null 2>&1 && getent group "${API_SERVICE_GROUP}" >/dev/null 2>&1; then
                sudo chgrp "${API_SERVICE_GROUP}" "${api_env_dir}" "${API_ENV_FILE}"
                sudo chmod 750 "${api_env_dir}"
                sudo chmod 640 "${API_ENV_FILE}"
            fi
            TELEMETRY_DATABASE_URL="$(sudo cat "${API_ENV_FILE}" | extract_telemetry_db_url_from_stream)"
            if [[ -n "${TELEMETRY_DATABASE_URL}" ]]; then
                export TELEMETRY_DATABASE_URL
                echo "[GetTalk Security] Loaded TELEMETRY_DATABASE_URL from ${API_ENV_FILE}."
            fi
        fi
    fi
}

ensure_secadmin_group_and_load_env

if [[ -z "${TELEMETRY_DATABASE_URL:-}" ]]; then
    echo "ERROR: TELEMETRY_DATABASE_URL is not set (and could not be loaded from ${API_ENV_FILE})." >&2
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

