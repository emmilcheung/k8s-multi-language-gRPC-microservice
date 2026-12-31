package com.ticketing.orders.integration;

import java.time.Duration;
import com.ticketing.orders.repository.AbandonedPurchases;
import com.ticketing.orders.grpc.ReleaseResult;
import com.ticketing.orders.exception.PurchaseLimitException;
import com.ticketing.orders.exception.SeatContentionException;
import com.ticketing.orders.grpc.AutoAssignAndReserveResponse;
import com.ticketing.orders.grpc.GetSeatingPlanResponse;
import com.ticketing.orders.grpc.GetTicketResponse;
import com.ticketing.orders.grpc.ReserveHeldSeatsResponse;
import com.ticketing.orders.grpc.ReserveQuotaResponse;
import com.ticketing.orders.grpc.SeatDetail;
import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.grpc.VenueServiceClient;
import com.ticketing.orders.repository.OrderRepository;
import com.ticketing.orders.service.IdempotencyKeys;
import com.ticketing.orders.service.PurchaseAbandonment;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.EnumSource;
import org.mockito.stubbing.Answer;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.test.web.server.LocalServerPort;
import org.springframework.http.HttpStatus;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.web.server.ResponseStatusException;
import org.testcontainers.containers.GenericContainer;
import org.testcontainers.containers.KafkaContainer;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;
import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;

import javax.sql.DataSource;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Instant;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyInt;
import static org.mockito.ArgumentMatchers.anyList;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.Mockito.doAnswer;
import static org.mockito.Mockito.when;

/**
 * The shop sends one idempotency key per purchase over GraphQL and repeats it
 * when an answer is late. One key must make at most one order.
 */
@SpringBootTest(webEnvironment = SpringBootTest.WebEnvironment.RANDOM_PORT)
@ActiveProfiles("test")
@DirtiesContext // stops this context from polling its containers once they are gone
@Testcontainers
class PurchaseIntentIntegrationTest {

    @Container
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>(
            DockerImageName.parse("postgres:16-alpine"))
            .withDatabaseName("order_test")
            .withUsername("test")
            .withPassword("test");

    @Container
    static KafkaContainer kafka = new KafkaContainer(
            DockerImageName.parse("confluentinc/cp-kafka:7.6.1"));

    @Container
    static GenericContainer<?> redis = new GenericContainer<>(
            DockerImageName.parse("redis:7-alpine")).withExposedPorts(6379);

    @DynamicPropertySource
    static void overrideProperties(DynamicPropertyRegistry registry) {
        registry.add("spring.datasource.url", postgres::getJdbcUrl);
        registry.add("spring.datasource.username", postgres::getUsername);
        registry.add("spring.datasource.password", postgres::getPassword);
        registry.add("spring.datasource.driver-class-name", () -> "org.postgresql.Driver");
        registry.add("spring.kafka.bootstrap-servers", kafka::getBootstrapServers);
        // The retry is run by the tests themselves.
        registry.add("order.abandoned-release.interval-ms", () -> "3600000");
        registry.add("redis.url", () -> "redis://" + redis.getHost() + ":" + redis.getMappedPort(6379));
    }

    /** The three ways the server makes an order. Priced zones are assigned automatically. */
    enum Way { GENERAL_ADMISSION, CHOSEN_SEATS, ASSIGNED_SEATS }

    /**
     * How ticket-service or venue-service says no, and what GraphQL then answers.
     * A refusal with no code here reaches the shop as a generic internal error.
     */
    enum Refusal {
        LIMIT_REACHED(Way.GENERAL_ADMISSION, null, null),
        SOLD_OUT(Way.GENERAL_ADMISSION, null, null),
        SEATS_TAKEN(Way.CHOSEN_SEATS, "CONFLICT", "Some seats are no longer available: "),
        SEAT_LIMIT_REACHED(Way.CHOSEN_SEATS, "PURCHASE_LIMIT", "Purchase limit exceeded for this ticket"),
        SECTION_SOLD_OUT(Way.ASSIGNED_SEATS, "CONFLICT", "Not enough seats are available in this section"),
        ASSIGNMENT_LIMIT_REACHED(Way.ASSIGNED_SEATS, "PURCHASE_LIMIT", "Purchase limit exceeded for this ticket"),
        SEATS_CONTENDED(Way.ASSIGNED_SEATS, "SEATS_CONTENDED",
                "Other buyers are taking these seats right now. Please try again.");

