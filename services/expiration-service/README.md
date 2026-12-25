# expiration-service

Handles order expiration. Consumes `orders.order.created` events from Kafka,
schedules a delayed job (via asynq + Redis) to fire at the order's `expiresAt`
time, and then publishes an `expiration.order.expiration_complete` event so
`order-service` can transition the order to `CANCELLED`.

## Responsibilities

- **Consume** `orders.order.created` — extract `orderId` and `expiresAt`.
- **Schedule** a Redis-backed asynq delayed task keyed by `orderId` (idempotent).
- **Process** the task when it fires and **publish** `expiration.order.expiration_complete`.
- Expose `/healthz/live`, `/healthz/ready`, and `/metrics` (Prometheus).

## Topics

| Direction | Topic | Key |
|---|---|---|
| Consume | `orders.order.created` | `orderId` |
| Produce | `expiration.order.expiration_complete` | `orderId` |
| DLQ | `orders.order.created.dlq` | as consumed |

A record that cannot be processed, malformed ones included, is published to the
DLQ before its offset is committed. An `orderId` that is not a UUID, or an
`expiresAt` that is not a date-time (an offset beyond 18:00 or with minute 60 included), is not retried, and its value is not logged.
The record key is never logged. If the DLQ rejects it, its partition waits
and the record is tried again (see
[§04](../../docs/04-asynchronous-messaging.md#consumer-rules)). Versions before
this behaviour dead-lettered to `expiration.order.expiration_complete.dlq`;
check there for older `orders.order.created` records (they carry the
`x-dlq-source-topic` header).

## Environment Variables

| Variable | Required | Default | Description |
|---|---|---|---|
| `REDIS_ADDR` | yes | — | Redis host:port used by asynq |
| `KAFKA_BROKERS` | yes | — | Comma-separated Kafka broker addresses |
| `PORT` | no | `8080` | HTTP port for health and metrics |
| `APP_ENV` | no | `development` | Environment name |
| `LOG_LEVEL` | no | `info` | Zap log level (debug/info/warn/error) |

## Running Locally

```bash
cp .env.example .env
# Edit .env with real values
source .env
go run ./cmd/server
```

Requires Docker Compose infrastructure (`docker-compose.yml` at repo root):

```bash
docker compose up -d redis kafka
```

## Testing

```bash
# Unit tests only (no Docker required)
go test ./internal/... -v

# Integration tests (requires Docker)
go test ./test/... -v -timeout 3m
```

## Build

```bash
CGO_ENABLED=1 go build -o expiration-service ./cmd/server
```

## Docker

```bash
docker build -t expiration-service .
docker run -e REDIS_ADDR=redis:6379 -e KAFKA_BROKERS=kafka:9092 expiration-service
```

## Architecture

```
orders.order.created (Kafka)
        │
        ▼
  Kafka Consumer
        │
        ▼
   Scheduler (asynq client)
        │  enqueue task keyed by orderId
        ▼
   Redis (asynq queue)
        │  fires at expiresAt
        ▼
   Worker (asynq server)
        │
        ▼
   Kafka Producer
        │
        ▼
expiration.order.expiration_complete (Kafka)
        │
        ▼
  order-service → CANCELLED
```
