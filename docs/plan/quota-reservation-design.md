# Quota-Based Ticket Reservation System — Detailed Design Document

**Status:** REVISED — implementation-ready baseline after architecture review 2026-04-01  
**Author:** Principal Engineer (Agent)  
**Date:** 2026-04-01  
**Scope:** ticket-service, order-service, proto, client  

---

## 1. Executive Summary

Transform the current **1 ticket = 1 purchasable unit** model into a **1 ticket = N-seat quota** model for non-seated inventory.

This revision intentionally replaces the earlier pure-counter design with a **counter + reservation ledger** model because purchase inventory must be correct under retries, duplicate Kafka delivery, process crashes, and partial failures.

### V1 Outcome

- A ticket has `quota`, `reserved`, `sold`, `maxPerUser`, and `available = quota - reserved - sold`.
- Reservation is a **synchronous gRPC write** from `order-service` to `ticket-service`.
- The hot path still uses **Redis Lua** for atomic availability checks.
- Every successful reservation also creates a **durable reservation record** keyed by `reservationId` before success is returned.
- Cancellation and completion operate by `reservationId`, not only by `ticketId + quantity`.
- The design is **idempotent** for retries and Kafka redelivery.
- The existing `orderId` field on tickets is removed because quota tickets are no longer a 1:1 reservation model.

### Why This Revision Exists

The previous draft had several production risks:

- duplicate `orders.order.cancelled` or `orders.order.completed` events could corrupt counters
- per-user limit enforcement was race-prone because it happened after reservation
- Redis was temporarily treated as authoritative without enough durable reservation identity
- the Redisson lock strategy was inconsistent across sections

This revision resolves those issues while keeping the high-throughput Redis gate.

---

## 2. Current Architecture (Baseline)

### Ticket Model (MongoDB)

Current `ticket-service` stores a ticket as:

```go
type Ticket struct {
    ID        string    `bson:"_id"`
    Title     string    `bson:"title"`
    Price     float64   `bson:"price"`
    UserID    string    `bson:"userId"`
    OrderID   string    `bson:"orderId,omitempty"`
    Version   int       `bson:"version"`
    CreatedAt time.Time `bson:"createdAt"`
    UpdatedAt time.Time `bson:"updatedAt"`
}
```

### Current Reservation Flow

```text
POST /api/orders -> order-service
  1. Acquire Redisson lock on ticketId
  2. gRPC ValidateTicketAvailability -> ticket-service checks orderId == ""
  3. DB guard in order-service rejects another active order for same ticket
  4. Create order + outbox in PostgreSQL
  5. Publish orders.order.created
  6. ticket-service Kafka consumer sets ticket.orderId
```

### Current Problem

The reservation is asynchronous and 1:1. It does not support:

- multi-quantity purchases
- immediate sold-out feedback at quota scale
- multiple active orders for the same ticket up to quota
- safe idempotent release/finalize operations

---

## 3. Target Architecture

### 3.1 Ticket Inventory Model

```go
type Ticket struct {
    ID         string    `bson:"_id"`
    Title      string    `bson:"title"`
    Price      string    `bson:"price"` // decimal string; migrate from float during implementation
    UserID     string    `bson:"userId"`
    Quota      int       `bson:"quota"`
    Reserved   int       `bson:"reserved"`
    Sold       int       `bson:"sold"`
    MaxPerUser int       `bson:"maxPerUser"`
    Version    int       `bson:"version"`
    CreatedAt  time.Time `bson:"createdAt"`
    UpdatedAt  time.Time `bson:"updatedAt"`
}
```

Rules:

- `quota >= 1`
- `reserved >= 0`
- `sold >= 0`
- `reserved + sold <= quota`
- `maxPerUser >= 1`

### 3.2 Reservation Ledger

Add a new MongoDB collection owned by `ticket-service`:

```go
type TicketReservation struct {
    ID            string     `bson:"_id"`           // reservationId (UUID)
    TicketID      string     `bson:"ticketId"`
    OrderID       string     `bson:"orderId,omitempty"`
    UserID        string     `bson:"userId"`
    Quantity      int        `bson:"quantity"`
    Status        string     `bson:"status"`        // RESERVED | RELEASED | SOLD | EXPIRED
    ExpiresAt     *time.Time `bson:"expiresAt,omitempty"`
    CreatedAt     time.Time  `bson:"createdAt"`
    UpdatedAt     time.Time  `bson:"updatedAt"`
}
```