        final Way way;
        final String code;
        final String message;

        Refusal(Way way, String code, String message) {
            this.way = way;
            this.code = code;
            this.message = message;
        }
    }

    @MockitoBean
    VenueServiceClient venueServiceClient;

    @MockitoBean
    TicketServiceClient ticketServiceClient;

    @Autowired
    OrderRepository orderRepository;

    @Autowired
    JdbcTemplate jdbc;

    @Autowired
    DataSource dataSource;

    @Autowired
    PurchaseAbandonment purchaseAbandonment;

    @Autowired
    AbandonedPurchases abandonedPurchases;

    @LocalServerPort
    int port;

    private final ObjectMapper mapper = new ObjectMapper();
    private final HttpClient http = HttpClient.newHttpClient();
    private final UUID userId = UUID.randomUUID();
    private final UUID ticketId = UUID.randomUUID();
    private final String planId = UUID.randomUUID().toString();
    private final String sectionId = UUID.randomUUID().toString();
    private final String seatId = UUID.randomUUID().toString();

    /** Requests that reached the step that takes places. */
    private final AtomicInteger reserves = new AtomicInteger();

    // ── Stand-ins ─────────────────────────────────────────────────────────────

    private Object accept() {
        return ReserveQuotaResponse.newBuilder().setSuccess(true)
                .setTitle("Concert").setPrice("10.00").setQuantity(1).build();
    }

    private SeatDetail seat() {
        return SeatDetail.newBuilder().setSeatId(seatId).setSectionId(sectionId)
                .setSeatLabel("A1").setPrice("10.00").build();
    }

    private Object accept(Way way) {
        return switch (way) {
            case GENERAL_ADMISSION -> accept();
            case CHOSEN_SEATS -> ReserveHeldSeatsResponse.newBuilder().setSuccess(true).addSeats(seat()).build();
            case ASSIGNED_SEATS -> AutoAssignAndReserveResponse.newBuilder().setSuccess(true).addSeats(seat()).build();
        };
    }

    private Object refuse(Refusal refusal) {
        return switch (refusal) {
            // What the two clients make of each gRPC status.
            case LIMIT_REACHED -> throw new ResponseStatusException(
                    HttpStatus.UNPROCESSABLE_ENTITY, "Purchase limit exceeded for this ticket");
            case SOLD_OUT -> throw new ResponseStatusException(
                    HttpStatus.CONFLICT, "Ticket is sold out or quota exceeded: " + ticketId);
            case SEAT_LIMIT_REACHED, ASSIGNMENT_LIMIT_REACHED -> throw new PurchaseLimitException();
            case SEATS_CONTENDED -> throw new SeatContentionException();
            case SEATS_TAKEN -> ReserveHeldSeatsResponse.newBuilder()
                    .setSuccess(false).addUnavailableSeatIds(seatId).build();
            case SECTION_SOLD_OUT -> AutoAssignAndReserveResponse.newBuilder().setSuccess(false).build();
        };
    }

    /** Sets up the ticket, its plan and what the reserve step answers. */
    private void shop(Way way, Answer<Object> reserve) {
        when(ticketServiceClient.getTicket(ticketId)).thenReturn(GetTicketResponse.newBuilder()
                .setTicketId(ticketId.toString())
                .setSeatingPlanId(way == Way.GENERAL_ADMISSION ? "" : planId)
                .setTitle("Concert").setPrice("10.00").setVersion(1).build());
        if (way != Way.GENERAL_ADMISSION) {
            when(venueServiceClient.getSeatingPlan(anyString())).thenReturn(GetSeatingPlanResponse.newBuilder()
                    .setPlanId(planId).setTicketId(ticketId.toString()).setStatus("active")
                    .setAssignmentMode(way == Way.CHOSEN_SEATS ? "manual" : "auto").build());
        }
        Answer<Object> counted = invocation -> {
            reserves.incrementAndGet();
            return reserve.answer(invocation);
        };
        switch (way) {
            case GENERAL_ADMISSION -> doAnswer(counted).when(ticketServiceClient).reserveQuota(
                    anyString(), any(UUID.class), any(UUID.class), anyInt(), any(Instant.class));
            case CHOSEN_SEATS -> doAnswer(counted).when(venueServiceClient).reserveHeldSeats(
                    anyString(), anyString(), any(UUID.class), any(UUID.class), anyList(), any(Instant.class));
            case ASSIGNED_SEATS -> doAnswer(counted).when(venueServiceClient).autoAssignAndReserve(
                    anyString(), anyString(), anyString(), any(UUID.class), any(UUID.class), anyInt(),
                    any(Instant.class));
        }
    }

