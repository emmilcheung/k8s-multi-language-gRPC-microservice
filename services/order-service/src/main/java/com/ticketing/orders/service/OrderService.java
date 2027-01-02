package com.ticketing.orders.service;

import tools.jackson.core.JacksonException;
import tools.jackson.databind.ObjectMapper;
import com.ticketing.orders.dto.CreateOrderRequest;
import com.ticketing.orders.dto.OrderResponse;
import com.ticketing.orders.dto.RefundEligibilityResponse;
import com.ticketing.orders.entity.CancelReason;
import com.ticketing.orders.entity.Order;
import com.ticketing.orders.entity.OrderSeat;
import com.ticketing.orders.entity.OrderStatus;
import com.ticketing.orders.entity.OrderType;
import com.ticketing.orders.entity.OutboxMessage;
import com.ticketing.orders.event.OrderCancelledEvent;
import com.ticketing.orders.event.OrderCompletedEvent;
import com.ticketing.orders.event.OrderRefundedEvent;
import com.ticketing.orders.event.RefundCompleted;
import com.ticketing.orders.event.OrderUnfulfillableEvent;
import com.ticketing.orders.exception.BadRequestException;
import com.ticketing.orders.exception.ConflictException;
import com.ticketing.orders.exception.ForbiddenException;
import com.ticketing.orders.exception.IdempotencyKeyExhaustedException;
import com.ticketing.orders.exception.IdempotencyKeyReusedException;
import com.ticketing.orders.exception.NotFoundException;
import com.ticketing.orders.exception.OrderTotalTooHighException;
import com.ticketing.orders.grpc.AutoAssignAndReserveResponse;
import com.ticketing.orders.grpc.GetTicketResponse;
import com.ticketing.orders.grpc.ReserveHeldSeatsResponse;
import com.ticketing.orders.grpc.ReservationReleasedException;
import com.ticketing.orders.grpc.ReserveQuotaResponse;
import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.grpc.VenueServiceClient;
import com.ticketing.orders.kafka.KafkaTraceContext;
import com.ticketing.orders.repository.AbandonedPurchases;
import com.ticketing.orders.repository.OrderRepository;
import com.ticketing.orders.repository.OrderSeatRepository;
import com.ticketing.orders.repository.OutboxRepository;
import io.grpc.Status;
import io.grpc.StatusRuntimeException;
import io.micrometer.core.instrument.MeterRegistry;
import jakarta.persistence.EntityManager;
import jakarta.persistence.PersistenceContext;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.http.HttpStatus;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;
import org.springframework.web.server.ResponseStatusException;

import java.time.Duration;
import java.time.Instant;
import java.time.OffsetDateTime;
import java.time.temporal.ChronoUnit;
import java.util.List;
import java.util.Optional;
import java.util.UUID;
import java.util.stream.Collectors;

// replaced Redisson distributed lock + ValidateTicketAvailability with a
// synchronous ReserveQuota gRPC call. Atomicity is now enforced by the inventory
// owner (ticket-service) through the reservation ledger, not by an application-level
// lock.  If the DB transaction fails after a successful reservation, a synchronous
// ReleaseReservation compensation call is made immediately.
//
// added createSeatedOrder() for MANUAL_SEATED and AUTO_ASSIGN_SEATED flows
// backed by VenueServiceClient RPCs.

/**
 * Core business logic for order lifecycle.
 *
 * <p>Design decisions:
 * <ul>
 *   <li>All state changes and outbox writes happen in a single {@code @Transactional} boundary
 *       to guarantee the outbox pattern (no event lost, no partial state).</li>
 *   <li>gRPC calls happen outside the transaction (network I/O should not hold a DB connection).
 *       Compensation is called synchronously on TX failure.</li>
 *   <li>Authorisation (ownership check) happens before any write.</li>
 *   <li>The transactional creation is delegated to {@link OrderTransactionService} (GA) or
 *       {@link SeatedOrderTransactionService} (seated) to avoid the Spring AOP self-invocation
 *       proxy bypass.</li>
 * </ul>
 */
@Service
public class OrderService {

    private static final Logger log = LoggerFactory.getLogger(OrderService.class);

    @Value("${order.expiration.minutes:15}")
    private int expirationMinutes;

    @PersistenceContext
    private EntityManager entityManager;

    private final OrderRepository orderRepository;
    private final OrderSeatRepository orderSeatRepository;
    private final OutboxRepository outboxRepository;
    private final TicketServiceClient ticketServiceClient;
    private final VenueServiceClient venueServiceClient;
    private final ObjectMapper objectMapper;
    private final OrderTransactionService orderTransactionService;
    private final SeatedOrderTransactionService seatedOrderTransactionService;
    private final MeterRegistry meterRegistry;
    private final TicketReplicaSync ticketReplicaSync;
    private final AbandonedPurchases abandonedPurchases;
    private final Duration paymentGrace;

    /**
     * venue-service keeps a seat reservation for the order lifetime plus this much
     * (see the {@code expirationMinutes + 1} reservation expiry below). The payment
     * grace must fit inside it, or an order kept open for a charge would outlive
     * its seats.
     */
    static final Duration RESERVATION_BUFFER = Duration.ofMinutes(1);

    /**
     * Kept free of the payment grace: the reservation's own expiry is computed slightly
     * before the order's, so the real buffer is a little under {@link #RESERVATION_BUFFER}.
     */
    static final Duration RESERVATION_SAFETY_MARGIN = Duration.ofSeconds(15);

