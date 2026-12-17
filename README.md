> 이 애플리케이션 레포지토리는 AI 코드 에이전트가 구현했습니다.

# svc-core

Go 1.25 / chi — schedule domain API + AI (Gemini) text extraction.

Full cross-service E2E scenario (paste text → extract → confirm → event → batch reminder sent/skipped) is a
manual runbook, not an automated test — see [`E2E.md`](./E2E.md).

(Toolchain bumped from 1.23 to 1.25: the testcontainers-go integration-test
dependency's own go.mod requires it. Application code has no 1.24+/1.25+
language-feature dependency — the bump only affects the build image.)

## Planned 2026.12.18.2

To reschedule an existing all-day event, send both dates and its timezone. A time-only edit that keeps the event all-day now returns 400 without changing its revision. ICS export preserves positive sub-second durations as at least one second.

## Planned 2026.12.18.1

- Find free time across seven local dates with weekday and buffer filters. All-day creates and edits reject local clock fields that would otherwise be discarded.
- Calendar import confirmation and idempotent replay return the same `Schedule` fields as list and detail, including `id`, `start_date` and `all_day`.
- MySQL sessions use UTC. The outbox sets `available_at` explicitly in UTC so a server using a positive time offset cannot delay a new event by that offset. Existing rows retain their original timestamps.

## Ports

| Port | Purpose |
|------|---------|
| `8080` | HTTP API + `/metrics` (single port) |

## Environment Variables

```bash
HTTP_PORT=8080       # listen port (default 8080)
DB_HOST=             # required
DB_PORT=3306         # default 3306
DB_USER=             # required
DB_PASSWORD=         # required, no default — never commit
DB_NAME=             # required
DB_TLS=true          # default true (HeatWave requires TLS); set false for local/testcontainers MySQL
JWKS_URL=http://auth.auth.svc.cluster.local:3000/.well-known/jwks.json  # default shown; in-cluster auth JWKS endpoint
AUTH_INTROSPECT_URL=http://auth.auth.svc.cluster.local:3000/introspect  # default shown; active-account check for every authenticated request
JWT_ISSUER=          # required, no default (environment-specific, e.g. auth.example.com)
JWT_AUDIENCE=core    # default core, matches the fixed contract value
NATS_URL=nats://nats.data.svc.cluster.local:4222  # default shown; in-cluster JetStream broker
OTEL_TRACES_EXPORTER=none  # default none if unset; set otlp once a collector exists

GEMINI_BASE_URL=https://generativelanguage.googleapis.com  # default shown
GEMINI_MODEL=gemini-3.5-flash-lite                          # default shown
GEMINI_API_KEY=      # optional — fallback used only when a request omits the X-Gemini-Key BYOK header; never commit
```

Auth: every `/schedules*` request requires `Authorization: Bearer <access-token>` — a JWT (ES256) issued by the auth
service, verified locally against its JWKS (in-memory cache, lazy refresh on an unknown `kid`). `iss` and `aud` are
checked against `JWT_ISSUER`/`JWT_AUDIENCE`. The authenticated user id always comes from the token's `sub` claim —
never from a request body or path parameter. Requests without a valid token get 401.

After local JWT verification, Core checks `AUTH_INTROSPECT_URL` with the same bearer token (2-second timeout). An inactive account gets 401; Auth failures return 503 before any schedule handler runs.

## Database

```bash
# sqlc 코드 생성 (db/queries → internal/repo)
sqlc generate
```

The server applies pending embedded SQL in `db/migrations/` using the existing
`schema_migrations` history before it listens. Migration locking prevents
concurrent startup from applying the same change twice. The configured DB user
must have the permissions required by the migrations. A failed or dirty migration
stops startup; it never runs `down` or forces migration history. `/readyz` also checks the database, `event_outbox`, and `schedule_create_requests`,
while `/healthz` remains process-only.

`db/migrate.go` and `db/migrations/*.sql` must remain in the Docker build
context for embedding. The unit suite checks that `.dockerignore` includes them.

## Schedule domain events (NATS JetStream)

On startup this service connects to `NATS_URL` and declares (create-or-update, idempotent — no human
action needed) a `APP_SCHEDULES` stream with exactly three subjects (never a wildcard, so it cannot
collide with the DLQ stream batch owns):

```
app.schedules.created.v1
app.schedules.updated.v1
app.schedules.deleted.v1
```