    private Map<String, Object> input(Way way, String key) {
        var input = new HashMap<String, Object>();
        input.put("ticketId", ticketId.toString());
        input.put("quantity", 1);
        if (way != Way.GENERAL_ADMISSION) {
            input.put("planId", planId);
        }
        if (way == Way.CHOSEN_SEATS) {
            input.put("seatIds", List.of(seatId));
        }
        if (way == Way.ASSIGNED_SEATS) {
            input.put("sectionId", sectionId);
        }
        if (key != null) {
            input.put("idempotencyKey", key);
        }
        return input;
    }

    private JsonNode send(Way way, Map<String, Object> input) {
        String field = way == Way.GENERAL_ADMISSION ? "createOrder" : "createSeatedOrder";
        String type = way == Way.GENERAL_ADMISSION ? "CreateOrderInput" : "CreateSeatedOrderInput";
        String query = "mutation($input: %s!) { %s(input: $input) { id } }".formatted(type, field);
        return graphql(userId, query, Map.of("input", input));
    }

    /** The order the key made, or null once the key can never make one. */
    private String abandon(UUID buyer, String key) {
        JsonNode response = graphql(buyer,
                "mutation($key: String!) { abandonPurchase(idempotencyKey: $key) { orderId } }",
                Map.of("key", key));
        assertThat(response.path("errors").size()).as("errors in %s", response).isZero();
        JsonNode outcome = response.path("data").path("abandonPurchase");
        assertThat(outcome.has("orderId")).as("outcome in %s", response).isTrue();
        return outcome.path("orderId").isNull() ? null : outcome.path("orderId").asString();
    }

    private JsonNode graphql(UUID buyer, String query, Map<String, Object> variables) {
        try {
            var request = HttpRequest.newBuilder(URI.create("http://localhost:" + port + "/graphql"))
                    .header("Content-Type", "application/json")
                    .header("X-User-Id", buyer.toString())
                    .POST(HttpRequest.BodyPublishers.ofString(mapper.writeValueAsString(
                            Map.of("query", query, "variables", variables))))
                    .build();
            return mapper.readTree(http.send(request, HttpResponse.BodyHandlers.ofString()).body());
        } catch (Exception e) {
            throw new IllegalStateException(e);
        }
    }

    private static String orderId(JsonNode response) {
        assertThat(response.path("errors").size()).as("errors in %s", response).isZero();
        JsonNode data = response.path("data");
        String id = data.has("createOrder")
                ? data.path("createOrder").path("id").asString()
                : data.path("createSeatedOrder").path("id").asString();
        assertThat(id).isNotBlank();
        return id;
    }

    private int orders() {
        return orderRepository.findAllByUserIdWithTicket(userId).size();
    }

    // ── Tests ─────────────────────────────────────────────────────────────────

    @ParameterizedTest
    @EnumSource(Way.class)
    void aRepeatAfterTheOrderWasSavedIsAnsweredWithItEvenOnceTheHoldIsGone(Way way) {
        shop(way, invocation -> reserves.get() == 1 ? accept(way) : refuse(refusalFor(way)));

        String first = orderId(send(way, input(way, "intent-saved-01")));
        String repeat = orderId(send(way, input(way, "intent-saved-01")));

        assertThat(repeat).isEqualTo(first);
        assertThat(orders()).isEqualTo(1);
        assertThat(reserves).hasValue(1);
    }

    @ParameterizedTest
    @EnumSource(Way.class)
    void twoRequestsAtTheSameMomentMakeOneOrder(Way way) throws Exception {
        var bothArrived = new CountDownLatch(2);
        shop(way, invocation -> {
            bothArrived.countDown();
            assertThat(bothArrived.await(10, TimeUnit.SECONDS)).isTrue();
            return accept(way);
        });

        assertOneOrderForBoth(way, "intent-race-001");
    }

