package com.ticketing.orders.integration;

import com.ticketing.orders.dto.CreateOrderRequest;
import com.ticketing.orders.dto.OrderResponse;
import com.ticketing.orders.entity.OrderStatus;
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
import com.ticketing.orders.kafka.TicketEventConsumer;
import com.ticketing.orders.service.OrderService;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.flywaydb.core.Flyway;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.EnumSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.test.web.server.LocalServerPort;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.kafka.support.Acknowledgment;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;
import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;

import java.math.BigDecimal;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.sql.Connection;
import java.sql.DriverManager;
import java.sql.SQLException;
import java.time.Instant;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicInteger;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyInt;
import static org.mockito.ArgumentMatchers.anyList;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.doAnswer;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

/**
 * An order keeps the price it was made at, whatever happens to the ticket afterwards.
 *
 * <p>The database starts as an installation from before {@code orders.unit_price}, with orders
 * in every state, so the application's own startup performs the upgrade. Amounts are written
 * by hand: 10% service fee and $1.50 per ticket.
 */
@SpringBootTest(webEnvironment = SpringBootTest.WebEnvironment.RANDOM_PORT, properties = {
        "spring.kafka.listener.auto-startup=false",
        "order.ticket-replica.reconcile-interval-ms=3600000"})
@ActiveProfiles("test")
@DirtiesContext // stops this context from polling its containers once they are gone
@Testcontainers
class OrderPriceIntegrationTest {

    @Container
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>(
            DockerImageName.parse("postgres:16-alpine"));

    private static final UUID BUYER = UUID.randomUUID();
    /** The ticket of the orders below. Made at 24.755, now $40.00. */
    private static final UUID OLD_TICKET = UUID.randomUUID();

    private static final UUID OPEN_WITH_EVENT = UUID.randomUUID();
    private static final UUID OPEN_WITHOUT_EVENT = UUID.randomUUID();
    private static final UUID OPEN_SEATED = UUID.randomUUID();
    private static final UUID PAID_WITH_AMOUNT = UUID.randomUUID();
    private static final UUID PAID_UNEVEN_AMOUNT = UUID.randomUUID();
    private static final UUID PAID_YESTERDAY = UUID.randomUUID();
    private static final UUID PAID_WITH_NEITHER = UUID.randomUUID();
    private static final UUID CANCELLED = UUID.randomUUID();
    private static final UUID REFUNDED_WITH_NEITHER = UUID.randomUUID();

    @DynamicPropertySource
    static void overrideProperties(DynamicPropertyRegistry registry) throws SQLException {
        seedBeforeUpgrade();
        registry.add("spring.datasource.url", postgres::getJdbcUrl);
        registry.add("spring.datasource.username", postgres::getUsername);
        registry.add("spring.datasource.password", postgres::getPassword);
        registry.add("spring.datasource.driver-class-name", () -> "org.postgresql.Driver");
        registry.add("spring.kafka.bootstrap-servers", () -> "localhost:1");
    }

    private static void seedBeforeUpgrade() throws SQLException {
        Flyway.configure()
                .dataSource(postgres.getJdbcUrl(), postgres.getUsername(), postgres.getPassword())
                .target("11")
                .load()
                .migrate();
        try (var db = DriverManager.getConnection(
                postgres.getJdbcUrl(), postgres.getUsername(), postgres.getPassword())) {
            execute(db, "INSERT INTO order_tickets (id, title, price, ticket_version) VALUES (?, 'Show', 40.00, 5)",
                    OLD_TICKET);
            insertOrder(db, OPEN_WITH_EVENT, "AWAITING_PAYMENT", "GA", null, null);
            insertCreatedEvent(db, OPEN_WITH_EVENT, "24.76");
            insertOrder(db, OPEN_WITHOUT_EVENT, "CREATED", "GA", null, null);
            insertOrder(db, OPEN_SEATED, "CREATED", "MANUAL_SEATED", null, null);
            insertCreatedEvent(db, OPEN_SEATED, "24.76");
            for (String price : List.of("20.00", "45.00")) {
                execute(db, "INSERT INTO order_seats (order_id, seat_id, section_id, seat_label, price) "
                                + "VALUES (?, gen_random_uuid(), gen_random_uuid(), 'A1', ?)",
                        OPEN_SEATED, new BigDecimal(price));
            }
            insertOrder(db, PAID_WITH_AMOUNT, "COMPLETE", "GA", 5747, null);
            insertOrder(db, PAID_UNEVEN_AMOUNT, "COMPLETE", "GA", 5748, null);
            insertOrder(db, PAID_YESTERDAY, "COMPLETE", "GA", null, null);
            insertCreatedEvent(db, PAID_YESTERDAY, "24.76");
            insertOrder(db, PAID_WITH_NEITHER, "COMPLETE", "GA", null, null);
            insertOrder(db, CANCELLED, "CANCELLED", "GA", null, "EXPIRED");
            insertOrder(db, REFUNDED_WITH_NEITHER, "CANCELLED", "GA", null, "UNFULFILLABLE_REFUNDED");
        }
    }

