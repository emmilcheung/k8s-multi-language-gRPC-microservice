package com.ticketing.orders.integration;

import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;
import com.ticketing.orders.entity.CancelReason;
import com.ticketing.orders.entity.OrderStatus;
import com.ticketing.orders.entity.OrderTicket;
import com.ticketing.orders.event.RefundCompleted;
import com.ticketing.orders.grpc.FinalizeReservationRequest;
import com.ticketing.orders.grpc.FinalizeReservationResponse;
import com.ticketing.orders.grpc.ReleaseReservationRequest;
import com.ticketing.orders.grpc.ReleaseReservationResponse;
import com.ticketing.orders.grpc.ReserveQuotaRequest;
import com.ticketing.orders.grpc.ReserveQuotaResponse;
import com.ticketing.orders.grpc.TicketServiceGrpc;
import com.ticketing.orders.grpc.ValidateTicketRequest;
import com.ticketing.orders.grpc.ValidateTicketResponse;
import com.ticketing.orders.repository.OrderRepository;
import com.ticketing.orders.repository.OrderTicketRepository;
import com.ticketing.orders.service.OrderService;
import io.grpc.ManagedChannel;
import io.grpc.Server;
import io.grpc.Status;
import io.grpc.inprocess.InProcessChannelBuilder;
import io.grpc.inprocess.InProcessServerBuilder;
import io.grpc.stub.StreamObserver;
import org.apache.kafka.clients.admin.Admin;
import org.apache.kafka.common.TopicPartition;
import org.junit.jupiter.api.*;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Primary;
import org.springframework.http.MediaType;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.MvcResult;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.kafka.core.KafkaTemplate;
import org.springframework.transaction.support.TransactionTemplate;
import org.testcontainers.containers.GenericContainer;
import org.testcontainers.containers.KafkaContainer;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;

import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.CyclicBarrier;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.*;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.*;

/**
 * Full-stack integration test — real PostgreSQL + Kafka via Testcontainers,
 * in-process gRPC server for ticket-service stub.
 *
 * stub now implements {@code ReserveQuota} (GA path) and
 * {@code ReleaseReservation} (compensation path) in addition to the legacy
 * {@code ValidateTicketAvailability}. The concurrency test uses an atomic flag
 * on the stub to simulate ticket-service returning RESOURCE_EXHAUSTED on the
 * second concurrent reservation attempt — exactly what the real ticket-service
 * does when the per-ticket quota is exhausted.
 *
 * Test data is isolated per-test: each test inserts its own seed data and the
 * database is reset between tests via {@code @AfterEach}.
 */
@SpringBootTest(webEnvironment = SpringBootTest.WebEnvironment.RANDOM_PORT)
@AutoConfigureMockMvc
@ActiveProfiles("test")
@DirtiesContext // stops this context from polling its containers once they are gone
@Testcontainers
class OrderIntegrationTest {