Why this exists:

- makes `ReleaseReservation` and `FinalizeReservation` idempotent
- gives a durable link between counters and orders
- supports reconciliation and operational recovery
- lets `ticket-service` enforce per-user reservation caps atomically

### 3.3 Ownership Boundaries

`ticket-service` owns:

- quota inventory counters
- quota reservation ledger
- sold-out and per-user purchase enforcement for GA tickets

`order-service` owns:

- order creation and lifecycle
- outbox event production
- order read model for clients

### 3.4 Reservation Flow

```text
POST /api/orders -> order-service
  1. Generate reservationId (UUID)
  2. gRPC ReserveQuota(ticketId, reservationId, userId, quantity, reservationExpiresAt)
  3. ticket-service atomically checks quota and per-user limit
  4. ticket-service decrements Redis availability
  5. ticket-service writes durable reservation row + updates Mongo ticket counters
  6. ticket-service returns reservation details
  7. order-service creates order + outbox within one DB transaction
  8. order-service stores reservationId on the order
  9. if DB transaction fails, order-service synchronously calls ReleaseReservation(reservationId)
```

### 3.5 Finalization Flow

```text
On order cancellation / expiration:
  orders.order.cancelled -> ticket-service consumer
    -> ReleaseReservation(reservationId)

On payment capture:
  orders.order.completed -> ticket-service consumer
    -> FinalizeReservation(reservationId, orderId)
```

Both operations are idempotent:

- releasing an already released reservation is success
- finalizing an already sold reservation is success
- releasing a sold reservation is a no-op success

---

## 4. Core Design Decisions

| Decision | Choice | Rationale |
|---|---|---|
| Reservation API | synchronous gRPC | immediate purchase feedback |
| Hot path gate | Redis Lua | atomic, low latency |
| Durability | Mongo ticket + reservation collections | inventory correctness and recoverability |
| Idempotency key | `reservationId` | safe retries and Kafka redelivery |
| Per-user limit enforcement | inside `ticket-service` reserve path | removes cross-service race |
| Order-service distributed lock | remove from target design | atomicity belongs in inventory owner, not application lock |
| Deprecated availability RPC | keep temporarily but compute full `available = quota - reserved - sold` | backward compatibility during rollout |
| Money format | decimal string in gRPC/events | avoid float drift on purchase paths |

---

## 5. Redis Design

### 5.1 Key Structure

Use Redis hash tags so the design remains compatible with Redis Cluster. IDs are
URL-escaped inside the keys, so an ID containing `:`, `{` or `}` cannot collide
with another key, and IDs are never parsed back out of a key.

```text
ticket-service:{ticketId}:available             -> STRING int   quota - reserved - sold
ticket-service:{ticketId}:buyer-holds:{userId}  -> HASH         holdToken -> "<qty>:<reservationId>"   (one hash per buyer)
ticket-service:{ticketId}:hold-index            -> ZSET         "<len(user)>:<user><holdToken>" scored by the time it is next due for a check (ms)
```

Notes:

- All keys share the `{ticketId}` hash tag and can participate in one Lua script.
- Keys are persistent inventory keys by design. This is one of the rare intentional exceptions to the default TTL guideline.
- There is one entry per create attempt, keyed by the attempt's `holdToken`
  (generated before the Redis step and also stored on the ledger row), in the
  hash of the buyer who made it. **No sum is stored.** A buyer's count is the sum
  of the quantities in their own hash, added up by the reserve script (a buyer has
  few entries, since each holds at least one unit of a capped total). The count
  therefore cannot disagree with the entries behind it, and losing any single key
  cannot make one hold's removal lower another's count: removal is by token in
  that buyer's hash and subtracts nothing when the token is not there.
- The index member names the buyer as well as the token, so recovery finds an
  entry without a ticket-wide hash.
- The earlier per-buyer integer `ticket-service:{ticketId}:user-reserved:{userId}`
  is no longer read or written. Leftover keys are inert and may be deleted with
  `SCAN MATCH 'ticket-service:*:user-reserved:*'` + `DEL`.

### 5.2 Reserve Lua Script

Inputs:

- availability, the buyer's `buyer-holds` hash and `hold-index` keys
- holdToken, requested quantity, maxPerUser, first check time, encoded entry, the buyer's part of the index member

