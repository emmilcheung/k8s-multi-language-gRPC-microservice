package com.ticketing.orders.integration;

import com.ticketing.orders.entity.OrderTicket;
import com.ticketing.orders.kafka.TicketEventConsumer;
import com.ticketing.orders.repository.OrderTicketRepository;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.flywaydb.core.Flyway;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.kafka.support.Acknowledgment;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;

import com.google.protobuf.Timestamp;
import com.ticketing.orders.dto.CreateOrderRequest;
import com.ticketing.orders.grpc.*;
import com.ticketing.orders.kafka.PaymentEventConsumer;
import com.ticketing.orders.service.OrderService;
import com.ticketing.orders.service.TicketReplicaSync;
import io.grpc.Status;
import io.grpc.inprocess.InProcessChannelBuilder;
import io.grpc.inprocess.InProcessServerBuilder;
import io.grpc.stub.StreamObserver;
import org.junit.jupiter.api.AfterEach;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Primary;

import java.math.BigDecimal;
import java.sql.DriverManager;
import java.sql.SQLException;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verifyNoInteractions;

/**
 * The local ticket copy must end in the newest state whatever order the created and updated
 * events arrive in: they travel on two topics, which have no common order.
 *
 * <p>Events are handed straight to the listener, so the arrival order is exact. The payload
 * has the shape ticket-service publishes.
 *
 * <p>The database starts as an installation from before {@code ticket_version} with one
 * ticket already copied, so the application's own startup performs the upgrade.
 */
@SpringBootTest(properties = {
        "spring.kafka.listener.auto-startup=false",
        "order.ticket-replica.reconcile-interval-ms=3600000"})
@DirtiesContext // stops this context from polling its containers once they are gone
@Testcontainers
class TicketReplicaOrderingIntegrationTest {

    private static final String CREATED = "tickets.ticket.created";
    private static final String UPDATED = "tickets.ticket.updated";
    private static final String OLD_START = "2030-01-01T10:00:00Z";
    private static final String NEW_START = "2030-02-02T20:00:00Z";

    @Container
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>(
            DockerImageName.parse("postgres:16-alpine"));

    private static final UUID EXISTING = UUID.randomUUID();

    @DynamicPropertySource
    static void overrideProperties(DynamicPropertyRegistry registry) throws SQLException {
        seedBeforeUpgrade();
        registry.add("spring.datasource.url", postgres::getJdbcUrl);
        registry.add("spring.datasource.username", postgres::getUsername);
        registry.add("spring.datasource.password", postgres::getPassword);
        registry.add("spring.kafka.bootstrap-servers", () -> "localhost:1");
    }

    @Autowired
    TicketEventConsumer consumer;

    @Autowired
    OrderTicketRepository repository;

    // ticket-service: GetTicket answers for the tickets listed here and fails otherwise.
    static final Map<UUID, GetTicketResponse> tickets = new ConcurrentHashMap<>();
    static volatile Runnable duringReserve;
    static volatile Runnable duringLookup;

    @AfterEach
    void resetHooks() {
        duringReserve = null;
        duringLookup = null;
    }

    static class StubTicketService extends TicketServiceGrpc.TicketServiceImplBase {

        @Override
        public void getTicket(GetTicketRequest request, StreamObserver<GetTicketResponse> observer) {
            GetTicketResponse ticket = tickets.get(UUID.fromString(request.getTicketId()));
            if (ticket == null) {
                observer.onError(Status.UNAVAILABLE.asRuntimeException());
                return;
            }
            Runnable hook = duringLookup;
            duringLookup = null;
            if (hook != null) {
                hook.run();
            }
            observer.onNext(ticket);
            observer.onCompleted();
        }

        @Override
        public void reserveQuota(ReserveQuotaRequest request, StreamObserver<ReserveQuotaResponse> observer) {
            Runnable hook = duringReserve;
            duringReserve = null;
            if (hook != null) {
                hook.run();
            }
            observer.onNext(ReserveQuotaResponse.newBuilder()
                    .setSuccess(true)
                    .setReservationId(request.getReservationId())
                    .setTicketId(request.getTicketId())
                    .setTitle("reserved")
                    .setPrice("10.00")
                    .setQuantity(request.getQuantity())
                    .build());
            observer.onCompleted();
        }

