# venue-service — Agent Guidelines

> Service-specific notes; defers to root [`/AGENTS.md`](../../AGENTS.md) on conflict.

---

## Service Identity

| Field | Value |
|---|---|
| **Role** | Venue and seated inventory — venue templates, seating plans, seat holds, seated reservation ledger |
| **Language** | Go 1.25+ |
| **Framework** | Echo v4 (HTTP), gRPC server (serves `order-service`) |
| **Module** | `github.com/acme/venue-service` |
| **Test tooling** | `testify` + `testcontainers-go` |
| **Database** | PostgreSQL (dedicated `venue_db` — NOT shared with other services) |
| **Cache** | Redis (shared cluster, cluster-safe keys with hash tags) |
| **Messaging** | Kafka consumer (`orders.order.cancelled`, `orders.order.completed`, `attendance.order.passes_revoked`) |
| **gRPC** | Server — exposes `VenueService` (proto: `/proto/venue/v1/`) |
| **HTTP port** | 3003 |
| **gRPC port** | 50052 |

---

## Quick Commands

```bash
# Build
go build ./...

# Run all tests (unit + integration)
go test ./...

# Run only unit tests (no Testcontainers)
go test -short ./...

# Vet (must pass before push)
go vet ./...

# Run service locally (with env vars)
go run ./cmd/server
```

---

## Project Layout

```
cmd/
  server/
    main.go             ← entry-point; validates config, wires deps, starts Echo + gRPC
internal/
  config/               ← env var parsing + validation (fail loudly at startup)
  grpc/                 ← gRPC server implementation (VenueService)
  handler/              ← Echo HTTP handlers (health, seat-hold, availability, SSE)
  health/               ← DBChecker, RedisChecker, KafkaChecker
  kafka/                ← OrderConsumer + Producer (CloudEvents envelope)
  middleware/           ← Echo middleware (request logger with OTel trace injection)
  migrations/           ← golang-migrate SQL files + Run() bootstrap
  repository/           ← domain types + repository interfaces + sentinel errors
  service/              ← VenueService business logic (Kafka event handlers)
  tracing/              ← OpenTelemetry SDK bootstrap
pkg/
  logger/               ← zap JSON logger constructor
test/                   ← integration tests (Testcontainers — PostgreSQL + Kafka)
```

---

## Key Design Decisions

See [`docs/plan/venue-seating-plan-design.md`](../../docs/plan/venue-seating-plan-design.md) for the full design.

- **Seat inventory owned exclusively by venue-service.** No other service queries the venue DB.
- **All seated purchase operations are keyed by `reservationId`** — not `orderId` or raw seat IDs.
- **`ticket_id` on `seating_plans` is nullable** during draft creation; required before activation.
- **Redis keys are cluster-safe**: all keys use hash tag `{planId}` to avoid cross-slot scripts.
- **PostgreSQL reservation rows are the durable source of truth.** Redis is the hot path only.
- **Kafka consumer is idempotent**: `ReleaseReservation` and `FinalizeReservation` are no-ops on already-terminal reservations.

---

## gRPC — Venue gRPC Server

- Proto source of truth: [`/proto/venue/v1/`](../../proto/venue/v1/).
- Generated stubs in [`/libs/grpc-stubs/go/venue/v1/`](../../libs/grpc-stubs/go/venue/v1/) — do NOT hand-edit.
- The seated reservation lifecycle RPCs and `AutoAssignAndReserve` are implemented in `internal/grpc/server.go`.
- `AutoAssignAndReserve` picks and reserves seats one request at a time per section (advisory lock in `ReservationRepo.AutoAssignAndCreate`), so buyers do not collide on the same block. It makes at most 3 attempts when a chosen seat is held or taken by another path, then answers `success=false` if the section is short and `ABORTED` (try again) if it is not. Auto-assigns across all sections use at most half of `DB_POOL_MAX`.
- `hold.RedisSyncedReservations` implements `ReservationRepository` method by method (no embedding): a new method that reserves or frees seats must update Redis there.