Behavior:

1. add up the buyer's own entries, and add any of their index members that are
   missing back to `hold-index` (due at this attempt's first check time, existing
   members keep their time). This happens before any refusal below, so an attempt
   that is refused repairs the index too
2. if the token is already in the buyer's hash, succeed without debiting again (a retry of the same attempt)
3. fail if the availability key is absent (the caller reseeds from MongoDB and retries)
4. fail if `available < quantity`
5. fail if `sum + quantity > maxPerUser`
6. decrement availability, add the entry to the buyer's hash and its member to `hold-index`
7. return remaining inventory

### 5.3 Release / Finalize Lua Scripts

Both take the token from the ledger row and act on that one entry:

`ReleaseReservation`:

- if the entry exists in that buyer's hash: removes it and its index member and
  returns its units to availability, all in the one script
- if the entry is gone (already released, recovered, or never recorded): does nothing

`FinalizeReservation`:

- removes the entry and its index member only
- does not change availability because the quantity was already removed at reserve time

Because removal is by token and happens at most once, a release or finalize that
is repeated, delayed, or arrives after recovery cannot lower another hold's
units. These scripts are only executed after the reservation ledger state
transition is validated.

### 5.4 Recovery of stranded entries

If a release, finalize or sweep loses its Redis step, the entry stays and the
buyer's count is too high. The reconciler checks due entries (via `hold-index`, reading each entry from its buyer's hash)
against the reservation ledger, one entry at a time:

| Ledger | Action |
|---|---|
| row carries this token and is `RESERVED` | keep (live) |
| row carries this token and has ended | remove |
| row carries another token (or none) | remove (this attempt can never commit) |
| no row | write the abort marker under the reservation ID (the fence a pending-hold recovery uses), then remove |
| ledger unreadable or unfenceable | keep |

Removal is by token and never credits availability, so recovery runs after the
pass has recomputed availability for every ticket; the time it takes cannot make
the MongoDB values written to Redis old. Ledger rows of a batch (200 entries)
are read with one query; an ended row never becomes active again, so acting on
that read is safe, and entries with no row are fenced one at a time.

Time only decides **when** an entry is checked, never whether removing it is
safe. A new entry is first checked 2 minutes after it was created. An entry found
live is checked again 1 minute later, i.e. in every pass.

Latency: a stranded entry is removed by the first pass after its first check
becomes due, however often it was seen live before. When every tick leads to a
pass that is **one reconcile interval plus 2 minutes** (5 + 2 minutes by
default). The pass only runs on the replica that wins the leader lease, which
lasts one interval and is not released after a successful pass (unchanged from
main). A tick that arrives just before the lease expires finds it held, so a
pass can be missed, and when the leader crashes mid-pass the next pass waits for
the lease to expire. The bound that includes a missed tick or a leader change is
therefore **two reconcile intervals plus 2 minutes** (12 minutes by default);
each further missed tick adds one interval.

Work per pass is bounded: the index members read (including ones whose entry is
already gone, which are dropped as they are found) count against 1,000 per
ticket and 10,000 per pass. Whether another batch is read depends on how many
members the last batch read, not on how many still had an entry. If a ticket has
more due entries than one turn reads, each turn reads the ones that have been
due longest. Let `A` = 1,000 (reads per ticket turn), `B` = 10,000 (reads per
pass), `N` = the number of tickets and `k` = the number of turns a ticket needs
to reach its stranded entry (`ceil((due entries ahead of it + 1) / A)`).

A pass stops in one of two ways: it completes the whole ticket list, or it
spends its budget. It stores where the next pass continues: the first ticket it
did not reach, or, if the budget cut a ticket's turn short, that same ticket,
which then gets a full allowance. A ticket that used its full `A` does not hold
the position. The position is written only when the pass ends with a known
outcome, so a pass that is cancelled keeps the position it started from.