    private static void insertOrder(Connection db, UUID id, String status, String type, Integer captured,
                                    String cancelReason) throws SQLException {
        execute(db, "INSERT INTO orders (id, user_id, status, expires_at, ticket_id, reservation_id, quantity, "
                        + "order_type, captured_amount, cancel_reason) "
                        + "VALUES (?, ?, ?, now() + interval '1 hour', ?, gen_random_uuid(), 2, ?, ?::int, ?)",
                id, BUYER, status, OLD_TICKET, type, captured, cancelReason);
    }

    private static void insertCreatedEvent(Connection db, UUID orderId, String price) throws SQLException {
        execute(db, "INSERT INTO outbox (topic, partition_key, published, payload) "
                        + "VALUES ('orders.order.created', ?, true, ?::jsonb)",
                orderId.toString(), "{\"data\":{\"orderId\":\"%s\",\"ticketPrice\":%s}}".formatted(orderId, price));
    }

    private static void execute(Connection db, String sql, Object... values) throws SQLException {
        try (var statement = db.prepareStatement(sql)) {
            for (int i = 0; i < values.length; i++) {
                statement.setObject(i + 1, values[i]);
            }
            statement.executeUpdate();
        }
    }

    @MockitoBean
    TicketServiceClient ticketServiceClient;

    @MockitoBean
    VenueServiceClient venueServiceClient;

    @Autowired
    OrderService orderService;

    @Autowired
    TicketEventConsumer ticketConsumer;

    @Autowired
    PaymentEventConsumer paymentConsumer;

    @Autowired
    JdbcTemplate jdbc;

    @LocalServerPort
    int port;

    private final ObjectMapper mapper = new ObjectMapper();
    private final Map<UUID, GetTicketResponse> tickets = new ConcurrentHashMap<>();

    @BeforeEach
    void stubTicketService() {
        when(ticketServiceClient.getTicket(any(UUID.class))).thenAnswer(inv -> tickets.get(inv.<UUID>getArgument(0)));
        when(ticketServiceClient.finalizeReservation(any(UUID.class), anyString())).thenReturn(true);
        when(venueServiceClient.finalizeSeatReservation(any(UUID.class), anyString())).thenReturn(true);
    }

    // ── Orders made before the upgrade ───────────────────────────────────────

    @Test
    void ordersFromBeforeTheUpgrade_areFixedAtTheEarliestPriceKnown() throws Exception {
        for (String price : List.of("40.00", "55.00")) {
            reprice(OLD_TICKET, "40.00".equals(price) ? 6 : 7, price);

            assertShown(BUYER, OPEN_WITH_EVENT, "49.52", "4.95", "3.00", "57.47");
            assertShown(BUYER, OPEN_WITHOUT_EVENT, "80.00", "8.00", "3.00", "91.00");
            assertShown(BUYER, OPEN_SEATED, "65.00", "6.50", "3.00", "74.50");
            assertShown(BUYER, PAID_WITH_AMOUNT, "49.52", "4.95", "3.00", "57.47");
            // Half of $49.53 is no whole cent. The unit price must still not follow the ticket.
            assertShown(BUYER, PAID_UNEVEN_AMOUNT, "49.53", "4.95", "3.00", "57.48");
            assertThat(orderJson(BUYER, PAID_UNEVEN_AMOUNT).path("ticket").path("price").asString())
                    .isEqualTo("24.77");
            assertShown(BUYER, PAID_YESTERDAY, "49.52", "4.95", "3.00", "57.47");
            assertShown(BUYER, CANCELLED, "80.00", "8.00", "3.00", "91.00");
        }
        // Nothing says what these were paid at, so they still follow the ticket: 2 x $55.00.
        assertShown(BUYER, PAID_WITH_NEITHER, "110.00", "11.00", "3.00", "124.00");
        assertShown(BUYER, REFUNDED_WITH_NEITHER, "110.00", "11.00", "3.00", "124.00");
        assertThat(jdbc.queryForList("SELECT id FROM orders WHERE user_id = ? AND unit_price IS NULL",
                UUID.class, BUYER)).containsExactlyInAnyOrder(
                OPEN_SEATED, PAID_WITH_AMOUNT, PAID_UNEVEN_AMOUNT, PAID_WITH_NEITHER, REFUNDED_WITH_NEITHER);
    }

