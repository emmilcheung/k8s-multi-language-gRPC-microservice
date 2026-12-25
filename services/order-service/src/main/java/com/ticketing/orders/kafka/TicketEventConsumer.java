package com.ticketing.orders.kafka;

import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;
import com.ticketing.orders.entity.OrderTicket;
import com.ticketing.orders.repository.OrderTicketRepository;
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
 *   - tickets.ticket.created  → upsert an OrderTicket row
 *   - tickets.ticket.updated  → update title / price on existing row
 *
 * Idempotent: re-processing the same event is safe because we upsert by ticket ID.
 * Offsets are committed AFTER successful DB write (AGENTS.md §3.5). The listener is
 * deliberately not {@code @Transactional}: {@code save} commits in its own transaction
 * before returning, so a write that only fails at commit is never acknowledged first.
 * Tracing: Spring Kafka observation (observation-enabled: true) auto-creates a
 * CONSUMER span and propagates the W3C trace context from Kafka headers.
 */
@Component
public class TicketEventConsumer {

    private static final Logger log = LoggerFactory.getLogger(TicketEventConsumer.class);

    private final OrderTicketRepository orderTicketRepository;
    private final ObjectMapper objectMapper;

    public TicketEventConsumer(OrderTicketRepository orderTicketRepository,
                               ObjectMapper objectMapper) {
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
            final OffsetDateTime startsAt = data.hasNonNull("startsAt")
                    ? OffsetDateTime.parse(data.path("startsAt").asText())
                    : null;

            orderTicketRepository.findById(ticketId).ifPresentOrElse(
                    existing -> {
                        existing.setTitle(title);
                        existing.setPrice(price);
                        existing.setStartsAt(startsAt);
                        orderTicketRepository.save(existing);
                        log.info("Ticket replica updated ticketId={}", ticketId);
                    },
                    () -> {
                        orderTicketRepository.save(new OrderTicket(ticketId, title, price, startsAt));
                        log.info("Ticket replica created ticketId={}", ticketId);
                    }
            );

            ack.acknowledge();
        } catch (Exception e) {
            log.error("Failed to process ticket event: {}", e.getMessage(), e);
            // Re-throw to trigger the configured error handler (DLQ after retries)
            throw new RuntimeException("Ticket event processing failed", e);
        }
    }
}