    private static final String ABANDONED_MESSAGE =
            "This purchase was given up, so no order was made for it";

    private static final String SECTION_SOLD_OUT_MESSAGE =
            "Not enough seats are available in this section";

    private static final long MAX_PAYMENT_GRACE_SECONDS =
            RESERVATION_BUFFER.minus(RESERVATION_SAFETY_MARGIN).toSeconds();

    public OrderService(
            OrderRepository orderRepository,
            OrderSeatRepository orderSeatRepository,
            OutboxRepository outboxRepository,
            TicketServiceClient ticketServiceClient,
            VenueServiceClient venueServiceClient,
            ObjectMapper objectMapper,
            OrderTransactionService orderTransactionService,
            SeatedOrderTransactionService seatedOrderTransactionService,
            MeterRegistry meterRegistry,
            TicketReplicaSync ticketReplicaSync,
            AbandonedPurchases abandonedPurchases,
            @Value("${order.payment-grace-seconds:45}") long paymentGraceSeconds) {
        if (paymentGraceSeconds < 0 || paymentGraceSeconds > MAX_PAYMENT_GRACE_SECONDS) {
            throw new IllegalStateException("order.payment-grace-seconds must be between 0 and "
                    + MAX_PAYMENT_GRACE_SECONDS + " (the venue seat-reservation buffer past order expiry, minus a "
                    + RESERVATION_SAFETY_MARGIN.toSeconds() + " s safety margin), got "
                    + paymentGraceSeconds);
        }
        this.paymentGrace = Duration.ofSeconds(paymentGraceSeconds);
        this.orderRepository = orderRepository;
        this.orderSeatRepository = orderSeatRepository;
        this.outboxRepository = outboxRepository;
        this.ticketServiceClient = ticketServiceClient;
        this.venueServiceClient = venueServiceClient;
        this.objectMapper = objectMapper;
        this.orderTransactionService = orderTransactionService;
        this.seatedOrderTransactionService = seatedOrderTransactionService;
        this.meterRegistry = meterRegistry;
        this.ticketReplicaSync = ticketReplicaSync;
        this.abandonedPurchases = abandonedPurchases;
    }

    /**
     * Run a compensation release without letting its failure mask the original
     * business exception. If the release itself fails, the reservation is NOT
     * lost: ticket-service's quota reconciler (reconciler/quota_reconciler.go) and
     * venue-service's reservation sweeper (hold/reservation_sweeper.go, backed by
     * ReservationRepo.SweepExpiredReservations) reclaim reservations past their
     * {@code expiresAt}, each on a 5 min cadence (worst case ~21 min). We log loudly and count the failure so the condition
     * is alertable instead of silent.
     */
    private void compensate(String flow, UUID reservationId, Runnable release) {
        try {
            release.run();
        } catch (Exception compensationFailure) {
            log.error("Compensation FAILED — reservation {} (flow={}) will be reclaimed by the expiry sweep",
                    reservationId, flow, compensationFailure);
            meterRegistry.counter("order.compensation.failures", "flow", flow).increment();
        }
    }

    /**
     * A keyed create failed and no winning order exists, so the reservation stays held until
     * the expiry sweep (see keyedWinner). Counting it makes a burst of order-DB failures
     * during an on-sale visible as stranded inventory rather than apparent sell-outs.
     */
    private void keyedFailureUncompensated(String flow, UUID reservationId) {
        log.warn("Keyed create failed with no winning order — reservation {} (flow={}) stays held until the expiry sweep",
                reservationId, flow);
        meterRegistry.counter("order.keyed.uncompensated", "flow", flow).increment();
    }

    // ── Create (GA) ───────────────────────────────────────────────────────────

    /**
     * Create a new order for a ticket using the GA reservation flow.
     *
     * <p>Steps:
     * <ol>
     *   <li>Generate a reservationId (idempotency key).</li>
     *   <li>Call gRPC ReserveQuota on ticket-service BEFORE opening a DB transaction.</li>
     *   <li>If reservation succeeds, delegate to OrderTransactionService which atomically
     *       creates the order and outbox message within a single {@code @Transactional} boundary.</li>
     *   <li>If the DB transaction fails, immediately call ReleaseReservation as compensation.</li>
     * </ol>
     */
    public OrderResponse createOrder(UUID userId, CreateOrderRequest request) {
        return createOrder(userId, request, null).order();
    }

