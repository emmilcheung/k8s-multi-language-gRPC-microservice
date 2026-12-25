package com.ticketing.orders.kafka;

import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;
import com.ticketing.orders.repository.OrderTicketRepository;
import com.ticketing.orders.service.TicketReplicaSync;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.kafka.annotation.KafkaListener;
import org.springframework.kafka.support.Acknowledgment;
import org.springframework.stereotype.Component;

import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.UUID;

/**
 * Maintains the local replica of ticket data consumed from ticket-service events.
 *
 * Handles:
 *   - tickets.ticket.created, tickets.ticket.updated → upsert an OrderTicket row
 *
 * The two topics have no common order, so the event's {@code data.version} (the ticket's
 * version in ticket-service) decides: an event is applied only if it is newer than what the
 * row holds. This also makes duplicates and redelivery harmless. A row whose version is
 * unknown takes no events and is filled by {@link TicketReplicaSync}.
 * Offsets are committed AFTER successful DB write (AGENTS.md §3.5). The listener is
 * deliberately not {@code @Transactional}: {@code applyIfNewer} commits in its own
 * transaction before returning, so a write that only fails at commit is never acknowledged first.
 * Tracing: Spring Kafka observation (observation-enabled: true) auto-creates a
 * CONSUMER span and propagates the W3C trace context from Kafka headers.
 */
@Component
public class TicketEventConsumer {

    private static final Logger log = LoggerFactory.getLogger(TicketEventConsumer.class);

    private final OrderTicketRepository orderTicketRepository;
    private final TicketReplicaSync ticketReplicaSync;
    private final ObjectMapper objectMapper;

    public TicketEventConsumer(OrderTicketRepository orderTicketRepository,
                               ObjectMapper objectMapper,
                               TicketReplicaSync ticketReplicaSync) {
        this.ticketReplicaSync = ticketReplicaSync;
        this.orderTicketRepository = orderTicketRepository;
        this.objectMapper = objectMapper;
    }

    @KafkaListener(
            topics = {"tickets.ticket.created", "tickets.ticket.updated"},
            groupId = "order-service",
            containerFactory = "kafkaListenerContainerFactory"
    )
    public void onTicketEvent(ConsumerRecord<String, String> record, Acknowledgment ack) {
        try {
            JsonNode root = objectMapper.readTree(record.value());
            JsonNode data = root.path("data");

            UUID ticketId = UUID.fromString(data.path("id").asText());
            String title = data.path("title").asText();
            BigDecimal price = new BigDecimal(data.path("price").asText());
            JsonNode eventDetail = data.path("event");
            final OffsetDateTime startsAt = eventDetail.hasNonNull("startsAt")
                    ? OffsetDateTime.parse(eventDetail.path("startsAt").asText())
                    : null;
            int version = ticketVersion(data);

            boolean written =
                    orderTicketRepository.applyIfNewer(ticketId, title, price, startsAt, version, false) == 1;
            if (!written) {
                // An unverified copy takes no events; fill it from ticket-service, then offer
                // the event again. The snapshot can be cached and older than this event.
                ticketReplicaSync.ensureVerified(ticketId);
                written = orderTicketRepository.applyIfNewer(
                        ticketId, title, price, startsAt, version, false) == 1;
            }
            if (written) {
                log.info("Ticket replica written ticketId={} ticketVersion={}", ticketId, version);
            } else {
                log.info("Ticket event not applied to replica ticketId={} ticketVersion={}",
                        ticketId, version);
            }

            ack.acknowledge();
        } catch (Exception e) {
            log.error("Failed to process ticket event: {}", e.getMessage(), e);
            // Re-throw to trigger the configured error handler (DLQ after retries)
            throw new RuntimeException("Ticket event processing failed", e);
        }
    }

    /** An event without a version cannot be ordered, so it is rejected (and dead-lettered). */
    private static int ticketVersion(JsonNode data) {
        JsonNode version = data.path("version");
        if (!version.isIntegralNumber() || !version.canConvertToInt() || version.intValue() < 1) {
            throw new IllegalArgumentException("Ticket event has no positive integer data.version");
        }
        return version.intValue();
    }
}
