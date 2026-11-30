# satya-bot

Personal Telegram bot for one chat. It reads `status.json` (written every
minute by `trisatya.dev/scripts/status.sh`) and sends:

- `DOWN <service>` / `UP <service> (pulih)` when a service changes state
- `WARN ...` when status.json is missing or older than `STALE_AFTER`
- a summary on `/status`

`/ask <question>` goes to Claude (`/riset <topic>` runs a slower research mode:
effort high, up to 20 tool rounds, cross-checked sources and a confidence level) (`claude-haiku-5-5` through OpenCode Go's
Anthropic Messages endpoint) with tools: `calculate` (exact arithmetic),
`forecast` (linear trend, CAGR, ~80% prediction range), `get_vps_status`,
`get_exchange_rate` (ECB daily reference rates via api.frankfurter.dev), 
`wikipedia_search` / `wikipedia_article` (id or en Wikipedia, plain text), and
`web_search` + `web_fetch` (Tavily search and extract) when `TAVILY_API_KEY` is
set. Claude's own server-side web search is not used: OpenCode Go accepts the
tool but does not run it. History is kept
per chat in SQLite (`data/bot.db`); `/reset` starts a new conversation and
only the current one is sent to the model; after `CONVERSATION_IDLE` (3h)
without a question a new one starts on its own. Photos, images and PDFs (up to
5 MB) go to Claude with the caption as the question. `/usage` shows token use
per day and month (recorded per request in SQLite) and the OpenCode Go
allowance meters. Without `OPENCODE_API_KEY` chat is off and the rest still
works.

With `WORKBENCH_API_KEY` the bot is an MCP client of workbench
(`WORKBENCH_URL`, default https://mcp.trisatya.dev/mcp): `search_tools`,
`get_tool_schema`, `execute_tools` and `list_integrations` are offered to the
model as `wb_*`. Before `execute_tools` runs, each plugin tool's effect label is
looked up; only `read` tools plus `browser_start`, `browser_navigate` and
`browser_close` are allowed, because the model reads untrusted pages and
workbench holds the owner's logged-in browser and OAuth tokens. `connect`,
`get_auth_url` and `curl_session` are not offered. Web search through the
workbench browser uses Bing; Google, DuckDuckGo and Mojeek answer the VPS with
a captcha.

Messages from any other chat are ignored and logged with their chat id.

## Run locally

    cp .env.example .env   # fill TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID
    docker compose up --build

With `STATUS_DIR=./testdata` the sample file is older than 3 minutes, so the
bot reports a `WARN` right after it starts. That is expected.

## Test

    go test ./...
    # one real request against OpenCode Go (costs a few hundred tokens)
    LIVE_OPENCODE_API_KEY=... go test -run TestLiveOpenCode -v ./...

## Backup

`scripts/backup.sh` copies `data/bot.db` with SQLite's online backup API to
`~/backups/satya-bot/bot-<timestamp>.db.gz` (14 days), from the trisatya
crontab at 03:30. Restore steps are in the script header.

## Deploy

Push to `main` runs `.github/workflows/deploy.yml`: gofmt, vet, test,
shellcheck, build and push `ghcr.io/trisatyaelisa-dev/satya-bot:<sha>`, then
SSH to the VPS with a deploy key that may only run `scripts/deploy.sh`. That
script checks out the SHA, pulls the image, recreates the container, waits for
the `started` log line, and rolls back to the previous commit if it does not
appear. Each deploy makes the bot send "satya-bot aktif".

Repo secrets: `VPS_SSH_KEY`, `VPS_KNOWN_HOSTS`, `VPS_HOST`, `VPS_USER`.
`.env` on the VPS (`~/satya-bot/.env`) is not managed by the pipeline.