    @Test
    void orderInsertedByAnOlderPod_getsThePriceThatPodUsed() throws Exception {
        UUID ticket = UUID.randomUUID();
        UUID buyer = UUID.randomUUID();
        UUID order = UUID.randomUUID();
        reprice(ticket, 1, "24.76");
        // Exactly the columns the previous version writes.
        jdbc.update("INSERT INTO orders (id, user_id, status, expires_at, ticket_id, version, created_at, "
                + "updated_at, reservation_id, quantity, order_type, plan_id, section_id, request_fingerprint, "
                + "cancel_reason, captured_amount) VALUES (?, ?, 'CREATED', now() + interval '1 hour', ?, 0, now(), "
                + "now(), gen_random_uuid(), 2, 'GA', NULL, NULL, NULL, NULL, NULL)", order, buyer, ticket);

        reprice(ticket, 2, "40.00");
        assertShown(buyer, order, "49.52", "4.95", "3.00", "57.47");

        capture(order, 5747);
        reprice(ticket, 3, "50.00");
        assertShown(buyer, order, "49.52", "4.95", "3.00", "57.47");
    }

    @Test
    void amountCapturedByAnOlderPod_isTheTotal_evenIfItDiffersFromTheOrdersPrice() throws Exception {
        UUID ticket = UUID.randomUUID();
        UUID buyer = UUID.randomUUID();
        reprice(ticket, 1, "24.755");
        UUID order = Kind.GA.place(this, buyer, ticket);

        // The previous version priced the order from the ticket's price at payment, $40.00.
        capture(order, 9100);

        assertShown(buyer, order, "80.00", "8.00", "3.00", "91.00");
        assertThat(orderService.refundEligibility(order, buyer).refundableAmount()).isEqualTo(9100);
    }

    // ── A reprice at every step ──────────────────────────────────────────────

    /** Two tickets each. GA at 24.755, a zone at $20.00, and seats at $20.00 and $45.00. */
    enum Kind {
        GA("49.52", "4.95", "57.47", 5747),
        ZONE("40.00", "4.00", "47.00", 4700),
        SEATS("65.00", "6.50", "74.50", 7450);

        final String subtotal;
        final String serviceFee;
        final String total;
        final int cents;

        Kind(String subtotal, String serviceFee, String total, int cents) {
            this.subtotal = subtotal;
            this.serviceFee = serviceFee;
            this.total = total;
            this.cents = cents;
        }

        UUID place(OrderPriceIntegrationTest test, UUID buyer, UUID ticket) {
            return switch (this) {
                case GA -> test.placeGa(buyer, ticket, "24.755");
                case ZONE -> test.placeSeated(buyer, ticket, "auto", "20.00", "20.00");
                case SEATS -> test.placeSeated(buyer, ticket, "manual", "20.00", "45.00");
            };
        }
    }

    @ParameterizedTest
    @EnumSource(Kind.class)
    void repriceAtAnyStep_changesNothing(Kind kind) throws Exception {
        UUID ticket = UUID.randomUUID();
        UUID buyer = UUID.randomUUID();
        reprice(ticket, 1, "24.755");
        UUID order = kind.place(this, buyer, ticket);

        reprice(ticket, 2, "40.00"); // unpaid
        assertShown(buyer, order, kind.subtotal, kind.serviceFee, "3.00", kind.total);

        orderService.markAwaitingPayment(order);
        reprice(ticket, 3, "50.00"); // payment pending
        assertShown(buyer, order, kind.subtotal, kind.serviceFee, "3.00", kind.total);
        // payment-service charges this figure.
        assertThat(orderJson(buyer, order).path("total").asString()).isEqualTo(kind.total);

        capture(order, kind.cents);
        reprice(ticket, 4, "60.00"); // paid
        assertShown(buyer, order, kind.subtotal, kind.serviceFee, "3.00", kind.total);
        assertThat(orderService.getOrder(order, buyer).getStatus()).isEqualTo(OrderStatus.COMPLETE);
        assertThat(orderService.refundEligibility(order, buyer).refundableAmount()).isEqualTo(kind.cents);

        reprice(ticket, 1, "24.755"); // a replayed event
        reprice(ticket, 9, "1.00");
        assertShown(buyer, order, kind.subtotal, kind.serviceFee, "3.00", kind.total);
    }