    /**
     * The first request commits while the second is between looking for the order
     * and taking places: what the second is refused is what the first now holds.
     * Contention is left out: venue-service answers a duplicate of a request that
     * holds seats with those seats before it would report contention.
     */
    @ParameterizedTest
    @EnumSource(value = Refusal.class, mode = EnumSource.Mode.EXCLUDE, names = "SEATS_CONTENDED")
    void aRequestRefusedBecauseItsTwinWonIsAnsweredWithThatOrder(Refusal refusal) throws Exception {
        var secondArrived = new CountDownLatch(1);
        var arrivals = new AtomicInteger();
        shop(refusal.way, invocation -> {
            if (arrivals.incrementAndGet() == 1) {
                assertThat(secondArrived.await(10, TimeUnit.SECONDS)).isTrue();
                return accept(refusal.way);
            }
            secondArrived.countDown();
            long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(10);
            while (orders() == 0 && System.nanoTime() < deadline) {
                Thread.sleep(20);
            }
            return refuse(refusal);
        });

        assertOneOrderForBoth(refusal.way, "intent-twin-001");
    }

    @ParameterizedTest
    @EnumSource(Refusal.class)
    void aRefusalWithNoOrderBehindItStaysARefusal(Refusal refusal) {
        shop(refusal.way, invocation -> refuse(refusal));

        JsonNode first = send(refusal.way, input(refusal.way, "intent-refused-1"));
        JsonNode repeat = send(refusal.way, input(refusal.way, "intent-refused-1"));

        assertRefused(first, refusal);
        assertRefused(repeat, refusal);
        // The repeat asked the other service again; it was not refused by order-service itself.
        assertThat(reserves).hasValue(2);
        assertThat(orders()).isZero();
    }

    @ParameterizedTest
    @EnumSource(Way.class)
    void aKeyRepeatedWithAChangedSelectionIsRefused(Way way) {
        shop(way, invocation -> accept(way));
        orderId(send(way, input(way, "intent-reuse-01")));

        var changed = input(way, "intent-reuse-01");
        switch (way) {
            case GENERAL_ADMISSION -> changed.put("quantity", 2);
            case CHOSEN_SEATS -> changed.put("seatIds", List.of(UUID.randomUUID().toString()));
            case ASSIGNED_SEATS -> changed.put("sectionId", UUID.randomUUID().toString());
        }
        JsonNode reused = send(way, changed);

        assertThat(reused.path("errors").size()).as("errors in %s", reused).isEqualTo(1);
        assertThat(orders()).isEqualTo(1);
        assertThat(reserves).hasValue(1);
    }

    @Test
    void anotherKeyOrNoKeyIsAnotherPurchase() {
        Way way = Way.GENERAL_ADMISSION;
        shop(way, invocation -> accept(way));

        orderId(send(way, input(way, "intent-first-01")));
        orderId(send(way, input(way, "intent-second-1")));
        orderId(send(way, input(way, null)));
        orderId(send(way, input(way, null)));

        assertThat(orders()).isEqualTo(4);
    }

    // ── Abandoning a purchase ─────────────────────────────────────────────────

    @ParameterizedTest
    @EnumSource(Way.class)
    void anAbandonedPurchaseNeverBecomesAnOrder(Way way) {
        shop(way, invocation -> accept(way));

        assertThat(abandon(userId, "intent-given-up")).isNull();
        assertThat(abandon(userId, "intent-given-up")).isNull();
        JsonNode late = send(way, input(way, "intent-given-up"));

        assertGivenUp(late);
        assertThat(reserves).hasValue(0);
        assertThat(orders()).isZero();
        // The buyer's next purchase is not affected.
        orderId(send(way, input(way, "intent-the-next-1")));
        assertThat(orders()).isEqualTo(1);
    }

    @ParameterizedTest
    @EnumSource(Way.class)
    void abandoningAPurchaseThatMadeAnOrderAnswersWithThatOrder(Way way) {
        shop(way, invocation -> accept(way));
        String made = orderId(send(way, input(way, "intent-was-made")));

        assertThat(abandon(userId, "intent-was-made")).isEqualTo(made);
        assertThat(abandon(userId, "intent-was-made")).isEqualTo(made);

        assertThat(orderId(send(way, input(way, "intent-was-made")))).isEqualTo(made);
        assertThat(orders()).isEqualTo(1);
    }