    /**
     * as {@link #createOrder(UUID, CreateOrderRequest)}, but with an optional
     * {@code Idempotency-Key}. With a key the reservationId is derived from (user, key), a
     * retry replays the existing order, and a concurrent duplicate collapses onto the winner.
     */
    public CreateOrderResult createOrder(UUID userId, CreateOrderRequest request, String idempotencyKey) {
        UUID ticketId = request.getTicketId();
        int quantity = request.getQuantity();
        UUID reservationId = UUID.randomUUID();
        String fingerprint = null;
        if (idempotencyKey != null) {
            IdempotencyKeys.requireValid(idempotencyKey);
            reservationId = IdempotencyKeys.reservationId(userId, idempotencyKey);
            fingerprint = IdempotencyKeys.fingerprint(objectMapper, request);
            Optional<OrderResponse> replay = findReplay(userId, reservationId, fingerprint);
            if (replay.isPresent()) {
                return new CreateOrderResult(replay.get(), true);
            }
            // Only to take no places for it: the database refuses its order anyway.
            if (abandonedPurchases.contains(reservationId)) {
                throw new ConflictException(ABANDONED_MESSAGE);
            }
        }
        final UUID resId = reservationId;

        // Set reservation expiry to order expiry + a small buffer so that ticket-service's
        // expiry worker does not reclaim the reservation before the order TX commits.
        Instant reservationExpiresAt = Instant.now().plus(expirationMinutes + 1, ChronoUnit.MINUTES);

        // Step 1: reserve quota outside the DB transaction (network I/O must not hold a
        // connection).  This is the authoritative availability check — no Redisson lock needed.
        ReserveQuotaResponse reserveResponse;
        try {
            reserveResponse = ticketServiceClient.reserveQuota(
                    ticketId.toString(), resId, userId, quantity, reservationExpiresAt);
        } catch (ReservationReleasedException e) {
            // Same handling as the seated path: a random (unkeyed) id can never hit this.
            throw new IdempotencyKeyExhaustedException();
        } catch (ResponseStatusException refused) {
            return winnerOrThrow(userId, resId, fingerprint, refused);
        }

        // Before the transaction (a remote call): the copy gets the ticket's current state.
        ticketReplicaSync.refresh(ticketId);

        // Step 2: create order + outbox in a single DB transaction.
        try {
            requireInTime(idempotencyKey, reservationExpiresAt);
            return new CreateOrderResult(orderTransactionService.createOrderTransactional(
                    userId, ticketId, reserveResponse, resId, quantity, fingerprint), false);
        } catch (Exception e) {
            if (idempotencyKey != null) {
                Optional<CreateOrderResult> winner = keyedWinner(userId, resId, fingerprint);
                if (winner.isPresent()) {
                    return winner.get();
                }
                if (!(e instanceof OrderTotalTooHighException) && !isAbandoned(resId)) {
                    keyedFailureUncompensated("ga", resId);
                    throw e; // a keyed request keeps its reservation, see keyedWinner
                }
            }
            // Compensation: release the reservation so inventory is returned immediately.
            log.error("Order TX failed after successful ReserveQuota — compensating reservationId={} ticketId={}",
                    resId, ticketId, e);
            compensate("ga", resId,
                    () -> ticketServiceClient.releaseReservation(resId, "COMPENSATION"));
            throwIfAbandoned(idempotencyKey, resId);
            throw e;
        }
    }

    // ── Create (Seated) ───────────────────────────────────────────────────────

    /**
     * Create a new order using the seated reservation flow.
     *
     * <p>Supports two sub-flows:
     * <ul>
     *   <li><b>MANUAL_SEATED</b> — client specifies exact seatIds it has held; calls
     *       {@code ReserveHeldSeats} on venue-service.</li>
     *   <li><b>AUTO_ASSIGN_SEATED</b> — client specifies a sectionId and quantity; calls
     *       {@code AutoAssignAndReserve} on venue-service which picks the best seats.</li>
     * </ul>
     *
     * <p>WS4: validates that the order type matches the plan's assignment mode.
     * The seller's mode choice is inviolable — buyers cannot override it.
     *
     * <p>If the gRPC call succeeds but the DB transaction fails, a best-effort compensation
     * call to {@code ReleaseSeatReservation} is made so seats are not held indefinitely.
     */
    public OrderResponse createSeatedOrder(UUID userId, CreateOrderRequest request) {
        return createSeatedOrder(userId, request, null).order();
    }