Bound, in the worst case where every ticket always has due entries (live
entries become due again before each pass). Between two turns of a ticket X,
every other ticket reads at most `A`, plus at most one cut ticket per pass
boundary that is read again for up to another `A`. If X is passed over for `p`
whole passes, those passes read `p·B` in total, so
`p·B <= (N-1)·A + (p-1)·A`, i.e. `p <= (N-2)·A / (B-A)`. With the defaults
that is `p <= floor((N-2)/9)`. X therefore gets a turn at least every
`max(1, floor((N-2)/9) + 1)` passes (1 pass for up to 10 tickets, 2 for 11 to
19; for one ticket `floor((N-2)/9)` is negative, so the `max` keeps it at 1) and
its stranded entry is checked within `k · max(1, floor((N-2)/9) + 1)` passes. Add the
latency bound above for the tick and leader-change cost of each pass. When the
tickets are not all busy a pass finishes the list early, so this is an upper
bound. Assumptions: the ticket list and its order stay the same between the
passes concerned, no pass is interrupted, passes do not overlap, the position
is read successfully at the start of a pass, and the position write succeeds (a
failed read or write restarts from the first ticket or this replica's own
position, which can delay a ticket by one more cycle). Overlapping leaders can
overwrite each other's position, and a pass cancelled during the position write
may still leave that write applied. The position lives in Redis, so it survives a
change of leader; if its ticket no longer exists the next pass starts from the
first one. Example: 11 tickets of which the first ten stay busy and the last
has a stranded entry behind three live ones: pass 1 gives the last ticket the
rest of the budget, pass 2 starts there with a full allowance and removes it.

Losing one Redis key (the keys have no TTL, but Redis can lose data on a
failover or a flush) is handled without manual action:

| Key lost | What happens |
|---|---|
| availability | reserve answers "reseed required" and reseeds from MongoDB; the pass recomputes it |
| a buyer's hash | those holds are forgotten: the count drops to what is left (never above), index members without an entry are dropped when found, and a later release of a forgotten hold removes nothing and lowers nothing else; the pass recomputes availability |
| the index | the entries stay and count, but are not checked until the buyer's next attempt (accepted or **refused**) puts the members back; they are then checked within the latency bound above |