    @Test
    void aBuyerCanOnlyAbandonTheirOwnPurchases() {
        Way way = Way.GENERAL_ADMISSION;
        shop(way, invocation -> accept(way));
        UUID stranger = UUID.randomUUID();
        orderId(send(way, input(way, "intent-mine-made")));

        // The answer is the same as for a key nobody has used.
        assertThat(abandon(stranger, "intent-mine-made")).isNull();
        assertThat(abandon(stranger, "intent-mine-next")).isNull();

        orderId(send(way, input(way, "intent-mine-next")));
        assertThat(orders()).isEqualTo(2);
    }

    /** The request is already past every check when the purchase is abandoned. */
    @ParameterizedTest
    @EnumSource(Way.class)
    void aRequestStillRunningWhenItsPurchaseIsAbandonedMakesNoOrder(Way way) throws Exception {
        var taking = new CountDownLatch(1);
        var abandoned = new CountDownLatch(1);
        shop(way, invocation -> {
            taking.countDown();
            assertThat(abandoned.await(20, TimeUnit.SECONDS)).isTrue();
            return accept(way);
        });
        try (var executor = Executors.newSingleThreadExecutor()) {
            var running = executor.submit(() -> send(way, input(way, "intent-running1")));
            assertThat(taking.await(20, TimeUnit.SECONDS)).isTrue();

            assertThat(abandon(userId, "intent-running1")).isNull();
            abandoned.countDown();

            assertGivenUp(running.get(20, TimeUnit.SECONDS));
        }
        assertThat(orders()).isZero();
    }

    /** The abandonment has not committed when the order is inserted. */
    @ParameterizedTest
    @EnumSource(Way.class)
    void anOrderInsertedWhileItsAbandonmentCommitsIsRefused(Way way) throws Exception {
        shop(way, invocation -> accept(way));
        UUID reservationId = IdempotencyKeys.reservationId(userId, "intent-commit-1");
        // Closed in reverse order: the connection first, so a failure cannot leave a request waiting.
        try (var executor = Executors.newSingleThreadExecutor();
             var other = dataSource.getConnection()) {
            other.setAutoCommit(false);
            try (var abandonment = other.prepareStatement("SELECT abandon_purchase(?, ?)")) {
                abandonment.setObject(1, reservationId);
                abandonment.setObject(2, userId);
                abandonment.execute();
            }
            var running = executor.submit(() -> send(way, input(way, "intent-commit-1")));
            awaitLockWaiters(1);
            other.commit();

            assertGivenUp(running.get(20, TimeUnit.SECONDS));
        }
        assertThat(orders()).isZero();
    }

    /** The order has been inserted, and has not committed, when it is abandoned. */
    @ParameterizedTest
    @EnumSource(Way.class)
    void abandoningWhileTheOrderCommitsAnswersWithThatOrder(Way way) throws Exception {
        shop(way, invocation -> accept(way));
        // Holds this buyer's order transaction open after its insert.
        jdbc.execute("""
                CREATE OR REPLACE FUNCTION test_pause_order() RETURNS trigger LANGUAGE plpgsql AS $$
                BEGIN PERFORM pg_advisory_xact_lock(4242); RETURN NEW; END $$""");
        jdbc.execute("CREATE TRIGGER trg_test_pause_order AFTER INSERT ON orders FOR EACH ROW "
                + "WHEN (NEW.user_id = '" + userId + "') EXECUTE FUNCTION test_pause_order()");
        try (var executor = Executors.newFixedThreadPool(2);
             var gate = dataSource.getConnection()) {
            gate.setAutoCommit(false);
            try (var lock = gate.createStatement()) {
                lock.execute("SELECT pg_advisory_xact_lock(4242)");
            }
            var running = executor.submit(() -> send(way, input(way, "intent-commit-2")));
            awaitLockWaiters(1);
            var abandoning = executor.submit(() -> abandon(userId, "intent-commit-2"));
            awaitLockWaiters(2);
            assertThat(abandoning.isDone()).isFalse();
            gate.commit();

            assertThat(abandoning.get(20, TimeUnit.SECONDS))
                    .isEqualTo(orderId(running.get(20, TimeUnit.SECONDS)));
        } finally {
            jdbc.execute("DROP TRIGGER trg_test_pause_order ON orders");
        }
        assertThat(orders()).isEqualTo(1);
    }

