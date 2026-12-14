#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"
if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
 echo "Usage: bash scripts/restore.sh <backup-directory> [--yes]" >&2
 exit 2
fi
BACKUP_DIR="$1"
CONFIRM="${2:-}"
BACKUP_ENCRYPTION_PASSPHRASE="${BACKUP_ENCRYPTION_PASSPHRASE:-}"
if [ ! -d "$BACKUP_DIR" ] || [ ! -f "$BACKUP_DIR/SHA256SUMS" ]; then
 echo "Backup directory must contain SHA256SUMS" >&2
 exit 2
fi
BACKUP_DIR="$(cd "$BACKUP_DIR" && pwd)"
(cd "$BACKUP_DIR" && sha256sum -c SHA256SUMS)

tmp_dir="$(mktemp -d)"
cleanup(){ rm -rf "$tmp_dir"; }
trap cleanup EXIT
backup_crypt() {
  local action="$1" input="$2" output="$3"
  if [ -n "${BACKUP_CRYPT_BIN:-}" ]; then
    BACKUP_ENCRYPTION_PASSPHRASE="$BACKUP_ENCRYPTION_PASSPHRASE" "$BACKUP_CRYPT_BIN" "$action" "$input" "$output"
  else
    docker compose run --rm --no-deps -T -v "$tmp_dir:/backup" --entrypoint /app/backup-crypt app \
      "$action" "/backup/$(basename "$input")" "/backup/$(basename "$output")"
  fi
}

if [ -f "$BACKUP_DIR/postgres.dump.age" ] && [ -f "$BACKUP_DIR/tg_card_data.tar.gz.age" ]; then
  echo "Encrypted age backup detected; decrypting into a private temporary directory..."
  cp -- "$BACKUP_DIR/postgres.dump.age" "$tmp_dir/"
  cp -- "$BACKUP_DIR/tg_card_data.tar.gz.age" "$tmp_dir/"
  backup_crypt decrypt "$tmp_dir/postgres.dump.age" "$tmp_dir/postgres.dump"
  backup_crypt decrypt "$tmp_dir/tg_card_data.tar.gz.age" "$tmp_dir/tg_card_data.tar.gz"
  DB_ARCHIVE="$tmp_dir/postgres.dump"
  DATA_ARCHIVE="$tmp_dir/tg_card_data.tar.gz"
elif [ -f "$BACKUP_DIR/postgres.dump" ] && [ -f "$BACKUP_DIR/tg_card_data.tar.gz" ]; then
  echo "Legacy plaintext backup detected. It will be restored for backward compatibility."
  DB_ARCHIVE="$BACKUP_DIR/postgres.dump"
  DATA_ARCHIVE="$BACKUP_DIR/tg_card_data.tar.gz"
else
  echo "Backup directory must contain both encrypted (.age) or legacy plaintext archive files" >&2
  exit 2
fi

if [ "$CONFIRM" != "--yes" ]; then
 echo "WARNING: this will stop the application and OVERWRITE the current PostgreSQL database and /app/data volume."
 echo "Backup: $BACKUP_DIR"
 read -r -p "Type RESTORE to continue: " answer
 [ "$answer" = "RESTORE" ] || { echo "Restore cancelled."; exit 1; }
fi

# Validate both archives before stopping the application or modifying the database.
# Decryption and SHA-256 checks alone do not prove that the contained archives are
# structurally readable. A failed preflight must leave the live app untouched.
echo "[1/6] Ensuring PostgreSQL is online for non-destructive archive validation..."
docker compose up -d db
for attempt in $(seq 1 30); do
 if docker compose exec -T db pg_isready -U tgcard -d tgcard >/dev/null 2>&1; then break; fi
 sleep 2
done
docker compose exec -T db pg_isready -U tgcard -d tgcard >/dev/null

echo "[2/6] Validating PostgreSQL dump and application-data archive..."
if ! docker compose exec -T db pg_restore --list < "$DB_ARCHIVE" >/dev/null; then
 echo "PostgreSQL backup archive is invalid; application and database were not modified." >&2
 exit 1
fi
if ! tar -tzf "$DATA_ARCHIVE" >/dev/null; then
 echo "Application-data backup archive is invalid; application and database were not modified." >&2
 exit 1
fi

echo "[3/6] Stopping the application..."
docker compose stop app

echo "[4/6] Restoring PostgreSQL database..."
docker compose exec -T db pg_restore -U tgcard -d tgcard --clean --if-exists --no-owner < "$DB_ARCHIVE"

echo "[5/6] Replacing /app/data volume contents..."
docker compose run --rm --no-deps -T --name "tg-card-restore-$(date -u +%Y%m%dT%H%M%SZ)" --entrypoint sh app -c 'for item in /app/data/* /app/data/.[!.]* /app/data/..?*; do [ -e "$item" ] || continue; rm -rf "$item"; done; tar -xzf - -C /app/data' < "$DATA_ARCHIVE"

echo "[6/6] Starting the application..."
docker compose up -d app
echo "Restore complete. Verify application health and recent orders before resuming operations."
