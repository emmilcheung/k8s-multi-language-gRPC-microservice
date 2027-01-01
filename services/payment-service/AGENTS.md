# payment-service — Agent Guidelines

> Service-specific notes; defers to root [`/AGENTS.md`](../../AGENTS.md) on conflict.

---

## Service Identity

| Field | Value |
|---|---|
| **Role** | Payment processing — observes `orders.order.created`, charges via Stripe, emits `payments.payment.captured` |
| **Language** | TypeScript / Node.js 24 LTS |
| **Framework** | NestJS 11 |
| **Package manager** | pnpm 10 |
| **Test runner** | Vitest |
| **Database** | PostgreSQL via Drizzle ORM |
| **Messaging** | Kafka consumer + producer (`kafkajs`) |
| **External dependency** | Stripe (`stripe` SDK) |
| **Pattern** | Transactional outbox relay (`outbox-relay.service.ts`) |
| **HTTP port** | 3002 |

---

## Quick Commands

```bash
# Install dependencies
pnpm install

# Run in dev (watch mode)
pnpm start:dev

# Run unit tests
pnpm test

# Run integration tests (requires Postgres + Kafka running)
pnpm test:integration

# Lint (must pass before push)
pnpm lint && pnpm tsc --noEmit

# Generate a new DB migration
pnpm migrate:generate

# Apply pending migrations
pnpm migrate
```

---

## Project Layout

```
src/
  main.ts                       ← bootstrap; validates env at startup (fail loudly)
  app.module.ts
  tracing.ts                    ← OTel SDK init — must be first import in main.ts
  common/                       ← shared filters, interceptors, pipes
  database/                     ← Drizzle client, schema, connection pool
  kafka/                        ← KafkaJS consumer/producer modules
  migrate.ts
  modules/
    payments/
      payments.controller.ts    ← thin; delegates to service
      payments.service.ts       ← orchestrates Stripe charge + DB write + outbox insert
      payments.repository.ts    ← DB access only
      payments.dto.ts           ← class-validator DTOs
      outbox-relay.service.ts   ← polls outbox table, publishes to Kafka, deletes on ack
      stripe.constants.ts       ← Stripe event type constants
    health/                     ← GET /healthz/live + GET /healthz/ready
    metrics/                    ← Prometheus /metrics
migrations/                     ← append-only SQL files
test/                           ← integration tests (Vitest + Testcontainers)
```

---

## NestJS Conventions