    @Test
    void abandonedPurchasesAreForgottenAfterAWeek() {
        UUID old = UUID.randomUUID();
        UUID recent = UUID.randomUUID();
        String insert = "INSERT INTO abandoned_purchases (reservation_id, user_id, abandoned_at) "
                + "VALUES (?, ?, now() - ?::interval)";
        jdbc.update(insert, old, userId, "8 days");
        jdbc.update(insert, recent, userId, "6 days");

        purchaseAbandonment.forgetOld();

        assertThat(jdbc.queryForList("SELECT reservation_id FROM abandoned_purchases WHERE user_id = ?",
                UUID.class, userId)).containsExactly(recent);
    }

    // ── Releases that did not happen ──────────────────────────────────────────

    private void ticketAnswers(UUID reservationId, ReleaseResult result) {
        when(ticketServiceClient.releaseReservation(reservationId, "ABANDONED")).thenReturn(result);
    }

    private void venueAnswers(UUID reservationId, ReleaseResult result) {
        when(venueServiceClient.releaseSeatReservation(reservationId, "ABANDONED")).thenReturn(result);
    }

    /** Gives up a purchase for which both services answer as given, and lets its retry come due. */
    private UUID givenUp(String key, ReleaseResult ticket, ReleaseResult venue) {
        UUID reservationId = IdempotencyKeys.reservationId(userId, key);
        ticketAnswers(reservationId, ticket);
        venueAnswers(reservationId, venue);
        purchaseAbandonment.abandon(userId, key);
        makeDue(reservationId);
        return reservationId;
    }

    private void makeDue(UUID reservationId) {
        jdbc.update("UPDATE abandoned_purchases SET release_at = now() WHERE reservation_id = ? "
                + "AND release_at IS NOT NULL", reservationId);
    }

    private boolean pending(UUID reservationId) {
        return jdbc.queryForObject("SELECT release_at IS NOT NULL FROM abandoned_purchases "
                + "WHERE reservation_id = ?", Boolean.class, reservationId);
    }

    /** A new instance knows only what is stored, as after a restart. */
    private PurchaseAbandonment restarted() {
        return new PurchaseAbandonment(abandonedPurchases, ticketServiceClient, venueServiceClient, 15);
    }

    @ParameterizedTest
    @EnumSource(Way.class)
    void aReleaseThatFailedIsRetriedUntilConfirmed(Way way) {
        boolean ga = way == Way.GENERAL_ADMISSION;
        UUID reservationId = givenUp("intent-retry-1",
                ga ? ReleaseResult.UNREACHABLE : ReleaseResult.NOTHING_HELD,
                ga ? ReleaseResult.NOTHING_HELD : ReleaseResult.UNREACHABLE);
        assertThat(pending(reservationId)).isTrue();

        if (ga) {
            ticketAnswers(reservationId, ReleaseResult.RELEASED);
        } else {
            venueAnswers(reservationId, ReleaseResult.RELEASED);
        }
        restarted().retryReleases();

        assertThat(pending(reservationId)).isFalse();
        restarted().retryReleases();
        verify(ticketServiceClient, times(2)).releaseReservation(reservationId, "ABANDONED");
        verify(venueServiceClient, times(2)).releaseSeatReservation(reservationId, "ABANDONED");
    }

    @Test
    void aConfirmedReleaseIsNotRetried() {
        UUID reservationId = givenUp("intent-retry-2", ReleaseResult.RELEASED, ReleaseResult.NOTHING_HELD);

        assertThat(pending(reservationId)).isFalse();
    }

    /** A request still running reserves after the purchase was given up and nothing was found. */
    @Test
    void aLateReservationIsReleased() {
        UUID reservationId = givenUp("intent-retry-3",
                ReleaseResult.NOTHING_HELD, ReleaseResult.NOTHING_HELD);
        restarted().retryReleases();
        assertThat(pending(reservationId)).isTrue();

        ticketAnswers(reservationId, ReleaseResult.RELEASED);
        makeDue(reservationId);
        restarted().retryReleases();

        assertThat(pending(reservationId)).isFalse();
    }