Every schedule mutation writes the matching serialized event to `event_outbox` in the same transaction
as its database write, using the database's own clock (`SELECT UTC_TIMESTAMP(3)`, not application time)
as `occurred_at`. A dispatcher publishes committed rows and retries failures, so a committed mutation
always has a durable event to deliver:

| action | subject |
|--------|---------|
| `POST /schedules` | `app.schedules.created.v1` |
| `PATCH /schedules/{id}` | `app.schedules.updated.v1` |
| `POST /schedules/{id}/reminders`, `DELETE /schedules/{id}/reminders/{reminderId}` | `app.schedules.updated.v1` (full reminders snapshot) |
| `DELETE /schedules/{id}` | `app.schedules.deleted.v1` |
| `POST /schedules/bulk-delete` | `app.schedules.deleted.v1` per id actually deleted |

Every publish carries `Content-Type: application/json`, a `Nats-Msg-Id: <subject>:<schedule_id>:<occurred_at>`
header so JetStream's server-side dedup window absorbs publish retries, and a W3C `traceparent` header
propagated from the request's trace context via the composite `TraceContext`+`Baggage` propagator.

Publishing is asynchronous and best-effort from the HTTP caller's perspective: if NATS is unreachable
(at startup or at publish time), the HTTP request still succeeds — the durable row is retried with
exponential backoff, and each failed attempt is logged and counted
(`domain_event_publish_failed_total{subject}`), never surfaced as a 5xx to the caller. See `internal/events` for the publisher/stream-declaration code and
`internal/events/*_integration_test.go` / `internal/api/events_integration_test.go` for testcontainers-go
coverage (dedup, header shape, reminders-snapshot semantics, per-id bulk-delete correctness).

## Metrics

`/metrics` (same port as the API, see above) exposes, alongside the Go/process default collectors:

| metric | type | labels | meaning |
|--------|------|--------|---------|
| `http_server_requests_total` | counter | `method`, `route`, `status` | RED — request rate / error rate |
| `http_server_request_duration_seconds` | histogram | `method`, `route`, `status` | RED — latency |
| `domain_event_published_total` | counter | `subject` | successful NATS publishes |
| `domain_event_publish_failed_total` | counter | `subject` | failed NATS publish attempts |

`route` is chi's matched path template (e.g. `/schedules/{id}`), never a raw path, to keep cardinality bounded.

## Local Development

```bash
go mod download
docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=core mysql:8
DB_HOST=127.0.0.1 DB_USER=root DB_PASSWORD=root DB_NAME=core DB_TLS=false \
  JWT_ISSUER=http://auth.auth.svc.cluster.local:3000 go run ./cmd/server
go test ./...
```

## Testing

`go test ./...` runs unit-level checks only — no external services required. This includes
`internal/events/publisher_test.go`, which covers the nil-JetStream (NATS unreachable) fail-fast-and-count
path without Docker.

`internal/db/migrate_integration_test.go` checks startup migration on an empty
database, the version 1 → 2 upgrade, repeated startup, and rejection of dirty
migration history. It requires Docker and the `integration` build tag.

`internal/api/integration_test.go` is a full HTTP-level integration test — testcontainers-go boots a real
MySQL 8 container, applies the core and event-outbox migrations, and drives `/schedules` CRUD, the reminders
sub-resource, bulk-delete, cross-user 404 scoping, and JWT authentication (valid token → 200, missing/malformed/
expired/wrong-key/wrong-issuer/wrong-audience → 401) through the same router/service stack `cmd/server` uses.
The auth service is not required to be running: the test generates its own ES256 key pair, serves it as a JWKS
from a local `httptest` server, and mints tokens signed against that key.

`internal/events/stream_integration_test.go` boots a real NATS server (JetStream enabled) and covers stream
declaration (exact subjects, idempotent create-or-update) and publishing (headers, dedup, payload round-trip)
in isolation. `internal/api/events_integration_test.go` boots MySQL *and* NATS together and drives every
mutating `/schedules*` endpoint through the real HTTP/service stack, asserting the resulting
`app.schedules.*.v1` events land on the stream in order with the right subject, reminders snapshot, and
per-id bulk-delete correctness, plus that `domain_event_published_total`/`http_server_requests_total` show up
on `/metrics`.