    /** as {@link #createSeatedOrder(UUID, CreateOrderRequest)}, with an optional {@code Idempotency-Key}. */
    public CreateOrderResult createSeatedOrder(UUID userId, CreateOrderRequest request, String idempotencyKey) {
        request.validate();

        UUID ticketId = request.getTicketId();
        int quantity = request.getQuantity();
        OrderType orderType = request.determineOrderType();

        UUID reservationId = UUID.randomUUID();
        String fingerprint = null;
        if (idempotencyKey != null) {
            IdempotencyKeys.requireValid(idempotencyKey);
            reservationId = IdempotencyKeys.reservationId(userId, idempotencyKey);
            fingerprint = IdempotencyKeys.fingerprint(objectMapper, request);
            Optional<OrderResponse> replay = findReplay(userId, reservationId, fingerprint);
            if (replay.isPresent()) {
                return new CreateOrderResult(replay.get(), true);
            }
            // Only to take no places for it: the database refuses its order anyway.
            if (abandonedPurchases.contains(reservationId)) {
                throw new ConflictException(ABANDONED_MESSAGE);
            }
        }
        final UUID resId = reservationId;
        final String fp = fingerprint;
        Instant reservationExpiresAt = Instant.now().plus(expirationMinutes + 1, ChronoUnit.MINUTES);

        // WS4: Fetch plan and validate assignment mode matches the order type.
        String planId = request.getPlanId();
        if (planId == null || orderType == OrderType.GA) {
            throw new BadRequestException("A seated order requires a seating plan and seats or a section");
        }
        var planResponse = venueServiceClient.getSeatingPlan(planId);
        String assignmentMode = planResponse.getAssignmentMode();

        if ("auto".equals(assignmentMode) && orderType == OrderType.MANUAL_SEATED) {
            throw new BadRequestException(
                    "This seating plan uses automatic assignment. Do not provide explicit seat IDs.");
        }

        if ("manual".equals(assignmentMode) && orderType == OrderType.AUTO_ASSIGN_SEATED) {
            throw new BadRequestException(
                    "This seating plan requires manual seat selection. Use the manual flow with specific seat IDs.");
        }

        if (!"auto".equals(assignmentMode) && !"manual".equals(assignmentMode)) {
            throw new BadRequestException("Unknown seating plan assignment mode");
        }
        if (!planId.equals(planResponse.getPlanId()) || !ticketId.toString().equals(planResponse.getTicketId())) {
            throw new BadRequestException("Seating plan does not belong to this ticket");
        }
        // Only venue-service can atomically verify an existing manual hold during a pause.
        boolean checkHeldSeats = orderType == OrderType.MANUAL_SEATED && "inactive".equals(planResponse.getStatus());
        if (!"active".equals(planResponse.getStatus()) && !checkHeldSeats) {
            throw new ConflictException("Seating plan is not active");
        }

        // A ticket can replace an inactive plan. Check the reverse link too, using
        // the same snapshot we use for the order copy, before reserving any seats.
        GetTicketResponse snapshot;
        try {
            snapshot = ticketServiceClient.getTicket(ticketId);
        } catch (StatusRuntimeException e) {
            if (e.getStatus().getCode() == Status.Code.NOT_FOUND) {
                throw new NotFoundException("Ticket not found");
            }
            throw new ResponseStatusException(HttpStatus.SERVICE_UNAVAILABLE, "Cannot verify seating plan", e);
        }
        if (!ticketId.toString().equals(snapshot.getTicketId()) || !planId.equals(snapshot.getSeatingPlanId())) {
            throw new BadRequestException("Seating plan is not attached to this ticket");
        }
        ticketReplicaSync.applySnapshot(ticketId, snapshot);

        if (orderType == OrderType.MANUAL_SEATED) {
            List<String> seatIds = request.getSeatIds();

            ReserveHeldSeatsResponse reserveResponse;
            try {
                reserveResponse = venueServiceClient.reserveHeldSeats(
                        planId, ticketId.toString(), resId, userId, seatIds, reservationExpiresAt);
            } catch (ReservationReleasedException e) {
                throw new IdempotencyKeyExhaustedException();
            } catch (ResponseStatusException refused) {
                return winnerOrThrow(userId, resId, fp, refused);
            }

            if (!reserveResponse.getSuccess()) {
                List<String> unavailable = reserveResponse.getUnavailableSeatIdsList();
                return winnerOrThrow(userId, resId, fp,
                        new ConflictException("Some seats are no longer available: " + unavailable));
            }

            try {
                requireInTime(idempotencyKey, reservationExpiresAt);
                return new CreateOrderResult(seatedOrderTransactionService.createSeatedOrderTransactional(
                        userId, ticketId, UUID.fromString(planId),
                        resId, quantity, reserveResponse.getSeatsList(),
                        OrderType.MANUAL_SEATED, null, fp), false);
            } catch (Exception e) {
                if (idempotencyKey != null) {
                    Optional<CreateOrderResult> winner = keyedWinner(userId, resId, fp);
                    if (winner.isPresent()) {
                        return winner.get();
                    }
                    if (!(e instanceof OrderTotalTooHighException) && !isAbandoned(resId)) {
                        keyedFailureUncompensated("seated_manual", resId);
                        throw e; // a keyed request keeps its reservation, see keyedWinner
                    }
                }
                log.error("Seated order TX failed after ReserveHeldSeats — compensating "
                        + "reservationId={} ticketId={}", resId, ticketId, e);
                compensate("seated_manual", resId,
                        () -> venueServiceClient.releaseSeatReservation(resId, "COMPENSATION"));
                throwIfAbandoned(idempotencyKey, resId);
                throw e;
            }
        }

        // AUTO_ASSIGN_SEATED
        String sectionId = request.getSectionId();

        AutoAssignAndReserveResponse assignResponse;
        try {
            assignResponse = venueServiceClient.autoAssignAndReserve(
                    planId, ticketId.toString(), sectionId, resId, userId,
                    quantity, reservationExpiresAt);
        } catch (ReservationReleasedException e) {
            throw new IdempotencyKeyExhaustedException();
        } catch (ResponseStatusException refused) {
            return winnerOrThrow(userId, resId, fp, refused);
        }

        if (!assignResponse.getSuccess()) {
            // Nothing was reserved for this request, so there is nothing to release.
            return winnerOrThrow(userId, resId, fp, new ConflictException(SECTION_SOLD_OUT_MESSAGE));
        }

        try {
            // Checked inside the try: a reservation exists, so the rules below for
            // releasing it (or, for a keyed request, not releasing it) apply.
            if (assignResponse.getSeatsCount() != quantity) {
                log.error("AutoAssignAndReserve returned {} seats for a quantity of {} "
                        + "reservationId={} ticketId={}",
                        assignResponse.getSeatsCount(), quantity, resId, ticketId);
                throw new ConflictException(SECTION_SOLD_OUT_MESSAGE);
            }
            requireInTime(idempotencyKey, reservationExpiresAt);
            return new CreateOrderResult(seatedOrderTransactionService.createSeatedOrderTransactional(
                    userId, ticketId, UUID.fromString(planId),
                    resId, quantity, assignResponse.getSeatsList(),
                    OrderType.AUTO_ASSIGN_SEATED, UUID.fromString(sectionId), fp), false);
        } catch (Exception e) {
            if (idempotencyKey != null) {
                Optional<CreateOrderResult> winner = keyedWinner(userId, resId, fp);
                if (winner.isPresent()) {
                    return winner.get();
                }
                if (!(e instanceof OrderTotalTooHighException) && !isAbandoned(resId)) {
                    keyedFailureUncompensated("seated_auto", resId);
                    throw e; // a keyed request keeps its reservation, see keyedWinner
                }
            }
            log.error("Seated order TX failed after AutoAssignAndReserve — compensating "
                    + "reservationId={} ticketId={}", resId, ticketId, e);
            compensate("seated_auto", resId,
                    () -> venueServiceClient.releaseSeatReservation(resId, "COMPENSATION"));
            throwIfAbandoned(idempotencyKey, resId);
            throw e;
        }
    }

