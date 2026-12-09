# LOE schedule

Telegram bot and [HTTP API](API.md) for Lvivoblenergo outage schedules.
Follow one group or get updates for all groups.

## Quick start

With Go 1.27.5 or later and Docker Compose, build the app and initialize PostgreSQL.

```sh
docker compose up -d --wait
export DATABASE_URL='postgres://loe:loe@localhost:5433/loe?sslmode=disable'
export TZ=Europe/Kyiv
go build -o loe-schedule ./cmd/loe-schedule
./loe-schedule migrate
```

## Commands

Run `./loe-schedule <command>`. Export the settings below using
[.env.example](.env.example) as a guide. Only `outages` can run without `DATABASE_URL`.

| Command | Purpose | Extra settings |
| --- | --- | --- |
| `migrate` | Apply pending migrations | — |
| `bot` | Handle `/start`, `/stop`, `/set` and `/unset` | `TELEGRAM_BOT_TOKEN` |
| `notify` | Save schedules and send changes once | `TELEGRAM_BOT_TOKEN`, `SCHEDULE_API_URL` |
| `api` | Serve the [API](API.md) at `127.0.0.1:8080` | `API_TOKEN`, `OUTAGE_API_URL` |
| `users` | List subscribers and Telegram profiles | `TELEGRAM_BOT_TOKEN` |
| `outages` | Print current outages | `OUTAGE_API_URL` |

## Stack

`net/http` handles routing and `slog` records requests. `pgx/v5` and `pgxpool` share
connections across workers, and handwritten [SQL](internal/store/queue.go)
makes row locks explicit. Goose tracks [migrations](internal/store/migrations).

`errgroup` stops workers together on queue errors. `x/image` renders PNGs
in memory using [Inter](resources/fonts/OFL.txt).

## Tests

Run `go test -race ./...`. To include PostgreSQL tests, first export
`TEST_DATABASE_URL` from [.env.example](.env.example). Use a disposable
database ending in `_test` because tests recreate schemas.