        @Override
        public void finalizeReservation(FinalizeReservationRequest request,
                                        StreamObserver<FinalizeReservationResponse> observer) {
            observer.onNext(FinalizeReservationResponse.newBuilder().build());
            observer.onCompleted();
        }
    }

    @TestConfiguration
    static class GrpcTestConfig {
        @Bean
        @Primary
        TicketServiceGrpc.TicketServiceBlockingStub ticketServiceBlockingStub() throws Exception {
            String name = InProcessServerBuilder.generateName();
            InProcessServerBuilder.forName(name).directExecutor()
                    .addService(new StubTicketService()).build().start();
            return TicketServiceGrpc.newBlockingStub(
                    InProcessChannelBuilder.forName(name).directExecutor().build());
        }
    }

    @Autowired
    OrderService orderService;

    @Autowired
    PaymentEventConsumer paymentConsumer;

    @Autowired
    TicketReplicaSync replicaSync;

    private static void seedBeforeUpgrade() throws SQLException {
        Flyway.configure()
                .dataSource(postgres.getJdbcUrl(), postgres.getUsername(), postgres.getPassword())
                .target("9")
                .load()
                .migrate();
        try (var connection = DriverManager.getConnection(
                        postgres.getJdbcUrl(), postgres.getUsername(), postgres.getPassword());
                var insert = connection.prepareStatement(
                        "INSERT INTO order_tickets (id, title, price) VALUES (?, 'edited', 30.00)")) {
            insert.setObject(1, EXISTING);
            insert.executeUpdate();
        }
    }

    @Test
    void rowFromBeforeTheUpgrade_isFilledFromTicketService_notFromAReplayedOlderEvent() {
        // The row's real version is unknown: a replayed v2 may be older than what it holds.
        deliver(UPDATED, event(EXISTING, 2, "v2", "20.00", OLD_START));
        assertThat(repository.findById(EXISTING).orElseThrow().getTitle()).isEqualTo("edited");

        tickets.put(EXISTING, snapshot(EXISTING, 6, "v6", "60.00", NEW_START));
        deliver(UPDATED, event(EXISTING, 2, "v2", "20.00", OLD_START));
        assertCopy(EXISTING, "v6", "60.00", NEW_START);

        deliver(UPDATED, event(EXISTING, 7, "v7", "70.00", NEW_START));
        assertCopy(EXISTING, "v7", "70.00", NEW_START);
    }

    @Test
    void delayedCreatedEventAfterPlacement_doesNotReplaceTheCopy() {
        UUID id = UUID.randomUUID();
        // Reservations have moved the ticket past the version its events carried.
        tickets.put(id, snapshot(id, 5, "current", "50.00", NEW_START));

        placeOrder(id);
        assertCopy(id, "current", "50.00", NEW_START);

        deliver(CREATED, event(id, 1, "old", "10.00", OLD_START));
        assertCopy(id, "current", "50.00", NEW_START);
    }

    @Test
    void olderEventHandledWhilePlacingBeforeTheCopyIsWritten_isReplaced() {
        UUID id = UUID.randomUUID();
        tickets.put(id, snapshot(id, 5, "current", "50.00", NEW_START));
        duringReserve = () -> deliver(UPDATED, event(id, 2, "old", "20.00", OLD_START));

        placeOrder(id);

        assertCopy(id, "current", "50.00", NEW_START);
    }

    @Test
    void olderEventHandledAfterTheCopyIsWritten_isIgnored_andANewerOneApplies() {
        UUID id = UUID.randomUUID();
        tickets.put(id, snapshot(id, 5, "current", "50.00", NEW_START));
        placeOrder(id);

        deliver(UPDATED, event(id, 2, "old", "20.00", OLD_START));
        assertCopy(id, "current", "50.00", NEW_START);

        deliver(UPDATED, event(id, 8, "newer", "80.00", OLD_START));
        assertCopy(id, "newer", "80.00", OLD_START);
    }