    // ── Idempotency ─────────────────────────────────────────────────────

    /**
     * Existing order for a derived reservationId: same fingerprint is a replay, a different
     * one is key reuse.
     */
    private Optional<OrderResponse> findReplay(UUID userId, UUID reservationId, String fingerprint) {
        return orderRepository.findByReservationIdAndUserId(reservationId, userId).map(order -> {
            if (!fingerprint.equals(order.getRequestFingerprint())) {
                throw new IdempotencyKeyReusedException();
            }
            List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(order.getId());
            // Such an order was written without its seats (a refusal taken for success).
            // Answering with it would report a purchase that has no reservation behind it.
            if (order.getOrderType() == OrderType.AUTO_ASSIGN_SEATED && seats.size() != order.getQuantity()) {
                log.error("Order {} has {} seats for a quantity of {} — not replaying it",
                        order.getId(), seats.size(), order.getQuantity());
                throw new ConflictException("Order " + order.getId() + " for this Idempotency-Key has no "
                        + "valid seat assignment. Cancel it if it is still open and retry with a new key.");
            }
            return OrderResponse.from(order, seats);
        });
    }

    /**
     * The reserve step refused. A request with the same key may have committed its order since
     * {@link #findReplay} looked, and what was refused here is then what that order holds: the
     * seats, or the buyer's limit. Answer with the order, not the refusal.
     *
     * @param fingerprint null for a request without a key, which is simply refused
     */
    private CreateOrderResult winnerOrThrow(UUID userId, UUID reservationId, String fingerprint,
                                            RuntimeException refusal) {
        if (fingerprint != null) {
            Optional<CreateOrderResult> winner = keyedWinner(userId, reservationId, fingerprint);
            if (winner.isPresent()) {
                return winner.get();
            }
        }
        throw refusal;
    }

    /**
     * A keyed create failed after a successful reserve. The reservation is shared by every
     * request with this key (same derived id), so releasing it could strand a sibling's
     * committed order (oversell): a keyed request does not compensate. Instead return the
     * winning order if there is one; the caller rethrows the original failure otherwise.
     *
     * <p>One failure does compensate: a refused total ({@link OrderTotalTooHighException}).
     * A retry with the key is then answered as exhausted. For seats no sibling can be
     * stranded: venue-service answers each request with the prices stored on the reservation,
     * so all of them are refused. ticket-service answers a repeated GA reservation with the
     * ticket's price now, so after a reprice between two such requests one can be refused here
     * while the other commits its order. Nothing is oversold: a released reservation cannot be
     * finalized, so if that order is paid it is refunded, see {@link #markComplete}.
     *
     * <p>Cost: a failed keyed order holds its quota until the reservation expires, unless the
     * buyer gives the purchase up first (see PurchaseAbandonment). The expiry
     * is order.expiration.minutes + 1 (default 16 min, set in this class); ticket-service
     * reclaims it on its next reconciler sweep (reconciler/quota_reconciler.go, 5 min
     * interval), so up to ~21 min. venue-service stores the same expiresAt on the seat
     * reservation and reclaims it via hold/reservation_sweeper.go
     * (ReservationRepo.SweepExpiredReservations, 5 min interval), also up to ~21 min.
     */
    private Optional<CreateOrderResult> keyedWinner(UUID userId, UUID reservationId, String fingerprint) {
        try {
            Optional<OrderResponse> winner = findReplay(userId, reservationId, fingerprint);
            if (winner.isPresent()) {
                return Optional.of(new CreateOrderResult(winner.get(), true));
            }
        } catch (IdempotencyKeyReusedException | ConflictException refused) {
            throw refused;
        } catch (RuntimeException lookupFailure) {
            log.warn("Winner lookup failed after keyed create failure — surfacing original error "
                    + "reservationId={} lookupError={}", reservationId, lookupFailure.toString());
        }
        return Optional.empty();
    }

    /**
     * A keyed request saves its order within its reservation's lifetime or not at all.
     * That bounds how long a request can still be running, and so how long a given-up
     * purchase must be remembered.
     */
    private void requireInTime(String idempotencyKey, Instant reservationExpiresAt) {
        if (idempotencyKey != null && Instant.now().isAfter(reservationExpiresAt)) {
            throw new ConflictException("This purchase took too long, so no order was made for it");
        }
    }

    /**
     * Whether no request with this key can save an order any more. Its reservation
     * then has no sibling to strand and is released. A failed lookup says no.
     */
    private boolean isAbandoned(UUID reservationId) {
        try {
            return abandonedPurchases.contains(reservationId);
        } catch (RuntimeException lookupFailure) {
            log.warn("Abandoned-purchase lookup failed reservationId={} lookupError={}",
                    reservationId, lookupFailure.toString());
            return false;
        }
    }

    /** Says why the order could not be saved, rather than passing on the database's refusal. */
    private void throwIfAbandoned(String idempotencyKey, UUID reservationId) {
        if (idempotencyKey != null && isAbandoned(reservationId)) {
            throw new ConflictException(ABANDONED_MESSAGE);
        }
    }

