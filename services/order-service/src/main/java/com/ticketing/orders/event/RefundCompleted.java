package com.ticketing.orders.event;

import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;

import java.time.OffsetDateTime;
import java.util.UUID;

/** The payment outbox emits only full refunds, with amounts in minor units. */
public record RefundCompleted(UUID orderId, UUID userId, UUID paymentId, UUID refundId,
                              int amount, OffsetDateTime time) {
    public static final String TOPIC = "payments.refund.completed";

    public static RefundCompleted parse(ObjectMapper mapper, String value) {
        try {
            JsonNode root = mapper.readTree(value);
            JsonNode data = root.path("data");
            JsonNode amount = data.path("amount");
            if (TOPIC.equals(root.path("type").asText())
                    && "payment-service".equals(root.path("source").asText())
                    && amount.isIntegralNumber() && amount.canConvertToInt() && amount.asInt() > 0) {
                return new RefundCompleted(id(data, "orderId"), id(data, "userId"),
                        id(data, "paymentId"), id(data, "refundId"), amount.asInt(),
                        OffsetDateTime.parse(root.path("time").asText()));
            }
        } catch (RuntimeException ignored) {
            // Parse exceptions can include the original record. Never attach them to Kafka errors.
        }
        throw new IllegalArgumentException("Invalid completed refund");
    }

    private static UUID id(JsonNode data, String field) {
        String value = data.path(field).asText();
        UUID id = UUID.fromString(value);
        if (!id.toString().equalsIgnoreCase(value)) {
            throw new IllegalArgumentException("Invalid UUID");
        }
        return id;
    }
}
