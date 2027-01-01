# order-service — Agent Guidelines

> Service-specific notes; defers to root [`/AGENTS.md`](../../AGENTS.md) on conflict.

---

## Service Identity

| Field | Value |
|---|---|
| **Role** | Order lifecycle management — creates orders, coordinates with ticket and payment services, enforces expiration |
| **Language** | Java 21 |
| **Framework** | Spring Boot 3.4.x |
| **Build tool** | Maven |
| **Test runner** | JUnit 5 + Testcontainers |
| **Database** | PostgreSQL via Spring Data JPA / Hibernate; schema managed by Flyway |
| **Messaging** | Kafka consumer + producer (`spring-kafka`) |
| **gRPC** | Client — calls `ticket-service` `TicketService` (Netty, `grpc-netty-shaded 1.68.x`) |
| **Pattern** | Transactional outbox |
| **HTTP port** | 8082 |

---

## Quick Commands

```bash
# Compile
mvn -q compile

# Run unit tests
mvn -q test

# Run integration tests (requires Docker for Testcontainers)
mvn -q verify -Pfailsafe

# Lint / style check (must pass before push)
mvn -q checkstyle:check

# Build fat JAR
mvn -q package -DskipTests

# Run locally
java -jar target/order-service-*.jar
```

---

## Project Layout

```
src/
  main/
    java/com/ticketing/orders/
      OrderServiceApplication.java   ← main; validates config at startup
      config/                        ← Spring @Configuration classes (Kafka, gRPC client, etc.)
      controller/                    ← @RestController — thin, delegates to service layer
      dto/                           ← request/response DTOs (Bean Validation annotations)
      entity/                        ← JPA @Entity classes
      event/                         ← Kafka event envelope POJOs (CloudEvents)
      exception/                     ← @ControllerAdvice global handler + custom exceptions
      grpc/                          ← gRPC client wrappers (calls ticket-service)
      kafka/                         ← Kafka consumer + producer
      outbox/                        ← Transactional outbox table entity + relay scheduler
      repository/                    ← Spring Data JPA repositories
      service/                       ← Business logic
    resources/
      application.yml                ← config (properties loaded from env vars)
      db/migration/                  ← Flyway SQL migration files (append-only)
  test/
    java/com/ticketing/orders/       ← JUnit 5 unit + integration tests
```

---

## Spring Boot Conventions

- **Fail loudly at startup.** Use `@Value` with no default, or a `@ConfigurationProperties` class with `@Validated`, so Spring refuses to start when required properties are absent.
- **Controllers are thin** — delegate entirely to the `@Service` layer. No business logic in `@RestController`.
- **Service layer orchestrates; repositories access data.** Do not call a repository directly from a controller.
- **Bean Validation on all DTOs.** Use `@Valid` on `@RequestBody` parameters. Annotate DTO fields with `@NotNull`, `@NotBlank`, `@Size`, `@Pattern`, etc. Unknown fields are rejected by Jackson `DeserializationFeature.FAIL_ON_UNKNOWN_PROPERTIES = true` (set globally in config).
- **`@ControllerAdvice`** handles exceptions globally and maps them to the canonical error response format (see [§03 API Design](../../docs/03-api-design.md)).
- Use constructor injection (`@RequiredArgsConstructor` or explicit constructor) — avoid field injection with `@Autowired`.
- **Immutable DTOs preferred**: use Java records or Lombok `@Value` for response DTOs.

---

## gRPC — Client Rules (calls ticket-service)

- Generated stubs are in [`/libs/grpc-stubs/`](../../libs/grpc-stubs/) — **never hand-edit them**; regenerate with `make proto` at repo root.
- The gRPC client bean is configured in `config/`, injected into `grpc/` wrappers.
- **Always set explicit deadlines** on every stub call: 5 s for reads, 10 s for writes.
- Handle gRPC `StatusRuntimeException` and map to appropriate HTTP responses in `@ControllerAdvice`:
  - `NOT_FOUND` → 404
  - `INVALID_ARGUMENT` → 400
  - `UNAVAILABLE` → 503 (trigger circuit breaker)
- **Circuit breaker** around the gRPC client (Resilience4j): open at 50% errors over 10 s; fallback required (e.g. return 503 with retry hint).

---

## Kafka — Consumer & Producer Rules

