#!/usr/bin/env bash
# Deploys a commit of this repo on the VPS, with health check and automatic rollback.
#
# Usage: deploy.sh [commit-sha]     (default: origin/main)
# GitHub Actions calls it over SSH; the deploy key is restricted in
# ~/.ssh/authorized_keys to run only this script, and the requested SHA
# arrives in SSH_ORIGINAL_COMMAND.
#
# The bot has no HTTP port, so "healthy" means: the new container is running,
# has not restarted, and logged "started" (which it does only after getMe
# succeeded, i.e. the token works and api.telegram.org is reachable).
#
# Everything is inside main() so bash has parsed the whole script before
# `git reset` rewrites this file on disk.

set -euo pipefail

REPO_DIR="$HOME/satya-bot"
HEALTH_TRIES=15   # x 2s = 30s
SETTLE_S=5        # stay up this long after "started" to catch a crash loop

log() { echo "[deploy] $*"; }

healthy() {
  local since="$1" i cid state
  for ((i = 1; i <= HEALTH_TRIES; i++)); do
    sleep 2
    cid="$(docker compose ps -q bot)"
    [[ -n "$cid" ]] || continue
    if docker logs --since "$since" "$cid" 2>&1 | grep -q ' INFO started '; then
      sleep "$SETTLE_S"
      state="$(docker inspect -f '{{.State.Running}} {{.RestartCount}}' "$cid")"
      if [[ "$state" == "true 0" ]]; then
        log "health check passed (attempt $i)"
        return 0
      fi
      log "container not stable after start: running/restarts = $state"
      break
    fi
  done
  log "health check FAILED; last log lines:"
  [[ -n "${cid:-}" ]] && docker logs --tail 10 "$cid" 2>&1 | sed 's/^/[bot] /'
  return 1
}

# --force-recreate: a docs-only commit can yield the same image, and without a
# fresh container there is no new "started" line for healthy() to find.
start() {
  mkdir -p data   # bind mount source for the SQLite chat history
  IMAGE_TAG="$(git rev-parse HEAD)"
  BOT_USER="$(id -u):$(id -g)"   # container writes ./data as this user
  export IMAGE_TAG BOT_USER
  docker compose config -q &&
  docker compose pull -q &&
  docker compose up -d --remove-orphans --no-build --force-recreate
}

main() {
  local target="${1:-${SSH_ORIGINAL_COMMAND:-}}"
  cd "$REPO_DIR"

  git fetch -q origin
  if [[ -z "$target" ]]; then
    target="$(git rev-parse origin/main)"
  elif [[ ! "$target" =~ ^[0-9a-f]{7,40}$ ]]; then
    log "refusing: '$target' is not a commit SHA"
    exit 2
  fi

  local previous since
  previous="$(git rev-parse HEAD)"
  target="$(git rev-parse "$target^{commit}")"
  log "current: $previous"
  log "target:  $target"

  if [[ "$previous" == "$target" ]]; then
    log "already at target, nothing to do"
    exit 0
  fi

  git reset -q --hard "$target"

  since="$(date +%s)"
  if start && healthy "$since"; then
    log "deployed $target"
    docker image prune -f >/dev/null
    exit 0
  fi

  log "ROLLING BACK to $previous"
  git reset -q --hard "$previous"
  since="$(date +%s)"
  if start && healthy "$since"; then
    log "rollback succeeded; $target was NOT deployed"
  else
    log "ROLLBACK ALSO FAILED; manual action needed"
  fi
  exit 1
}

main "$@"
