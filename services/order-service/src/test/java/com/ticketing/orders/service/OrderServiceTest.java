package com.ticketing.orders.service;

import tools.jackson.databind.ObjectMapper;
import com.ticketing.orders.dto.CreateOrderRequest;
import com.ticketing.orders.dto.OrderResponse;
import com.ticketing.orders.dto.RefundEligibilityResponse;
import com.ticketing.orders.entity.CancelReason;
import com.ticketing.orders.entity.Order;
import com.ticketing.orders.entity.OrderSeat;
import com.ticketing.orders.entity.OrderStatus;
import com.ticketing.orders.entity.OrderTicket;
import com.ticketing.orders.entity.OrderType;
import com.ticketing.orders.entity.OutboxMessage;
import com.ticketing.orders.event.RefundCompleted;
import com.ticketing.orders.exception.BadRequestException;
import com.ticketing.orders.exception.ConflictException;
import com.ticketing.orders.exception.ForbiddenException;
import com.ticketing.orders.exception.NotFoundException;
import com.ticketing.orders.exception.OrderTotalTooHighException;
import com.ticketing.orders.grpc.AutoAssignAndReserveResponse;
import com.ticketing.orders.grpc.GetSeatingPlanResponse;
import com.ticketing.orders.grpc.GetTicketResponse;
import com.ticketing.orders.grpc.ReserveHeldSeatsResponse;
import com.ticketing.orders.grpc.ReserveQuotaResponse;
import com.ticketing.orders.grpc.SeatDetail;
import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.grpc.VenueServiceClient;
import com.ticketing.orders.kafka.PaymentEventConsumer;
import com.ticketing.orders.repository.OrderRepository;
import com.ticketing.orders.repository.OrderSeatRepository;
import com.ticketing.orders.repository.OrderTicketRepository;
import com.ticketing.orders.repository.OutboxRepository;
import io.grpc.Status;
import io.grpc.StatusRuntimeException;
import io.micrometer.core.instrument.simple.SimpleMeterRegistry;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
import org.junit.jupiter.params.provider.ValueSource;
import org.mockito.ArgumentCaptor;
import org.mockito.Mock;
import org.mockito.junit.jupiter.MockitoExtension;
import org.mockito.junit.jupiter.MockitoSettings;
import org.mockito.quality.Strictness;
import org.springframework.kafka.support.Acknowledgment;
import org.springframework.test.util.ReflectionTestUtils;

import java.math.BigDecimal;
import java.time.Instant;
import java.time.OffsetDateTime;
import java.util.Collections;
import java.util.List;
import java.util.Optional;
import java.util.UUID;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.assertj.core.api.Assertions.within;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyInt;
import static org.mockito.ArgumentMatchers.anyList;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.atLeastOnce;
import static org.mockito.Mockito.doThrow;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

/**
 * Unit tests for {@link OrderService} and {@link OrderTransactionService}.
 *
 * Redisson distributed lock removed. Order creation now uses
 * ReserveQuota gRPC call (GA reservation path). Tests verify:
 * - reserveQuota is called and order is saved on success
 * - compensation (releaseReservation) is called when the DB transaction fails
 * - gRPC errors propagate without compensation
 */
@ExtendWith(MockitoExtension.class)
@MockitoSettings(strictness = Strictness.LENIENT)
class OrderServiceTest {

    @Mock jakarta.persistence.EntityManager entityManager;
    @Mock OrderRepository orderRepository;
    @Mock OrderSeatRepository orderSeatRepository;
    @Mock OrderTicketRepository orderTicketRepository;
    @Mock OutboxRepository outboxRepository;
    @Mock TicketServiceClient ticketServiceClient;
    @Mock VenueServiceClient venueServiceClient;
    @Mock TicketReplicaSync ticketReplicaSync;
    @Mock com.ticketing.orders.repository.AbandonedPurchases abandonedPurchases;

    // The two collaborating services — constructed manually so we can wire them together
    private OrderTransactionService orderTransactionService;
    private SeatedOrderTransactionService seatedOrderTransactionService;
    private OrderService orderService;
    private SimpleMeterRegistry meterRegistry;

    private final UUID userId   = UUID.randomUUID();
    private final UUID ticketId = UUID.randomUUID();
    private final UUID orderId  = UUID.randomUUID();

    private OrderTicket ticket;

    @BeforeEach
    void setUp() {
        ObjectMapper objectMapper = new ObjectMapper();

        orderTransactionService = new OrderTransactionService(
                orderRepository, orderTicketRepository, outboxRepository, objectMapper);
        ReflectionTestUtils.setField(orderTransactionService, "expirationMinutes", 15);

        seatedOrderTransactionService = new SeatedOrderTransactionService(
                orderRepository, orderTicketRepository, orderSeatRepository, outboxRepository,
                objectMapper);
        ReflectionTestUtils.setField(seatedOrderTransactionService, "expirationMinutes", 15);

        meterRegistry = new SimpleMeterRegistry();
        orderService = new OrderService(
                orderRepository, orderSeatRepository, outboxRepository, ticketServiceClient,
                venueServiceClient, objectMapper, orderTransactionService,
                seatedOrderTransactionService, meterRegistry, ticketReplicaSync,
                abandonedPurchases, 45);
        ReflectionTestUtils.setField(orderService, "expirationMinutes", 15);
        ReflectionTestUtils.setField(orderService, "entityManager", entityManager);

        ticket = new OrderTicket(ticketId, "Concert Ticket", new BigDecimal("49.99"));

        // Default stub: no order_seats for any order (GA tests don't create them)
        when(orderSeatRepository.findAllByOrderId(any(UUID.class)))
                .thenReturn(Collections.emptyList());
    }

    /** Build a minimal {@link ReserveQuotaResponse} suitable for use in tests. */
    private ReserveQuotaResponse buildReserveResponse(UUID resId, int qty) {
        return ReserveQuotaResponse.newBuilder()
                .setSuccess(true)
                .setReservationId(resId.toString())
                .setTicketId(ticketId.toString())
                .setTitle(ticket.getTitle())
                .setPrice(ticket.getPrice().toPlainString())
                .setQuantity(qty)
                .setRemaining(9)
                .build();
    }

    // ── createOrder (full flow through OrderService + OrderTransactionService) ─

    @Test
    void createOrder_should_call_reserveQuota_and_save_order() {
        UUID reservationId = UUID.randomUUID();
        ReserveQuotaResponse reserveResponse = buildReserveResponse(reservationId, 1);

        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());

