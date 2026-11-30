#!/usr/bin/env bash
# Nightly backup of the chat history database (data/bot.db).
#
# Uses SQLite's online backup API (Python's sqlite3 on the host), so the copy
# is consistent while the bot keeps writing, WAL included. .env is not backed
# up: it holds only tokens that can be re-issued (Telegram, OpenCode).
#
# Restore:
#   cd ~/satya-bot && docker compose stop bot
#   gunzip -c ~/backups/satya-bot/bot-<timestamp>.db.gz > data/bot.db
#   rm -f data/bot.db-wal data/bot.db-shm && docker compose start bot

set -euo pipefail

REPO_DIR="$HOME/satya-bot"
BACKUP_DIR="${BACKUP_DIR:-$HOME/backups/satya-bot}"
KEEP_DAYS="${KEEP_DAYS:-14}"

umask 077
mkdir -p "$BACKUP_DIR"
cd "$REPO_DIR"

if [[ ! -f data/bot.db ]]; then
  echo "backup: data/bot.db does not exist yet, nothing to do"
  exit 0
fi

ts="$(date -u +%Y%m%dT%H%M%SZ)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

python3 -I - data/bot.db "$work/bot.db" <<'PY'
import sqlite3, sys
src = sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True)
dst = sqlite3.connect(sys.argv[2])
src.backup(dst)
ok = dst.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
dst.close(); src.close()
sys.exit(0 if ok else 1)
PY

out="$BACKUP_DIR/bot-$ts.db.gz"
gzip -c "$work/bot.db" > "$out.part"
mv "$out.part" "$out"
find "$BACKUP_DIR" -name 'bot-*.db.gz' -mtime +"$KEEP_DAYS" -delete
echo "backup: $out ($(du -h "$out" | cut -f1))"
