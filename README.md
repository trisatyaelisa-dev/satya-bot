# satya-bot

Telegram bot that reports VPS status to one chat. It reads `status.json`
(written every minute by `trisatya.dev/scripts/status.sh`) and sends:

- `DOWN <service>` / `UP <service> (pulih)` when a service changes state
- `WARN ...` when status.json is missing or older than `STALE_AFTER`
- a summary on `/status`

Messages from any other chat are ignored and logged with their chat id.

## Run locally

    cp .env.example .env   # fill TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID
    docker compose up --build

With `STATUS_DIR=./testdata` the sample file is older than 3 minutes, so the
bot reports a `WARN` right after it starts. That is expected.

## Test

    go test ./...

## Deploy

Push to `main` runs `.github/workflows/deploy.yml`: gofmt, vet, test,
shellcheck, build and push `ghcr.io/trisatyaelisa-dev/satya-bot:<sha>`, then
SSH to the VPS with a deploy key that may only run `scripts/deploy.sh`. That
script checks out the SHA, pulls the image, recreates the container, waits for
the `started` log line, and rolls back to the previous commit if it does not
appear. Each deploy makes the bot send "satya-bot aktif".

Repo secrets: `VPS_SSH_KEY`, `VPS_KNOWN_HOSTS`, `VPS_HOST`, `VPS_USER`.
`.env` on the VPS (`~/satya-bot/.env`) is not managed by the pipeline.