`internal/ai/gemini_test.go` is a DB-free unit suite covering the Gemini client in isolation against a local
`httptest` stub: BYOK header takes priority over the server fallback key, no key at all fails fast without an
HTTP call, a 429/5xx is retried exactly once; a persistent 429 returns `RateLimitedError` with
the upstream's `Retry-After`, while a persistent 5xx returns `ErrUpstreamUnavailable`. A non-retryable
status (e.g. 400) fails immediately without a retry.

`internal/api/extract_integration_test.go` boots a real MySQL container and drives `POST /schedules/extract`
through the full HTTP/service stack against a local Gemini stub (never the real API): a happy-path call returns
candidates and persists a `success` `ai_extractions` row, text over 10000 Unicode characters is rejected with `413` before the
stub is ever called, an invalid `timezone` is `400`, a stub stuck on `429` surfaces as `429` +
`Retry-After`, and a stub stuck on 5xx surfaces as `503 ai_upstream_unavailable`.

All of the above are gated behind a build tag so CI without a Docker daemon still passes `go test ./...`:

```bash
go test -tags=integration ./...
```

Requires a running Docker daemon (Docker Desktop or equivalent) reachable from the test process.

### CI

`.github/workflows/test.yml` runs the full suite (`go test -tags=integration ./...`) on every push to `main`
and every PR, on `ubuntu-latest` (Docker preinstalled, no extra setup). Jenkins runs the unit-only gate
(`go test ./...`, no Docker) ahead of image build; see `../test-contract.md` for the full contract.

## Build

```bash
docker build --build-arg GIT_SHA=$(git rev-parse --short HEAD) -t core .
```

## API

| Method | Path | Description |
|--------|------|-------------|
| GET | `/healthz` | Liveness probe → `{"status":"ok"}` |
| GET | `/readyz` | DB/outbox readiness → 200 `{"status":"ready"}` or 503 `{"status":"not ready"}` |
| GET | `/openapi.yaml` | OpenAPI 3.0 spec for this API (see below) |
| POST | `/schedules` | Create a schedule (optionally with `reminders`) |
| GET | `/schedules?from=&to=` | List overlapping schedules with optional status, q, source, timezone, limit and cursor |
| GET | `/schedules.ics?from=&to=` | Export up to 100 matching events with optional source and timezone |
| GET | `/schedules/week-review` | Review seven local dates of schedule load and conflicts |
| GET | `/schedules/availability` | Find free time on one local date |
| GET | `/schedules/availability/week` | Find free time on selected weekdays over seven local dates |
| POST | `/schedules/{id}/reschedule` | Move one confirmed timed event into a free slot |
| GET | `/schedules/{id}` | Get one schedule (includes reminders) |
| PATCH | `/schedules/{id}` | Partial update |
| DELETE | `/schedules/{id}` | Hard delete → 204 |
| POST | `/schedules/bulk-delete` | `{ids:[...]}` (max 100) → `{deleted: n}` |
| GET | `/schedules/{id}/reminders` | List reminders |
| POST | `/schedules/{id}/reminders` | Add a reminder |
| DELETE | `/schedules/{id}/reminders/{reminderId}` | Remove a reminder |
| POST | `/schedules/extract` | `{text, now, timezone}` → Gemini extraction → `{candidates:[...]}` (not persisted) |

Accessing another user's schedule (or a nonexistent one) always returns 404, never 403.

`POST /schedules` accepts an optional `Idempotency-Key` (up to 128 characters).
The same user, key, and normalized content return the original `201` response
for 24 hours, including after the schedule is deleted; changing content with
the same key returns `409`. Send a new key for a genuinely new save. Omitting
the header preserves legacy behavior. The header name and 24-hour window are
the current D00 contract assumption pending shared sign-off.

### All-day input

Use `all_day: true` with `start_date`, exclusive `end_date` and `timezone`.
Creation and recurrence preview reject `local_start_at` or `local_end_at`
for all-day events with HTTP 400. Existing absolute timestamp input for
all-day creation still derives calendar dates. For PATCH, set `all_day` to
false to switch to timed local input. Date overrides require both dates
and a timezone. Cloning an all-day schedule can still shift its span with
a local start, provided there are no explicit date overrides.

### Review seven days

`GET /schedules/week-review?from_date=2026-10-01&timezone=Asia%2FSeoul`