    @ParameterizedTest
    @EnumSource(Kind.class)
    void refundedBecauseItCouldNotBeFulfilled_keepsTheAmount(Kind kind) throws Exception {
        UUID ticket = UUID.randomUUID();
        UUID buyer = UUID.randomUUID();
        UUID order = kind.place(this, buyer, ticket);
        when(ticketServiceClient.finalizeReservation(any(UUID.class), anyString())).thenReturn(false);
        when(venueServiceClient.finalizeSeatReservation(any(UUID.class), anyString())).thenReturn(false);

        capture(order, kind.cents);
        reprice(ticket, 9, "60.00");

        assertShown(buyer, order, kind.subtotal, kind.serviceFee, "3.00", kind.total);
        assertThat(jdbc.queryForObject("SELECT captured_amount FROM orders WHERE id = ?", Integer.class, order))
                .isEqualTo(kind.cents);
    }

    // ── The ticket copy lags ─────────────────────────────────────────────────

    @Test
    void newOrder_takesTheReservedPrice_notTheOneInALaggingCopy() throws Exception {
        UUID ticket = UUID.randomUUID();
        UUID buyer = UUID.randomUUID();
        reprice(ticket, 1, "10.00");

        UUID order = placeGa(buyer, ticket, "24.755");

        assertShown(buyer, order, "49.52", "4.95", "3.00", "57.47");
        assertThat(orderJson(buyer, order).path("ticket").path("price").asString()).isEqualTo("24.76");
        assertThat(eventPrice(order)).isEqualByComparingTo("24.76");

        reprice(ticket, 2, "24.755"); // the event the copy was waiting for
        reprice(ticket, 1, "10.00");  // the old one again
        assertShown(buyer, order, "49.52", "4.95", "3.00", "57.47");
    }

    @Test
    void createdEventOfASeatedOrder_statesASeatPrice_notTheStoredTicketPrice() {
        UUID ticket = UUID.randomUUID();
        reprice(ticket, 1, "9876.54");

        assertThat(eventPrice(Kind.SEATS.place(this, UUID.randomUUID(), ticket))).isEqualByComparingTo("20.00");
    }

    // ── An order that cannot be charged ──────────────────────────────────────

    @Test
    void orderAboveTheHighestTotal_isRefusedOverRestAndGraphQl_andLeavesNothing() throws Exception {
        UUID ticket = UUID.randomUUID();
        UUID buyer = UUID.randomUUID();
        stubQuota(ticket, "454544.09");
        String message = "The total is too high for one order. An order can be at most $999,999.99, "
                + "fees included. Choose fewer tickets.";
        Map<String, Object> input = Map.of("ticketId", ticket.toString(), "quantity", 2);

        var rest = post(buyer, "/api/orders", input);
        assertThat(rest.statusCode()).isEqualTo(422);
        JsonNode error = mapper.readTree(rest.body()).path("error");
        assertThat(error.path("code").asString()).isEqualTo("ORDER_TOTAL_TOO_HIGH");
        assertThat(error.path("message").asString()).isEqualTo(message);

        var graphql = post(buyer, "/graphql", Map.of(
                "query", "mutation($input: CreateOrderInput!) { createOrder(input: $input) { id } }",
                "variables", Map.of("input", input)));
        JsonNode errors = mapper.readTree(graphql.body()).path("errors");
        assertThat(errors.path(0).path("message").asString()).as("%s", errors).isEqualTo(message);
        assertThat(errors.path(0).path("extensions").path("code").asString()).isEqualTo("ORDER_TOTAL_TOO_HIGH");

        assertThat(orderService.listOrders(buyer)).isEmpty();
        assertThat(jdbc.queryForObject("SELECT count(*) FROM outbox WHERE payload::text LIKE ?", Integer.class,
                "%" + ticket + "%")).isZero();
        verify(ticketServiceClient, org.mockito.Mockito.times(2))
                .releaseReservation(any(UUID.class), eq("COMPENSATION"));

        stubQuota(ticket, "454544.08");
        assertThat(post(buyer, "/api/orders", input).statusCode()).isEqualTo(201);
        assertThat(orderService.listOrders(buyer)).extracting(OrderResponse::getTotal).containsExactly("999999.98");
    }

