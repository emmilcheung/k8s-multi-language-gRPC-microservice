# Asynchronous Messaging (Kafka)

## When to Use Kafka vs gRPC

| Use Kafka | Use gRPC |
|---|---|
| Event fan-out to multiple consumers | One caller needs an immediate response |
| Cross-domain eventual consistency | Strong consistency within a request scope |
| Audit log / event sourcing | Real-time bi-directional streaming between two services |
| Decoupling producer from consumer lifecycle | Internal lookups and aggregations |

## Topic Naming Convention

```
<domain>.<entity>.<event-verb>

Examples:
orders.order.created
orders.order.cancelled
payments.payment.captured
inventory.stock.depleted
```

## Event Schema

Follow **CloudEvents v1.0** spec. Every event envelope must contain:

```json
{
  "specversion": "1.0",
  "type": "orders.order.created",
  "source": "order-service",
  "id": "<uuid-v4>",
  "time": "<ISO-8601>",
  "datacontenttype": "application/json",
  "data": { /* domain payload */ }
}
```

Validate against the schema registry before producing.

## Producer Rules

- Events are **immutable facts** — never mutate or delete a published event.
- Use **transactional outbox pattern** when producing from a database transaction: write to an `outbox` table in the same DB transaction as the business update; a relay process publishes to Kafka. Never produce to Kafka directly inside a DB transaction.
- Set `acks=all` and `enable.idempotence=true` on every producer.
- Partition key = primary entity ID (e.g. `orderId`) to preserve per-entity ordering.

## Outbox Relay Claim Contract

Every relay runs on every replica. Without a claim step, N replicas read the same unpublished rows and publish each event N times. **A relay must claim a row before publishing it** — reading unpublished rows and publishing them is not an acceptable implementation at any replica count, including one, because the replica count is a deployment decision that changes without touching the relay.

One contract, two mechanisms, chosen by the store:

**SQL stores (Postgres).** Claim and publish inside a single transaction:

```sql
SELECT ... FROM outbox
WHERE published = false
ORDER BY created_at ASC
LIMIT :batch_size
FOR UPDATE SKIP LOCKED
```

`SKIP LOCKED` is what makes concurrent relays claim *disjoint* rows instead of queueing behind each other. Mark the rows published **on that same transaction**. Claiming on one connection and marking on another is a defect, not a style choice: the claim's row locks are held by the first connection, so the second blocks on it while the first waits for the second to return — a deadlock Postgres cannot detect, because it only sees one session waiting on another's lock. It resolves at `lock_timeout`, not by aborting.

**Document stores (Mongo).** Claim by lease: `findOneAndUpdate` a row whose lease is absent or expired, setting a `claimToken` and a `leaseUntil`. The lease expiry *is* the recovery path — a relay that crashes mid-publish releases its rows when the lease lapses, with no reaper process. `SKIP LOCKED`'s equivalent is the atomicity of `findOneAndUpdate` itself.

Both mechanisms give at-least-once delivery, never exactly-once. Duplicates remain possible whenever a publish succeeds and the mark-published does not, so **consumers must dedupe on the envelope `id`** (Event Schema, above) to satisfy the idempotency requirement in Consumer Rules. The claim eliminates the *systematic* N× duplication of un-claimed relays; it does not eliminate duplicates.

**Commit per batch, not per message.** Marking each message published in its own transaction is structurally incompatible with holding a `SKIP LOCKED` claim open: an inner `REQUIRES_NEW` transaction updating a row the outer transaction has locked blocks on the outer, while the outer synchronously waits for that inner call to return. Per-message durability therefore requires abandoning `SKIP LOCKED` for claim-by-`UPDATE`, which costs a lease column, a migration and a stuck-claim reaper. The tradeoff accepted here is that one failing row can affect the rest of its batch; make the batch size configurable by environment variable so it can be tuned down under load.

**Keep the claim short.** The claim transaction holds row locks for as long as it is open, including across every broker round-trip in the batch. Do not do unbounded work inside it, and do not size batches so large that a slow broker holds locks for seconds.

**Testing a relay claim is where this goes wrong most often.** A concurrency test must drive the real relay, not re-implement its query — a test that issues its own `FOR UPDATE SKIP LOCKED` verifies PostgreSQL, and stays green when the claim is deleted from the service. The test must be shown to fail with the claim removed before it is trusted.

Reference implementations: `order-service` (JPA native query), `payment-service` (Drizzle `.for('update', { skipLocked: true })`), `attendance-service` (pgx), `ticket-service` (Mongo lease).

## Consumer Rules

- Consumers must be **idempotent** — the same message may be delivered more than once.
- Use consumer group IDs named after the service: `order-service`, `notification-service`.
- Commit offsets **after** successful processing, not before.
- On processing failure: retry with back-off (exponential, max 3 attempts; order-service makes three retries after the first delivery, after 1, 2 and 4 s), then route to a **Dead Letter Topic** (`<original-topic>.dlq`). Never silently discard a message.
- Dead-letter topics are provisioned in `infra/helm/files/topics.yaml` (managed Kafka does not auto-create topics) and have fewer partitions than their source, so a consumer must not publish to the source partition number: publish to `<topic>.dlq` with no fixed partition (key-hashed) and keep the original topic, partition and offset in the `kafka_dlt-original-*` headers. order-service does this in `KafkaConfig`.
- If publishing to the `.dlq` fails, do not skip the record. order-service redelivers it and repeats the retry cycle until the `.dlq` accepts it, so the partition stalls (consumer lag, repeated error logs) instead of losing the event.
- attendance-service, expiration-service and venue-service do the same for their consumers: the partition is paused, rewound to the failed record five seconds later and the whole cycle repeats, while their other partitions carry on. A shutdown in the middle of the retries neither commits nor dead-letters the record. A record that can never be processed goes to the `.dlq` at once, without retries: one they cannot decode, one with an identifier that is not a UUID (`orderId`; in venue-service also `reservationId`, in attendance-service also `ticketId`, `userId` and `seatIds`), an `expiresAt` that is not a date-time in the form order-service writes, offset within 18:00 (expiration-service), a general-admission order without a quantity, a quantity beyond 32 bits or one seat listed twice in any spelling (attendance-service), and a completed order without an `orderId` or a reservation already in a final state (venue-service). Their `.dlq` copies keep the key, value and source headers and add `x-dlq-source-topic` and `x-dlq-error`. Decode errors never quote the payload, the values of a record that failed validation appear in no failure log, error, span or `x-dlq-*` header, and the dead-letter logs name a record by topic, partition and offset, never by its key. Other failures (database, Redis, broker) are retried: attendance-service makes three retries after the first delivery, the other two make two.
- order-service commits a record's offset as soon as the `.dlq` has accepted it. A `.dlq` can still contain duplicates (for example after a lost acknowledgement, or a stop between the publish and the commit): deduplicate by original topic, partition and offset (`kafka_dlt-original-*` headers).
- When rolling order-service back, check both `<topic>.dlq` and `<topic>-dlt`: a version from before the rename dead-letters to `-dlt`.
- order-service used to dead-letter to `<topic>-dlt`. Records already in a `-dlt` topic (only possible where the broker auto-creates topics, e.g. local compose) are not read or moved by any service; read them with a console consumer and replay or delete them by hand, then delete the topic. Nothing new is written there.
- Do not mix business logic with offset management — separate the Kafka polling loop from the handler function.