Send a bearer token and supply each parameter once. The response echoes
`from_date` and `timezone` and returns seven consecutive local calendar dates
in `days`, starting with the requested date. A day can contain 23 or 25 hours.
Each day counts your confirmed and tentative schedules separately, including
all-day schedules. `all_day_count` counts only confirmed all-day schedules.
Cancelled and deleted schedules do not appear.

Only confirmed timed schedules contribute to `busy_minutes` (one or more
active) and `overlap_minutes` (two or more). Each minute of triple overlap
counts once. Durations use elapsed time, clipped to each day, and each
total rounds up once. Adjacent appointments do not overlap. A missing end
implies 30 minutes for both timed counts and durations.

`conflicts` shows up to three participating events ordered by original
start and ID, with title, ID, original UTC timestamps and a null end when
unspecified. `has_more_conflicts` indicates additional participants.
A week with over 5,000 matching schedules returns 422 with
`week_review_limit_exceeded` and no partial summary.

### Find free time

`GET /schedules/availability?date=2026-10-01&timezone=Asia%2FSeoul&start_time=09%3A00&end_time=18%3A00&duration_minutes=60`

Use a bearer token. Supply each parameter once. Use an IANA timezone, a
calendar date (past dates are allowed), and two increasing HH:MM times
on that date, from 00:00 to 23:59. Duration is 1–720 elapsed minutes.
The response echoes the five inputs and includes a `slots` array, empty
if nothing fits. Each free interval offers one earliest whole-minute start
and its end as UTC `start_at` and `end_at`. UTC `available_until` marks
the exact free interval boundary. Ambiguous local results include
`start_fold` or `end_fold` as `earlier` or `later`.

Only your confirmed schedules block time, across all sources and regardless
of list filters. All-day schedules use fixed calendar dates with exclusive
end dates. Events without an end block 30 minutes from their start, even
across midnight. Overlaps merge and adjacent appointments can touch.
Results are a snapshot. This endpoint neither creates nor reserves a slot.

Invalid or repeated required inputs return 400. A skipped or repeated search
boundary returns 422 with code `nonexistent_local_time` or `ambiguous_local_time`.
More than 1,000 matching schedules return 422 with code
`availability_limit_exceeded`. Narrow the search hours and retry.

Supply `buffer_minutes` once to keep 0–120 whole minutes free before and
after each confirmed timed neighbor. The response echoes the numeric value
only when supplied. Omission means zero. The check includes nearby events
outside the window and across midnight. A 15-minute buffer after an event
ending at 09:45 allows a 10:00 start. The buffer does not shrink the search
window itself or extend an all-day event into adjacent dates.
`available_until` already accounts for the gap before the next timed event.

### Find openings on preferred weekdays

`GET /schedules/availability/week?date=2026-10-01&timezone=Asia%2FSeoul&start_time=09%3A00&end_time=18%3A00&duration_minutes=60&buffer_minutes=15&weekdays=1,3,5`

Use the same bearer token and daily search inputs. The optional buffer
has the same meaning. Supply `weekdays` once as distinct comma-separated
ISO numbers (Monday 1 through Sunday 7). Unknown, repeated or moving
parameters return 400. The server scans seven local dates starting on
`date`. It echoes sorted weekday numbers and returns only selected dates
in calendar order. The example returns Friday October 2, Monday October 5
and Wednesday October 7.

Each item in `days` has a local `date` and the usual UTC `slots` array.
A nonexistent or repeated local search boundary produces empty slots
and a day-level `error` of `nonexistent_local_time` or `ambiguous_local_time`.
Other dates are still searched. All queries share one read-only snapshot.
A database failure or more than 1,000 matching blocks on any searched
date fails the entire request. The latter returns 422 with
`availability_limit_exceeded`.

### Move a schedule

Add both `moving_id` (UUID) and `moving_revision` (positive integer) to
the availability query. Match the event's timezone and elapsed duration
in minutes. A missing end uses 30 minutes. The server checks ownership
and revision and excludes that event before applying the result limit.
It echoes the lowercase ID and numeric revision. If the earliest suggestion
is unchanged, it tries the next minute in the same opening.