    /**
     * Two requests with one key, and a reprice between them. ticket-service answers the second
     * with the new price, so it is refused and releases the reservation the first one commits
     * its order on. A released reservation cannot be finalized, so the payment is refunded.
     */
    @Test
    void orderWhoseReservationARefusedDuplicateReleased_isRefundedOncePaid() throws Exception {
        UUID ticket = UUID.randomUUID();
        UUID buyer = UUID.randomUUID();
        tickets.put(ticket, snapshot(ticket, "", 1, "24.76"));
        CreateOrderRequest request = new CreateOrderRequest();
        request.setTicketId(ticket.toString());
        request.setQuantity(2);
        Set<UUID> released = ConcurrentHashMap.newKeySet();
        doAnswer(inv -> released.add(inv.getArgument(0)))
                .when(ticketServiceClient).releaseReservation(any(UUID.class), anyString());
        when(ticketServiceClient.finalizeReservation(any(UUID.class), anyString()))
                .thenAnswer(inv -> !released.contains(inv.<UUID>getArgument(0)));
        AtomicInteger calls = new AtomicInteger();
        when(ticketServiceClient.reserveQuota(
                eq(ticket.toString()), any(UUID.class), any(UUID.class), anyInt(), any(Instant.class)))
                .thenAnswer(inv -> {
                    boolean first = calls.incrementAndGet() == 1;
                    if (first) { // the duplicate runs before the first request commits
                        assertThatThrownBy(() -> orderService.createOrder(buyer, request, "one-key-for-both"))
                                .isInstanceOf(OrderTotalTooHighException.class);
                    }
                    return ReserveQuotaResponse.newBuilder().setSuccess(true)
                            .setReservationId(inv.getArgument(1).toString()).setTicketId(ticket.toString())
                            .setTitle("Show").setPrice(first ? "24.76" : "454544.09").setQuantity(2).build();
                });

        UUID order = orderService.createOrder(buyer, request, "one-key-for-both").order().getId();
        assertThat(released).hasSize(1);
        capture(order, 5747);

        assertThat(orderService.getOrder(order, buyer).getStatus()).isEqualTo(OrderStatus.CANCELLED);
        assertThat(jdbc.queryForList("SELECT topic FROM outbox WHERE partition_key = ?", String.class,
                order.toString())).containsExactlyInAnyOrder(
                "orders.order.created", "orders.order.cancelled", "orders.order.unfulfillable");
    }

    // ── helpers ──────────────────────────────────────────────────────────────

    private void stubQuota(UUID ticket, String price) {
        when(ticketServiceClient.reserveQuota(
                eq(ticket.toString()), any(UUID.class), any(UUID.class), anyInt(), any(Instant.class)))
                .thenAnswer(inv -> ReserveQuotaResponse.newBuilder()
                        .setSuccess(true).setReservationId(inv.getArgument(1).toString())
                        .setTicketId(ticket.toString()).setTitle("Show").setPrice(price)
                        .setQuantity(inv.<Integer>getArgument(3)).build());
        tickets.putIfAbsent(ticket, snapshot(ticket, "", 1, price));
    }

    private UUID placeGa(UUID buyer, UUID ticket, String price) {
        stubQuota(ticket, price);
        CreateOrderRequest request = new CreateOrderRequest();
        request.setTicketId(ticket.toString());
        request.setQuantity(2);
        return orderService.createOrder(buyer, request).getId();
    }

