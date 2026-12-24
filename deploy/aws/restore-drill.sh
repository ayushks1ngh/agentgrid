#!/usr/bin/env bash
# A restore drill (ADR-100): prove a backup can be read and restored, without touching production.
# Decrypts a backup from deploy/aws/backup.sh, restores it into a throwaway Postgres container,
# checks what came back, prints a report, and removes the container.
#
#   deploy/aws/restore-drill.sh                 the newest backup in credentials/backups/
#   deploy/aws/restore-drill.sh FILE.dump.enc   that one
#
# To restore for real into a new database, run the same pg_restore against its URL; see
# docs/RUNBOOK_DR.md. This script never connects to anything but its own container.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
cd "$ROOT"
PG_IMAGE=${PG_IMAGE:-postgres:17-alpine}
KEY=${BACKUP_KEY_FILE:-credentials/backup.key}
FILE=${1:-$(ls -1t ${BACKUP_DIR:-credentials/backups}/agentgrid-*.dump.enc 2>/dev/null | head -1 || true)}
[ -n "$FILE" ] && [ -s "$FILE" ] || { echo "drill: no backup found (run deploy/aws/backup.sh first)" >&2; exit 1; }
[ -s "$KEY" ] || { echo "drill: no key at $KEY" >&2; exit 1; }

if [ -s "$FILE.sha256" ]; then
  (cd "$(dirname "$FILE")" && sha256sum --quiet -c "$(basename "$FILE").sha256") || { echo "drill: $FILE does not match its checksum" >&2; exit 1; }
fi

NAME=agentgrid-drill-$$
WORK=$(mktemp -d)
trap 'docker rm -f "$NAME" >/dev/null 2>&1 || true; rm -rf "$WORK"' EXIT
start=$(date +%s)

openssl enc -d -aes-256-cbc -pbkdf2 -iter 200000 -pass "file:$KEY" -in "$FILE" -out "$WORK/db.dump"
docker run -d --name "$NAME" -e POSTGRES_PASSWORD=drill -e POSTGRES_DB=drill "$PG_IMAGE" >/dev/null
for _ in $(seq 1 60); do docker exec "$NAME" pg_isready -U postgres -d drill >/dev/null 2>&1 && break; sleep 1; done
docker cp "$WORK/db.dump" "$NAME:/tmp/db.dump" >/dev/null
docker exec "$NAME" pg_restore --no-owner --no-privileges --exit-on-error -U postgres -d drill /tmp/db.dump
restored=$(( $(date +%s) - start ))

q() { docker exec "$NAME" psql -U postgres -d drill -At -c "$1"; }
tables=$(q "SELECT count(*) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema')")
echo "restore drill: $(basename "$FILE")"
echo "  restored in ${restored}s, $tables tables"
fail=0
# Each service's own tables, where that service keeps them in this database.
for t in schema_migrations txn outbox audit_record auth_account auth_session gw_order gw_doc backoffice_migrations settlement_cycle; do
  n=$(q "SELECT CASE WHEN to_regclass('public.$t') IS NULL THEN -1 ELSE (SELECT count(*) FROM public.$t) END" 2>/dev/null || echo -1)
  if [ "$n" = -1 ]; then printf '  %-24s absent\n' "$t"; else printf '  %-24s %s rows\n' "$t" "$n"; fi
done
[ "$tables" -gt 0 ] || { echo "  FAIL: nothing was restored"; fail=1; }
# The switch's audit chain must still link: each record names the hash of the one before it.
if [ "$(q "SELECT to_regclass('public.audit_record') IS NOT NULL")" = t ]; then
  broken=$(q "SELECT count(*) FROM audit_record a JOIN audit_record b ON b.seq = a.seq - 1 WHERE a.prev_hash <> b.hash" 2>/dev/null || echo "?")
  if [ "$broken" = 0 ]; then echo "  audit chain: links intact"; else echo "  FAIL: audit chain: $broken broken link(s)"; fail=1; fi
fi
[ "$fail" = 0 ] && echo "  PASS" || exit 1