    // ── Containers ────────────────────────────────────────────────────────────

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
        registry.add("redis.url", () -> "redis://" + redis.getHost() + ":" + redis.getMappedPort(6379));
    }

    // ── In-process gRPC stub for ticket-service ───────────────────────────────

    static Server grpcServer;
    static ManagedChannel grpcChannel;

    /**
     * Minimal ticket-service stub.
     *
     * <ul>
     *   <li>{@code ReserveQuota} — succeeds on the first call per test; if
     *       {@link #reservedOnce} is already set, returns RESOURCE_EXHAUSTED to
     *       simulate a sold-out / quota-exceeded scenario (used by the concurrency
     *       test).  Each test resets the flag via {@link #reset()}.
     *   <li>{@code ReleaseReservation} — always succeeds (best-effort compensation).
     *   <li>{@code ValidateTicketAvailability} — kept for legacy compatibility.
     * </ul>
     */
    static class StubTicketService extends TicketServiceGrpc.TicketServiceImplBase {

        /** Set to true after the first ReserveQuota is accepted. */
        final AtomicBoolean reservedOnce = new AtomicBoolean(false);

        /** how many ReserveQuota / ReleaseReservation calls reached ticket-service. */
        final AtomicInteger reserveCalls = new AtomicInteger();
        final AtomicInteger releaseCalls = new AtomicInteger();
        final AtomicInteger finalizeCalls = new AtomicInteger();

        /**
         * when set, ReserveQuota behaves like the real ticket-service for a repeated
         * reservationId (idempotent success) instead of the one-shot quota gate, and every
         * caller waits at this barrier so two concurrent same-key requests are guaranteed
         * to both miss the order lookup and race into the unique index.
         */
        volatile CyclicBarrier reserveBarrier;
        volatile boolean idempotentReserve;

        void reset() {
            reservedOnce.set(false);
            reserveCalls.set(0);
            releaseCalls.set(0);
            finalizeCalls.set(0);
            reserveBarrier = null;
            idempotentReserve = false;
        }

        @Override
        public void reserveQuota(
                ReserveQuotaRequest request,
                StreamObserver<ReserveQuotaResponse> responseObserver) {
            reserveCalls.incrementAndGet();
            if (idempotentReserve) {
                try {
                    CyclicBarrier barrier = reserveBarrier;
                    if (barrier != null) {
                        barrier.await(5, TimeUnit.SECONDS);
                    }
                } catch (Exception e) {
                    responseObserver.onError(Status.INTERNAL.withDescription("barrier").asRuntimeException());
                    return;
                }
                responseObserver.onNext(ReserveQuotaResponse.newBuilder()
                        .setSuccess(true)
                        .setReservationId(request.getReservationId())
                        .setTicketId(request.getTicketId())
                        .setTitle("Test Concert")
                        .setPrice("79.99")
                        .setQuantity(request.getQuantity())
                        .setRemaining(9)
                        .build());
                responseObserver.onCompleted();
                return;
            }
            if (reservedOnce.compareAndSet(false, true)) {
                responseObserver.onNext(ReserveQuotaResponse.newBuilder()
                        .setSuccess(true)
                        .setReservationId(UUID.randomUUID().toString())
                        .setTicketId(request.getTicketId())
                        .setTitle("Test Concert")
                        .setPrice("79.99")
                        .setQuantity(request.getQuantity())
                        .setRemaining(9)
                        .build());
                responseObserver.onCompleted();
            } else {
                // Quota exhausted — the second concurrent caller gets 409 via RESOURCE_EXHAUSTED
                responseObserver.onError(
                        Status.RESOURCE_EXHAUSTED
                                .withDescription("Ticket quota exhausted")
                                .asRuntimeException());
            }
        }

        @Override
        public void releaseReservation(
                ReleaseReservationRequest request,
                StreamObserver<ReleaseReservationResponse> responseObserver) {
            releaseCalls.incrementAndGet();
            responseObserver.onNext(ReleaseReservationResponse.newBuilder().build());
            responseObserver.onCompleted();
        }

        @Override
        public void finalizeReservation(
                FinalizeReservationRequest request,
                StreamObserver<FinalizeReservationResponse> responseObserver) {
            finalizeCalls.incrementAndGet();
            responseObserver.onNext(FinalizeReservationResponse.newBuilder().build());
            responseObserver.onCompleted();
        }

        @Override
        public void validateTicketAvailability(
                ValidateTicketRequest request,
                StreamObserver<ValidateTicketResponse> responseObserver) {
            responseObserver.onNext(ValidateTicketResponse.newBuilder()
                    .setAvailable(true)
                    .setTicketId(request.getTicketId())
                    .setTitle("Test Concert")
                    .setPrice("79.99")
                    .build());
            responseObserver.onCompleted();
        }
    }

    static StubTicketService stubTicketService;

    @TestConfiguration
    static class GrpcTestConfig {
        @Bean
        @Primary
        TicketServiceGrpc.TicketServiceBlockingStub ticketServiceBlockingStub() throws Exception {
            String serverName = InProcessServerBuilder.generateName();
            stubTicketService = new StubTicketService();
            grpcServer = InProcessServerBuilder.forName(serverName)
                    .directExecutor()
                    .addService(stubTicketService)
                    .build()
                    .start();
            grpcChannel = InProcessChannelBuilder.forName(serverName)
                    .directExecutor()
                    .build();
            return TicketServiceGrpc.newBlockingStub(grpcChannel);
        }
    }

    @AfterAll
    static void tearDownGrpc() {
        if (grpcChannel != null) grpcChannel.shutdownNow();
        if (grpcServer != null) grpcServer.shutdownNow();
    }

    // ── Test wiring ───────────────────────────────────────────────────────────

    @Autowired MockMvc mockMvc;
    @Autowired ObjectMapper objectMapper;
    @Autowired OrderTicketRepository orderTicketRepository;
    @Autowired OrderRepository orderRepository;
    @Autowired OrderService orderService;
    @Autowired KafkaTemplate<String, String> kafkaTemplate;
    @Autowired JdbcTemplate jdbcTemplate;
    @Autowired TransactionTemplate transactions;

    private final UUID userId = UUID.randomUUID();
    private UUID ticketId;

    @BeforeEach
    void setUp() {
        ticketId = UUID.randomUUID();
        orderTicketRepository.save(new OrderTicket(ticketId, "Test Concert", new BigDecimal("79.99")));
        // Reset the stub's reservation gate so each test starts fresh
        if (stubTicketService != null) {
            stubTicketService.reset();
        }
    }

    @AfterEach
    void cleanup() {
        orderRepository.deleteAll();
        orderTicketRepository.deleteAll();
    }

    // Idempotency-Key on POST /api/orders ─────────────
    // Why: an MCP tool call may be retried by the host after a timeout. Without a
    // key every retry mints a fresh reservationId and buys the tickets twice.

    private MvcResult postWithKey(UUID user, String key, String body) throws Exception {
        var req = post("/api/orders")
                .header("X-User-Id", user)
                .contentType(MediaType.APPLICATION_JSON)
                .content(body);
        if (key != null) {
            req = req.header("Idempotency-Key", key);
        }
        return mockMvc.perform(req).andReturn();
    }

    private String idOf(MvcResult r) throws Exception {
        return objectMapper.readTree(r.getResponse().getContentAsString()).path("id").asText();
    }

    @Test
    @DisplayName("same key same body returns same order with one reserve call")
    void F_1_same_key_same_body_returns_same_order_with_one_reserve_call() throws Exception {
        stubTicketService.idempotentReserve = true;
        String body = "{ \"ticketId\": \"%s\" }".formatted(ticketId);

        MvcResult first = postWithKey(userId, "retry-key-0001", body);
        MvcResult second = postWithKey(userId, "retry-key-0001", body);

        assertThat(first.getResponse().getStatus()).isEqualTo(201);
        assertThat(first.getResponse().getHeader("Idempotent-Replayed")).isNull();
        assertThat(second.getResponse().getStatus()).isEqualTo(200);
        assertThat(second.getResponse().getHeader("Idempotent-Replayed")).isEqualTo("true");
        assertThat(idOf(second)).isEqualTo(idOf(first));
        // The replay must not touch inventory: exactly one reserve reached ticket-service.
        assertThat(stubTicketService.reserveCalls.get()).isEqualTo(1);
        assertThat(orderRepository.count()).isEqualTo(1);
    }

    @Test
    @DisplayName("same key different body is rejected 422 without reserving")
    void F_2_same_key_different_body_is_rejected_422_without_reserving() throws Exception {
        stubTicketService.idempotentReserve = true;
        String body = "{ \"ticketId\": \"%s\", \"quantity\": 1 }".formatted(ticketId);
        String other = "{ \"ticketId\": \"%s\", \"quantity\": 2 }".formatted(ticketId);

        postWithKey(userId, "retry-key-0002", body);
        MvcResult reused = postWithKey(userId, "retry-key-0002", other);

        assertThat(reused.getResponse().getStatus()).isEqualTo(422);
        assertThat(objectMapper.readTree(reused.getResponse().getContentAsString())
                .path("error").path("code").asText()).isEqualTo("IDEMPOTENCY_KEY_REUSED");
        assertThat(stubTicketService.reserveCalls.get()).isEqualTo(1);
        assertThat(orderRepository.count()).isEqualTo(1);
    }

    @Test
    @DisplayName("concurrent same key yields one order and never compensates")
    void F_3_concurrent_same_key_yields_one_order_and_never_compensates() throws Exception {
        stubTicketService.idempotentReserve = true;
        stubTicketService.reserveBarrier = new CyclicBarrier(2);
        String body = "{ \"ticketId\": \"%s\" }".formatted(ticketId);

        ExecutorService executor = Executors.newFixedThreadPool(2);
        try {
            CompletableFuture<MvcResult> a = CompletableFuture.supplyAsync(() -> callWithKey(body), executor);
            CompletableFuture<MvcResult> b = CompletableFuture.supplyAsync(() -> callWithKey(body), executor);
            MvcResult ra = a.get(15, TimeUnit.SECONDS);
            MvcResult rb = b.get(15, TimeUnit.SECONDS);

            // Both requests went through ReserveQuota (barrier proves they raced), one insert
            // lost the uq_orders_reservation_id race, and both callers see the winner.
            assertThat(stubTicketService.reserveCalls.get()).isEqualTo(2);
            assertThat(orderRepository.count()).isEqualTo(1);
            assertThat(List.of(ra.getResponse().getStatus(), rb.getResponse().getStatus()))
                    .containsExactlyInAnyOrder(201, 200);
            assertThat(idOf(ra)).isEqualTo(idOf(rb));
            // The reservation is shared by the winner, so releasing it would strand the winner's order.
            assertThat(stubTicketService.releaseCalls.get()).isZero();
        } finally {
            executor.shutdownNow();
        }
    }

    private MvcResult callWithKey(String body) {
        try {
            return postWithKey(userId, "race-key-00003", body);
        } catch (Exception e) {
            throw new RuntimeException(e);
        }
    }

    @Test
    @DisplayName("without header behaviour is unchanged")
    void F_4_without_header_behaviour_is_unchanged() throws Exception {
        stubTicketService.idempotentReserve = true;
        String body = "{ \"ticketId\": \"%s\" }".formatted(ticketId);

        MvcResult first = postWithKey(userId, null, body);
        MvcResult second = postWithKey(userId, null, body);

        assertThat(first.getResponse().getStatus()).isEqualTo(201);
        assertThat(second.getResponse().getStatus()).isEqualTo(201);
        assertThat(idOf(second)).isNotEqualTo(idOf(first));
        assertThat(second.getResponse().getHeader("Idempotent-Replayed")).isNull();
        assertThat(stubTicketService.reserveCalls.get()).isEqualTo(2);
        assertThat(orderRepository.findAll()).allSatisfy(o -> assertThat(o.getRequestFingerprint()).isNull());
    }

    @Test
    @DisplayName("malformed key is 400 validation failed before any reserve")
    void F_5_malformed_key_is_400_validation_failed_before_any_reserve() throws Exception {
        stubTicketService.idempotentReserve = true;
        String body = "{ \"ticketId\": \"%s\" }".formatted(ticketId);

        for (String bad : List.of("short", "has space in it", "bad/char/key!", "x".repeat(129))) {
            MvcResult r = postWithKey(userId, bad, body);
            assertThat(r.getResponse().getStatus()).as(bad).isEqualTo(400);
            assertThat(objectMapper.readTree(r.getResponse().getContentAsString())
                    .path("error").path("code").asText()).isEqualTo("VALIDATION_FAILED");
        }
        assertThat(stubTicketService.reserveCalls.get()).isZero();
        assertThat(orderRepository.count()).isZero();
    }

    // ── POST /api/orders ──────────────────────────────────────────────────────

    @Test
    void createOrder_returns_201_and_order_body() throws Exception {
        String body = """
                { "ticketId": "%s" }
                """.formatted(ticketId);

        MvcResult result = mockMvc.perform(post("/api/orders")
                        .header("X-User-Id", userId)
                        .contentType(MediaType.APPLICATION_JSON)
                        .content(body))
                .andExpect(status().isCreated())
                .andExpect(jsonPath("$.status").value("created"))
                .andExpect(jsonPath("$.ticket.id").value(ticketId.toString()))
                .andReturn();

        JsonNode json = objectMapper.readTree(result.getResponse().getContentAsString());
        assertThat(json.path("id").asText()).isNotBlank();
        assertThat(json.path("quantity").asInt()).isEqualTo(1);
    }

    @Test
    void createOrder_returns_409_when_ticket_quota_exhausted() throws Exception {
        String body = """
                { "ticketId": "%s" }
                """.formatted(ticketId);

        // First order — succeeds (stub allows one reservation)
        mockMvc.perform(post("/api/orders")
                        .header("X-User-Id", userId)
                        .contentType(MediaType.APPLICATION_JSON)
                        .content(body))
                .andExpect(status().isCreated());

        // Second order for same ticket — stub returns RESOURCE_EXHAUSTED → 409 CONFLICT
        mockMvc.perform(post("/api/orders")
                        .header("X-User-Id", UUID.randomUUID())
                        .contentType(MediaType.APPLICATION_JSON)
                        .content(body))
                .andExpect(status().isConflict());
    }

    @Test
    void createOrder_returns_409_or_201_when_concurrent_requests_for_same_ticket() throws Exception {
        String body = """
                { "ticketId": "%s" }
                """.formatted(ticketId);

        CountDownLatch ready = new CountDownLatch(2);
        CountDownLatch start = new CountDownLatch(1);
        ExecutorService executor = Executors.newFixedThreadPool(2);
        List<Integer> statuses = Collections.synchronizedList(new ArrayList<>());

        Runnable createOrderCall = () -> {
            try {
                ready.countDown();
                start.await(5, TimeUnit.SECONDS);
                int status = mockMvc.perform(post("/api/orders")
                                .header("X-User-Id", UUID.randomUUID())
                                .contentType(MediaType.APPLICATION_JSON)
                                .content(body))
                        .andReturn()
                        .getResponse()
                        .getStatus();
                statuses.add(status);
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        };

        CompletableFuture<Void> f1 = CompletableFuture.runAsync(createOrderCall, executor);
        CompletableFuture<Void> f2 = CompletableFuture.runAsync(createOrderCall, executor);

        assertThat(ready.await(5, TimeUnit.SECONDS)).isTrue();
        start.countDown();

        f1.get(10, TimeUnit.SECONDS);
        f2.get(10, TimeUnit.SECONDS);
        executor.shutdownNow();

        long createdCount = statuses.stream().filter(s -> s == 201).count();
        long conflictOrBadRequest = statuses.stream().filter(s -> s == 409 || s == 400).count();

        assertThat(statuses).hasSize(2);
        assertThat(createdCount).isEqualTo(1);
        assertThat(conflictOrBadRequest).isEqualTo(1);
    }

    @Test
    void createOrder_returns_400_when_ticketId_missing() throws Exception {
        mockMvc.perform(post("/api/orders")
                        .header("X-User-Id", userId)
                        .contentType(MediaType.APPLICATION_JSON)
                        .content("{}"))
                .andExpect(status().isBadRequest())
                .andExpect(jsonPath("$.error.code").value("VALIDATION_FAILED"));
    }

    // ── GET /api/orders ───────────────────────────────────────────────────────

    @Test
    void listOrders_returns_empty_list_when_user_has_no_orders() throws Exception {
        mockMvc.perform(get("/api/orders")
                        .header("X-User-Id", UUID.randomUUID()))
                .andExpect(status().isOk())
                .andExpect(content().json("[]"));
    }

    @Test
    void listOrders_returns_orders_belonging_to_user() throws Exception {
        String body = """
                { "ticketId": "%s" }
                """.formatted(ticketId);

        mockMvc.perform(post("/api/orders")
                        .header("X-User-Id", userId)
                        .contentType(MediaType.APPLICATION_JSON)
                        .content(body))
                .andExpect(status().isCreated());

        mockMvc.perform(get("/api/orders")
                        .header("X-User-Id", userId))
                .andExpect(status().isOk())
                .andExpect(jsonPath("$.length()").value(1))
                .andExpect(jsonPath("$[0].userId").value(userId.toString()));
    }

    // ── GET /api/orders/{id} ──────────────────────────────────────────────────

    @Test
    void getOrder_returns_403_when_user_is_not_owner() throws Exception {
        String body = """
                { "ticketId": "%s" }
                """.formatted(ticketId);

        MvcResult createResult = mockMvc.perform(post("/api/orders")
                        .header("X-User-Id", userId)
                        .contentType(MediaType.APPLICATION_JSON)
                        .content(body))
                .andExpect(status().isCreated())
                .andReturn();

        String orderId = objectMapper.readTree(
                createResult.getResponse().getContentAsString()).path("id").asText();

        mockMvc.perform(get("/api/orders/" + orderId)
                        .header("X-User-Id", UUID.randomUUID()))
                .andExpect(status().isForbidden());
    }

    @Test
    void getOrder_returns_404_for_unknown_order() throws Exception {
        mockMvc.perform(get("/api/orders/" + UUID.randomUUID())
                        .header("X-User-Id", userId))
                .andExpect(status().isNotFound());
    }

    // ── DELETE /api/orders/{id} ───────────────────────────────────────────────

    @Test
    void cancelOrder_returns_cancelled_order() throws Exception {
        String body = """
                { "ticketId": "%s" }
                """.formatted(ticketId);

        MvcResult createResult = mockMvc.perform(post("/api/orders")
                        .header("X-User-Id", userId)
                        .contentType(MediaType.APPLICATION_JSON)
                        .content(body))
                .andExpect(status().isCreated())
                .andReturn();

        String orderId = objectMapper.readTree(
                createResult.getResponse().getContentAsString()).path("id").asText();

        mockMvc.perform(delete("/api/orders/" + orderId)
                        .header("X-User-Id", userId))
                .andExpect(status().isOk())
                .andExpect(jsonPath("$.status").value("cancelled"));
    }

    @Test
    void cancelOrder_returns_400_when_order_already_cancelled() throws Exception {
        String body = """
                { "ticketId": "%s" }
                """.formatted(ticketId);

        MvcResult createResult = mockMvc.perform(post("/api/orders")
                        .header("X-User-Id", userId)
                        .contentType(MediaType.APPLICATION_JSON)
                        .content(body))
                .andExpect(status().isCreated())
                .andReturn();

        String orderId = objectMapper.readTree(
                createResult.getResponse().getContentAsString()).path("id").asText();

        // First cancel
        mockMvc.perform(delete("/api/orders/" + orderId)
                        .header("X-User-Id", userId))
                .andExpect(status().isOk());

        // Second cancel — already terminal
        mockMvc.perform(delete("/api/orders/" + orderId)
                        .header("X-User-Id", userId))
                .andExpect(status().isBadRequest())
                .andExpect(jsonPath("$.error.code").value("BAD_REQUEST"));
    }

    // ── Kafka consumer integration ────────────────────────────────────────────

    private String refundNotice(UUID id, UUID payment) {
        return """
                {"type":"payments.refund.completed","source":"payment-service","time":"2026-01-02T00:00:00Z",
                 "data":{"orderId":"%s","userId":"%s","paymentId":"%s","refundId":"%s","amount":2345}}
                """.formatted(id, userId, payment, UUID.randomUUID());
    }

    private List<String> transitionTopics(UUID id) {
        return jdbcTemplate.queryForList("""
                SELECT topic FROM outbox WHERE partition_key = ? AND topic <> 'orders.order.created'
                ORDER BY created_at
                """, String.class, id.toString());
    }

    @Test
    void openRefundDeadLettersThenReplaysAfterNormalCompletion() throws Exception {
        stubTicketService.idempotentReserve = true;
        UUID id = createOrderAndReturnId(ticketId, userId);
        UUID payment = UUID.randomUUID();
        String event = refundNotice(id, payment);
        UUID next = createOrderAndReturnId(ticketId, userId);
        orderService.markComplete(next, 2345);

        kafkaTemplate.send(RefundCompleted.TOPIC, 0, id.toString(), event).get(10, TimeUnit.SECONDS);
        kafkaTemplate.send(RefundCompleted.TOPIC, 0, next.toString(), refundNotice(next, UUID.randomUUID()))
                .get(10, TimeUnit.SECONDS);
        assertDeadLettered(RefundCompleted.TOPIC, event);
        awaitCondition(() -> orderRepository.findById(next).orElseThrow().getRefundedAt() != null);
        assertThat(orderService.getOrder(id, userId).getStatus()).isEqualTo(OrderStatus.CREATED);
        assertThat(transitionTopics(id)).isEmpty();

        publish("payments.payment.captured", """
                {"data":{"orderId":"%s","paymentId":"%s","amount":2499}}
                """.formatted(id, payment));
        awaitOrderStatus(id, OrderStatus.COMPLETE);
        assertThat(transitionTopics(id)).containsExactly("orders.order.completed");
        kafkaTemplate.send(RefundCompleted.TOPIC, 0, id.toString(), event).get(10, TimeUnit.SECONDS);
        var sent = kafkaTemplate.send(RefundCompleted.TOPIC, 0, id.toString(), event)
                .get(10, TimeUnit.SECONDS).getRecordMetadata();
        try (Admin admin = Admin.create(java.util.Map.of("bootstrap.servers", kafka.getBootstrapServers()))) {
            awaitCondition(() -> {
                var offset = admin.listConsumerGroupOffsets("order-service")
                        .partitionsToOffsetAndMetadata().get(5, TimeUnit.SECONDS)
                        .get(new TopicPartition(RefundCompleted.TOPIC, 0));
                return offset != null && offset.offset() == sent.offset() + 1;
            });
        }
        // Simulate a V14 writer omitting all new columns.
        jdbcTemplate.update("UPDATE orders SET status = 'COMPLETE', version = version + 1 WHERE id = ?", id);
        assertThat(orderService.getOrder(id, userId).getStatus()).isEqualTo(OrderStatus.REFUNDED);
        assertThat(orderService.getOrder(id, userId).getTotal()).isEqualTo("24.99");
        assertThat(transitionTopics(id)).containsExactly("orders.order.completed", "orders.order.refunded");
    }

    @Test
    void buyerCancellationWaitsForRejectedRefundWithoutLosingItsVersion() throws Exception {
        UUID id = createOrderAndReturnId(ticketId, userId);
        RefundCompleted notice = RefundCompleted.parse(objectMapper, refundNotice(id, UUID.randomUUID()));
        try (var pool = Executors.newSingleThreadExecutor()) {
            var cancellation = transactions.execute(tx -> {
                // Keep the listener's row lock until the buyer's UPDATE is actually blocked.
                tx.setRollbackOnly();
                Assertions.assertThrows(IllegalArgumentException.class, () -> orderService.markRefunded(notice));
                var result = pool.submit(() -> orderService.cancelOrder(id, userId));
                Assertions.assertDoesNotThrow(() -> awaitCondition(() -> jdbcTemplate.queryForObject("""
                        SELECT EXISTS (SELECT 1 FROM pg_locks
                            WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))
                        """, Boolean.class)));
                return result;
            });
            assertThat(cancellation.get(10, TimeUnit.SECONDS).getStatus()).isEqualTo(OrderStatus.CANCELLED);
        }
        var order = orderRepository.findById(id).orElseThrow();
        assertThat(order.getCancelReason()).isEqualTo(CancelReason.CANCELLED_BY_USER);
        assertThat(order.getRefundedAt()).isNull();
        assertThat(transitionTopics(id)).containsExactly("orders.order.cancelled");
    }

    @Test
    void paymentCapturedEvent_marks_order_complete() throws Exception {
        UUID orderId = createOrderAndReturnId(ticketId, userId);
        orderService.markAwaitingPayment(orderId);

        String event = """
                {
                  "specversion":"1.0",
                  "type":"payments.payment.captured",
                  "source":"payment-service",
                  "id":"%s",
                  "time":"%s",
                  "datacontenttype":"application/json",
                  "data":{"orderId":"%s"}
                }
                """.formatted(UUID.randomUUID(), OffsetDateTime.now(), orderId);

        publish("payments.payment.captured", event);
        awaitOrderStatus(orderId, OrderStatus.COMPLETE);
    }

    // Kafka redelivers, and redeliveries can land on different consumers at once.
    // The order row lock must make exactly one of them sell the reservation and
    // announce completion; the rest must see COMPLETE and do nothing.
    @Test
    void markComplete_shouldFinalizeAndEmitOnce_whenCaptureIsHandledFiveTimesConcurrently() throws Exception {
        UUID orderId = createOrderAndReturnId(ticketId, userId);
        orderService.markAwaitingPayment(orderId);

        ExecutorService pool = Executors.newFixedThreadPool(5);
        try {
            CyclicBarrier start = new CyclicBarrier(5);
            List<Future<?>> calls = new ArrayList<>();
            for (int i = 0; i < 5; i++) {
                calls.add(pool.submit(() -> {
                    start.await();
                    orderService.markComplete(orderId, null);
                    return null;
                }));
            }
            for (Future<?> call : calls) {
                call.get(20, TimeUnit.SECONDS);
            }
        } finally {
            pool.shutdownNow();
        }

        assertThat(orderRepository.findById(orderId).orElseThrow().getStatus())
                .isEqualTo(OrderStatus.COMPLETE);
        assertThat(stubTicketService.finalizeCalls.get()).isEqualTo(1);
        Integer completedEvents = jdbcTemplate.queryForObject(
                "SELECT count(*) FROM outbox WHERE partition_key = ? AND topic = 'orders.order.completed'",
                Integer.class, orderId.toString());
        assertThat(completedEvents).isEqualTo(1);
    }

    @Test
    void expirationEvent_cancels_non_terminal_order() throws Exception {
        UUID orderId = createOrderAndReturnId(ticketId, userId);

        String event = """
                {
                  "specversion":"1.0",
                  "type":"expiration.order.expiration_complete",
                  "source":"expiration-service",
                  "id":"%s",
                  "time":"%s",
                  "datacontenttype":"application/json",
                  "data":{"orderId":"%s"}
                }
                """.formatted(UUID.randomUUID(), OffsetDateTime.now(), orderId);

        publish("expiration.order.expiration_complete", event);
        awaitOrderStatus(orderId, OrderStatus.CANCELLED);
    }

        @Test
        void paymentFailedEvent_cancels_payable_order() throws Exception {
                UUID orderId = createOrderAndReturnId(ticketId, userId);
                orderService.markAwaitingPayment(orderId);

                String event = """
                                {
                                  "specversion":"1.0",
                                  "type":"payments.payment.failed",
                                  "source":"payment-service",
                                  "id":"%s",
                                  "time":"%s",
                                  "datacontenttype":"application/json",
                                  "data":{"orderId":"%s","reason":"Mock payment declined"}
                                }
                                """.formatted(UUID.randomUUID(), OffsetDateTime.now(), orderId);

                publish("payments.payment.failed", event);
                awaitOrderStatus(orderId, OrderStatus.CANCELLED);
        }

    @Test
    void ticketUpdatedEvent_updates_local_ticket_replica() throws Exception {
        String updatedTitle = "Updated Concert Title";
        String event = """
                {
                  "specversion":"1.0",
                  "type":"tickets.ticket.updated",
                  "source":"ticket-service",
                  "id":"%s",
                  "time":"%s",
                  "datacontenttype":"application/json",
                  "data":{
                    "id":"%s",
                    "title":"%s",
                    "price":"120.50",
                    "version":2
                  }
                }
                """.formatted(UUID.randomUUID(), OffsetDateTime.now(), ticketId, updatedTitle);

        // Events apply to a copy whose source version is known.
        jdbcTemplate.update("UPDATE order_tickets SET ticket_version = 1 WHERE id = ?", ticketId);

        publish("tickets.ticket.updated", event);

        awaitCondition(() -> orderTicketRepository.findById(ticketId)
                .map(t -> updatedTitle.equals(t.getTitle())
                        && new BigDecimal("120.50").compareTo(t.getPrice()) == 0)
                .orElse(false));
    }

    @Test
    void poisonExpirationEvent_isRetriedThenDeadLettered() throws Exception {
        String topic = "expiration.order.expiration_complete";
        String poison = "{not-json " + UUID.randomUUID();

        long start = System.currentTimeMillis();
        publish(topic, poison);
        assertDeadLettered(topic, poison);
        // Exponential back-off (1s, 2s, 4s) means the record cannot be dead-lettered before the retries ran.
        assertThat(System.currentTimeMillis() - start).isGreaterThanOrEqualTo(6_500L);
    }

    private void assertDeadLettered(String topic, String poison) throws Exception {
        java.util.Properties props = new java.util.Properties();
        props.put(org.apache.kafka.clients.consumer.ConsumerConfig.BOOTSTRAP_SERVERS_CONFIG,
                kafka.getBootstrapServers());
        props.put(org.apache.kafka.clients.consumer.ConsumerConfig.GROUP_ID_CONFIG, "dlq-probe-" + UUID.randomUUID());
        props.put(org.apache.kafka.clients.consumer.ConsumerConfig.AUTO_OFFSET_RESET_CONFIG, "earliest");
        props.put(org.apache.kafka.clients.consumer.ConsumerConfig.KEY_DESERIALIZER_CLASS_CONFIG,
                org.apache.kafka.common.serialization.StringDeserializer.class.getName());
        props.put(org.apache.kafka.clients.consumer.ConsumerConfig.VALUE_DESERIALIZER_CLASS_CONFIG,
                org.apache.kafka.common.serialization.StringDeserializer.class.getName());

        // The .dlq topic is auto-created by this test broker when the first record is
        // dead-lettered, after the back-off (1s + 2s + 4s). Subscribing earlier races topic
        // creation. (Managed Kafka does not auto-create; DeadLetterRoutingIntegrationTest
        // covers the provisioned layout.)
        Thread.sleep(9_000);

        // Dead-letter destination is "<topic>.dlq", the name provisioned in topics.yaml.
        try (var probe = new org.apache.kafka.clients.consumer.KafkaConsumer<String, String>(props)) {
            probe.subscribe(List.of(topic + ".dlq"));
            org.apache.kafka.clients.consumer.ConsumerRecord<String, String> dead = null;
            long deadline = System.currentTimeMillis() + 30_000;
            while (dead == null && System.currentTimeMillis() < deadline) {
                for (var r : probe.poll(java.time.Duration.ofMillis(500))) {
                    if (poison.equals(r.value())) {
                        dead = r;
                    }
                }
            }
            assertThat(dead).as("poison record reaches the dead-letter topic").isNotNull();
            assertThat(dead.headers().lastHeader("kafka_dlt-original-topic")).isNotNull();
            assertThat(dead.headers().lastHeader("kafka_dlt-exception-fqcn")).isNotNull();
        }
    }

    // ── Helpers ───────────────────────────────────────────────────────────────

    private UUID createOrderAndReturnId(UUID targetTicketId, UUID targetUserId) throws Exception {
        String body = """
                { "ticketId": "%s" }
                """.formatted(targetTicketId);

        MvcResult result = mockMvc.perform(post("/api/orders")
                        .header("X-User-Id", targetUserId)
                        .contentType(MediaType.APPLICATION_JSON)
                        .content(body))
                .andExpect(status().isCreated())
                .andReturn();

        return UUID.fromString(
                objectMapper.readTree(result.getResponse().getContentAsString()).path("id").asText());
    }

    private void publish(String topic, String payload) throws Exception {
        kafkaTemplate.send(topic, payload).get(10, TimeUnit.SECONDS);
    }

    private void awaitOrderStatus(UUID orderId, OrderStatus expected) throws Exception {
        awaitCondition(() -> orderRepository.findByIdWithTicket(orderId)
                .map(o -> o.getStatus() == expected)
                .orElse(false));
    }

    private void awaitCondition(Condition condition) throws Exception {
        long deadline = System.currentTimeMillis() + 10_000;
        while (System.currentTimeMillis() < deadline) {
            if (condition.ok()) {
                return;
            }
            Thread.sleep(100);
        }
        Assertions.fail("Condition not met within timeout");
    }

    @FunctionalInterface
    private interface Condition {
        boolean ok() throws Exception;
    }
}