---

## Kafka — Consumer Rules

- Consumed topics: `orders.order.cancelled`, `orders.order.completed`, `attendance.order.passes_revoked` (see [Returns](#returns-of-refunded-orders)).
- Order events are processed only if they carry a non-empty `reservationId`; GA-only orders are skipped.
- A record that can never be processed is dead-lettered without retries: it does not decode, names neither id, has an `orderId` or `reservationId` that is not a UUID, completes an order without an `orderId`, or targets a reservation already in a final state. A revocation is also unprocessable if its `type` is not the topic name or one of its four `data` fields is missing or malformed.
- Values that fail validation are not logged; dead-letter logs carry topic, partition and offset, never the key.
- Manual commit: only commit after successful processing or after `<topic>.dlq` has accepted the record.
- If the `.dlq` rejects a record, its partition is paused and the record is tried again; see [§04](../../docs/04-asynchronous-messaging.md#consumer-rules).
- Consumer group ID: `venue-service`.

### Returns of refunded orders

attendance-service publishes `attendance.order.passes_revoked` once it has voided a
refunded order's passes: `orderId`, `usedQuantity`, `usedSeatIds`, `usedUnknown`.
venue-service does not consume `orders.order.refunded`: places may be sold again only
after the old passes are refused.

- The revocation is stored in `order_returns` before any seat changes. The first one per order wins.
- Seats not in `usedSeatIds` go back to `AVAILABLE`, or to `BLOCKED` if the organizer asked to close them while they were sold (`seats.close_requested_for`). Their items get `returned_at` and no longer count toward the buyer limit. The reservation becomes `RELEASED` once every item is returned.
- Nothing is returned (`outcome` = `kept_unknown` or `kept_mismatch`) if `usedUnknown` is true, `usedQuantity` differs from the number of `usedSeatIds`, or a listed seat is not in the order. Those places stay sold until someone corrects them by hand.
- A notice received before a matching sale is stored as pending (`applied_at` is null). `hold.ReturnRecovery` checks every 30 s for a matching sold reservation. A duplicate notice can apply the pending return sooner.
- With Redis configured, recovery repeats a return's cache write until a successful pass at least one minute after the DB return.
- Each such pass also records in Redis which reservation gave each seat back (kept 24 h). The finalize "sold" write and the reconciler's seed check that record in the script that writes, so one that was prepared before the return and arrives after it leaves the seat free. A missing seats hash therefore does not hold a return back.
- An order with no seated reservation here leaves a pending row and changes nothing.

Limits and assumptions:

- **Assumed of order-service:** one order never gets both a refund notice and a cancellation. A refund is recorded only on a `COMPLETE` order, `COMPLETE` is written only after venue-service accepted the finalize, and no cancel path changes a terminal order (`@Version` settles the race between cancel and completion). If a cancellation could follow, then one arriving between an early notice and the sale would release every place, used ones too, for resale.
- The return holds seat-row locks while it writes Redis. The code sets a 2 s context deadline, but the Redis client as configured does not apply it to a socket read or write, so the client's own timeouts and retries decide how long the locks are held. A 2.7 s write pause held them for 2.8 s.
- While old and new pods run together: an old pod counts the returned places of a partly returned order in the per-buyer limit; a close of a sold seat served by an old pod is not remembered, so a refund puts the seat back on sale; and an old pod's "sold" write or seed does not check the return record.
- Open seat maps do not show a returned seat live when Redis is not configured or the publish failed. Reloading does. (Seats freed by a cancelled order are not pushed to open maps either.)
- A revocation without the CloudEvents `id`, `source`, `time` or `specversion` is still handled when its `type` and `data` are valid. The two order topics do not require them either.

---

## Database Rules

- **Dedicated PostgreSQL instance** (`postgres-venue`). No cross-service DB access.
- Migrations in `internal/migrations/` — numbered `001_` to `NNN_`, append-only after merge.
- `golang-migrate` runs automatically at startup via `migrations.Run()`.
- UUID primary keys everywhere.
- Optimistic concurrency on `seating_plans` via `version` column.
- Named columns in all queries — `SELECT *` is forbidden.

### Migration 014 (`order_returns`) — rollback

Pods on the previous release keep working beside the new columns and table, and they
start on a database at version 14: the runner logs that the database is newer than
the binary and leaves it as it is. Leave the schema at 14 when rolling back. A release
from before that runner check cannot start there. The down migration drops the stored
revocations and return marks.

Old pods do not read `attendance.order.passes_revoked`. Records published while no new
pod runs are read later only if the topic still holds them.

### Migration 006 (`idx_seats_held_by_plan`) — deploy and recovery

`006` builds a partial index with `CREATE INDEX CONCURRENTLY` at pod startup, before
the health endpoint is up. Measured on 5M seats (855 MB): about 1.2 s. It can still be
slow if it waits on long-running transactions on `seats`, because a concurrent build
waits for every open transaction on the table. Deploy it outside an onsale.

If a pod is killed mid-build (startup probe), golang-migrate leaves version 6 marked
dirty and every pod then fails startup with a dirty-database error. The half-built
index is `INVALID`. To recover, against the venue database:

```sql
DROP INDEX CONCURRENTLY IF EXISTS idx_seats_held_by_plan;
UPDATE schema_migrations SET version = 5, dirty = false;
```

Then restart the pods; the migration runs again. If it keeps timing out, raise the
startup probe's `failureThreshold` for that rollout.

---

## Redis Key Conventions (Cluster-Safe)

All keys are scoped to a plan via hash tag:

```
venue:{planId}:seats                     → HASH   seatId → stateByte
venue:{planId}:hold:{seatId}            → STRING hold metadata (TTL = holdTtlSec)
venue:{planId}:user-holds:{userId}      → SET    seatIds held by user (TTL)
venue:{planId}:changes                  → PUBSUB channel for SSE
venue:{planId}:returned:{reservationId}  → HASH   seatId → stateByte after its return (TTL 24 h)
```

This ensures all keys for a plan land on the same Redis Cluster slot.

---

## Security Notes

- **Never accept `userId` from the request body** for hold/reserve endpoints — derive from Kong-injected `X-User-Id` header.
- Attendee names are PII — do not log them.
- Sanitise seat labels and organizer-defined names before logging.
- Rate-limit hold endpoints aggressively at Kong and service level.

---

## Environment Variables

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `DATABASE_URL` | yes | — | PostgreSQL DSN |
| `KAFKA_BROKERS` | yes | — | Comma-separated broker list |
| `REDIS_URL` | no | — | Redis URL (optional) |
| `PORT` | no | 3003 | HTTP server port |
| `GRPC_PORT` | no | 50052 | gRPC server port |
| `LOG_LEVEL` | no | info | Zap log level |
| `APP_ENV` | no | development | Environment tag |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | no | — | OTel collector; no-op if unset |
| `SEATED_CAP_ENFORCED` | no | false | Enforce the ticket's `maxPerUser` (from ticket-service `GetTicket`) per buyer per seating plan on holds and reserves. ticket-service stores 0 as 1, so every ticket has a limit — audit existing seated tickets before turning it on. Holds keep each ticket's limit for a minute and keep using the last known one while ticket-service is down; only a ticket never read before refuses the hold (503) |

---

## Hard Stops (inherit from root)

See [§15 Agent Hard Stops](../../docs/15-agent-hard-stops.md). Key items for this service:

- Do **not** run DB migrations against any non-local environment without explicit confirmation.
- Do **not** modify Kafka topic configuration without explicit confirmation.
- Do **not** hand-edit files in `libs/grpc-stubs/go/` — regenerate with `make proto`.
- Do **not** add a new Go module dependency (`go get`) without noting it and explaining why.
- Do **not** log `userId`, attendee names, or any PII.
