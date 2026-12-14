# loe-schedule-go-api

A Telegram bot for Lvivoblenergo (LOE) hourly power outage schedules.
Subscribers follow every group or their own and get the schedule as an image
whenever it changes. The same data is available through an internal REST API.

## Run

Requires Go 1.27 and Docker.

```sh
docker compose up -d --wait        # PostgreSQL on 127.0.0.1:5433
cp .env.example .env               # set TELEGRAM_BOT_TOKEN and API_TOKEN
go build -o loe-schedule ./cmd/loe-schedule
./loe-schedule migrate             # create or update the tables
```

| Command | Purpose |
|---------|---------|
| `loe-schedule bot` | Answers `/start`, `/stop`, `/set <group>`, `/unset` |
| `loe-schedule notify` | Sends schedule changes; run every 10 minutes with `TZ=Europe/Kyiv` |
| `loe-schedule api` | Serves the REST API on `API_ADDR` |
| `loe-schedule outages` | Prints current emergency outages |
| `loe-schedule users` | Prints subscribers |
| `loe-schedule migrate` | Applies new database migrations |

Configuration is read from the environment and `.env`; see
[.env.example](.env.example).

## REST API

Listens on `127.0.0.1:8080` by default. `/subscriptions` requires
`Authorization: Bearer $API_TOKEN`. Errors are `{"error": "..."}`.

| Route | Response |
|-------|----------|
| `GET /schedule/{date}` | The day's schedule as JSON, with `ETag` |
| `GET /schedule/{date}/groups/{group}/image` | The group's PNG, with `ETag` |
| `POST /subscriptions` | 201, or 409 if already subscribed; takes `Idempotency-Key` |
| `GET /subscriptions/{chat_id}` | The subscription; `ETag` is its version |
| `PATCH /subscriptions/{chat_id}` | Changes the group; requires `If-Match` |
| `DELETE /subscriptions/{chat_id}` | 204, or 404 |
| `GET /outages` | Current outages from the provider |

## How it works

- State is in PostgreSQL: subscriptions, rendered images and a delivery queue.
- The schema comes from the SQL files in `internal/store/migrations/`.
  `loe-schedule migrate` applies the new ones in one transaction under an
  advisory lock and records them in `schema_migrations`; run it after each
  update. A database made before migrations is recognised as `0001`.
- Each notify pass saves the new schedule and its deliveries in one
  transaction; workers then send them with `FOR UPDATE SKIP LOCKED`,
  respecting Telegram rate limits and retrying failures.
- Images are rendered in memory, uploaded once and resent by `file_id`.
- Subscription changes use optimistic locking on a version column.
- With an `Idempotency-Key`, a retried `POST /subscriptions` gets the first
  answer again (`Idempotent-Replayed: true`); the same key with another body
  is 422, and 409 while the first request still runs. Keys last a day.

## Test

```sh
export TEST_DATABASE_URL='postgres://loe:loe@localhost:5433/loe_test?sslmode=disable'
go test -race ./...
```

Without `TEST_DATABASE_URL` the database tests are skipped. They also
check the migrations and, with `EXPLAIN`, that the queue and key cleanup
queries can use their indexes. The notifier's goroutine leak tests run in
`testing/synctest` bubbles on a fake clock.

## Profile

```sh
go test -bench . -benchmem -cpuprofile cpu.out ./internal/schedule
go tool pprof -http :0 cpu.out
```

With `PPROF_ADDR=127.0.0.1:6060`, `loe-schedule api` also serves runtime
profiles: `go tool pprof http://127.0.0.1:6060/debug/pprof/heap`.

Fonts: [Inter](https://rsms.me/inter/), SIL Open Font License.