    // ── Read ──────────────────────────────────────────────────────────────────

    @Transactional(readOnly = true)
    public OrderResponse findById(UUID orderId) {
        return orderRepository.findByIdWithTicket(orderId)
                .map(order -> {
                    List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(orderId);
                    return OrderResponse.from(order, seats);
                })
                .orElse(null);
    }

    /**
     * Batch-load orders by a list of IDs in a single DB round-trip.
     *
     * <p>Used by the federation entity fetcher to avoid N+1 queries when Apollo
     * Router resolves a batch of {@code Order} entity references.  The returned
     * map preserves lookup by ID so the caller can fan results back in the order
     * the representations were received.
     *
     * @param orderIds list of order UUIDs to fetch
     * @return map from UUID → OrderResponse; missing orders are absent from the map
     */
    @Transactional(readOnly = true)
    public java.util.Map<UUID, OrderResponse> findByIds(List<UUID> orderIds) {
        // JpaRepository.findAllById issues a single WHERE id IN (...) query.
        List<Order> orders = orderRepository.findAllById(orderIds);
        java.util.Map<UUID, OrderResponse> result = new java.util.HashMap<>(orders.size());
        for (Order order : orders) {
            List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(order.getId());
            result.put(order.getId(), OrderResponse.from(order, seats));
        }
        return result;
    }

    /**
     * Returns the order. payment-service reads it here before charging, so a payable
     * order whose payment window has closed is expired on the spot rather than waiting
     * for the sweep: its seats may already be released, and a charge now would only be
     * refunded. Not read-only for that reason.
     *
     * <p>The order read here is detached before expiring it, so the lock query in
     * expireOrder loads the row fresh. Otherwise a payment that completed after this
     * read would be hidden behind the stale managed copy and cancelled. The response
     * is built from the row as expireOrder left it.
     */
    @Transactional
    public OrderResponse getOrder(UUID orderId, UUID userId) {
        Order order = orderRepository.findByIdWithTicket(orderId)
                .orElseThrow(() -> new NotFoundException("Order not found: " + orderId));
        if (!order.getUserId().equals(userId)) {
            throw new ForbiddenException("You do not own this order");
        }
        if (!order.isTerminal() && !order.getExpiresAt().plus(paymentGrace).isAfter(OffsetDateTime.now())) {
            entityManager.detach(order);
            expireOrder(orderId);
            order = orderRepository.findByIdWithTicket(orderId)
                    .orElseThrow(() -> new NotFoundException("Order not found: " + orderId));
        }
        List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(orderId);
        return OrderResponse.from(order, seats);
    }

    @Transactional(readOnly = true)
    public List<OrderResponse> listOrders(UUID userId) {
        return orderRepository.findAllByUserIdWithTicket(userId)
                .stream()
                .map(order -> {
                    List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(order.getId());
                    return OrderResponse.from(order, seats);
                })
                .collect(Collectors.toList());
    }

    @Transactional(readOnly = true)
    public RefundEligibilityResponse refundEligibility(UUID orderId, UUID userId) {
        Order order = orderRepository.findByIdWithTicket(orderId).orElse(null);
        if (order == null) {
            return null;
        }
        if (!order.getUserId().equals(userId)) {
            return new RefundEligibilityResponse(order.getId(), false, "NOT_OWNER", 0, null);
        }
        if (order.getStatus() != OrderStatus.COMPLETE || order.getRefundedAt() != null) {
            return new RefundEligibilityResponse(order.getId(), false, "WRONG_STATE", 0, null);
        }

        OffsetDateTime startsAt = order.getTicket().getStartsAt();
        if (startsAt == null) {
            return new RefundEligibilityResponse(order.getId(), false, "PAST_CUTOFF", 0, null);
        }
        OffsetDateTime cutoffAt = startsAt.minusHours(24);
        if (!OffsetDateTime.now().isBefore(cutoffAt)) {
            return new RefundEligibilityResponse(
                    order.getId(),
                    false,
                    "PAST_CUTOFF",
                    0,
                    cutoffAt.toInstant().toString()
            );
        }

        return new RefundEligibilityResponse(
                order.getId(),
                true,
                null,
                // What payment-service refunds is what it captured, never a current price.
                order.getCapturedAmount(),
                cutoffAt.toInstant().toString()
        );
    }

    // ── Cancel ────────────────────────────────────────────────────────────────

    @Transactional
    public OrderResponse cancelOrder(UUID orderId, UUID userId) {
        Order order = orderRepository.findByIdWithTicket(orderId)
                .orElseThrow(() -> new NotFoundException("Order not found: " + orderId));
        if (!order.getUserId().equals(userId)) {
            throw new ForbiddenException("You do not own this order");
        }
        if (order.isTerminal()) {
            throw new BadRequestException("Order is already in a terminal state: " + order.getStatus());
        }

        order.setStatus(OrderStatus.CANCELLED);
        order.setCancelReason(CancelReason.CANCELLED_BY_USER);
        orderRepository.save(order);

        List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(orderId);
        writeOutbox("orders.order.cancelled", order.getId().toString(),
                buildCancelledEventWithSeats(order, seats));

        log.info("Order cancelled orderId={} userId={}", orderId, userId);
        return OrderResponse.from(order, seats);
    }

    // ── Internal state transitions (called by Kafka consumers) ───────────────

