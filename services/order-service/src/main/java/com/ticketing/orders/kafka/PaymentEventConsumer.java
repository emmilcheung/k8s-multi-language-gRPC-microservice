package com.ticketing.orders.kafka;

import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;
import com.ticketing.orders.event.RefundCompleted;
import com.ticketing.orders.service.OrderService;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.kafka.annotation.KafkaListener;
import org.springframework.kafka.support.Acknowledgment;
import org.springframework.stereotype.Component;

import java.util.UUID;

/**
 * Consumes capture and completed refund events from payment-service.
 *
 * When {@code payments.payment.captured} arrives this consumer marks the
 * corresponding order as COMPLETE via OrderService#markComplete.
 *
 * Idempotent: markComplete is a no-op if the order is already COMPLETE or
 * in a state that does not allow payment (CANCELLED or already COMPLETE).
 * Tracing: Spring Kafka observation (observation-enabled: true) auto-creates a
 * CONSUMER span and propagates the W3C trace context from Kafka headers.
 */
@Component
public class PaymentEventConsumer {

    private static final Logger log = LoggerFactory.getLogger(PaymentEventConsumer.class);

    private final OrderService orderService;
    private final ObjectMapper objectMapper;

    public PaymentEventConsumer(OrderService orderService, ObjectMapper objectMapper) {
        this.orderService = orderService;
        this.objectMapper = objectMapper;
    }

    @KafkaListener(topics = RefundCompleted.TOPIC, groupId = "order-service")
    public void onRefundCompleted(ConsumerRecord<String, String> record, Acknowledgment ack) {
        orderService.markRefunded(RefundCompleted.parse(objectMapper, record.value()));
        ack.acknowledge();
    }

    @KafkaListener(
            topics = "payments.payment.captured",
            groupId = "order-service",
            containerFactory = "kafkaListenerContainerFactory"
    )
    public void onPaymentCaptured(ConsumerRecord<String, String> record, Acknowledgment ack) {
        JsonNode data;
        UUID orderId;
        try {
            data = objectMapper.readTree(record.value()).path("data");
            orderId = canonicalId(data.path("orderId").asText());
        } catch (RuntimeException ignored) {
            throw new IllegalArgumentException("Invalid capture event");
        }
        UUID paymentId = null;
        try {
            paymentId = canonicalId(data.path("paymentId").asText());
        } catch (IllegalArgumentException ignored) {
            log.warn("Capture has no usable payment ID orderId={}", orderId);
        }
        orderService.markComplete(orderId, capturedAmount(data, orderId), paymentId);
        ack.acknowledge();
    }

    private static UUID canonicalId(String value) {
        if (value == null || value.length() != 36) {
            throw new IllegalArgumentException("Invalid UUID");
        }
        UUID id = UUID.fromString(value);
        if (!id.toString().equalsIgnoreCase(value)) {
            throw new IllegalArgumentException("Invalid UUID");
        }
        return id;
    }

    /** A missing or unusable amount must not stop a paid order from completing. */
    private static Integer capturedAmount(JsonNode data, UUID orderId) {
        JsonNode amount = data.path("amount");
        if (amount.isIntegralNumber() && amount.canConvertToInt() && amount.asInt() > 0) {
            return amount.asInt();
        }
        log.warn("Payment captured event has no usable amount orderId={}", orderId);
        return null;
    }
}