    @Test
    void newerEventHandledWhileTheLookupIsInFlight_isNotOverwrittenByIt() {
        UUID id = UUID.randomUUID();
        tickets.put(id, snapshot(id, 5, "current", "50.00", OLD_START));
        duringLookup = () -> deliver(UPDATED, event(id, 6, "newer", "60.00", NEW_START));

        placeOrder(id);

        assertCopy(id, "newer", "60.00", NEW_START);
    }

    @Test
    void failedLookup_stillPlacesTheOrder_andTheCopyIsFilledOnTheNextEvent() {
        UUID id = UUID.randomUUID();

        placeOrder(id);
        deliver(CREATED, event(id, 1, "old", "10.00", OLD_START));
        assertThat(repository.findById(id).orElseThrow().getTitle()).isEqualTo("reserved");
        assertThat(repository.findById(id).orElseThrow().getStartsAt()).isNull();

        tickets.put(id, snapshot(id, 5, "current", "50.00", NEW_START));
        deliver(CREATED, event(id, 1, "old", "10.00", OLD_START));
        assertCopy(id, "current", "50.00", NEW_START);
    }

    @Test
    void eventNewerThanTheCachedSnapshot_isAppliedAfterTheCopyIsFilled() {
        UUID id = UUID.randomUUID();
        repository.insertIfAbsent(id, "reserved", new BigDecimal("10.00"));
        // ticket-service's cache can still answer with the state from before the update.
        tickets.put(id, snapshot(id, 4, "cached", "40.00", OLD_START));

        deliver(UPDATED, event(id, 5, "updated", "50.00", NEW_START));

        assertCopy(id, "updated", "50.00", NEW_START);
    }

    @Test
    void failedLookup_isRetriedWithoutAnyEvent() {
        UUID id = UUID.randomUUID();
        placeOrder(id);
        tickets.put(id, snapshot(id, 5, "current", "50.00", NEW_START));

        replicaSync.reconcileUnverified();

        assertCopy(id, "current", "50.00", NEW_START);
    }

    @Test
    void refundAmountIsWhatWasCaptured_alsoAfterTheTicketIsRepriced() {
        UUID id = UUID.randomUUID();
        tickets.put(id, snapshot(id, 1, "show", "79.99", NEW_START));
        UUID userId = UUID.randomUUID();
        UUID orderId = placeOrder(userId, id);
        capture(orderId, ",\"amount\":8949");

        deliver(UPDATED, event(id, 9, "show", "120.00", NEW_START));

        var eligibility = orderService.refundEligibility(orderId, userId);
        assertThat(eligibility.eligible()).isTrue();
        assertThat(eligibility.refundableAmount()).isEqualTo(8949);
    }

    @Test
    void orderWithoutACapturedAmount_statesNone_untilTheCaptureIsReplayed() {
        UUID id = UUID.randomUUID();
        tickets.put(id, snapshot(id, 1, "show", "79.99", NEW_START));
        UUID userId = UUID.randomUUID();
        UUID orderId = placeOrder(userId, id);
        capture(orderId, "");

        var eligibility = orderService.refundEligibility(orderId, userId);
        assertThat(eligibility.eligible()).isTrue();
        assertThat(eligibility.refundableAmount()).isNull();

        capture(orderId, ",\"amount\":8949");
        assertThat(orderService.refundEligibility(orderId, userId).refundableAmount()).isEqualTo(8949);
    }