    /**
     * Mark an order as AWAITING_PAYMENT (called when expiration timer starts).
     * No-op if the order is already terminal.
     */
    @Transactional
    public void markAwaitingPayment(UUID orderId) {
        orderRepository.findByIdWithTicket(orderId).ifPresent(order -> {
            if (!order.isTerminal() && order.getStatus() == OrderStatus.CREATED) {
                order.setStatus(OrderStatus.AWAITING_PAYMENT);
                orderRepository.save(order);
                log.info("Order moved to AWAITING_PAYMENT orderId={}", orderId);
            }
        });
    }

    /** Unexpected open orders must be retried and dead-lettered without a version change. */
    @Transactional
    public void markRefunded(RefundCompleted refund) {
        Order order = orderRepository.findByIdWithTicketForUpdate(refund.orderId())
                .orElseThrow(() -> new IllegalArgumentException("Unknown refund order"));
        if (order.getStatus() == OrderStatus.CANCELLED) {
            return;
        }
        if (order.getStatus() != OrderStatus.COMPLETE) {
            throw new IllegalArgumentException("Refund requires a completed order");
        }
        if (!order.getUserId().equals(refund.userId())) {
            throw new IllegalArgumentException("Refund owner mismatch");
        }
        if (order.getCapturedPaymentId() != null && !order.getCapturedPaymentId().equals(refund.paymentId())) {
            throw new IllegalArgumentException("Refund payment mismatch");
        }
        if (order.getRefundedAt() != null) {
            if (!order.getRefundPaymentId().equals(refund.paymentId())
                    || !order.getRefundId().equals(refund.refundId())) {
                throw new IllegalArgumentException("Conflicting refund identity");
            }
            return;
        }
        order.recordRefund(refund.paymentId(), refund.refundId(), refund.amount(), refund.time());
        warnIfAmountsDiffer(order);
        orderRepository.save(order);
        List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(order.getId());
        writeOutbox(OrderRefundedEvent.TOPIC, order.getId().toString(), OrderRefundedEvent.from(order, seats));
    }

    private void warnIfAmountsDiffer(Order order) {
        if (order.getRefundedAt() != null && order.getCapturedAmount() != null
                && !order.getCapturedAmount().equals(order.getRefundAmount())) {
            log.warn("Refund differs from capture orderId={} refundId={}", order.getId(), order.getRefundId());
        }
    }

    @Transactional
    public void markComplete(UUID orderId, Integer capturedAmount) {
        markComplete(orderId, capturedAmount, null);
    }

    /**
     * Settle an order after its payment was captured.
     *
     * <p>A payable order is completed only once its reservation is finalized (SOLD),
     * so a paid order is never COMPLETE without its tickets. When it can't be
     * fulfilled — it was already cancelled, or its reservation was released — the
     * order ends CANCELLED with {@link CancelReason#UNFULFILLABLE_REFUNDED} and
     * {@code orders.order.unfulfillable} is emitted so payment-service refunds the
     * charge. A failed finalize call (service down, timeout) is thrown so the Kafka
     * retry handles it: being unreachable is not proof the reservation is gone, and
     * refunding on it would cancel orders that could still be fulfilled.
     *
     * <p>The order row is locked for the whole decision so an expiry can't cancel
     * it after the reservation is finalized. Idempotent: a COMPLETE order, or one
     * already marked unfulfillable, is left alone. A compatible replay can fill in
     * the missing payment ID or captured amount of a COMPLETE order.
     *
     * @param capturedAmount amount charged in minor units, null if the event has none
     */
    @Transactional
    public void markComplete(UUID orderId, Integer capturedAmount, UUID paymentId) {
        orderRepository.findByIdWithTicketForUpdate(orderId).ifPresent(order -> {
            if (order.getStatus() == OrderStatus.COMPLETE) {
                UUID knownPayment = order.getCapturedPaymentId() != null
                        ? order.getCapturedPaymentId() : order.getRefundPaymentId();
                if (paymentId != null && knownPayment != null && !paymentId.equals(knownPayment)) {
                    throw new IllegalArgumentException("Conflicting capture identity");
                }
                if (order.getCapturedPaymentId() == null && paymentId != null) {
                    order.setCapturedPaymentId(paymentId);
                }
                if (order.getCapturedAmount() == null && capturedAmount != null) {
                    order.setCapturedAmount(capturedAmount);
                    warnIfAmountsDiffer(order);
                    orderRepository.save(order);
                }
                return;
            }
            if (order.getCancelReason() == CancelReason.UNFULFILLABLE_REFUNDED) {
                return;
            }
            order.setCapturedPaymentId(paymentId);
            order.setCapturedAmount(capturedAmount);
            if (!order.isAwaitingPayment()) {
                markUnfulfillable(order, "ORDER_CANCELLED");
                return;
            }
            if (!finalizeReservation(order)) {
                order.setStatus(OrderStatus.CANCELLED);
                List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(orderId);
                writeOutbox("orders.order.cancelled", order.getId().toString(),
                        buildCancelledEventWithSeats(order, seats));
                markUnfulfillable(order, "RESERVATION_RELEASED");
                return;
            }

            order.setStatus(OrderStatus.COMPLETE);
            orderRepository.save(order);

            List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(orderId);
            List<String> seatIds = seats.stream()
                    .map(s -> s.getSeatId().toString())
                    .collect(Collectors.toList());

            writeOutbox("orders.order.completed", order.getId().toString(),
                    new OrderCompletedEvent(
                            order.getId().toString(),
                            order.getUserId().toString(),
                            order.getTicket().getId().toString(),
                            order.getReservationId() != null ? order.getReservationId().toString() : null,
                            order.getQuantity(),
                            order.getVersion(),
                            seatIds.isEmpty() ? null : seatIds
                    ));

            log.info("Order completed orderId={} reservationId={} orderType={}",
                    orderId, order.getReservationId(), order.getOrderType());
        });
    }