    private UUID placeSeated(UUID buyer, UUID ticket, String mode, String... prices) {
        String plan = UUID.randomUUID().toString();
        String section = UUID.randomUUID().toString();
        List<SeatDetail> seats = java.util.stream.Stream.of(prices)
                .map(price -> SeatDetail.newBuilder().setSeatId(UUID.randomUUID().toString())
                        .setSectionId(section).setSeatLabel("A1").setPrice(price).build())
                .toList();
        tickets.put(ticket, snapshot(ticket, plan, 1, "24.755"));
        when(venueServiceClient.getSeatingPlan(plan)).thenReturn(GetSeatingPlanResponse.newBuilder()
                .setPlanId(plan).setTicketId(ticket.toString()).setStatus("active").setAssignmentMode(mode).build());
        when(venueServiceClient.reserveHeldSeats(eq(plan), anyString(), any(UUID.class), any(UUID.class),
                anyList(), any(Instant.class)))
                .thenReturn(ReserveHeldSeatsResponse.newBuilder().setSuccess(true).addAllSeats(seats).build());
        when(venueServiceClient.autoAssignAndReserve(eq(plan), anyString(), anyString(), any(UUID.class),
                any(UUID.class), anyInt(), any(Instant.class)))
                .thenReturn(AutoAssignAndReserveResponse.newBuilder().setSuccess(true).addAllSeats(seats).build());

        CreateOrderRequest request = new CreateOrderRequest();
        request.setTicketId(ticket.toString());
        request.setPlanId(plan);
        request.setQuantity(seats.size());
        if ("manual".equals(mode)) {
            request.setSeatIds(seats.stream().map(SeatDetail::getSeatId).toList());
        } else {
            request.setSectionId(section);
        }
        return orderService.createSeatedOrder(buyer, request).getId();
    }

    private static GetTicketResponse snapshot(UUID ticket, String plan, int version, String price) {
        return GetTicketResponse.newBuilder().setTicketId(ticket.toString()).setSeatingPlanId(plan)
                .setTitle("Show").setPrice(price).setVersion(version).build();
    }

    /** The ticket event of a price edit, in the shape ticket-service publishes. */
    private void reprice(UUID ticket, int version, String price) {
        tickets.computeIfAbsent(ticket, id -> snapshot(id, "", version, price));
        ticketConsumer.onTicketEvent(new ConsumerRecord<>("tickets.ticket.updated", 0, 0L, "key", """
                {"data":{"id":"%s","title":"Show","price":"%s","version":%d,\
                "event":{"startsAt":"2099-01-01T10:00:00Z"}}}""".formatted(ticket, price, version)),
                mock(Acknowledgment.class));
    }

    private void capture(UUID order, int cents) {
        paymentConsumer.onPaymentCaptured(new ConsumerRecord<>("payments.payment.captured", 0, 0L, "key",
                "{\"data\":{\"orderId\":\"%s\",\"amount\":%d}}".formatted(order, cents)),
                mock(Acknowledgment.class));
    }

    private BigDecimal eventPrice(UUID order) {
        return jdbc.queryForObject("SELECT (payload -> 'data' ->> 'ticketPrice')::numeric FROM outbox "
                + "WHERE topic = 'orders.order.created' AND partition_key = ?", BigDecimal.class, order.toString());
    }

    private HttpResponse<String> post(UUID buyer, String path, Object body) throws Exception {
        return send(HttpRequest.newBuilder(URI.create("http://localhost:" + port + path))
                .header("Content-Type", "application/json").header("X-User-Id", buyer.toString())
                .POST(HttpRequest.BodyPublishers.ofString(mapper.writeValueAsString(body))));
    }

    private JsonNode orderJson(UUID buyer, UUID order) throws Exception {
        return mapper.readTree(send(HttpRequest.newBuilder(
                URI.create("http://localhost:" + port + "/api/orders/" + order))
                .header("X-User-Id", buyer.toString())).body());
    }

    private static HttpResponse<String> send(HttpRequest.Builder request) throws Exception {
        try (HttpClient http = HttpClient.newHttpClient()) {
            return http.send(request.build(), HttpResponse.BodyHandlers.ofString());
        }
    }

    /** The same amounts on the order page, in My orders and in the order payment-service reads. */
    private void assertShown(UUID buyer, UUID order, String subtotal, String serviceFee, String facilityFee,
                             String total) throws Exception {
        OrderResponse listed = orderService.listOrders(buyer).stream()
                .filter(o -> o.getId().equals(order)).findFirst().orElseThrow();
        for (OrderResponse shown : List.of(orderService.getOrder(order, buyer), listed)) {
            assertThat(List.of(shown.getSubtotal(), shown.getServiceFee(), shown.getFacilityFee(), shown.getTotal()))
                    .containsExactly(subtotal, serviceFee, facilityFee, total);
        }
        assertThat(orderJson(buyer, order).path("total").asString()).isEqualTo(total);
    }
}