Same base conventions as all NestJS services — see [auth-service AGENTS.md](../auth-service/AGENTS.md#nestjs-conventions). Key reminders:

- Controllers are **thin** — delegate to service layer.
- Business logic in `*.service.ts`; DB access isolated in `*.repository.ts`.
- **ValidationPipe globally configured** with `whitelist: true, forbidNonWhitelisted: true`.
- Throw typed NestJS exceptions from services — never raw `Error` for operational cases.
- Config validated via Zod in `ConfigModule` at startup.

---

## Kafka — Consumer & Producer Rules

### Consumer

- Consumes: `orders.order.created`, and `orders.order.unfulfillable` (order-service captured a payment for an order it could not fulfil; the payment is refunded).
- Consumer group ID: `payment-service`.
- In real mode, `orders.order.created` is observational only. The single authoritative payment-initiation path is `POST /api/payments`.
- order-service sends `orders.order.created` with no `amount`: observe and commit it, and never create a payment from it. Only in mock mode does an event that carries a valid `amount` complete a payment. A malformed `amount` is invalid.
- An empty record value is dead-lettered like any other invalid record.
- **Idempotency is mandatory.** The same event can be delivered more than once — check whether a payment record already exists for the `orderId` before processing.
- Commit offsets **after** successful processing (not before).
- On failure: retry with exponential back-off (max 3 attempts), then route to the topic's DLT (`<topic>.dlq`). Never discard a message silently.
- If the DLT publish fails, the record stays uncommitted: its partition is paused and the record is fetched again until the DLT accepts it. Never throw out of the batch handler; KafkaJS stops the consumer for good on errors it considers not retriable.
- A group with no committed offset reads from the earliest retained record, so handlers must be safe to replay.
- The consumer connects in the background and keeps trying. `/healthz/ready` is 503 until it has joined; liveness does not depend on it.
- Log `safeErrorFields(err)` for processing failures, not the error message: a failed query's message contains the event's fields.
- Event fields are validated in `src/kafka/order-events.ts` before anything logs or stores them: ids are UUIDs, `expiresAt` is an ISO 8601 date-time with `Z` or an offset, `reason` is an upper-case code. An invalid record goes to the `.dlq` without retries, and only field names are logged.
- Separate Kafka polling/offset management from business logic handler functions.

### Shutdown

- Anything that uses Postgres or Kafka in the background stops in `onModuleDestroy` and waits for its work in progress. The pool closes in `onApplicationShutdown`, after the HTTP server.
- Every wait for Kafka on the way down is limited with `within` (`kafka/bounded-wait.ts`), because KafkaJS retries far past the grace period. Never wrap database or payment provider work in it. A given-up send leaves its row unpublished or its record uncommitted.

### Producer (via outbox relay)

- Following the **transactional outbox pattern**: inside the payment DB transaction, insert a row into the `outbox` table alongside the payment record. The `OutboxRelayService` (a scheduled NestJS task via `@nestjs/schedule`) polls the outbox, publishes to Kafka, and marks rows published on successful acknowledgement. It connects in the background and keeps trying; readiness does not wait for it, because rows are safe in the outbox and `/healthz/ready` already fails while Kafka is unreachable.
- Topic produced: `payments.payment.captured`.
- Partition key = `orderId`.
- Producer config: `acks: -1` (all), `idempotent: true`.
- CloudEvents envelope required on every published message.

---

## Stripe Integration Rules

- **Never log or store raw Stripe webhook payloads** in plaintext if they contain card data.
- **Always verify the webhook signature** (`stripe.webhooks.constructEvent`) before processing any Stripe-originated event. Reject requests without a valid `Stripe-Signature` header with `400`.
- Stripe API key is read from env var `STRIPE_SECRET_KEY` — never hardcode or commit it.
- Idempotency keys for Stripe API calls: use the `orderId` as the idempotency key to prevent double charges on retries.
- Map Stripe errors to appropriate HTTP responses: `card_declined` → `402`, `invalid_request_error` → `400`, network errors → `503`.

---

## Database — Drizzle ORM Rules

- Migration files are **append-only and immutable** after merge to `main`.
- Schema defined in `src/database/schema.ts` — single source of truth.
- **Never `SELECT *`** — name columns explicitly in Drizzle queries.
- UUID primary keys everywhere.
- `created_at` / `updated_at` on every table.
- The `outbox` table must be part of the same schema and migration lifecycle.
- **No cross-service DB access** — this service owns its own PostgreSQL instance exclusively.

---

## Security

- This service follows the consuming-service auth pattern — see [`/docs/06-security.md`](../../docs/06-security.md#consuming-service-pattern).
- **Ownership check:** verify the `X-User-Id` matches the order's `userId` before initiating a payment.
- Stripe webhook endpoint must **not** be routed through Kong's JWT plugin — it must use Stripe signature verification instead.
- **Input validation** on all DTOs: use `class-validator` with `forbidNonWhitelisted: true`.
- **ISO 4217 currency code validation** on any amount field — reject unknown currency strings.
- **Never log PII** (card numbers, email addresses) or secrets (`STRIPE_SECRET_KEY`).

---

## Observability

- `tracing.ts` **must be the first import** in `main.ts` before any NestJS module.
- Structured JSON logs via `nestjs-pino`; every log line includes `traceId`, `spanId`, `service=payment-service`.
- Prometheus at `GET /metrics`.
- RED metrics: `http_requests_total`, `http_request_duration_seconds`, `kafka_consumer_lag`.
- Health: `GET /healthz/live` and `GET /healthz/ready` (checks DB + Kafka broker connectivity).

---

## Testing

- **Unit tests** (`*.spec.ts`): mock Stripe SDK, Kafka producer, and DB repository. Use `vi.fn()` / `vi.mock()`.
- **Integration tests** (`test/`): Testcontainers for real PostgreSQL + Kafka. Use a Stripe test mode key (injected via env) — never a live key in tests.
- Test naming: `<subject> should <behaviour> when <condition>`.
- **Never make real Stripe charges in tests.** Use Stripe test cards and test mode; or mock the `stripe` module entirely in unit tests.
- Validate outbox relay end-to-end in integration tests: insert a payment, confirm the outbox record, trigger relay, confirm Kafka message produced.

---

## Environment Variables

Validated at startup via Zod — service refuses to start if any required var is missing.

| Variable | Purpose |
|---|---|
| `DATABASE_URL` | PostgreSQL connection string |
| `DB_POOL_MAX` | PostgreSQL pool max connections (default `20`) |
| `KAFKA_BROKERS` | Comma-separated Kafka broker list |
| `KAFKA_CLIENT_ID` | KafkaJS client ID |
| `KAFKA_GROUP_ID` | Consumer group ID (`payment-service`) |
| `ORDER_SERVICE_TIMEOUT_MS` | Order lookup timeout in milliseconds (default `5000`) |
| `ATTENDANCE_SERVICE_URL` | attendance-service base URL; a buyer's refund request is refused when a pass was used or the service cannot answer |
| `ATTENDANCE_SERVICE_TIMEOUT_MS` | Pass usage lookup timeout in milliseconds (default `2000`) |
| `STRIPE_SECRET_KEY` | Stripe secret API key |
| `STRIPE_WEBHOOK_SECRET` | Stripe webhook signing secret (required in production) |
| `REFUND_PROVIDER` | `simulated` (default — no money moves, no network call) or `stripe` (calls `refunds.create`) |
| `REFUND_ALLOW_LIVE` | `true` to allow `REFUND_PROVIDER=stripe` with an `sk_live_` key; startup fails without it (default `false`) |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTel Collector endpoint |
| `NODE_ENV` | `development` \| `production` \| `test` |

---

## Hard Stops (inherit from root)

See [§15 Agent Hard Stops](../../docs/15-agent-hard-stops.md). Key items for this service:

- Do **not** run `pnpm migrate` against a non-local database without explicit confirmation.
- Do **not** log or print `STRIPE_SECRET_KEY`, `STRIPE_WEBHOOK_SECRET`, or `DATABASE_URL`.
- Do **not** modify Kafka topic configuration without explicit confirmation.
- Do **not** add a new `pnpm` dependency without noting it and explaining why.