    /**
     * Finalizes the order's reservation with its owner (venue-service for seats,
     * ticket-service for GA). Returns false when the reservation is gone. Orders
     * without a reservation predate reservations and have nothing to finalize.
     */
    private boolean finalizeReservation(Order order) {
        if (order.getReservationId() == null) {
            return true;
        }
        String id = order.getId().toString();
        return order.getOrderType() == OrderType.GA
                ? ticketServiceClient.finalizeReservation(order.getReservationId(), id)
                : venueServiceClient.finalizeSeatReservation(order.getReservationId(), id);
    }

    private void markUnfulfillable(Order order, String reason) {
        order.setCancelReason(CancelReason.UNFULFILLABLE_REFUNDED);
        orderRepository.save(order);
        writeOutbox("orders.order.unfulfillable", order.getId().toString(),
                new OrderUnfulfillableEvent(
                        order.getId().toString(), order.getUserId().toString(), reason));
        log.warn("Payment captured for an order that cannot be fulfilled orderId={} reason={}",
                order.getId(), reason);
    }

    /**
     * Cancel an order after a payment failure event from payment-service.
     *
     * <p>Idempotent: only non-terminal payable orders are cancelled. This mirrors the
     * expiration-driven cancellation path but is triggered explicitly by payment failure.
     */
    @Transactional
    public void markPaymentFailed(UUID orderId) {
        orderRepository.findByIdWithTicket(orderId).ifPresent(order -> {
            if (order.isAwaitingPayment() && !order.isTerminal()) {
                order.setStatus(OrderStatus.CANCELLED);
                order.setCancelReason(CancelReason.PAYMENT_FAILED);
                orderRepository.save(order);

                List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(orderId);
                writeOutbox("orders.order.cancelled", order.getId().toString(),
                        buildCancelledEventWithSeats(order, seats));

                log.info("Order cancelled after payment failure orderId={} reservationId={} orderType={}",
                        orderId, order.getReservationId(), order.getOrderType());
            }
        });
    }

    /**
     * Cancel an order due to expiration (called by ExpirationEventConsumer).
     * Emits an outbox cancellation event so other services react.
     *
     * <p>An AWAITING_PAYMENT order is left open until the payment grace period after
     * its expiry has passed: the buyer may be mid 3-D Secure, and cancelling then would
     * refund a payment that could have succeeded. (The payment-initiated event fires
     * when the payment form loads, not on submit, so the grace is anchored on the
     * order's expiry.) Nothing re-delivers the Kafka event, so OrderExpirySweepJob
     * picks the order up again once the grace has passed. CREATED orders expire at
     * their deadline.
     *
     * <p>The row is locked, like markComplete, so an expiry can't cancel an order
     * while a capture is completing it (and the grace decision reads a settled row).
     */
    @Transactional
    public void expireOrder(UUID orderId) {
        orderRepository.findByIdWithTicketForUpdate(orderId).ifPresent(order -> {
            if (!order.isTerminal()) {
                if (isInPaymentGrace(order)) {
                    log.info("Order expiry deferred, payment may be in flight orderId={} expiresAt={}",
                            orderId, order.getExpiresAt());
                    return;
                }
                order.setStatus(OrderStatus.CANCELLED);
                order.setCancelReason(CancelReason.EXPIRED);
                orderRepository.save(order);

                List<OrderSeat> seats = orderSeatRepository.findAllByOrderId(orderId);
                writeOutbox("orders.order.cancelled", order.getId().toString(),
                        buildCancelledEventWithSeats(order, seats));

                log.info("Order expired orderId={}", orderId);
            }
        });
    }

    // ── Helpers ───────────────────────────────────────────────────────────────

    private boolean isInPaymentGrace(Order order) {
        return order.getStatus() == OrderStatus.AWAITING_PAYMENT
                && order.getExpiresAt().plus(paymentGrace).isAfter(OffsetDateTime.now());
    }

    private OrderCancelledEvent buildCancelledEventWithSeats(Order order, List<OrderSeat> seats) {
        List<String> seatIds = seats.stream()
                .map(s -> s.getSeatId().toString())
                .collect(Collectors.toList());

        if (order.getReservationId() != null) {
            // GA and seated paths — include reservationId so consumers can release appropriately
            return new OrderCancelledEvent(
                    order.getId().toString(),
                    order.getUserId().toString(),
                    order.getTicket().getId().toString(),
                    order.getReservationId().toString(),
                    order.getQuantity(),
                    order.getVersion(),
                    seatIds.isEmpty() ? null : seatIds
            );
        }

        // Legacy path — no reservationId; ticket-service falls back to ReleaseTicket
        return new OrderCancelledEvent(
                order.getId().toString(),
                order.getUserId().toString(),
                order.getTicket().getId().toString(),
                order.getVersion()
        );
    }

    private void writeOutbox(String topic, String partitionKey, Object payload) {
        try {
            String json = objectMapper.writeValueAsString(payload);
            outboxRepository.save(new OutboxMessage(
                    topic,
                    json,
                    partitionKey,
                    KafkaTraceContext.captureCurrentTraceHeaders()
            ));
        } catch (JacksonException e) {
            // This should never happen for our simple POJOs — treat as programmer error
            throw new IllegalStateException("Failed to serialise outbox payload", e);
        }
    }
}
