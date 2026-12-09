# HTTP API

The [API server](README.md#commands) listens on `http://127.0.0.1:8080`
by default. Run `notify` to populate the schedule.

## Public routes

| Request | Response |
| --- | --- |
| `GET /schedule/{date}` | Saved schedule as JSON for `YYYY-MM-DD` |
| `GET /schedule/{date}/groups/{group}/image` | Group schedule as PNG, for example `/schedule/2026-02-13/groups/2.1/image` |
| `GET /outages` | Current outages from the provider, or 502 if the request fails |

Invalid dates or group names return 400. Missing schedules and groups return 404.

## Subscriptions

Use `/subscriptions/{chat_id}` with `Authorization: Bearer $API_TOKEN`.
A chat ID is a nonzero integer and may be negative. Missing or invalid
credentials return 401.

| Method | Result |
| --- | --- |
| PUT | 201 with `Location` on creation. The same group returns 200 with the current version. Another group returns 409 |
| GET | 200 with the subscription and its version in `ETag` |
| PATCH | 200 with the updated subscription and a new `ETag` |
| DELETE | 204 with no body |

GET, PATCH and DELETE return 404 for an unknown chat.

Send `{"group":"2.1"}` for one group or `{"group":null}` for all groups.
PUT also accepts `{}` for all groups. A retry preserves the current selection.

To change groups, GET the subscription and pass its quoted ETag in
`If-Match` on PATCH. A missing version or `*` returns 428. A stale version
returns 412. Read the current subscription before retrying.

## Caching and errors

Schedule, image and subscription reads accept `If-None-Match`. A matching
ETag returns 304 with no body.

Handlers return JSON errors such as `{"error":"subscription changed"}`.
Unknown routes and unsupported methods use plain-text 404 and 405 responses.

PUT and PATCH accept a single JSON object up to 4 KiB. Malformed bodies,
unknown fields and wrong types return 400. Oversized bodies return 413
and unsupported media types return 415. An invalid group or a missing
group on PATCH returns 422.