### Consumer

- Consumes: `payments.payment.captured`, `payments.payment.initiated`, `payments.payment.failed`, `expiration.order.expiration_complete`, `tickets.ticket.created`, `tickets.ticket.updated`.
- Ticket copy (`order_tickets`): see "Ticket copy" below.
- Consumer group: `order-service`.
- **Idempotent handlers** — the same message may arrive more than once. Check for existing state before processing.
- Commit offsets after successful processing (ack mode `MANUAL_IMMEDIATE`, one record at a time). Acknowledge only after the database transaction has committed.
- On failure: three retries after the first delivery, with back-off of 1, 2 and 4 s (`DefaultErrorHandler`), then route to `<original-topic>.dlq` (`KafkaConfig`; topics provisioned in `infra/helm/files/topics.yaml`). If the .dlq publish itself fails the record is not skipped: the consumer redelivers it and retries the cycle until the .dlq accepts it. Once the .dlq has accepted a record, its offset is committed. Never silently discard. A failing .dlq publish blocks its own partition, and the retries and publish waits run on the consumer thread, so they also delay the other partitions that the same consumer holds.
- A `.dlq` can still contain duplicates: after a lost acknowledgement, or when the .dlq accepted a record but committing its offset failed and a rebalance or restart redelivers it. Deduplicate by original topic, partition and offset (`kafka_dlt-original-*` headers).
- Only versions before PR #177 dead-lettered to `<topic>-dlt`. When rolling back to one of those, check both `<topic>.dlq` and `<topic>-dlt`.
- Failed publishes (.dlq and outbox) are logged without the record's key or payload; keep it that way (`KafkaConfig`).

### Ticket copy (`order_tickets`)

- `ticket_version` is the ticket-service version the copy reflects. The copy only moves forward. The two ticket topics have no common order, so an event applies only if its `data.version` is higher. An event without a version is dead-lettered.
- Every order placement reads the ticket with `GetTicket` (2 s deadline, outside the circuit breaker) before the order transaction. A failed read does not fail the order.
- `ticket_version = 0` means unverified: a row from before the column, or a copy made while `GetTicket` failed. Events are never applied to it. `TicketReplicaSync` fills it from `GetTicket` at the next placement or event for the ticket, and by a pass every `order.ticket-replica.reconcile-interval-ms` (60 s). After filling a row for an event, the consumer applies that event again, so a cached older snapshot does not replace it. The pass runs on its own thread; every other `@Scheduled` job shares one (no pool size is set), so do not put slow remote calls on it.
- Watch `order.ticket_replica.unverified` (rows still unverified) and `order.ticket_replica.lookup_failed`. A ticket that ticket-service cannot return stays unverified, with a `WARN` on each pass.
- ticket-service serves `GetTicket` from a cache (60 s hard TTL). A load that began before an update can write the old state back after the invalidation, and an invalidation can be lost. An unverified row filled from such an entry holds the previous state if the update's event was already acknowledged (for example while the lookup failed, or by a pod from before `ticket_version`). It stays so until the next event for the ticket, or the next placement that reads a newer state.

### Price of an order

- An order keeps the price it was made at. `OrderAmounts` (`pricing/`) works out every amount shown or charged, from `orders.unit_price` for general admission and `order_seats.price` for seats and zones. Both come from the answer to the reservation. Never price an order from `order_tickets`, which follows later edits.
- Once a payment is captured, `captured_amount` is the total and the parts are made to add up to it.
- `OrderAmounts.MAX_ORDER_TOTAL` ($999,999.99) is the highest total an order may have, because Stripe cannot charge more. Above it the order is refused (422 `ORDER_TOTAL_TOO_HIGH`) and the reservation released, also for a request with an `Idempotency-Key`. Seated requests with one key all get the prices stored on the reservation, so all are refused. A repeated GA reservation is answered with the ticket's price now, so after a reprice one request can be refused while another with the same key commits its order: that order can no longer be finalized and, if paid, is refunded (`orders.order.unfulfillable`), so nothing is oversold. No other failure releases the reservation of a keyed request; giving the purchase up does (below).
- Paid general-admission orders from before `unit_price` have it null. With a `captured_amount` the price is worked back from that. With neither, the amounts still follow the ticket's current price; filling `captured_amount` (below) fixes them.