        when(ticketServiceClient.reserveQuota(
                eq(ticketId.toString()), any(UUID.class), eq(userId), eq(1), any(Instant.class)))
                .thenReturn(reserveResponse);
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));

        OrderResponse response = orderService.createOrder(userId, req);

        verify(ticketServiceClient).reserveQuota(
                eq(ticketId.toString()), any(UUID.class), eq(userId), eq(1), any(Instant.class));
        verify(orderRepository).save(any(Order.class));
        verify(outboxRepository).save(any());
        assertThat(response.getStatus()).isEqualTo(OrderStatus.CREATED);
        assertThat(response.getUserId()).isEqualTo(userId);
        assertThat(response.getQuantity()).isEqualTo(1);
    }

    @Test
    void createOrder_should_compensate_when_db_transaction_fails() {
        UUID reservationId = UUID.randomUUID();
        ReserveQuotaResponse reserveResponse = buildReserveResponse(reservationId, 1);

        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());

        when(ticketServiceClient.reserveQuota(
                eq(ticketId.toString()), any(UUID.class), eq(userId), eq(1), any(Instant.class)))
                .thenReturn(reserveResponse);
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenThrow(new RuntimeException("db write failed"));

        assertThatThrownBy(() -> orderService.createOrder(userId, req))
                .isInstanceOf(RuntimeException.class)
                .hasMessageContaining("db write failed");

        // Compensation: releaseReservation must be called with reason "COMPENSATION"
        verify(ticketServiceClient).releaseReservation(any(UUID.class), eq("COMPENSATION"));
    }

    @Test
    void createOrder_should_propagate_original_error_when_compensation_also_fails() {
        UUID reservationId = UUID.randomUUID();
        ReserveQuotaResponse reserveResponse = buildReserveResponse(reservationId, 1);

        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());

        when(ticketServiceClient.reserveQuota(
                eq(ticketId.toString()), any(UUID.class), eq(userId), eq(1), any(Instant.class)))
                .thenReturn(reserveResponse);
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenThrow(new RuntimeException("db write failed"));
        doThrow(new RuntimeException("ticket-service unavailable"))
                .when(ticketServiceClient).releaseReservation(any(UUID.class), eq("COMPENSATION"));

        // The ORIGINAL business failure must surface — the compensation failure
        // must never mask it (the reservation is reclaimed by the expiry sweep).
        assertThatThrownBy(() -> orderService.createOrder(userId, req))
                .isInstanceOf(RuntimeException.class)
                .hasMessageContaining("db write failed");

        // And the failed compensation must be observable (alertable counter).
        assertThat(meterRegistry.counter("order.compensation.failures", "flow", "ga").count())
                .isEqualTo(1.0);
    }

    @Test
    void createOrder_should_propagate_grpc_error_without_calling_compensation() {
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());

        when(ticketServiceClient.reserveQuota(
                eq(ticketId.toString()), any(UUID.class), eq(userId), eq(1), any(Instant.class)))
                .thenThrow(new RuntimeException("grpc down"));

        assertThatThrownBy(() -> orderService.createOrder(userId, req))
                .isInstanceOf(RuntimeException.class)
                .hasMessageContaining("grpc down");

        // No reservation was made — no compensation needed
        verify(ticketServiceClient, never()).releaseReservation(any(UUID.class), anyString());
        verify(orderRepository, never()).save(any(Order.class));
    }

    @Test
    void createOrder_should_upsert_ticket_replica_from_grpc_when_local_replica_missing() {
        UUID reservationId = UUID.randomUUID();
        ReserveQuotaResponse reserveResponse = buildReserveResponse(reservationId, 1);

        when(orderTicketRepository.findById(ticketId))
                .thenReturn(Optional.empty(), Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));

        OrderResponse response = orderTransactionService.createOrderTransactional(
                userId, ticketId, reserveResponse, reservationId, 1, null);

        verify(orderTicketRepository).insertIfAbsent(ticketId, reserveResponse.getTitle(),
                new BigDecimal(reserveResponse.getPrice()));
        verify(orderRepository).save(any(Order.class));
        assertThat(response.getStatus()).isEqualTo(OrderStatus.CREATED);
    }

    @Test
    void createOrder_should_persist_reservationId_and_quantity_on_order() {
        UUID reservationId = UUID.randomUUID();
        int quantity = 2;
        ReserveQuotaResponse reserveResponse = buildReserveResponse(reservationId, quantity);

        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));

        ArgumentCaptor<Order> orderCaptor = ArgumentCaptor.forClass(Order.class);
        when(orderRepository.save(orderCaptor.capture())).thenAnswer(inv -> inv.getArgument(0));

        orderTransactionService.createOrderTransactional(
                userId, ticketId, reserveResponse, reservationId, quantity, null);

        Order saved = orderCaptor.getValue();
        assertThat(saved.getReservationId()).isEqualTo(reservationId);
        assertThat(saved.getQuantity()).isEqualTo(quantity);
    }

    // ── getOrder ──────────────────────────────────────────────────────────────

    @Test
    void getOrder_should_return_order_when_user_is_owner() {
        Order order = new Order(userId, OrderStatus.CREATED,
                OffsetDateTime.now().plusMinutes(15), ticket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

        OrderResponse response = orderService.getOrder(orderId, userId);

        assertThat(response.getUserId()).isEqualTo(userId);
    }

    @Test
    void getOrder_should_throw_ForbiddenException_when_user_is_not_owner() {
        UUID anotherUser = UUID.randomUUID();
        Order order = new Order(anotherUser, OrderStatus.CREATED,
                OffsetDateTime.now().plusMinutes(15), ticket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

        assertThatThrownBy(() -> orderService.getOrder(orderId, userId))
                .isInstanceOf(ForbiddenException.class);
    }

    @Test
    void getOrder_should_throw_NotFoundException_when_order_not_found() {
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.empty());

        assertThatThrownBy(() -> orderService.getOrder(orderId, userId))
                .isInstanceOf(NotFoundException.class);
    }

    @Test
    void getOrder_should_expire_an_awaiting_payment_order_once_the_payment_grace_has_passed() {
        // payment-service reads the order here before charging. Past the grace the seats
        // may already be released, so the order must not be reported payable even if the
        // expiry sweep has not run yet; otherwise the buyer is charged and then refunded.
        Order order = new Order(userId, OrderStatus.AWAITING_PAYMENT,
                OffsetDateTime.now().minusSeconds(46), ticket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));
        when(orderRepository.findByIdWithTicketForUpdate(orderId)).thenReturn(Optional.of(order));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));

        OrderResponse response = orderService.getOrder(orderId, userId);

        assertThat(response.getStatus()).isEqualTo(OrderStatus.CANCELLED);
        assertThat(order.getCancelReason()).isEqualTo(CancelReason.EXPIRED);
        verify(outboxRepository).save(any());
    }

    @Test
    void getOrder_should_not_cancel_an_order_whose_payment_completed_after_it_was_first_read() {
        // A payment that completed at the last moment must not be cancelled by the
        // buyer's own page load. The first read sees AWAITING_PAYMENT past the grace,
        // but by the time the row is locked the capture has committed COMPLETE; the
        // expiry has to decide on that fresh state and the response must show it.
        Order stale = new Order(userId, OrderStatus.AWAITING_PAYMENT,
                OffsetDateTime.now().minusSeconds(46), ticket);
        Order fresh = new Order(userId, OrderStatus.COMPLETE,
                OffsetDateTime.now().minusSeconds(46), ticket);
        when(orderRepository.findByIdWithTicket(orderId))
                .thenReturn(Optional.of(stale), Optional.of(fresh));
        when(orderRepository.findByIdWithTicketForUpdate(orderId)).thenReturn(Optional.of(fresh));

        OrderResponse response = orderService.getOrder(orderId, userId);

        assertThat(response.getStatus()).isEqualTo(OrderStatus.COMPLETE);
        assertThat(fresh.getCancelReason()).isNull();
        verify(entityManager).detach(stale);
        verify(orderRepository, never()).save(any(Order.class));
        verify(outboxRepository, never()).save(any());
    }

    @Test
    void getOrder_should_expire_a_created_order_once_the_payment_grace_has_passed() {
        // A payment that was never reported as initiated leaves the order CREATED; it
        // loses its seats on the same schedule as an AWAITING_PAYMENT one.
        Order order = new Order(userId, OrderStatus.CREATED,
                OffsetDateTime.now().minusSeconds(46), ticket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));
        when(orderRepository.findByIdWithTicketForUpdate(orderId)).thenReturn(Optional.of(order));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));

        OrderResponse response = orderService.getOrder(orderId, userId);

        assertThat(response.getStatus()).isEqualTo(OrderStatus.CANCELLED);
    }

    @Test
    void getOrder_should_keep_an_awaiting_payment_order_payable_inside_the_payment_grace() {
        // The buyer may be mid 3-D Secure just past the deadline; that payment must
        // still be allowed to complete.
        Order order = new Order(userId, OrderStatus.AWAITING_PAYMENT,
                OffsetDateTime.now().minusSeconds(10), ticket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

        OrderResponse response = orderService.getOrder(orderId, userId);

        assertThat(response.getStatus()).isEqualTo(OrderStatus.AWAITING_PAYMENT);
        verify(outboxRepository, never()).save(any());
    }

    @Test
    void getOrder_should_not_touch_an_order_that_is_already_terminal_past_the_grace() {
        Order order = new Order(userId, OrderStatus.COMPLETE,
                OffsetDateTime.now().minusMinutes(5), ticket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

        OrderResponse response = orderService.getOrder(orderId, userId);

        assertThat(response.getStatus()).isEqualTo(OrderStatus.COMPLETE);
        verify(outboxRepository, never()).save(any());
    }

    // ── cancelOrder ───────────────────────────────────────────────────────────

    @Test
    void cancelOrder_should_set_status_to_CANCELLED_and_write_outbox() {
        Order order = new Order(userId, OrderStatus.CREATED,
                OffsetDateTime.now().plusMinutes(15), ticket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));

        OrderResponse response = orderService.cancelOrder(orderId, userId);

        assertThat(response.getStatus()).isEqualTo(OrderStatus.CANCELLED);
        verify(outboxRepository).save(any());
    }

    @Test
    void cancelOrder_should_throw_BadRequestException_when_order_is_already_terminal() {
        Order order = new Order(userId, OrderStatus.COMPLETE,
                OffsetDateTime.now().minusMinutes(1), ticket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

        assertThatThrownBy(() -> orderService.cancelOrder(orderId, userId))
                .isInstanceOf(BadRequestException.class)
                .hasMessageContaining("terminal state");
    }

    @Test
    void cancelOrder_should_throw_ForbiddenException_when_user_is_not_owner() {
        UUID anotherUser = UUID.randomUUID();
        Order order = new Order(anotherUser, OrderStatus.CREATED,
                OffsetDateTime.now().plusMinutes(15), ticket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

        assertThatThrownBy(() -> orderService.cancelOrder(orderId, userId))
                .isInstanceOf(ForbiddenException.class);
    }

    // ── listOrders ────────────────────────────────────────────────────────────

    @Test
    void listOrders_should_return_all_orders_for_user() {
        Order o1 = new Order(userId, OrderStatus.CREATED,
                OffsetDateTime.now().plusMinutes(15), ticket);
        Order o2 = new Order(userId, OrderStatus.COMPLETE,
                OffsetDateTime.now().minusMinutes(5), ticket);
        when(orderRepository.findAllByUserIdWithTicket(userId)).thenReturn(List.of(o1, o2));

        List<OrderResponse> responses = orderService.listOrders(userId);

        assertThat(responses).hasSize(2);
    }

    @Test
    void refundEligibility_returnsEligibleForCompleteOrderBeforeCutoff() {
        OrderTicket futureTicket = new OrderTicket(
                ticketId,
                "Concert Ticket",
                new BigDecimal("49.99"),
                OffsetDateTime.now().plusDays(2)
        );
        Order order = new Order(userId, OrderStatus.COMPLETE, OffsetDateTime.now().plusMinutes(15), futureTicket);
        order.setCapturedAmount(5649);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

        RefundEligibilityResponse response = orderService.refundEligibility(orderId, userId);

        assertThat(response.eligible()).isTrue();
        assertThat(response.reason()).isNull();
        assertThat(response.refundableAmount()).isEqualTo(5649);
        assertThat(response.cutoffAt()).isNotNull();
    }

    @Test
    void refundEligibility_returnsWrongStateWhenOrderIsNotComplete() {
        OrderTicket futureTicket = new OrderTicket(
                ticketId,
                "Concert Ticket",
                new BigDecimal("49.99"),
                OffsetDateTime.now().plusDays(2)
        );
        Order order = new Order(userId, OrderStatus.CREATED, OffsetDateTime.now().plusMinutes(15), futureTicket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

        RefundEligibilityResponse response = orderService.refundEligibility(orderId, userId);

        assertThat(response.eligible()).isFalse();
        assertThat(response.reason()).isEqualTo("WRONG_STATE");
        assertThat(response.refundableAmount()).isZero();
    }

    @Test
    void refundEligibility_returnsPastCutoffWhenEventStartsSoon() {
        OrderTicket nearTicket = new OrderTicket(
                ticketId,
                "Concert Ticket",
                new BigDecimal("49.99"),
                OffsetDateTime.now().plusHours(6)
        );
        Order order = new Order(userId, OrderStatus.COMPLETE, OffsetDateTime.now().plusMinutes(15), nearTicket);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

        RefundEligibilityResponse response = orderService.refundEligibility(orderId, userId);

        assertThat(response.eligible()).isFalse();
        assertThat(response.reason()).isEqualTo("PAST_CUTOFF");
        assertThat(response.refundableAmount()).isZero();
    }

    // ── expireOrder ───────────────────────────────────────────────────────────

    @Test
    void expireOrder_should_cancel_active_order_and_write_outbox() {
        Order order = new Order(userId, OrderStatus.AWAITING_PAYMENT,
                OffsetDateTime.now().minusMinutes(1), ticket);
        when(orderRepository.findByIdWithTicketForUpdate(orderId)).thenReturn(Optional.of(order));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));

        orderService.expireOrder(orderId);

        verify(outboxRepository).save(any());
        assertThat(order.getStatus()).isEqualTo(OrderStatus.CANCELLED);
        assertThat(order.getCancelReason()).isEqualTo(CancelReason.EXPIRED);
    }

    @Test
    void expireOrder_should_be_noop_when_order_is_already_terminal() {
        Order order = new Order(userId, OrderStatus.COMPLETE,
                OffsetDateTime.now().minusMinutes(5), ticket);
        when(orderRepository.findByIdWithTicketForUpdate(orderId)).thenReturn(Optional.of(order));

        orderService.expireOrder(orderId);

        verify(outboxRepository, never()).save(any());
    }

    @Test
    void expireOrder_should_leave_awaiting_payment_order_open_inside_the_grace_period_after_expiry() {
        // The buyer may be mid 3-D Secure when the deadline passes; cancelling now
        // would turn a payment that is about to be captured into a refund.
        Order order = new Order(userId, OrderStatus.AWAITING_PAYMENT,
                OffsetDateTime.now().minusSeconds(10), ticket);
        when(orderRepository.findByIdWithTicketForUpdate(orderId)).thenReturn(Optional.of(order));

        orderService.expireOrder(orderId);

        assertThat(order.getStatus()).isEqualTo(OrderStatus.AWAITING_PAYMENT);
        verify(outboxRepository, never()).save(any());
        verify(orderRepository, never()).save(any());
    }

    @Test
    void expireOrder_should_cancel_awaiting_payment_order_once_the_grace_period_after_expiry_has_passed() {
        Order order = new Order(userId, OrderStatus.AWAITING_PAYMENT,
                OffsetDateTime.now().minusSeconds(61), ticket);
        when(orderRepository.findByIdWithTicketForUpdate(orderId)).thenReturn(Optional.of(order));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));

        orderService.expireOrder(orderId);

        assertThat(order.getStatus()).isEqualTo(OrderStatus.CANCELLED);
        assertThat(order.getCancelReason()).isEqualTo(CancelReason.EXPIRED);
        verify(outboxRepository).save(any());
    }

    @Test
    void expireOrder_should_cancel_a_created_order_at_its_deadline_without_any_grace() {
        Order order = new Order(userId, OrderStatus.CREATED,
                OffsetDateTime.now().minusSeconds(1), ticket);
        when(orderRepository.findByIdWithTicketForUpdate(orderId)).thenReturn(Optional.of(order));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));

        orderService.expireOrder(orderId);

        assertThat(order.getStatus()).isEqualTo(OrderStatus.CANCELLED);
        verify(outboxRepository).save(any());
    }

    @Test
    void constructor_should_reject_a_grace_period_that_leaves_no_safety_margin_before_the_seats_are_released() {
        // venue-service releases the seats 60 s after expiry, but the reservation's own
        // expiry is computed slightly before the order's, and the order sweep only runs
        // periodically. A grace that eats the whole buffer keeps orders open after their
        // seats are gone, so a buyer is charged and then refunded.
        assertThatThrownBy(() -> new OrderService(
                orderRepository, orderSeatRepository, outboxRepository, ticketServiceClient,
                venueServiceClient, new ObjectMapper(), orderTransactionService,
                seatedOrderTransactionService, meterRegistry, ticketReplicaSync,
                abandonedPurchases, 46))
                .isInstanceOf(IllegalStateException.class)
                .hasMessageContaining("order.payment-grace-seconds")
                .hasMessageContaining("45");
    }

    @Test
    void constructor_should_accept_the_largest_grace_period_that_keeps_the_safety_margin() {
        new OrderService(
                orderRepository, orderSeatRepository, outboxRepository, ticketServiceClient,
                venueServiceClient, new ObjectMapper(), orderTransactionService,
                seatedOrderTransactionService, meterRegistry, ticketReplicaSync,
                abandonedPurchases, 45);
    }

    @Test
    void constructor_should_reject_a_negative_grace_period() {
        assertThatThrownBy(() -> new OrderService(
                orderRepository, orderSeatRepository, outboxRepository, ticketServiceClient,
                venueServiceClient, new ObjectMapper(), orderTransactionService,
                seatedOrderTransactionService, meterRegistry, ticketReplicaSync,
                abandonedPurchases, -1))
                .isInstanceOf(IllegalStateException.class)
                .hasMessageContaining("order.payment-grace-seconds");
    }

    // ── markComplete ──────────────────────────────────────────────────────────

    private Order seatedOrder(OrderStatus status) {
        return new Order(userId, status, OffsetDateTime.now().plusMinutes(5), ticket,
                UUID.randomUUID(), 2, OrderType.MANUAL_SEATED, UUID.randomUUID(), null);
    }

    private Order gaOrder(OrderStatus status) {
        return new Order(userId, status, OffsetDateTime.now().plusMinutes(5), ticket,
                UUID.randomUUID(), 1);
    }

    private void lockReturns(Order order) {
        when(orderRepository.findByIdWithTicketForUpdate(orderId)).thenReturn(Optional.of(order));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));
    }

    private List<String> outboxTopics() {
        ArgumentCaptor<OutboxMessage> captor = ArgumentCaptor.forClass(OutboxMessage.class);
        verify(outboxRepository, atLeastOnce()).save(captor.capture());
        return captor.getAllValues().stream().map(OutboxMessage::getTopic).toList();
    }

    private String refundEvent(UUID buyer, UUID payment, UUID refund) {
        return """
                {"type":"payments.refund.completed","source":"payment-service","time":"2026-01-02T00:00:00Z",
                 "data":{"orderId":"%s","userId":"%s","paymentId":"%s","refundId":"%s","amount":2199}}
                """.formatted(orderId, buyer, payment, refund);
    }

    private void deliverRefund(String event, boolean accepted) {
        var listener = new PaymentEventConsumer(orderService, new ObjectMapper());
        var record = new ConsumerRecord<>(RefundCompleted.TOPIC, 0, 1, "private-key", event);
        Acknowledgment ack = mock(Acknowledgment.class);
        if (accepted) {
            listener.onRefundCompleted(record, ack);
            verify(ack).acknowledge();
        } else {
            assertThatThrownBy(() -> listener.onRefundCompleted(record, ack))
                    .isInstanceOf(IllegalArgumentException.class).hasNoCause();
            verify(ack, never()).acknowledge();
        }
    }

    @ParameterizedTest
    @CsvSource({
        "CREATED,          false, CREATED",
        "AWAITING_PAYMENT, false, AWAITING_PAYMENT",
        "CANCELLED,        true,  CANCELLED",
        "COMPLETE,         true,  REFUNDED"
    })
    void refundByState(OrderStatus state, boolean accepted, OrderStatus visible) {
        Order order = gaOrder(state);
        lockReturns(order);
        when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));
        UUID payment = UUID.randomUUID();
        UUID refund = UUID.randomUUID();
        boolean complete = state == OrderStatus.COMPLETE;
        boolean cancelled = state == OrderStatus.CANCELLED;
        CancelReason reason = cancelled ? CancelReason.EXPIRED : null;
        order.setCancelReason(reason);
        if (complete) {
            order.setCapturedPaymentId(payment);
            order.setCapturedAmount(2345);
        }
        String first = refundEvent(userId, payment, refund);
        deliverRefund(refundEvent(userId, UUID.randomUUID(), refund), cancelled);
        deliverRefund(refundEvent(UUID.randomUUID(), payment, refund), cancelled);
        assertThat(order.getRefundedAt()).isNull();
        deliverRefund(first, accepted);
        deliverRefund(first.replace("01-02", "01-03"), accepted);
        deliverRefund(refundEvent(userId, UUID.randomUUID(), refund), cancelled);
        deliverRefund(refundEvent(userId, payment, UUID.randomUUID()), cancelled);

        assertThat(order.getStatus()).isEqualTo(state);
        assertThat(order.getCancelReason()).isEqualTo(reason);
        assertThat(order.getCapturedAmount()).isEqualTo(complete ? 2345 : null);
        assertThat(OrderResponse.from(order).getStatus()).isEqualTo(visible);
        assertThat(orderService.refundEligibility(orderId, userId).eligible()).isFalse();
        if (!complete) {
            assertThat(order.getRefundedAt()).isNull();
            verify(orderRepository, never()).save(any());
            verify(outboxRepository, never()).save(any());
            if (cancelled) {
                return;
            }
            assertThat(order.isAwaitingPayment()).isTrue();
            when(ticketServiceClient.finalizeReservation(any(), anyString())).thenReturn(true);
            orderService.markComplete(orderId, 2345, payment);
            deliverRefund(first, true);
            deliverRefund(first, true);
            assertThat(outboxTopics()).containsExactly("orders.order.completed", "orders.order.refunded");
        } else {
            assertThat(outboxTopics()).containsExactly("orders.order.refunded");
        }
        assertThat(order.getStatus()).isEqualTo(OrderStatus.COMPLETE);
        assertThat(order.getCancelReason()).isNull();
        assertThat(order.getRefundId()).isEqualTo(refund);
        assertThat(order.getRefundedAt()).isEqualTo(OffsetDateTime.parse("2026-01-02T00:00:00Z"));
        assertThat(order.getRefundAmount()).isEqualTo(2199);
        assertThat(order.getCapturedAmount()).isEqualTo(2345);
        assertThat(OrderResponse.from(order).getStatus()).isEqualTo(OrderStatus.REFUNDED);
        assertThat(OrderResponse.from(order).getTotal()).isEqualTo("23.45");
    }

    @Test
    void captureReplayMustMatchRefundBeforeFillingEitherMissingField() {
        Order order = gaOrder(OrderStatus.CREATED);
        lockReturns(order);
        when(ticketServiceClient.finalizeReservation(any(), anyString())).thenReturn(true);
        orderService.markComplete(orderId, null, null);
        UUID payment = UUID.randomUUID();
        deliverRefund(refundEvent(userId, payment, UUID.randomUUID()), true);
        assertThatThrownBy(() -> orderService.markComplete(orderId, 1111, UUID.randomUUID()))
                .isInstanceOf(IllegalArgumentException.class);
        assertThat(order.getCapturedAmount()).isNull();
        assertThat(order.getCapturedPaymentId()).isNull();
        assertThat(OrderResponse.from(order).getTotal()).isEqualTo("21.99");
        orderService.markComplete(orderId, 2345, payment);
        assertThat(order.getCapturedPaymentId()).isEqualTo(payment);
        assertThat(order.getCapturedAmount()).isEqualTo(2345);
        assertThatThrownBy(() -> orderService.markComplete(orderId, 2222, UUID.randomUUID()))
                .isInstanceOf(IllegalArgumentException.class);
        assertThat(outboxTopics()).containsExactly("orders.order.completed", "orders.order.refunded");
    }

    @ParameterizedTest
    @ValueSource(strings = {"invalid-id", ""})
    void unusablePaymentIdDoesNotBlockCapture(String payment) {
        Order order = gaOrder(OrderStatus.CREATED);
        lockReturns(order);
        when(ticketServiceClient.finalizeReservation(any(), anyString())).thenReturn(true);
        String value = """
                {"data":{"orderId":"%s","paymentId":"%s","amount":2345}}
                """.formatted(orderId, payment);
        new PaymentEventConsumer(orderService, new ObjectMapper()).onPaymentCaptured(
                new ConsumerRecord<>("payments.payment.captured", 0, 1, "key", value), mock(Acknowledgment.class));
        assertThat(order.getCapturedPaymentId()).isNull();
        assertThat(order.getCapturedAmount()).isEqualTo(2345);
        assertThat(outboxTopics()).containsExactly("orders.order.completed");
    }

    @Test
    void rejectsBadNoticesBeforeAccessingTheOrderAndDoesNotAcknowledgeFailures() {
        String event = refundEvent(userId, UUID.randomUUID(), UUID.randomUUID());
        for (String bad : new String[]{"{private", null, event.replace("completed", "requested"),
                event.replace("completed", "failed"), event.replace("2199}", "0}"),
                event.replace(orderId.toString(), "private-id")}) {
            deliverRefund(bad, false);
        }
        verify(orderRepository, never()).findByIdWithTicketForUpdate(any());
        deliverRefund(event, false); // unknown order
        lockReturns(gaOrder(OrderStatus.COMPLETE));
        doThrow(new IllegalStateException("rollback")).when(outboxRepository).save(any());
        var listener = new PaymentEventConsumer(orderService, new ObjectMapper());
        Acknowledgment ack = mock(Acknowledgment.class);
        assertThatThrownBy(() -> listener.onRefundCompleted(
                new ConsumerRecord<>(RefundCompleted.TOPIC, 0, 1, "key", event), ack)).hasMessage("rollback");
        verify(ack, never()).acknowledge();
    }

    @Test
    void refundIncludesTheReservationAndSeatsEvenWhenCaptureAmountWasMissing() {
        Order order = seatedOrder(OrderStatus.COMPLETE);
        lockReturns(order);
        UUID seat = UUID.randomUUID();
        when(orderSeatRepository.findAllByOrderId(order.getId())).thenReturn(List.of(
                new OrderSeat(order.getId(), seat, UUID.randomUUID(), "A1", BigDecimal.TEN)));
        orderService.markRefunded(new RefundCompleted(orderId, userId, UUID.randomUUID(),
                UUID.randomUUID(), 2345, OffsetDateTime.now()));

        ArgumentCaptor<OutboxMessage> captor = ArgumentCaptor.forClass(OutboxMessage.class);
        verify(outboxRepository).save(captor.capture());
        OutboxMessage message = captor.getValue();
        assertThat(message.getTopic()).isEqualTo("orders.order.refunded");
        assertThat(message.getPartitionKey()).isEqualTo(order.getId().toString());
        var event = new ObjectMapper().readTree(message.getPayload());
        assertThat(event.path("type").asText()).isEqualTo("orders.order.refunded");
        var data = event.path("data");
        assertThat(data.path("orderId").asText()).isEqualTo(order.getId().toString());
        assertThat(data.path("ticketId").asText()).isEqualTo(ticketId.toString());
        assertThat(data.path("reservationId").asText()).isEqualTo(order.getReservationId().toString());
        assertThat(data.path("planId").asText()).isEqualTo(order.getPlanId().toString());
        assertThat(data.path("seatIds").get(0).asText()).isEqualTo(seat.toString());
        assertThat(data.path("quantity").asInt()).isEqualTo(2);
        assertThat(order.getCapturedAmount()).isNull();
        assertThat(OrderResponse.from(order).getTotal()).isEqualTo("23.45");
    }

    @Test
    void cancelledOrdersKeepTheirReasonAndNeverAnnounceARefund() {
        for (CancelReason reason : CancelReason.values()) {
            Order order = gaOrder(OrderStatus.CANCELLED);
            order.setCancelReason(reason);
            lockReturns(order);
            orderService.markRefunded(new RefundCompleted(orderId, userId, UUID.randomUUID(),
                    UUID.randomUUID(), 2345, OffsetDateTime.now()));
            assertThat(order.getStatus()).isEqualTo(OrderStatus.CANCELLED);
            assertThat(order.getCancelReason()).isEqualTo(reason);
            assertThat(order.getRefundedAt()).isNull();
        }
        verify(outboxRepository, never()).save(any());
    }

    @Test
    void markComplete_shouldCompleteAfterFinalizingSeats_whenReservationIsStillHeld() {
        Order order = seatedOrder(OrderStatus.AWAITING_PAYMENT);
        lockReturns(order);
        when(venueServiceClient.finalizeSeatReservation(eq(order.getReservationId()), anyString()))
                .thenReturn(true);

        orderService.markComplete(orderId, null);

        assertThat(order.getStatus()).isEqualTo(OrderStatus.COMPLETE);
        assertThat(order.getCancelReason()).isNull();
        assertThat(outboxTopics()).containsExactly("orders.order.completed");
    }

    @Test
    void markComplete_shouldCompleteAfterFinalizingQuota_whenGaReservationIsStillHeld() {
        Order order = gaOrder(OrderStatus.CREATED);
        lockReturns(order);
        when(ticketServiceClient.finalizeReservation(eq(order.getReservationId()), anyString()))
                .thenReturn(true);

        orderService.markComplete(orderId, null);

        assertThat(order.getStatus()).isEqualTo(OrderStatus.COMPLETE);
        verify(venueServiceClient, never()).finalizeSeatReservation(any(), anyString());
        assertThat(outboxTopics()).containsExactly("orders.order.completed");
    }

    // The buyer paid but their seats were released and may now belong to someone
    // else: completing would sell a ticket that doesn't exist, and doing nothing
    // would keep their money. Cancel and ask payment-service to refund.
    @Test
    void markComplete_shouldCancelAndRequestRefund_whenSeatReservationWasReleased() {
        Order order = seatedOrder(OrderStatus.AWAITING_PAYMENT);
        lockReturns(order);
        when(venueServiceClient.finalizeSeatReservation(eq(order.getReservationId()), anyString()))
                .thenReturn(false);

        orderService.markComplete(orderId, null);

        assertThat(order.getStatus()).isEqualTo(OrderStatus.CANCELLED);
        assertThat(order.getCancelReason()).isEqualTo(CancelReason.UNFULFILLABLE_REFUNDED);
        assertThat(outboxTopics())
                .containsExactly("orders.order.cancelled", "orders.order.unfulfillable");
    }

    @Test
    void markComplete_shouldCancelAndRequestRefund_whenGaReservationWasReleased() {
        Order order = gaOrder(OrderStatus.AWAITING_PAYMENT);
        lockReturns(order);
        when(ticketServiceClient.finalizeReservation(eq(order.getReservationId()), anyString()))
                .thenReturn(false);

        orderService.markComplete(orderId, null);

        assertThat(order.getStatus()).isEqualTo(OrderStatus.CANCELLED);
        assertThat(order.getCancelReason()).isEqualTo(CancelReason.UNFULFILLABLE_REFUNDED);
        assertThat(outboxTopics())
                .containsExactly("orders.order.cancelled", "orders.order.unfulfillable");
    }

    // Payment landed after the order had expired: the money must go back.
    @Test
    void markComplete_shouldRequestRefundWithoutFinalizing_whenOrderIsAlreadyCancelled() {
        Order order = seatedOrder(OrderStatus.CANCELLED);
        order.setCancelReason(CancelReason.EXPIRED);
        lockReturns(order);

        orderService.markComplete(orderId, null);

        assertThat(order.getStatus()).isEqualTo(OrderStatus.CANCELLED);
        assertThat(order.getCancelReason()).isEqualTo(CancelReason.UNFULFILLABLE_REFUNDED);
        verify(venueServiceClient, never()).finalizeSeatReservation(any(), anyString());
        assertThat(outboxTopics()).containsExactly("orders.order.unfulfillable");
    }

    // An outage says nothing about the seats. Refunding here would cancel orders
    // that are still fulfillable, so the failure must reach Kafka's retry instead.
    @Test
    void markComplete_shouldThrowAndLeaveOrderPayable_whenVenueIsUnavailable() {
        Order order = seatedOrder(OrderStatus.AWAITING_PAYMENT);
        lockReturns(order);
        when(venueServiceClient.finalizeSeatReservation(eq(order.getReservationId()), anyString()))
                .thenThrow(new StatusRuntimeException(Status.UNAVAILABLE));

        assertThatThrownBy(() -> orderService.markComplete(orderId, null))
                .isInstanceOf(StatusRuntimeException.class);

        assertThat(order.getStatus()).isEqualTo(OrderStatus.AWAITING_PAYMENT);
        assertThat(order.getCancelReason()).isNull();
        verify(outboxRepository, never()).save(any());
    }

    // Kafka delivers at least once; a redelivered capture must not sell, finalize
    // or emit twice.
    @Test
    void markComplete_shouldFinalizeAndEmitOnce_whenCaptureIsDeliveredFiveTimes() {
        Order order = seatedOrder(OrderStatus.AWAITING_PAYMENT);
        lockReturns(order);
        when(venueServiceClient.finalizeSeatReservation(eq(order.getReservationId()), anyString()))
                .thenReturn(true);

        for (int i = 0; i < 5; i++) {
            orderService.markComplete(orderId, null);
        }

        verify(venueServiceClient, times(1))
                .finalizeSeatReservation(any(), anyString());
        assertThat(outboxTopics()).containsExactly("orders.order.completed");
    }

    // Each unfulfillable event asks for a refund; repeats must not ask again.
    @Test
    void markComplete_shouldRequestRefundOnce_whenCaptureForCancelledOrderIsDeliveredFiveTimes() {
        Order order = seatedOrder(OrderStatus.CANCELLED);
        lockReturns(order);

        for (int i = 0; i < 5; i++) {
            orderService.markComplete(orderId, null);
        }

        assertThat(outboxTopics()).containsExactly("orders.order.unfulfillable");
    }

        @Test
        void markPaymentFailed_should_cancel_payable_order_and_write_cancelled_outbox_event() {
                Order order = new Order(userId, OrderStatus.AWAITING_PAYMENT,
                                OffsetDateTime.now().plusMinutes(5), ticket);
                when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));
                when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));

                orderService.markPaymentFailed(orderId);

                assertThat(order.getStatus()).isEqualTo(OrderStatus.CANCELLED);
                verify(outboxRepository).save(any());
        }

        @Test
        void markPaymentFailed_should_be_noop_when_order_is_terminal() {
                Order order = new Order(userId, OrderStatus.COMPLETE,
                                OffsetDateTime.now().minusMinutes(5), ticket);
                when(orderRepository.findByIdWithTicket(orderId)).thenReturn(Optional.of(order));

                orderService.markPaymentFailed(orderId);

                verify(outboxRepository, never()).save(any());
        }

    // ── createSeatedOrder (MANUAL_SEATED) ─────────────────────────────────────

    /** Build a minimal {@link SeatDetail} suitable for use in tests. */
    private SeatDetail buildSeatDetail(UUID seatId, UUID sectionId, String label) {
        return SeatDetail.newBuilder()
                .setSeatId(seatId.toString())
                .setSectionId(sectionId.toString())
                .setSeatLabel(label)
                .setPrice(ticket.getPrice().toPlainString())
                .build();
    }

    @Test
    void createSeatedOrder_manual_should_reserve_held_seats_and_persist_order_with_seats() {
        UUID seatId    = UUID.randomUUID();
        UUID sectionId = UUID.randomUUID();
        UUID planId    = UUID.randomUUID();

        SeatDetail seatDetail = buildSeatDetail(seatId, sectionId, "A1");

        ReserveHeldSeatsResponse reserveResponse = ReserveHeldSeatsResponse.newBuilder()
                .setSuccess(true)
                .setReservationId(UUID.randomUUID().toString())
                .addSeats(seatDetail)
                .build();

        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(planId.toString());
        req.setSeatIds(List.of(seatId.toString()));
        req.setQuantity(1);

        stubActivePlan(planId, "manual");
        when(venueServiceClient.reserveHeldSeats(
                eq(planId.toString()), eq(ticketId.toString()), any(UUID.class),
                eq(userId), anyList(), any(Instant.class)))
                .thenReturn(reserveResponse);
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));
        when(orderSeatRepository.saveAll(anyList())).thenAnswer(inv -> inv.getArgument(0));

        OrderResponse response = orderService.createSeatedOrder(userId, req);

        verify(venueServiceClient).reserveHeldSeats(
                eq(planId.toString()), eq(ticketId.toString()), any(UUID.class),
                eq(userId), anyList(), any(Instant.class));
        verify(orderRepository).save(any(Order.class));
        verify(orderSeatRepository).saveAll(anyList());
        verify(outboxRepository).save(any());
        assertThat(response.getStatus()).isEqualTo(OrderStatus.CREATED);
        assertThat(response.getOrderType()).isEqualTo(OrderType.MANUAL_SEATED);
        assertThat(response.getSeats()).hasSize(1);
    }

    @Test
    void createSeatedOrder_manual_should_throw_ConflictException_when_seats_unavailable() {
        UUID seatId = UUID.randomUUID();
        UUID planId = UUID.randomUUID();

        ReserveHeldSeatsResponse failResponse = ReserveHeldSeatsResponse.newBuilder()
                .setSuccess(false)
                .addUnavailableSeatIds(seatId.toString())
                .build();

        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(planId.toString());
        req.setSeatIds(List.of(seatId.toString()));
        req.setQuantity(1);

        stubActivePlan(planId, "manual");
        when(venueServiceClient.reserveHeldSeats(
                eq(planId.toString()), eq(ticketId.toString()), any(UUID.class),
                eq(userId), anyList(), any(Instant.class)))
                .thenReturn(failResponse);

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                .isInstanceOf(ConflictException.class)
                .hasMessageContaining("no longer available");

        verify(orderRepository, never()).save(any());
    }

    @Test
    void createSeatedOrder_manual_should_compensate_when_db_tx_fails() {
        UUID seatId    = UUID.randomUUID();
        UUID sectionId = UUID.randomUUID();
        UUID planId    = UUID.randomUUID();

        SeatDetail seatDetail = buildSeatDetail(seatId, sectionId, "B2");

        ReserveHeldSeatsResponse reserveResponse = ReserveHeldSeatsResponse.newBuilder()
                .setSuccess(true)
                .setReservationId(UUID.randomUUID().toString())
                .addSeats(seatDetail)
                .build();

        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(planId.toString());
        req.setSeatIds(List.of(seatId.toString()));
        req.setQuantity(1);

        stubActivePlan(planId, "manual");
        when(venueServiceClient.reserveHeldSeats(
                eq(planId.toString()), eq(ticketId.toString()), any(UUID.class),
                eq(userId), anyList(), any(Instant.class)))
                .thenReturn(reserveResponse);
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenThrow(new RuntimeException("db exploded"));

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                .isInstanceOf(RuntimeException.class)
                .hasMessageContaining("db exploded");

        verify(venueServiceClient).releaseSeatReservation(any(UUID.class), eq("COMPENSATION"));
    }

    @Test
    void createSeatedOrder_manual_should_propagate_original_error_when_compensation_also_fails() {
        UUID seatId    = UUID.randomUUID();
        UUID sectionId = UUID.randomUUID();
        UUID planId    = UUID.randomUUID();

        SeatDetail seatDetail = buildSeatDetail(seatId, sectionId, "B2");

        ReserveHeldSeatsResponse reserveResponse = ReserveHeldSeatsResponse.newBuilder()
                .setSuccess(true)
                .setReservationId(UUID.randomUUID().toString())
                .addSeats(seatDetail)
                .build();

        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(planId.toString());
        req.setSeatIds(List.of(seatId.toString()));
        req.setQuantity(1);

        stubActivePlan(planId, "manual");
        when(venueServiceClient.reserveHeldSeats(
                eq(planId.toString()), eq(ticketId.toString()), any(UUID.class),
                eq(userId), anyList(), any(Instant.class)))
                .thenReturn(reserveResponse);
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenThrow(new RuntimeException("db exploded"));
        doThrow(new RuntimeException("venue-service unavailable"))
                .when(venueServiceClient).releaseSeatReservation(any(UUID.class), eq("COMPENSATION"));

        // Original failure surfaces; failed compensation is counted, not masking.
        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                .isInstanceOf(RuntimeException.class)
                .hasMessageContaining("db exploded");

        assertThat(meterRegistry.counter("order.compensation.failures", "flow", "seated_manual").count())
                .isEqualTo(1.0);
    }

    @Test
    void createSeatedOrder_autoAssign_should_call_autoAssignAndReserve_and_persist_order() {
        UUID seatId    = UUID.randomUUID();
        UUID sectionId = UUID.randomUUID();
        UUID planId    = UUID.randomUUID();

        SeatDetail seatDetail = buildSeatDetail(seatId, sectionId, "C3");

        AutoAssignAndReserveResponse assignResponse = AutoAssignAndReserveResponse.newBuilder()
                .setSuccess(true)
                .setReservationId(UUID.randomUUID().toString())
                .addSeats(seatDetail)
                .build();

        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(planId.toString());
        req.setSectionId(sectionId.toString());
        req.setQuantity(1);

        stubActivePlan(planId, "auto");
        when(venueServiceClient.autoAssignAndReserve(
                eq(planId.toString()), eq(ticketId.toString()), eq(sectionId.toString()),
                any(UUID.class), eq(userId), eq(1), any(Instant.class)))
                .thenReturn(assignResponse);
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));
        when(orderSeatRepository.saveAll(anyList())).thenAnswer(inv -> inv.getArgument(0));

        OrderResponse response = orderService.createSeatedOrder(userId, req);

        verify(venueServiceClient).autoAssignAndReserve(
                eq(planId.toString()), eq(ticketId.toString()), eq(sectionId.toString()),
                any(UUID.class), eq(userId), eq(1), any(Instant.class));
        verify(orderRepository).save(any(Order.class));
        verify(orderSeatRepository).saveAll(anyList());
        verify(outboxRepository).save(any());
        assertThat(response.getStatus()).isEqualTo(OrderStatus.CREATED);
        assertThat(response.getOrderType()).isEqualTo(OrderType.AUTO_ASSIGN_SEATED);
        assertThat(response.getSeats()).hasSize(1);
    }

    // ── fee breakdown tests ───────────────────────────────────────────────────

    @Test
    void orderResponse_should_compute_fees_correctly_for_GA_order() {
        // GA order: ticket price $49.99, quantity 2
        // subtotal = 4999 cents * 2 = 9998 cents ($99.98)
        // serviceFee = Math.round(9998 * 0.10) = 1000 cents ($10.00)
        // facilityFee = 2 * 150 = 300 cents ($3.00)
        // tax = 0
        // total = 9998 + 1000 + 300 + 0 = 11298 cents ($112.98)
        UUID reservationId = UUID.randomUUID();
        Order order = new Order(userId, OrderStatus.CREATED,
                OffsetDateTime.now().plusMinutes(15), ticket, reservationId, 2);

        OrderResponse response = OrderResponse.from(order, Collections.emptyList());

        assertThat(response.getSubtotal()).isEqualTo("99.98");
        assertThat(response.getServiceFee()).isEqualTo("10.00");
        assertThat(response.getFacilityFee()).isEqualTo("3.00");
        assertThat(response.getTax()).isEqualTo("0.00");
        assertThat(response.getTotal()).isEqualTo("112.98");

        // Verify the invariant: total = subtotal + serviceFee + facilityFee + tax
        BigDecimal totalComputed = new BigDecimal(response.getSubtotal())
                .add(new BigDecimal(response.getServiceFee()))
                .add(new BigDecimal(response.getFacilityFee()))
                .add(new BigDecimal(response.getTax()));
        assertThat(totalComputed).isEqualByComparingTo(new BigDecimal(response.getTotal()));
    }

    // ── Pre-check: retry after a compensated seated reserve ───────────────

    @Test
    void F_pre_seated_retry_on_released_reservation_is_409_exhausted_and_creates_nothing() {
        UUID seatId = UUID.randomUUID();
        UUID planId = UUID.randomUUID();
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(planId.toString());
        req.setSeatIds(List.of(seatId.toString()));
        req.setQuantity(1);
        stubActivePlan(planId, "manual");
        // venue-service rejects a reserve on a RELEASED id (server.go ReserveHeldSeats); the key's
        // derived reservationId is therefore permanently dead and only a new key can succeed.
        when(venueServiceClient.reserveHeldSeats(
                anyString(), anyString(), any(UUID.class), eq(userId), anyList(), any(Instant.class)))
                .thenThrow(new com.ticketing.orders.grpc.ReservationReleasedException(
                        "reservation x was already released"));

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req, "retry-key-0009"))
                .isInstanceOf(com.ticketing.orders.exception.IdempotencyKeyExhaustedException.class);

        verify(orderRepository, never()).save(any());
        verify(venueServiceClient, never()).releaseSeatReservation(any(), anyString());
    }

    // ── A keyed request never compensates ──────────────────────

    private static final String KEY = "retry-key-0001";

    private CreateOrderRequest gaRequest() {
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        return req;
    }

    private void stubGaReserveThenTxFailure() {
        when(ticketServiceClient.reserveQuota(
                eq(ticketId.toString()), any(UUID.class), eq(userId), eq(1), any(Instant.class)))
                .thenAnswer(inv -> buildReserveResponse(inv.getArgument(1), 1));
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenThrow(new RuntimeException("db write failed"));
    }

    @Test
    void F_keyed_failure_with_throwing_lookup_surfaces_original_exception_and_never_releases() {
        stubGaReserveThenTxFailure();
        // pre-reserve replay lookup finds nothing; the post-failure lookup hits a dead DB
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty())
                .thenThrow(new IllegalStateException("db down"));

        assertThatThrownBy(() -> orderService.createOrder(userId, gaRequest(), KEY))
                .isInstanceOf(RuntimeException.class)
                .hasMessageContaining("db write failed");

        verify(ticketServiceClient, never()).releaseReservation(any(UUID.class), anyString());
    }

    @Test
    void F_keyed_failure_without_winner_rethrows_original_and_never_releases() {
        stubGaReserveThenTxFailure();
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty());

        assertThatThrownBy(() -> orderService.createOrder(userId, gaRequest(), KEY))
                .isInstanceOf(RuntimeException.class)
                .hasMessageContaining("db write failed");

        verify(ticketServiceClient, never()).releaseReservation(any(UUID.class), anyString());
        assertThat(meterRegistry.counter("order.keyed.uncompensated", "flow", "ga").count())
                .as("a stranded keyed reservation must be countable so it can be alerted on")
                .isEqualTo(1.0);
    }

    @Test
    void F_keyed_failure_with_winner_replays_and_never_releases() {
        CreateOrderRequest req = gaRequest();
        stubGaReserveThenTxFailure();
        Order winner = new Order(userId, OrderStatus.CREATED, OffsetDateTime.now().plusMinutes(15), ticket);
        winner.setRequestFingerprint(IdempotencyKeys.fingerprint(new ObjectMapper(), req));
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty())
                .thenReturn(Optional.of(winner));

        CreateOrderResult result = orderService.createOrder(userId, req, KEY);

        assertThat(result.replayed()).isTrue();
        verify(ticketServiceClient, never()).releaseReservation(any(UUID.class), anyString());
        assertThat(meterRegistry.counter("order.keyed.uncompensated", "flow", "ga").count())
                .as("a replayed winner strands nothing")
                .isZero();
    }

    @Test
    void F_unkeyed_failure_still_releases_the_reservation() {
        stubGaReserveThenTxFailure();

        assertThatThrownBy(() -> orderService.createOrder(userId, gaRequest(), null))
                .hasMessageContaining("db write failed");

        verify(orderRepository, never()).findByReservationIdAndUserId(any(UUID.class), any(UUID.class));
        verify(ticketServiceClient).releaseReservation(any(UUID.class), eq("COMPENSATION"));
    }

    // ── Abandoned purchases ────────────────────────────────────

    @Test
    void keyedRequestForAnAbandonedPurchaseTakesNothing() {
        when(abandonedPurchases.contains(IdempotencyKeys.reservationId(userId, KEY))).thenReturn(true);

        assertThatThrownBy(() -> orderService.createOrder(userId, gaRequest(), KEY))
                .isInstanceOf(com.ticketing.orders.exception.ConflictException.class)
                .hasMessageContaining("given up");

        org.mockito.Mockito.verifyNoInteractions(ticketServiceClient, venueServiceClient);
        verify(orderRepository, never()).save(any(Order.class));
    }

    @Test
    void keyedFailureOnAPurchaseAbandonedMeanwhileReturnsThePlaces() {
        stubGaReserveThenTxFailure();
        UUID reservationId = IdempotencyKeys.reservationId(userId, KEY);
        when(abandonedPurchases.contains(reservationId)).thenReturn(false, true);
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty());

        assertThatThrownBy(() -> orderService.createOrder(userId, gaRequest(), KEY))
                .isInstanceOf(com.ticketing.orders.exception.ConflictException.class)
                .hasMessageContaining("given up");

        verify(ticketServiceClient).releaseReservation(reservationId, "COMPENSATION");
        assertThat(meterRegistry.counter("order.keyed.uncompensated", "flow", "ga").count()).isZero();
    }

    /** What bounds how long an abandoned purchase has to be remembered. */
    @ParameterizedTest
    @ValueSource(strings = {"ga", "seated_manual", "seated_auto"})
    void keyedRequestOlderThanItsReservationIsNotSaved(String kind) {
        CreateOrderRequest req = pricedRequest(kind, List.of("10.00"));
        ReflectionTestUtils.setField(orderService, "expirationMinutes", -2);

        assertThatThrownBy(() -> place(kind, req, KEY))
                .isInstanceOf(com.ticketing.orders.exception.ConflictException.class)
                .hasMessageContaining("took too long");

        verify(orderRepository, never()).save(any(Order.class));
    }

    private CreateOrderRequest seatedManualRequest(UUID planId, UUID seatId) {
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(planId.toString());
        req.setSeatIds(List.of(seatId.toString()));
        req.setQuantity(1);
        stubActivePlan(planId, "manual");
        when(venueServiceClient.reserveHeldSeats(
                eq(planId.toString()), eq(ticketId.toString()), any(UUID.class),
                eq(userId), anyList(), any(Instant.class)))
                .thenReturn(ReserveHeldSeatsResponse.newBuilder()
                        .setSuccess(true)
                        .setReservationId(UUID.randomUUID().toString())
                        .addSeats(buildSeatDetail(seatId, UUID.randomUUID(), "B2"))
                        .build());
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenThrow(new RuntimeException("db exploded"));
        return req;
    }

    @Test
    void F_seated_keyed_failure_with_throwing_lookup_surfaces_original_and_never_releases() {
        CreateOrderRequest req = seatedManualRequest(UUID.randomUUID(), UUID.randomUUID());
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty())
                .thenThrow(new IllegalStateException("db down"));

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req, KEY))
                .hasMessageContaining("db exploded");

        verify(venueServiceClient, never()).releaseSeatReservation(any(), anyString());
        assertThat(meterRegistry.counter("order.keyed.uncompensated", "flow", "seated_manual").count())
                .isEqualTo(1.0);
    }

    @Test
    void F_seated_keyed_failure_with_winner_replays_and_never_releases() {
        CreateOrderRequest req = seatedManualRequest(UUID.randomUUID(), UUID.randomUUID());
        Order winner = new Order(userId, OrderStatus.CREATED, OffsetDateTime.now().plusMinutes(15), ticket);
        winner.setRequestFingerprint(IdempotencyKeys.fingerprint(new ObjectMapper(), req));
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty())
                .thenReturn(Optional.of(winner));

        CreateOrderResult result = orderService.createSeatedOrder(userId, req, KEY);

        assertThat(result.replayed()).isTrue();
        verify(venueServiceClient, never()).releaseSeatReservation(any(), anyString());
    }

    @Test
    void F_seated_unkeyed_failure_still_releases() {
        CreateOrderRequest req = seatedManualRequest(UUID.randomUUID(), UUID.randomUUID());

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req, null))
                .hasMessageContaining("db exploded");

        verify(venueServiceClient).releaseSeatReservation(any(UUID.class), eq("COMPENSATION"));
    }

    @Test
    void F_seated_auto_keyed_failure_without_winner_rethrows_original_and_never_releases() {
        UUID planId = UUID.randomUUID();
        UUID sectionId = UUID.randomUUID();
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(planId.toString());
        req.setSectionId(sectionId.toString());
        req.setQuantity(1);
        stubActivePlan(planId, "auto");
        when(venueServiceClient.autoAssignAndReserve(
                eq(planId.toString()), eq(ticketId.toString()), eq(sectionId.toString()),
                any(UUID.class), eq(userId), eq(1), any(Instant.class)))
                .thenReturn(AutoAssignAndReserveResponse.newBuilder()
                        .setSuccess(true)
                        .addSeats(buildSeatDetail(UUID.randomUUID(), sectionId, "A1")).build());
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenThrow(new RuntimeException("db exploded"));
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty());

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req, KEY))
                .hasMessageContaining("db exploded");

        verify(venueServiceClient, never()).releaseSeatReservation(any(), anyString());
        assertThat(meterRegistry.counter("order.keyed.uncompensated", "flow", "seated_auto").count())
                .isEqualTo(1.0);
    }

    @Test
    void F_keyed_ga_reserve_on_inactive_reservation_is_409_exhausted() {
        when(ticketServiceClient.reserveQuota(
                eq(ticketId.toString()), any(UUID.class), eq(userId), eq(1), any(Instant.class)))
                .thenThrow(new com.ticketing.orders.grpc.ReservationReleasedException(
                        "reservation no longer active: r is RELEASED"));

        assertThatThrownBy(() -> orderService.createOrder(userId, gaRequest(), KEY))
                .isInstanceOf(com.ticketing.orders.exception.IdempotencyKeyExhaustedException.class);

        verify(orderRepository, never()).save(any());
        verify(ticketServiceClient, never()).releaseReservation(any(UUID.class), anyString());
    }

    // ── Auto-assign: an order only ever holds the seats that were asked for ──

    private CreateOrderRequest autoRequest(int quantity, AutoAssignAndReserveResponse... responses) {
        UUID planId = UUID.randomUUID();
        UUID sectionId = UUID.randomUUID();
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(planId.toString());
        req.setSectionId(sectionId.toString());
        req.setQuantity(quantity);
        stubActivePlan(planId, "auto");
        var stubbing = when(venueServiceClient.autoAssignAndReserve(
                eq(planId.toString()), eq(ticketId.toString()), eq(sectionId.toString()),
                any(UUID.class), eq(userId), eq(quantity), any(Instant.class)));
        for (AutoAssignAndReserveResponse response : responses) {
            stubbing = stubbing.thenReturn(response);
        }
        // Lets an order be written if the service gets that far.
        org.mockito.Mockito.lenient().when(orderTicketRepository.findById(ticketId))
                .thenReturn(Optional.of(ticket));
        org.mockito.Mockito.lenient().when(orderRepository.save(any(Order.class)))
                .thenAnswer(inv -> inv.getArgument(0));
        org.mockito.Mockito.lenient().when(orderSeatRepository.saveAll(anyList()))
                .thenAnswer(inv -> inv.getArgument(0));
        return req;
    }

    private static AutoAssignAndReserveResponse refusal() {
        return AutoAssignAndReserveResponse.newBuilder().setSuccess(false).build();
    }

    private AutoAssignAndReserveResponse assigned(int seats) {
        var response = AutoAssignAndReserveResponse.newBuilder().setSuccess(true);
        for (int i = 1; i <= seats; i++) {
            response.addSeats(buildSeatDetail(UUID.randomUUID(), UUID.randomUUID(), "A" + i));
        }
        return response.build();
    }

    private void assertNothingWritten() {
        verify(orderRepository, never()).save(any());
        verify(orderSeatRepository, never()).saveAll(anyList());
        verify(outboxRepository, never()).save(any());
    }

    @Test
    void autoAssign_refused_is_a_conflict_and_leaves_nothing_behind() {
        CreateOrderRequest req = autoRequest(2, refusal());

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                .isInstanceOf(ConflictException.class)
                .hasMessage("Not enough seats are available in this section");

        assertNothingWritten();
        verify(venueServiceClient, never()).releaseSeatReservation(any(), anyString());
    }

    @Test
    void autoAssign_refused_keyed_request_tries_again_on_retry() {
        CreateOrderRequest req = autoRequest(1, refusal(), assigned(1));

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req, KEY))
                .isInstanceOf(ConflictException.class);
        assertNothingWritten();

        // The refusal reserved nothing, so seats freed since then can be had with the same key.
        assertThat(orderService.createSeatedOrder(userId, req, KEY).order().getSeats()).hasSize(1);
        verify(venueServiceClient, never()).releaseSeatReservation(any(), anyString());
    }

    /** Commits one keyed order for {@code req} and returns it with the seats stored for it. */
    private Order commitKeyedOrder(CreateOrderRequest req, java.util.List<OrderSeat> storedSeats) {
        var committed = new java.util.concurrent.atomic.AtomicReference<Order>();
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> {
            committed.set(inv.getArgument(0));
            return committed.get();
        });
        when(orderSeatRepository.saveAll(anyList())).thenAnswer(inv -> {
            storedSeats.addAll(inv.getArgument(0));
            return inv.getArgument(0);
        });
        orderService.createSeatedOrder(userId, req, KEY);
        return committed.get();
    }

    @Test
    void autoAssign_refused_keyed_request_replays_the_order_a_duplicate_just_committed() {
        CreateOrderRequest req = autoRequest(1, assigned(1), refusal());
        var seats = new java.util.ArrayList<OrderSeat>();
        Order committed = commitKeyedOrder(req, seats);
        when(orderSeatRepository.findAllByOrderId(any())).thenReturn(seats);
        // The duplicate missed the order on its first look and was then refused.
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty())
                .thenReturn(Optional.of(committed));

        var result = orderService.createSeatedOrder(userId, req, KEY);

        assertThat(result.replayed()).isTrue();
        assertThat(result.order().getSeats()).hasSize(1);
        verify(orderRepository).save(any());
        verify(outboxRepository).save(any());
    }

    @Test
    void autoAssign_never_replays_an_order_that_is_missing_seats() {
        CreateOrderRequest req = autoRequest(1, assigned(1), refusal());
        // Stored without its seats, as an instance without the seat checks would write it.
        Order seatless = commitKeyedOrder(req, new java.util.ArrayList<>());
        when(orderSeatRepository.findAllByOrderId(any())).thenReturn(Collections.emptyList());

        // Found on the first look.
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.of(seatless));
        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req, KEY))
                .isInstanceOf(ConflictException.class)
                .hasMessageContaining("no valid seat assignment");

        // Found only after venue-service refused: the duplicate that lost.
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty())
                .thenReturn(Optional.of(seatless));
        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req, KEY))
                .isInstanceOf(ConflictException.class)
                .hasMessageContaining("no valid seat assignment");

        verify(orderRepository).save(any());
        verify(venueServiceClient, never()).releaseSeatReservation(any(), anyString());
    }

    @Test
    void autoAssign_never_replays_a_seatless_winner_after_a_failed_write() {
        CreateOrderRequest req = autoRequest(1, assigned(1), assigned(1));
        Order seatless = commitKeyedOrder(req, new java.util.ArrayList<>());
        when(orderSeatRepository.findAllByOrderId(any())).thenReturn(Collections.emptyList());
        when(orderRepository.save(any(Order.class))).thenThrow(new RuntimeException("duplicate key"));
        when(orderRepository.findByReservationIdAndUserId(any(UUID.class), eq(userId)))
                .thenReturn(Optional.empty())
                .thenReturn(Optional.of(seatless));

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req, KEY))
                .isInstanceOf(ConflictException.class)
                .hasMessageContaining("no valid seat assignment");

        verify(venueServiceClient, never()).releaseSeatReservation(any(), anyString());
    }

    @Test
    void autoAssign_with_the_wrong_seat_count_releases_and_conflicts() {
        for (int seats : new int[] {0, 1, 3}) {
            CreateOrderRequest req = autoRequest(2, assigned(seats));

            assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                    .as("%d seats for a quantity of 2", seats)
                    .isInstanceOf(ConflictException.class);
        }

        assertNothingWritten();
        verify(venueServiceClient, org.mockito.Mockito.times(3))
                .releaseSeatReservation(any(UUID.class), eq("COMPENSATION"));
    }

    @Test
    void autoAssign_with_the_wrong_seat_count_never_releases_for_a_keyed_request() {
        CreateOrderRequest req = autoRequest(2, assigned(1));

        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req, KEY))
                .isInstanceOf(ConflictException.class);

        assertNothingWritten();
        verify(venueServiceClient, never()).releaseSeatReservation(any(), anyString());
        assertThat(meterRegistry.counter("order.keyed.uncompensated", "flow", "seated_auto").count())
                .isEqualTo(1.0);
    }

    private void stubActivePlan(UUID plan, String mode) {
        when(venueServiceClient.getSeatingPlan(plan.toString())).thenReturn(GetSeatingPlanResponse.newBuilder()
                .setPlanId(plan.toString()).setTicketId(ticketId.toString()).setStatus("active")
                .setAssignmentMode(mode).build());
        when(ticketServiceClient.getTicket(ticketId)).thenReturn(GetTicketResponse.newBuilder()
                .setTicketId(ticketId.toString()).setSeatingPlanId(plan.toString()).build());
    }

    private CreateOrderRequest seatedRequest(String mode, String status, UUID owner, UUID attached) {
        UUID plan = UUID.randomUUID();
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setPlanId(plan.toString());
        req.setQuantity(1);
        if ("manual".equals(mode)) {
            req.setSeatIds(List.of(UUID.randomUUID().toString()));
        } else {
            req.setSectionId(UUID.randomUUID().toString());
        }
        when(venueServiceClient.getSeatingPlan(plan.toString())).thenReturn(GetSeatingPlanResponse.newBuilder()
                .setPlanId(plan.toString()).setTicketId(owner.toString()).setStatus(status)
                .setAssignmentMode(mode).build());
        when(ticketServiceClient.getTicket(ticketId)).thenReturn(GetTicketResponse.newBuilder()
                .setTicketId(ticketId.toString()).setSeatingPlanId((attached == null ? plan : attached).toString())
                .build());
        return req;
    }

    @Test
    void inactiveAutoPlanCannotStartAnOrder() {
        var req = seatedRequest("auto", "inactive", ticketId, null);
        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                .isInstanceOf(ConflictException.class).hasMessage("Seating plan is not active");
        verify(venueServiceClient, never()).autoAssignAndReserve(any(), any(), any(), any(), any(), anyInt(), any());
        assertNothingWritten();
    }

    @Test
    void activePlanForAnotherTicketCannotBypassPause() {
        var req = seatedRequest("manual", "active", UUID.randomUUID(), null);
        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                .isInstanceOf(BadRequestException.class);
        verify(venueServiceClient, never()).reserveHeldSeats(any(), any(), any(), any(), any(), any());
        assertNothingWritten();
    }

    @Test
    void anotherActivePlanForSameTicketCannotBypassPause() {
        var req = seatedRequest("auto", "active", ticketId, UUID.randomUUID());
        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                .isInstanceOf(BadRequestException.class);
        verify(venueServiceClient, never()).autoAssignAndReserve(any(), any(), any(), any(), any(), anyInt(), any());
        assertNothingWritten();
    }

    @Test
    void inactiveManualPlanDelegatesHoldOwnershipAndExpiryToVenue() {
        var req = seatedRequest("manual", "inactive", ticketId, null);
        when(venueServiceClient.reserveHeldSeats(eq(req.getPlanId()), eq(ticketId.toString()), any(),
                eq(userId), eq(req.getSeatIds()), any())).thenThrow(new ConflictException("Seating plan is not active"));
        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                .isInstanceOf(ConflictException.class).hasMessage("Seating plan is not active");
        verify(venueServiceClient).reserveHeldSeats(eq(req.getPlanId()), eq(ticketId.toString()), any(),
                eq(userId), eq(req.getSeatIds()), any());
        assertNothingWritten();
    }

    @Test
    void unattachedTicketCannotUseAnActiveManualPlan() {
        var req = seatedRequest("manual", "active", ticketId, null);
        when(ticketServiceClient.getTicket(ticketId)).thenReturn(GetTicketResponse.newBuilder()
                .setTicketId(ticketId.toString()).build());
        assertThatThrownBy(() -> orderService.createSeatedOrder(userId, req))
                .isInstanceOf(BadRequestException.class);
        verify(venueServiceClient, never()).reserveHeldSeats(any(), any(), any(), any(), any(), any());
        assertNothingWritten();
    }

    // ── An order that cannot be charged is not made ──────────────────────────

    /** One request at {@code prices} per seat, or per ticket when there is no plan. */
    private CreateOrderRequest pricedRequest(String kind, List<String> prices) {
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId(ticketId.toString());
        req.setQuantity(prices.size());
        when(orderTicketRepository.findById(ticketId)).thenReturn(Optional.of(ticket));
        when(orderRepository.save(any(Order.class))).thenAnswer(inv -> inv.getArgument(0));
        if ("ga".equals(kind)) {
            when(ticketServiceClient.reserveQuota(
                    eq(ticketId.toString()), any(UUID.class), eq(userId), eq(prices.size()), any(Instant.class)))
                    .thenAnswer(inv -> buildReserveResponse(inv.getArgument(1), prices.size()).toBuilder()
                            .setPrice(prices.getFirst()).build());
            return req;
        }
        UUID planId = UUID.randomUUID();
        UUID sectionId = UUID.randomUUID();
        List<SeatDetail> seats = prices.stream()
                .map(price -> buildSeatDetail(UUID.randomUUID(), sectionId, "A1").toBuilder()
                        .setPrice(price).build())
                .toList();
        req.setPlanId(planId.toString());
        if ("seated_manual".equals(kind)) {
            stubActivePlan(planId, "manual");
            req.setSeatIds(seats.stream().map(SeatDetail::getSeatId).toList());
            when(venueServiceClient.reserveHeldSeats(
                    anyString(), anyString(), any(UUID.class), eq(userId), anyList(), any(Instant.class)))
                    .thenReturn(ReserveHeldSeatsResponse.newBuilder().setSuccess(true).addAllSeats(seats).build());
        } else {
            stubActivePlan(planId, "auto");
            req.setSectionId(sectionId.toString());
            when(venueServiceClient.autoAssignAndReserve(
                    anyString(), anyString(), anyString(), any(UUID.class), eq(userId),
                    eq(prices.size()), any(Instant.class)))
                    .thenReturn(AutoAssignAndReserveResponse.newBuilder().setSuccess(true).addAllSeats(seats).build());
        }
        return req;
    }

    private OrderResponse place(String kind, CreateOrderRequest req, String key) {
        return ("ga".equals(kind)
                ? orderService.createOrder(userId, req, key)
                : orderService.createSeatedOrder(userId, req, key)).order();
    }

    private void verifyReleased(String kind, int times) {
        if ("ga".equals(kind)) {
            verify(ticketServiceClient, times(times)).releaseReservation(any(UUID.class), eq("COMPENSATION"));
        } else {
            verify(venueServiceClient, times(times)).releaseSeatReservation(any(UUID.class), eq("COMPENSATION"));
        }
    }

    @ParameterizedTest
    @CsvSource({
            "ga, 454544.08, 454544.08, 999999.98",
            "seated_manual, 454544.08, 454544.08, 999999.98",
            "seated_auto, 454544.08, 454544.08, 999999.98",
            // Two equal prices cannot add up to exactly the limit.
            "seated_manual, 454544.08, 454544.09, 999999.99",
            "seated_auto, 454544.08, 454544.09, 999999.99"})
    void orderUpToTheHighestTotal_isMade(String kind, String first, String second, String total) {
        OrderResponse order = place(kind, pricedRequest(kind, List.of(first, second)), null);

        assertThat(order.getTotal()).isEqualTo(total);
        verify(orderRepository).save(any(Order.class));
        verify(outboxRepository).save(any());
        verifyReleased(kind, 0);
    }

    @Test
    void gaOrderAtExactlyTheHighestTotal_isMade() {
        OrderResponse order = place("ga",
                pricedRequest("ga", Collections.nCopies(22, "41320.95")), null);

        assertThat(order.getTotal()).isEqualTo("999999.99");
        verifyReleased("ga", 0);
    }

    @ParameterizedTest
    @CsvSource({
            // $1,000,000.00, one cent above the limit.
            "ga, 454544.09", "seated_manual, 454544.09", "seated_auto, 454544.09",
            // Above what the integer columns hold.
            "ga, 9999999999.99", "seated_manual, 9999999999.99", "seated_auto, 9999999999.99"})
    void orderAboveTheHighestTotal_leavesNothingAndReturnsThePlaces(String kind, String price) {
        CreateOrderRequest req = pricedRequest(kind, List.of(price, price));

        for (int attempt = 1; attempt <= 2; attempt++) {
            assertThatThrownBy(() -> place(kind, req, null))
                    .isInstanceOf(OrderTotalTooHighException.class)
                    .hasMessageContaining("too high for one order")
                    .hasMessageContaining("$999,999.99");
            verifyReleased(kind, attempt);
        }
        assertNothingWritten();
    }

    @ParameterizedTest
    @ValueSource(strings = {"ga", "seated_manual", "seated_auto"})
    void keyedOrderAboveTheHighestTotal_alsoReturnsThePlaces(String kind) {
        CreateOrderRequest req = pricedRequest(kind, List.of("454544.09", "454544.09"));

        assertThatThrownBy(() -> place(kind, req, KEY)).isInstanceOf(OrderTotalTooHighException.class);

        verifyReleased(kind, 1);
        assertNothingWritten();
        assertThat(meterRegistry.counter("order.keyed.uncompensated", "flow", kind).count()).isZero();

        // The key's reservation is released for good, so sending it again reserves nothing.
        var released = new com.ticketing.orders.grpc.ReservationReleasedException("released");
        when(ticketServiceClient.reserveQuota(
                anyString(), any(UUID.class), any(UUID.class), anyInt(), any(Instant.class))).thenThrow(released);
        when(venueServiceClient.reserveHeldSeats(
                anyString(), anyString(), any(UUID.class), any(UUID.class), anyList(), any(Instant.class)))
                .thenThrow(released);
        when(venueServiceClient.autoAssignAndReserve(
                anyString(), anyString(), anyString(), any(UUID.class), any(UUID.class), anyInt(), any(Instant.class)))
                .thenThrow(released);
        assertThatThrownBy(() -> place(kind, req, KEY))
                .isInstanceOf(com.ticketing.orders.exception.IdempotencyKeyExhaustedException.class);
        assertNothingWritten();
        verifyReleased(kind, 1);
    }

    @Test
    void paidOrderThatCannotBeFulfilled_keepsTheAmountThatWasCaptured() {
        for (OrderStatus status : List.of(OrderStatus.AWAITING_PAYMENT, OrderStatus.CANCELLED)) {
            Order order = gaOrder(status);
            lockReturns(order);
            when(ticketServiceClient.finalizeReservation(eq(order.getReservationId()), anyString()))
                    .thenReturn(false);

            orderService.markComplete(orderId, 5649);

            assertThat(order.getCancelReason()).isEqualTo(CancelReason.UNFULFILLABLE_REFUNDED);
            assertThat(OrderResponse.from(order, List.of()).getTotal()).isEqualTo("56.49");
        }
    }
}
