package com.ticketing.orders.entity;

import com.fasterxml.jackson.annotation.JsonValue;

/**
 * Valid status values for an order.
 * REFUNDED is a response-only projection for non-cancelled orders with refunded_at set.
 *
 * <p>{@link JsonValue} serializes the enum as lowercase JSON strings
 * (e.g. {@code "created"}) so the client-side TypeScript types match.</p>
 */
public enum OrderStatus {
    CREATED,
    AWAITING_PAYMENT,
    COMPLETE,
    CANCELLED,
    REFUNDED;

    /**
     * Serialise as lowercase snake_case for the REST API.
     * e.g. {@code AWAITING_PAYMENT} → {@code "awaiting_payment"}.
     */
    @JsonValue
    public String toJson() {
        return name().toLowerCase();
    }
}
