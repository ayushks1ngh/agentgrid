#!/usr/bin/env bash
# A logical backup of the production database (ADR-100), taken from this machine:
#   pg_dump (custom format) → AES-256 with a key kept in credentials/ → credentials/backups/,
#   then, when BACKUP_BUCKET is set, a copy in S3 (see backup_bucket in deploy/aws/terraform).
#
#   deploy/aws/backup.sh                  back up the database in credentials/prod.env
#   BACKUP_DATABASE_URL=… deploy/aws/backup.sh   back up another one (a drill source, a Neon branch)
#   BACKUP_KEEP=30 deploy/aws/backup.sh   keep the 30 newest local copies (default 14)
#   PG_DNS=1.1.1.1                        look names up there, when this machine's own DNS fails
#   PG_NETWORK=name                       run pg_dump on that Docker network (a local source)
#
# Neon also keeps point-in-time history; this is the copy that does not depend on Neon. The
# key is made on the first run as credentials/backup.key: keep a second copy of it somewhere
# else, or the backups cannot be read. Restore with deploy/aws/restore-drill.sh.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
cd "$ROOT"
PG_IMAGE=${PG_IMAGE:-postgres:17-alpine} # pg_dump must be at least the server's version
KEEP=${BACKUP_KEEP:-14}
KEY=${BACKUP_KEY_FILE:-credentials/backup.key}
DIR=${BACKUP_DIR:-credentials/backups}

# The URL is read with grep, never by sourcing the file: an unquoted & in it would run a job.
URL=${BACKUP_DATABASE_URL:-$(grep -h '^DATABASE_URL=' credentials/prod.env 2>/dev/null | tail -1 | cut -d= -f2- || true)}
[ -n "$URL" ] || { echo "backup: no DATABASE_URL in credentials/prod.env (or set BACKUP_DATABASE_URL)" >&2; exit 1; }

URL=${URL/-pooler./.} # Neon's pooler is not meant for pg_dump; the direct address is the same name without it

mkdir -p "$DIR" && chmod 700 "$DIR"
if [ ! -s "$KEY" ]; then
  umask 077
  openssl rand -base64 48 > "$KEY"
  echo "backup: made a new key at $KEY; keep a second copy somewhere safe, or the backups cannot be read" >&2
fi

STAMP=$(date -u +%Y%m%dT%H%M%SZ)
OUT="$DIR/agentgrid-$STAMP.dump.enc"
TMP="$OUT.part"
trap 'rm -f "$TMP"' EXIT

echo "backing up to $OUT ..."
start=$(date +%s)
# The URL goes in as an environment variable, so it never shows in the process list.
docker run --rm ${PG_DNS:+--dns "$PG_DNS"} ${PG_NETWORK:+--network "$PG_NETWORK"} -e PGURL="$URL" "$PG_IMAGE" sh -c 'exec pg_dump --format=custom --compress=6 --no-owner --no-privileges "$PGURL"' \
  | openssl enc -aes-256-cbc -pbkdf2 -iter 200000 -salt -pass "file:$KEY" > "$TMP"
[ -s "$TMP" ] || { echo "backup: pg_dump wrote nothing" >&2; exit 1; }
mv "$TMP" "$OUT"
chmod 600 "$OUT"
sha256sum "$OUT" | sed "s#  $DIR/#  #" > "$OUT.sha256"
echo "backed up $(du -h "$OUT" | cut -f1) in $(( $(date +%s) - start ))s"

if [ -n "${BACKUP_BUCKET:-}" ]; then
  export PATH=$HOME/.local/bin:$PATH
  aws s3 cp --only-show-errors "$OUT" "s3://$BACKUP_BUCKET/db/$(basename "$OUT")"
  aws s3 cp --only-show-errors "$OUT.sha256" "s3://$BACKUP_BUCKET/db/$(basename "$OUT").sha256"
  echo "copied to s3://$BACKUP_BUCKET/db/"
fi

# Keep the newest $KEEP local copies.
ls -1t "$DIR"/agentgrid-*.dump.enc 2>/dev/null | tail -n +"$((KEEP + 1))" | while read -r old; do rm -f "$old" "$old.sha256"; done
