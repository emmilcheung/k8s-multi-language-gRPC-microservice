package com.ticketing.orders.event;

import com.ticketing.orders.entity.Order;
import com.ticketing.orders.entity.OrderSeat;
import com.ticketing.orders.entity.OrderType;

import java.time.Instant;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.UUID;

public record OrderRefundedEvent(String specversion, String type, String source, UUID id,
                                 String time, String datacontenttype, Data data) {
    public static final String TOPIC = "orders.order.refunded";

    public record Data(UUID orderId, UUID userId, UUID ticketId, UUID reservationId,
                       OrderType orderType, int quantity, UUID planId, UUID sectionId,
                       List<UUID> seatIds, UUID paymentId, UUID refundId, int amount,
                       OffsetDateTime refundedAt) {}

    public static OrderRefundedEvent from(Order order, List<OrderSeat> seats, RefundCompleted refund) {
        Data data = new Data(order.getId(), order.getUserId(), order.getTicket().getId(),
                order.getReservationId(), order.getOrderType(), order.getQuantity(),
                order.getPlanId(), order.getSectionId(), seats.stream().map(OrderSeat::getSeatId).toList(),
                refund.paymentId(), refund.refundId(), refund.amount(), order.getRefundedAt());
        return new OrderRefundedEvent("1.0", TOPIC, "order-service", UUID.randomUUID(),
                Instant.now().toString(), "application/json", data);
    }
}