### Abandoned purchases

- The GraphQL mutation `abandonPurchase(idempotencyKey)` answers with the order the signed-in buyer's key made, or gives the key up for good (`orderId: null`). The shop calls it before it starts a purchase under a new key.
- The database holds the rule (V16): a `BEFORE INSERT` trigger on `orders` and `abandon_purchase()` take the same advisory lock on the reservation id until they commit. So it covers every replica and pods of the previous release. Do not replace it with a check before the insert, and keep both under READ COMMITTED.
- A release that is not confirmed is stored (`abandoned_purchases.release_at`) and retried every 30 s by any replica, until a service confirms it or the reservation lifetime has passed. "Holds nothing" does not finish it: a request still running may reserve late.
- A retry round runs every 15 s on its own thread and gets through everything due: batches of 100, `RETRY_CONCURRENCY` (8) purchases at a time, no new one started after 20 s so that no other process takes the same work in a round. It uses one database connection at a time. A service that leaves 8 calls in a row unanswered is not called again that round. A round with work first resets gRPC's reconnect backoff, which grows to about 2 minutes in an outage.
- A keyed request saves its order only within `order.expiration.minutes + 1` of arriving. Given-up purchases are kept for 7 days (`PurchaseAbandonment.KEPT`), far beyond that and beyond the 20 minutes the shop sends a key for.
- Giving a purchase up releases its reservation in ticket-service and venue-service (the only case besides `ORDER_TOTAL_TOO_HIGH` where a keyed reservation is released). The answer waits at most 2 s for the release; one not confirmed by then goes on being tried, as above.
- Rollout: order-service, then the router's supergraph, then the client. Rollback: client, router, then order-service. An older order-service still refuses given-up purchases through the trigger (as an internal error), so V16 stays.

### Refund amount

- `orders.captured_amount` is `data.amount` of `payments.payment.captured`, in minor units. `refundEligibility` returns it as `refundableAmount`; it is never worked out from ticket or seat prices.
- It is null for orders completed before the column (or by an older pod during a rollout). They stay eligible; the amount is just not stated. A redelivered or replayed captured event fills it.

### Rollout of V10 and V11

1. Deploy. Flyway marks every existing ticket copy unverified. While old pods still run, do not replay ticket topics or reset the group's offsets: an old pod applies any event and does not move `ticket_version`, so it can regress a row that a new pod already filled.
2. When no old pod is left, run `UPDATE order_tickets SET ticket_version = 0;` once. This makes every row be read again from ticket-service, including any an old pod overwrote.
3. Wait until `SELECT count(*) FROM order_tickets WHERE ticket_version = 0;` is 0, and check the `WARN` log for tickets that cannot be read. Replaying ticket events is safe from step 2 on.
4. Optional: fill `captured_amount` for older orders by replaying `payments.payment.captured` (as far as retention allows) or from payment-service's records.

### Rollout of V12 to V14

- V12 adds `orders.unit_price` and the trigger `trg_orders_unit_price`. An old pod still inserts orders without the column; the trigger fills it with the price that pod uses. V13 and V14 fill existing rows from the created event in the outbox (kept for a day), or else from the ticket copy. Paid orders that have no such event stay null.
- While old pods run, they still show and state amounts from the ticket copy. If a ticket is repriced in that window, an old pod can still quote the new price for an open order. The amount captured is then the order's total.
- When no old pod is left, a later migration can drop the trigger and `set_order_unit_price()`. A rollback to an older version needs no change to the database.

### Producer (via transactional outbox)

- **Do not produce to Kafka directly inside a `@Transactional` method.** Instead, write to the `outbox` table in the same transaction; a `@Scheduled` relay reads and publishes.
- Topics produced: `orders.order.created`, `orders.order.cancelled`, `orders.order.unfulfillable` (payment captured for an order that was already cancelled or whose reservation was released — payment-service refunds it).
- Partition key = `orderId`.
- Producer: `acks=all`, `enable.idempotence=true`.
- CloudEvents v1.0 envelope on every message.

---

## Database — JPA / Flyway Rules