    @Test
    void retryingStopsOnceTheReservationHasExpired() {
        UUID reservationId = givenUp("intent-retry-4", ReleaseResult.FAILED, ReleaseResult.FAILED);
        jdbc.update("UPDATE abandoned_purchases SET abandoned_at = now() - interval '17 minutes' "
                + "WHERE reservation_id = ?", reservationId);

        restarted().retryReleases();

        verify(ticketServiceClient, times(1)).releaseReservation(reservationId, "ABANDONED");
    }

    @Test
    void twoProcessesDoNotTakeTheSameRetry() throws Exception {
        UUID reservationId = givenUp("intent-retry-5", ReleaseResult.FAILED, ReleaseResult.FAILED);
        try (var other = dataSource.getConnection()) {
            other.setAutoCommit(false);
            try (var claim = other.prepareStatement(
                    "SELECT 1 FROM abandoned_purchases WHERE reservation_id = ? FOR UPDATE")) {
                claim.setObject(1, reservationId);
                claim.execute();
            }
            // It passes over the locked one rather than waiting for it.
            assertThat(CompletableFuture.supplyAsync(() -> abandonedPurchases
                    .claimDueReleases(Duration.ofMinutes(16), Duration.ofSeconds(30), 100))
                    .get(10, TimeUnit.SECONDS)).doesNotContain(reservationId);
            other.rollback();
        }

        assertThat(abandonedPurchases.claimDueReleases(Duration.ofMinutes(16), Duration.ofSeconds(30), 100))
                .contains(reservationId);
        assertThat(abandonedPurchases.claimDueReleases(Duration.ofMinutes(16), Duration.ofSeconds(30), 100))
                .doesNotContain(reservationId);
    }

    private void awaitLockWaiters(int waiters) throws InterruptedException {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(20);
        String waiting = "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted";
        while (jdbc.queryForObject(waiting, Integer.class) < waiters) {
            assertThat(System.nanoTime()).as("waiting for %s lock waiters", waiters).isLessThan(deadline);
            Thread.sleep(20);
        }
    }

    private static void assertGivenUp(JsonNode response) {
        assertThat(response.path("errors").size()).as("errors in %s", response).isEqualTo(1);
        JsonNode error = response.path("errors").path(0);
        assertThat(error.path("extensions").path("code").asString()).as("code in %s", response)
                .isEqualTo("CONFLICT");
        assertThat(error.path("message").asString()).contains("given up");
    }

    private static void assertRefused(JsonNode response, Refusal refusal) {
        assertThat(response.path("errors").size()).as("errors in %s", response).isEqualTo(1);
        JsonNode error = response.path("errors").path(0);
        JsonNode extensions = error.path("extensions");
        if (refusal.code == null) {
            assertThat(extensions.path("classification").asString()).isEqualTo("INTERNAL_ERROR");
            assertThat(extensions.has("code")).as("code in %s", response).isFalse();
        } else {
            assertThat(extensions.path("code").asString()).as("code in %s", response).isEqualTo(refusal.code);
            assertThat(error.path("message").asString()).startsWith(refusal.message);
        }
    }

    private static Refusal refusalFor(Way way) {
        return switch (way) {
            case GENERAL_ADMISSION -> Refusal.LIMIT_REACHED;
            case CHOSEN_SEATS -> Refusal.SEATS_TAKEN;
            case ASSIGNED_SEATS -> Refusal.SECTION_SOLD_OUT;
        };
    }

    private void assertOneOrderForBoth(Way way, String key) throws Exception {
        ExecutorService executor = Executors.newFixedThreadPool(2);
        try {
            var a = CompletableFuture.supplyAsync(() -> send(way, input(way, key)), executor);
            var b = CompletableFuture.supplyAsync(() -> send(way, input(way, key)), executor);

            assertThat(orderId(a.get(20, TimeUnit.SECONDS)))
                    .isEqualTo(orderId(b.get(20, TimeUnit.SECONDS)));
            assertThat(reserves).hasValue(2);
            assertThat(orders()).isEqualTo(1);
        } finally {
            executor.shutdownNow();
        }
    }
}