    @Test
    void eventWithoutAVersion_isRejected_andNotAcknowledged() {
        UUID id = UUID.randomUUID();
        Acknowledgment ack = mock(Acknowledgment.class);
        String unversioned = "{\"data\":{\"id\":\"%s\",\"title\":\"t\",\"price\":\"1.00\"}}"
                .formatted(id);

        assertThatThrownBy(() -> consumer.onTicketEvent(
                new ConsumerRecord<>(UPDATED, 0, 0L, "key", unversioned), ack))
                .hasRootCauseMessage("Ticket event has no positive integer data.version");

        verifyNoInteractions(ack);
        assertThat(repository.findById(id)).isEmpty();
    }

    @Test
    void createdArrivingAfterUpdated_doesNotOverwriteIt() {
        UUID id = UUID.randomUUID();

        deliver(UPDATED, event(id, 2, "new", "20.00", NEW_START));
        deliver(CREATED, event(id, 1, "old", "10.00", OLD_START));

        assertCopy(id, "new", "20.00", NEW_START);
    }

    @Test
    void everyArrivalOrderWithDuplicates_endsInTheNewestState() {
        record Versioned(String topic, int version, String title, String price, String startsAt) {}
        var created = new Versioned(CREATED, 1, "v1", "10.00", OLD_START);
        var second = new Versioned(UPDATED, 2, "v2", "20.00", OLD_START);
        // Versions skip numbers: reservations bump the ticket's version without an event.
        var third = new Versioned(UPDATED, 7, "v7", "70.00", NEW_START);

        for (List<Versioned> order : List.of(
                List.of(created, second, third), List.of(created, third, second),
                List.of(second, created, third), List.of(second, third, created),
                List.of(third, created, second), List.of(third, second, created))) {
            UUID id = UUID.randomUUID();
            for (Versioned v : order) {
                // Twice each, as a redelivery would be.
                deliver(v.topic(), event(id, v.version(), v.title(), v.price(), v.startsAt()));
                deliver(v.topic(), event(id, v.version(), v.title(), v.price(), v.startsAt()));
            }
            // The whole log again, as after an offset reset.
            for (Versioned v : order) {
                deliver(v.topic(), event(id, v.version(), v.title(), v.price(), v.startsAt()));
            }

            assertCopy(id, "v7", "70.00", NEW_START);
        }
    }

    private void placeOrder(UUID ticketId) {
        placeOrder(UUID.randomUUID(), ticketId);
    }

    private UUID placeOrder(UUID userId, UUID ticketId) {
        CreateOrderRequest request = new CreateOrderRequest();
        request.setTicketId(ticketId.toString());
        return orderService.createOrder(userId, request).getId();
    }

    private void capture(UUID orderId, String amountField) {
        paymentConsumer.onPaymentCaptured(new ConsumerRecord<>("payments.payment.captured", 0, 0L, "key",
                "{\"data\":{\"orderId\":\"%s\"%s}}".formatted(orderId, amountField)),
                mock(Acknowledgment.class));
    }

    private static GetTicketResponse snapshot(UUID id, int version, String title, String price, String startsAt) {
        return GetTicketResponse.newBuilder()
                .setTicketId(id.toString())
                .setTitle(title)
                .setPrice(price)
                .setVersion(version)
                .setEventStartsAt(Timestamp.newBuilder()
                        .setSeconds(OffsetDateTime.parse(startsAt).toEpochSecond()))
                .build();
    }

    private void deliver(String topic, String value) {
        consumer.onTicketEvent(new ConsumerRecord<>(topic, 0, 0L, "key", value), mock(Acknowledgment.class));
    }

    private static String event(UUID id, int version, String title, String price, String startsAt) {
        return """
                {"data":{"id":"%s","title":"%s","price":"%s","version":%d,"event":{"startsAt":"%s"}}}
                """.formatted(id, title, price, version, startsAt);
    }

    private void assertCopy(UUID id, String title, String price, String startsAt) {
        OrderTicket copy = repository.findById(id).orElseThrow();
        assertThat(copy.getTitle()).isEqualTo(title);
        assertThat(copy.getPrice()).isEqualByComparingTo(new BigDecimal(price));
        assertThat(copy.getStartsAt().toInstant()).isEqualTo(OffsetDateTime.parse(startsAt).toInstant());
    }
}
