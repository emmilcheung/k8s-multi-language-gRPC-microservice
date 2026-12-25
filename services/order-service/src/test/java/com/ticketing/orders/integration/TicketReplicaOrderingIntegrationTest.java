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

import java.math.BigDecimal;
import java.sql.DriverManager;
import java.sql.SQLException;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.UUID;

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
@SpringBootTest(properties = "spring.kafka.listener.auto-startup=false")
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
    void rowFromBeforeTheUpgrade_ignoresAStaleCreated_andStillTakesUpdates() {
        deliver(CREATED, event(EXISTING, 1, "old", "10.00", OLD_START));
        assertThat(repository.findById(EXISTING).orElseThrow().getTitle()).isEqualTo("edited");

        deliver(UPDATED, event(EXISTING, 4, "new", "20.00", NEW_START));
        assertCopy(EXISTING, "new", "20.00", NEW_START);
    }

    @Test
    void rowStoredFromTheReservationResponse_takesTheCreatedEvent_andIsNotOverwrittenLater() {
        UUID id = UUID.randomUUID();
        repository.insertIfAbsent(id, "reserved", new BigDecimal("10.00"));

        deliver(CREATED, event(id, 1, "reserved", "10.00", OLD_START));
        assertCopy(id, "reserved", "10.00", OLD_START);

        repository.insertIfAbsent(id, "late reservation", new BigDecimal("99.00"));
        assertCopy(id, "reserved", "10.00", OLD_START);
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
