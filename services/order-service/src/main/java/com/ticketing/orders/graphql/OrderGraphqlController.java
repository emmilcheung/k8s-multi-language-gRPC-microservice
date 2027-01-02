package com.ticketing.orders.graphql;

import com.ticketing.orders.dto.CreateOrderRequest;
import com.ticketing.orders.dto.OrderResponse;
import com.ticketing.orders.dto.RefundEligibilityResponse;
import com.ticketing.orders.service.OrderService;
import com.ticketing.orders.service.PurchaseAbandonment;
import graphql.GraphQLContext;
import org.springframework.graphql.data.method.annotation.Argument;
import org.springframework.graphql.data.method.annotation.MutationMapping;
import org.springframework.graphql.data.method.annotation.QueryMapping;
import org.springframework.graphql.data.method.annotation.SchemaMapping;
import org.springframework.stereotype.Controller;

import java.util.List;
import java.util.Map;
import java.util.UUID;

@Controller("orderGraphqlController")
public class OrderGraphqlController {

    private final OrderService orderService;
    private final PurchaseAbandonment purchaseAbandonment;

    public OrderGraphqlController(OrderService orderService, PurchaseAbandonment purchaseAbandonment) {
        this.orderService = orderService;
        this.purchaseAbandonment = purchaseAbandonment;
    }

    @QueryMapping
    public OrderResponse order(
            @Argument String id,
            GraphQLContext ctx) {
        String userId = ctx.get(UserIdInterceptor.USER_ID_KEY);
        if (userId == null) return null;
        return orderService.getOrder(UUID.fromString(id), UUID.fromString(userId));
    }

    @QueryMapping
    public List<OrderResponse> orders(GraphQLContext ctx) {
        String userId = ctx.get(UserIdInterceptor.USER_ID_KEY);
        if (userId == null) return List.of();
        return orderService.listOrders(UUID.fromString(userId));
    }

    @QueryMapping
    public RefundEligibilityResponse refundEligibility(
            @Argument String orderId,
            GraphQLContext ctx) {
        String userId = ctx.get(UserIdInterceptor.USER_ID_KEY);
        if (userId == null) return null;
        return orderService.refundEligibility(UUID.fromString(orderId), UUID.fromString(userId));
    }

    @MutationMapping
    public OrderResponse createOrder(
            @Argument Map<String, Object> input,
            GraphQLContext ctx) {
        String userId = ctx.get(UserIdInterceptor.USER_ID_KEY);
        if (userId == null) return null;
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId((String) input.get("ticketId"));
        req.setQuantity((Integer) input.getOrDefault("quantity", 1));
        return orderService.createOrder(
                UUID.fromString(userId), req, (String) input.get("idempotencyKey")).order();
    }

    @MutationMapping
    public OrderResponse cancelOrder(
            @Argument String id,
            GraphQLContext ctx) {
        String userId = ctx.get(UserIdInterceptor.USER_ID_KEY);
        if (userId == null) return null;
        return orderService.cancelOrder(UUID.fromString(id), UUID.fromString(userId));
    }

    @MutationMapping
    public OrderResponse createSeatedOrder(
            @Argument Map<String, Object> input,
            GraphQLContext ctx) {
        String userId = ctx.get(UserIdInterceptor.USER_ID_KEY);
        if (userId == null) return null;
        CreateOrderRequest req = new CreateOrderRequest();
        req.setTicketId((String) input.get("ticketId"));
        req.setQuantity((Integer) input.getOrDefault("quantity", 1));
        req.setPlanId((String) input.get("planId"));
        
        if (input.get("seatIds") instanceof java.util.List<?> seatList) {
            req.setSeatIds(seatList.stream()
                    .map(Object::toString)
                    .toList());
        }
        
        req.setSectionId((String) input.get("sectionId"));
        
        if (input.get("attendees") instanceof java.util.List<?> attendeeList) {
            var attendees = attendeeList.stream()
                    .map(a -> {
                        var map = (java.util.Map<String, Object>) a;
                        var info = new CreateOrderRequest.AttendeeInfo();
                        info.setSeatId((String) map.get("seatId"));
                        info.setName((String) map.get("name"));
                        return info;
                    })
                    .toList();
            req.setAttendees(attendees);
        }
        
        return orderService.createSeatedOrder(
                UUID.fromString(userId), req, (String) input.get("idempotencyKey")).order();
    }

    @MutationMapping
    public PurchaseAbandonment.PurchaseOutcome abandonPurchase(
            @Argument String idempotencyKey,
            GraphQLContext ctx) {
        String userId = ctx.get(UserIdInterceptor.USER_ID_KEY);
        if (userId == null) return null;
        return purchaseAbandonment.abandon(UUID.fromString(userId), idempotencyKey);
    }

    @SchemaMapping(typeName = "Order", field = "payment")
    public Map<String, Object> payment(OrderResponse order, GraphQLContext ctx) {
        String requesterId = ctx.get(UserIdInterceptor.USER_ID_KEY);
        if (requesterId == null || order == null || order.getUserId() == null || order.getId() == null) {
            return null;
        }
        if (!order.getUserId().toString().equals(requesterId)) {
            return null;
        }
        return Map.of(
                "__typename", "Payment",
                "orderId", order.getId().toString()
        );
    }

    @SchemaMapping(typeName = "User", field = "orders")
    public List<OrderResponse> userOrders(
            Map<String, Object> user,
            GraphQLContext ctx) {
        String requesterId = ctx.get(UserIdInterceptor.USER_ID_KEY);
        String userId = (String) user.get("id");
        if (requesterId == null || !userId.equals(requesterId)) {
            return List.of();
        }
        return orderService.listOrders(UUID.fromString(userId));
    }
}