- **Flyway migrations are append-only.** Files in `db/migration/` are immutable once merged to `main`. Use `V<N>__<description>.sql` naming.
- **Never alter the schema manually** or via Hibernate `hbm2ddl.auto=create/update` in production — set `validate` or `none`.
- **UUID primary keys** (`@GeneratedValue(strategy = GenerationType.UUID)` or custom generator).
- **Named constraints** on every FK, unique, and check constraint.
- `createdAt` / `updatedAt` on every entity, managed via JPA `@PrePersist` / `@PreUpdate` listeners.
- **Use `@Lock(LockModeType.PESSIMISTIC_WRITE)` or optimistic locking** (`@Version`) for concurrent order state updates.
- **JPQL: always project named fields.** Avoid `SELECT o FROM Order o` in bulk — name required attributes.
- **Index every FK** and every column in `WHERE` / `ORDER BY` clauses.

---

## Security

- This service follows the consuming-service auth pattern — see [`/docs/06-security.md`](../../docs/06-security.md#consuming-service-pattern). Read `X-User-Id` / `X-User-Roles` from the request via a `HandlerInterceptor` or filter.
- **Ownership check before any write:** confirm `X-User-Id` owns the order before allowing cancellations or updates.
- Bean Validation rejects unknown/malformed fields; `FAIL_ON_UNKNOWN_PROPERTIES = true` in Jackson config.
- **JPQL/HQL parameterised queries only.** Never interpolate user input into query strings.
- **No PII or secrets in logs.** Configure Logback masking patterns for sensitive fields.
- `spring-boot-starter-actuator` endpoints must be restricted — expose only `/actuator/health` and `/actuator/prometheus` externally; gate all others behind a management port or internal-only network policy.

---

## Observability

- Structured JSON logging via `logstash-logback-encoder`. Every log entry must carry `traceId`, `spanId`, `service=order-service`.
- OpenTelemetry Java agent auto-instruments Spring Boot, JDBC, Kafka, and gRPC. Include the agent JAR in the Docker `CMD` or via `JAVA_TOOL_OPTIONS=-javaagent:/otel-agent.jar`.
- Prometheus metrics exposed at `/actuator/prometheus`.
- RED metrics collected automatically via OTel + micrometer bridge.
- Health: `GET /actuator/health/liveness` and `GET /actuator/health/readiness` (Spring Boot Actuator probes).

---

## Testing

- **Unit tests** (JUnit 5): use `@ExtendWith(MockitoExtension.class)`, mock repositories and gRPC stub. No spring context required for pure unit tests.
- **Integration tests** (`@SpringBootTest` + Testcontainers): spin up real PostgreSQL and Kafka using `@Container` fields. Use `@Transactional` or manual cleanup in `@AfterEach`.
- **gRPC stub testing:** use `InProcessServer` / `InProcessChannelBuilder` from `grpc-testing` to stub the ticket-service without network.
- Test naming: `methodName_shouldBehaviour_whenCondition` (JUnit 5 style).
- Run `mvn test` for unit tests; require Docker for `mvn verify`.

---

## Environment Variables / Application Properties

Spring Boot reads from `application.yml` which maps to env vars. Startup fails if required vars are absent.

| Env Variable | Purpose |
|---|---|
| `DB_URL` | PostgreSQL JDBC URL |
| `DB_USERNAME` | Database username |
| `DB_PASSWORD` | Database password |
| `KAFKA_BOOTSTRAP_SERVERS` | Kafka broker list |
| `TICKET_GRPC_HOST` | ticket-service gRPC host |
| `TICKET_GRPC_PORT` | ticket-service gRPC port |
| `ORDER_TICKET_REPLICA_RECONCILE_INTERVAL_MS` | How often unverified ticket copies are re-read (default 60000) |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTel Collector endpoint |
| `SPRING_PROFILES_ACTIVE` | Spring profile (`local`, `prod`) |

---

## Hard Stops (inherit from root)

See [§15 Agent Hard Stops](../../docs/15-agent-hard-stops.md). Key items for this service:

- Do **not** run Flyway migrations against a non-local database without explicit confirmation.
- Do **not** change `hbm2ddl.auto` to `create`, `create-drop`, or `update` in any non-test profile.
- Do **not** log or print `DB_PASSWORD` or any credential.
- Do **not** hand-edit files in `libs/grpc-stubs/` — regenerate with `make proto`.
- Do **not** add a new Maven dependency to `pom.xml` without noting it and explaining why.