What a buyer can do while their entries are lost: after their hash is lost they
can reserve up to the cap again, so for a while they may hold more than the cap
(for example the forgotten live holds plus a new cap's worth). MongoDB's quota
guard still bounds the inventory, and the extra holds end by release, finalize or
expiry like any other. They are never refused for good: a count that is too high
can only come from entries that exist, and those are removed by the recovery
above; after an index loss the buyer's own next attempt starts that recovery.

Known limits: after total Redis loss buyer counts restart at zero (MongoDB's
quota guard still bounds inventory); a buyer whose index was lost and who never
tries again keeps a stranded entry unchecked (it only affects that buyer, and
their next attempt repairs it); during a rolling upgrade, old replicas keep using
the old key family, so a buyer's count can be briefly under- or over-stated until
they are replaced; MongoDB's conditional update remains the authority against
overselling. If the reconciler recomputes availability between a release's MongoDB
change and its Redis credit, availability is too high by those units until the
next pass (MongoDB still blocks an oversell); the same gap exists without this
change.

### 5.5 Counter update of an ended reservation

Releasing or finalizing a reservation changes two documents: the ledger row
(`RESERVED` to `RELEASED`/`SOLD`) and the ticket counters (`reserved`, `sold`).
The expiry sweep releases through the same path. If the second write was lost
(error, crash, cancelled context), a retry saw the ended row, reported success
and never touched the ticket, so the counters stayed wrong for good.

**Choice.** A multi-document transaction would close the gap, but the root
compose file runs a standalone `mongo:7` (no replica set) and the service
standard is single-document atomicity, so it is not available everywhere the
service runs. Applying the counters before the row ends was rejected: it frees
units before the ledger agrees and can oversell. The service instead uses an
owed marker on the ticket, like the pending holds of section 5.4.

**Flow** (one extra write and one extra read compared with the previous
conditional update plus counter update):

1. Ticket: `$push` an entry
   `{_id: token, reservationId, quantity, sold, at, epoch}` to `pendingEnds`. No
   counter changes. `epoch` is the row's `endEpoch` as the attempt read it,
   written also when it is 0: an entry without it counts as one from a replica
   without `endEpoch` (see below).
2. Ledger: compare-and-set `RESERVED` to the target status, only if the row's
   `endEpoch` has not passed the value recorded in the entry and `endAborted`
   does not contain the token; store `endToken` (finalize also stores the order
   id) and remove `endAborted`.
3. Ticket: one update that matches only while the entry is present and, in the
   same write, `$pull`s the entry, decrements `reserved` and (finalize) raises
   `sold`. Exactly-once comes from the entry being present.

The caller's context may end after step 2; step 3 and each clean-up run on a
context detached from the caller's cancellation, with its full short timeout
counted from the moment that write starts.

**Fencing, without clocks.** Whoever finds an entry (a retry, the reconciler)
resolves it against the ledger row:

| Row | Action |
|---|---|
| `RESERVED` | fence the attempt, then drop the entry (the transition can no longer land) |
| ended with this entry's token | apply it (step 3) |
| ended with another token, or by a replica without tokens | drop the entry |
| missing | drop the entry |

**Fence size.** Rejecting an entry raises the row's `endEpoch` to one above the
value the entry recorded (`$max`, so repeating it changes nothing). This is one
64-bit field, 18 bytes, however many attempts are rejected. It also rejects the
other attempts that read the same value: they get the "fenced, retry" error. A
new call can succeed, though recovery may reject it again. A push that fails or
loses its reply needs no fence, because that attempt never goes on to step 2.
It drops its entry, but a failed push can still land after that clean-up;
recovery then settles the entry like any other.

Replicas without `endEpoch` keep a list of rejected tokens, `endAborted`. An
entry with no epoch is theirs and is still rejected by adding its token to the
list, and every transition here still excludes listed tokens, so both versions
can run together. The list gains entries only while such replicas run (plus once
for each entry they left behind), and a transition by this version removes it.
Rows that are still `RESERVED` keep the entries they already have.

A delayed step 2 therefore cannot end a row after its entry was dropped, and a
delayed step 3 finds no entry. An attempt only reaches step 2 after step 1 was
acknowledged, so its entry cannot reappear after being dropped. Time only decides when the
reconciler first looks at an entry (`at` older than the pending-hold retry age);
it never decides whether to apply.

**Availability.** Counters change only after the row has ended, so any
uncertain state leaves `reserved` too high and MongoDB availability
(`quota - reserved - sold`) too low, never the other way. Redis is credited only
by the call whose own apply matched; every other path drops the hold and lets
the reconciler recompute from MongoDB. Redis can read too high for a while: if a
recompute runs between that call's apply and its Redis release, the units are
credited twice until the next pass. The MongoDB quota check on reserve still
prevents overselling.

**Recovery bound.** Each pass looks at up to 50 tickets and 100 entries per
ticket, runs before the availability recompute, and moves its position (Redis
key `ticket-service:reconciler:end-resume`, in memory without Redis) past every
ticket it visited whether or not it succeeded, so one failing ticket cannot
starve the rest. The pass reads one ticket more than it handles to know whether
a further page exists, so the position is empty after the last page even when
the ticket count is a multiple of 50. Let `M` be the number of tickets with
entries older than the retry age at the time of the pass: a cycle over them
takes `max(1, ceil(M/50))` passes. Assumptions: `M` and the ticket order stay
the same during the cycle, passes do not overlap, the position is read and
written successfully, and the entries are older than the retry age when their
ticket is reached (a pass cut short or a leader change adds the latency bound of
section 5.4 for each pass).

Limit: within one ticket a pass takes the first 100 due entries, and an entry
that fails still uses one of those places. If 100 entries of one ticket kept
failing, later entries on that ticket would not be reached. Failures there are
MongoDB errors rather than properties of an entry, so this is not expected to
last; a ticket with more than 100 due entries otherwise needs more than one
cycle step, as the entries ahead of it are removed.

**Redis availability.** When another caller or a retry applies the counters,
this call does not credit Redis; availability stays too low until the next
reconciler pass recomputes it from MongoDB.

**Rolling upgrade and rollback.** A row ended by a replica without this change
carries no `endToken`, so a new replica never applies it a second time. What is
not recovered: a counter update lost by an old replica, and counters stuck
before this change, have no marker and are not repaired. After a rollback an
entry left by a new replica stays unapplied until a new replica runs again and
is never applied twice; old replicas ignore `pendingEnds`.

---

## 6. gRPC Contract

```protobuf
service TicketService {
  rpc GetTicket(GetTicketRequest) returns (GetTicketResponse);
  rpc ValidateTicketAvailability(ValidateTicketRequest) returns (ValidateTicketResponse); // deprecated
  rpc ReserveQuota(ReserveQuotaRequest) returns (ReserveQuotaResponse);
  rpc ReleaseReservation(ReleaseReservationRequest) returns (ReleaseReservationResponse);
  rpc FinalizeReservation(FinalizeReservationRequest) returns (FinalizeReservationResponse);
}

message ReserveQuotaRequest {
  string ticket_id = 1;
  string reservation_id = 2;
  string user_id = 3;
  int32 quantity = 4;
  google.protobuf.Timestamp expires_at = 5;
}

message ReserveQuotaResponse {
  bool success = 1;
  string reservation_id = 2;
  string ticket_id = 3;
  int32 quantity = 4;
  int32 remaining = 5;
  string title = 6;
  string price = 7;
  int32 max_per_user = 8;
}

message ReleaseReservationRequest {
  string reservation_id = 1;
  string reason = 2; // CANCELLED | EXPIRED | COMPENSATION
}

message ReleaseReservationResponse {
  bool success = 1;
  string reservation_id = 2;
  int32 remaining = 3;
}

message FinalizeReservationRequest {
  string reservation_id = 1;
  string order_id = 2;
}

message FinalizeReservationResponse {
  bool success = 1;
  string reservation_id = 2;
}
```

Notes:

- all write RPCs use explicit deadlines
- `reservation_id` is caller-generated so retries are safe
- `order_id` is only required once an order exists

---

## 7. Order-Service Changes

### 7.1 Order Model

Add `reservationId` and `quantity` to `Order`.

```text
orders
  id
  user_id
  ticket_id
  reservation_id
  quantity
  status
  expires_at
  version
```

### 7.2 CreateOrderRequest

```java
public class CreateOrderRequest {
    @NotBlank
    private String ticketId;

    @Min(1)
    private int quantity = 1;
}
```

### 7.3 Order Creation Flow

```text
1. order-service generates reservationId
2. reserve via gRPC
3. if reserve fails -> return 409 or 422
4. create order + outbox in one transaction
5. if transaction fails -> ReleaseReservation(reservationId, COMPENSATION)
```

### 7.4 Redisson

Remove Redisson from the target purchase path.

Reason:

- platform guidance prefers data-store concurrency control over application-level distributed locks
- the inventory owner now enforces atomicity directly
- keeping both mechanisms adds latency and creates inconsistent failure modes

Redisson can remain temporarily during rollout only if the team wants a short-lived migration safety flag, but it is not part of the target architecture.

---

## 8. Ticket-Service Data Changes

### 8.1 Ticket Collection Migration

Target fields:

- remove `orderId`
- add `quota`, `reserved`, `sold`, `maxPerUser`

Migration strategy:

1. backfill all tickets with default `quota=1`, `reserved=0`, `sold=0`, `maxPerUser=1`
2. for tickets currently reserved by `orderId`, backfill a matching `TicketReservation` row with `quantity=1`, `status=RESERVED`
3. after all code paths stop reading `orderId`, remove it from documents and indexes

Do not use duplicate keys in Mongo filters. Example migration shape:

```javascript
db.tickets.updateMany(
  { quota: { $exists: false } },
  { $set: { quota: 1, reserved: 0, sold: 0, maxPerUser: 1 } }
)
```

### 8.2 Reservation Collection Indexes

Required indexes:

- `{ ticketId: 1, status: 1 }`
- `{ userId: 1, ticketId: 1, status: 1 }`
- `{ orderId: 1 }` sparse
- `{ expiresAt: 1 }` for reconciliation / expiry sweep

---

## 9. Event Schema Changes

### 9.1 Order Events

`orders.order.created` data adds:

- `reservationId`
- `quantity`

`orders.order.cancelled` data adds:

- `reservationId`
- `quantity`

`orders.order.completed` is added with:

- `orderId`
- `ticketId`
- `reservationId`
- `quantity`
- `version`

These events remain CloudEvents v1.0.

### 9.2 Ticket Events

`tickets.ticket.created` and `tickets.ticket.updated` add:

- `quota`
- `reserved`
- `sold`
- `maxPerUser`

`orderId` is removed from ticket events after all consumers are migrated.

---

## 10. Failure Handling and Reconciliation

### 10.1 Reserve Failure Modes

If Redis reserve succeeds but Mongo persistence fails:

1. attempt immediate Redis compensation using the same quantity
2. return `INTERNAL` to caller
3. emit an error metric and structured log with `reservationId`, `ticketId`, `userId`

Never return success before durable reservation persistence succeeds.

### 10.2 Reconciliation Job

Run a periodic job in `ticket-service`:

1. scan all active reservations
2. recompute per-ticket `reserved`
3. compare with ticket document counters
4. compare with Redis availability, and check the per-buyer entries against the ledger (section 5.4)
5. correct Redis drift to match Mongo
6. alert on durable drift rather than silently rewriting Mongo

### 10.3 Reservation Expiry

Expired reservations are released by a background worker if an order was never created or if compensation failed.

This worker:

1. finds `status=RESERVED` and `expiresAt < now`
2. transitions reservation to `EXPIRED`
3. applies the release Lua script idempotently
4. decrements Mongo `reserved`

---

## 11. API and Validation Notes

- public REST still flows through Kong
- `order-service` derives user identity from trusted headers, not request body
- `quantity < 1` is `400`
- `quantity > maxPerUser` is `422`
- sold-out / quota conflict is `409`
- all service errors use the canonical error envelope

---

## 12. Implementation Plan

### Phase 1: Proto

1. add new write RPCs and reservation fields
2. regenerate Go and Java stubs

### Phase 2: ticket-service schema and repository

1. extend `Ticket`
2. add `TicketReservation`
3. add repository methods:
   - `ReserveQuota`
   - `ReleaseReservation`
   - `FinalizeReservation`
   - `FindReservationByID`

### Phase 3: Redis quota manager

1. implement cluster-safe Lua scripts
2. support reserve / release / finalize
3. expose metrics for reserve conflicts and drift corrections

### Phase 4: gRPC server

1. implement new RPCs
2. keep `ValidateTicketAvailability` temporarily
3. compute deprecated availability as `quota - reserved - sold > 0`

### Phase 5: order-service

1. add `quantity` and `reservationId` to order model
2. update create-order orchestration
3. add compensation call on transaction failure
4. publish updated outbox events

### Phase 6: Kafka consumers

1. `orders.order.cancelled` -> `ReleaseReservation`
2. `orders.order.completed` -> `FinalizeReservation`
3. make handlers idempotent by reservation state

### Phase 7: Client

1. show remaining count
2. support quantity input
3. handle `409` sold-out and `422` purchase-limit errors

---

## 13. Breaking Changes and Rollout

### Additive First

Deploy in this order:

1. deploy proto changes and new ticket-service code that supports both old and new reads
2. backfill quota fields and reservation collection
3. deploy order-service using `ReserveQuota`
4. enable new Kafka consumers for release/finalize
5. remove old `orderId` ticket reservation logic after traffic is drained

### Backward Compatibility

- existing clients omitting `quantity` get default `1`
- deprecated `ValidateTicketAvailability` remains during migration
- old tickets behave as `quota=1`

---

## 14. QA and Verification Strategy

### Unit

- reserve succeeds when quota and per-user limit allow
- reserve fails when sold out
- reserve fails when per-user limit exceeded
- release is idempotent
- finalize is idempotent
- deprecated availability includes `sold`

### Integration

- 500 concurrent reservations against quota 100 -> exactly 100 succeed
- duplicate `orders.order.cancelled` does not over-release inventory
- duplicate `orders.order.completed` does not double-sell inventory
- transaction failure after reserve triggers compensation
- Redis restart followed by reconciliation restores accurate cache state

### Contract

- order-service and ticket-service agree on new proto fields
- Kafka event payloads include `reservationId` and `quantity`

### Load

- 100K+ reserve attempts on hot ticket stay within target latency budget
- no overselling under load
- no per-user limit bypass under concurrency

---

## 15. Risk Analysis

| Risk | Severity | Mitigation |
|---|---|---|
| Overselling under concurrency | Critical | Redis Lua + durable reservation row + Mongo reconciliation |
| Duplicate cancel/complete event | Critical | idempotent reservation state machine keyed by `reservationId` |
| Compensation failure after order TX failure | High | synchronous release attempt + expiry worker + alerting |
| Redis data loss | Medium | Redis rebuilt from Mongo counters and active reservations |
| Purchase limit bypass | High | atomic per-user check inside reserve Lua path |
| Money precision drift | High | move purchase contracts to decimal string |

---

## 16. Final Recommendation

This revised design is a better fit for production-grade quota purchasing than the original counter-only draft.

The important architectural rule is:

**inventory changes must be keyed by a durable reservation identity, not by counters alone.**

That keeps the fast path fast while making the system safe under retries, duplicates, and partial failure.
