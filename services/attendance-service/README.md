# attendance-service

Admission boundary service for the QR-based attendance system. Manages event attendance policies, admission credentials, and scan events.

## Responsibilities

- Issues `AdmissionCredential` records when orders complete (via `orders.order.completed` Kafka events, WS2)
- Validates QR tokens and records scan events at check-in (WS2)
- Provides buyer admission pass queries via GraphQL and REST
- Provides organizer attendance policy management and summary reporting
- Exposes scanner endpoints for check-in by QR token or buyer identity fallback (WS2)

## Stack

- **Language:** Go
- **HTTP:** Echo v4
- **GraphQL:** gqlgen (Apollo Federation v2 subgraph)
- **Database:** PostgreSQL (golang-migrate embedded migrations)
- **Messaging:** Kafka (CloudEvents envelope)
- **Observability:** OpenTelemetry (OTLP), Prometheus, zap

## API Surface

### GraphQL (`/graphql`)

```graphql
query {
  admissionPass(ticketId: "...", orderId: "...") { id status issuedAt }
  attendancePolicy(eventId: "...") { requireQrForEntry allowManualOverride }
  attendanceSummary(eventId: "...") { totalAdmitted totalDenied }
}
```

### REST

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/attendance/tickets/:ticketId` | Buyer: get admission pass |
| GET | `/api/attendance/events/:eventId/settings` | Organizer: get policy |
| PATCH | `/api/attendance/events/:eventId/settings` | Organizer: update policy |
| GET | `/api/attendance/events/:eventId/summary` | Organizer: scan summary |
| GET | `/api/attendance/events/:eventId/checkins` | Organizer: list checked-in attendees |
| POST | `/api/attendance/scan/validate` | Scanner: validate token (WS2) |
| POST | `/api/attendance/scan/check-in` | Scanner: record check-in (WS2) |
| POST | `/api/attendance/scan/check-in-user` | Scanner: fallback check-in by buyer user ID |
| GET | `/internal/orders/:orderId/pass-usage` | payment-service only, not routed by Kong: whether a pass of the caller's order has been used, asked before a refund |
| GET | `/healthz/live` | Liveness probe |
| GET | `/healthz/ready` | Readiness probe (Postgres + Kafka) |
| GET | `/metrics` | Prometheus metrics |

For this release, `eventId` is derived from ticket metadata and uses the ticket UUID as the event identifier until a separate event aggregate ID is introduced.

### Refunds

When this version first records an order's refund from `orders.order.refunded`, it revokes the order's unused passes and, in the same transaction, queues one `attendance.order.passes_revoked` event (partition key `orderId`):

| `data` field | Meaning |
|---|---|
| `orderId` | The refunded order |
| `usedQuantity` | How many of its passes had already been used to enter |
| `usedSeatIds` | Seats of those used passes, priced-zone places included; empty for general admission |
| `usedUnknown` | A used pass cannot be tied to its seat or unit; consumers must return none of the order's places |

Once the event is out, no unused pass of the order can enter. Delivery is at least once, so consumers must be idempotent on `orderId`. Refunds processed before this event existed, or by pods without it during a rolling update or after a rollback, have none.

A record that cannot be delivered, such as when its topic is missing, is retried with no attempt limit and holds back newer records (all of them with one replica). The relay ticks every 2 s and the producer uses a 10 s message timeout. While the topic is missing, a send can time out or fail sooner with an unknown-topic error, so retry intervals can vary.

Where `kafkaTopics.enabled` is true (the chart default), a `post-install,post-upgrade` hook Job creates `attendance.order.passes_revoked` and its dead-letter topic. New pods can run before the Job has.

`values-staging.yaml` and `values-prod.yaml` in `infra/helm` set it to false, and MSK does not create topics by itself. **Create both by hand before deploying this version to those environments**, as listed in [`infra/helm/files/topics.yaml`](../../infra/helm/files/topics.yaml):

| Topic | Partitions | `retention.ms` | `cleanup.policy` |
|---|---|---|---|
| `attendance.order.passes_revoked` | 6 | 604800000 (7 days) | `delete` |
| `attendance.order.passes_revoked.dlq` | 3 | 1209600000 (14 days) | `delete` |

The same values files set replication factor 3 and `min.insync.replicas` 2.

Email delivery is intentionally out of scope in this service. The follow-on shape is a separate `notification-service` that consumes `attendance.qr.issued` and sends buyer emails with hosted admission links.

## Configuration

See `.env.example` for all required environment variables.

## Running locally

```bash
cp .env.example .env
# Edit .env with your local values
go run ./cmd/server
```

## Tests

```bash
# Unit tests (fast, no Docker)
go test -short ./...

# Integration tests (requires Docker)
go test ./test/...
```

### Check-in against the real accounts service

`test/checkin_accounts_e2e_test.go` drives `POST /api/attendance/scan/check-in`
through the production handler, permission client and Postgres repositories,
with permission answers coming over gRPC from a booted user-service
(`user-service/src/grpc/accounts.harness.integration.spec.ts`). Both databases
are throwaway Testcontainers, seeded fresh on every run and removed afterwards.
It is opt-in because it needs Docker, node and pnpm (with user-service
dependencies installed):

```bash
ATTENDANCE_E2E_ACCOUNTS=1 go test ./test -run TestCheckIn_RealAccountsServiceAndPostgres -count=1 -v
```

Simulated boundary: ticket-service. The test supplies each event's owning
account itself; Kong, JWT/header signing, Apollo and Kafka are not involved,
and the caller's user id and `X-Organizer-Account` are set directly on the
request.

### Check-in through Kong

`test/checkin_gateway_smoke_test.go` runs the same scenarios through the real
gateway. It builds and boots a disposable stack from
`test/gateway/docker-compose.yml` (Kong, auth-service, Apollo router,
user-service, ticket-service, attendance-service, plus their own Postgres,
Mongo, Redis and Kafka) under a unique compose project, with
`AUTHZ_ENFORCED=on` in that stack only. Users sign up and sign in through Kong;
accounts, invitations and door-staff scopes go through GraphQL, events through
`POST /api/tickets`. Only Kong is published, on a free `127.0.0.1` port; keys
are generated per run and never written to disk. Needs Docker (first run builds
the images, a few minutes; cached layers make later runs faster):

```bash
ATTENDANCE_GATEWAY_SMOKE=1 go test ./test -run TestCheckIn_ThroughKong -count=1 -v -timeout 25m
```

Teardown (`down -v --remove-orphans --rmi local`) is registered with the test
and removes only that project's containers, network, volumes and built images.
If a run is killed before it can clean up, remove leftovers with
`docker compose -p <gwsmoke-…> -f test/gateway/docker-compose.yml down -v --rmi local`.

Simulated boundary: order-service and payment-service are not in the stack, so
the `orders.order.completed` event that makes attendance-service issue
credentials is published directly to the stack's Kafka. Venue-service is absent
(no seated events). Rate limits are the local Kong values.

## Database schema

Managed by embedded SQL migrations in `internal/migrations/`:

- `event_attendance_policies` — per-event QR enforcement settings
- `admission_credentials` — issued credentials per ticket/order
- `scan_events` — audit log of every check-in attempt