To accept a suggestion, send `POST /schedules/{id}/reschedule` with the
bearer token, the original strong `If-Match` ETag, a fresh `Idempotency-Key`
and the UTC start. Pass the same optional buffer as in the search, for example
`{"start_at":"2032-01-01T10:00:00Z","buffer_minutes":15}`. The server checks
the gap again at save time and returns 409 `slot_unavailable` if it no longer
fits. Reuse the same buffer on retry. Omission and zero are equivalent.
Use whole minutes and the Z suffix. A move preserves elapsed duration,
timezone, reminders and other fields. A missing end stays null. Only the
selected occurrence moves. Already started recurring occurrences, all-day,
cancelled, tentative and non-integral or out-of-range (1–720 minutes)
durations are ineligible.

The transaction checks for conflicts again, including all-day blocks
across midnight. A newly occupied slot returns 409 `slot_unavailable`.
A stale revision returns 412. An unchanged start or unsupported move
returns 422. Success returns the schedule and updated ETag. Retry the
same request with the same key and original ETag within 24 hours to replay
the original result. Reusing the key for another move returns 409.
Normal creates and edits retain their existing overlap policy.

### Filter schedules by source

Both list and ICS export accept one optional `source` query parameter.
Use `manual`, `ai`, or `ics` (imported events). Omit it for all sources.
Empty, repeated or unknown values return HTTP 400. Filtering precedes the
page or export limit. Keep the same source when following a list cursor.

Filtered exports include a calendar-level `X-PLANNED-SOURCE` property
(for example, `X-PLANNED-SOURCE:ai`) before any events, even for empty
results. Clients can check this line before downloading from mixed server
versions. Unfiltered exports omit it. Import ignores this metadata and
records imported events as `ics`.

Example: `GET /schedules?from=2026-10-01T00:00:00Z&to=2026-10-02T00:00:00Z&source=ai&status=confirmed&q=review`.

## Gemini text extraction

`POST /schedules/extract` (`internal/ai`) turns free-form text into schedule candidates without persisting anything — the client confirms a candidate by
POSTing it to `/schedules` with `source=ai` separately.

- **Key priority**: request header `X-Gemini-Key` (BYOK) → server env `GEMINI_API_KEY` fallback. Neither present → `502`. The key is never logged, put in
  a metric label, or stored.
- **Structured output**: the Gemini request sets `responseSchema` so the model's JSON output matches the `candidates` shape directly — no separate
  parsing/mapping step for the happy path.
- **Limits**: blank `text` → `400`; over 10000 Unicode characters or 64KiB UTF-8 → `413` before any Gemini call. Each Gemini HTTP attempt has a 10s timeout. A `429`/5xx response is retried exactly
  once after a fixed backoff. A persistent `429` returns `429` with `Retry-After` (from Gemini when present, otherwise a fixed default);
  a persistent 5xx returns `503 ai_upstream_unavailable`.
- **Audit trail**: every call — success, or failure for any reason (missing key, upstream error, malformed response) — writes exactly one `ai_extractions`
  row (`status` success/partial/failed, `latency_ms`, `raw_text`). The insert itself is best-effort: a DB error there is logged, not surfaced, since the
  caller's actual request already ran to completion by that point.
- **Timezone**: `now`/`timezone` let the model convert relative expressions ("다음주 화요일") into absolute UTC timestamps. `timezone` is validated with
  Go's `time.LoadLocation` — the binary embeds the IANA zoneinfo database (`time/tzdata`) since the distroless runtime image ships none.
- **Confirmation**: every candidate carries `needs_confirmation` and `issues`. Missing or invalid start times return `start_at: null`, never a fabricated timestamp; the client must require correction before saving.
- **Candidate cap**: the response contains at most 20 candidates and `truncated: true` if Gemini returned more; split the input to inspect the remainder.
- **No configured key**: if neither BYOK nor the server key is available, the API returns `502 {"error":"ai_key_unavailable"}` so the client can explain why extraction is disabled.

## OpenAPI spec

`api/openapi.yaml` is the OpenAPI 3.0 contract for every endpoint above, hand-written to match the
implementation exactly (chi has no Fastify-swagger-style auto generator). It is embedded into the
binary at build time (`api/openapi.go`, `go:embed`) and served as-is:

```bash
curl http://localhost:8080/openapi.yaml
```

Paste that output into any OpenAPI viewer (Swagger Editor, Redocly, etc.) to browse it interactively —
this service does not bundle a UI. The bearer JWT auth documented there matches the scheme described above.
