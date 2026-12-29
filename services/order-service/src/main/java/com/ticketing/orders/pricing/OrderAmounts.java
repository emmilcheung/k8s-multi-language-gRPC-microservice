package com.ticketing.orders.pricing;

import com.ticketing.orders.entity.Order;
import com.ticketing.orders.entity.OrderSeat;

import java.math.BigDecimal;
import java.math.RoundingMode;
import java.util.List;

/**
 * What an order costs, in dollars with two decimals. The parts always add up to the total.
 *
 * <p>Worked out from what the order recorded when it was made: {@code orders.unit_price}, or
 * the prices in {@code order_seats}. Never from {@code order_tickets}, which follows later
 * price edits. Once a payment was captured, its amount is the total.
 *
 * @param unitPrice price of one ticket, to the nearest cent if worked back from a captured
 *                  amount; for a seated order the lowest price among its seats
 */
public record OrderAmounts(
        BigDecimal unitPrice,
        BigDecimal subtotal,
        BigDecimal serviceFee,
        BigDecimal facilityFee,
        BigDecimal tax,
        BigDecimal total) {

    /**
     * The highest total an order may have. Stripe takes at most eight digits, 99999999 cents,
     * for one US dollar charge, so a larger order would hold its places and then fail at
     * payment. Never raise it above 21474836.47: amounts are stored as 32-bit cents
     * ({@code orders.captured_amount}, and {@code payments.amount} in payment-service).
     */
    public static final BigDecimal MAX_ORDER_TOTAL = new BigDecimal("999999.99");

    private static final BigDecimal SERVICE_FEE_RATE = new BigDecimal("0.10");
    private static final BigDecimal FACILITY_FEE = new BigDecimal("1.50");
    private static final BigDecimal NO_TAX = cents(BigDecimal.ZERO);

    /** Amounts for {@code quantity} tickets at one price. */
    public static OrderAmounts ofUnits(BigDecimal unitPrice, int quantity) {
        BigDecimal unit = cents(unitPrice);
        return withFees(unit, unit.multiply(BigDecimal.valueOf(quantity)), quantity);
    }

    /** Amounts for an order with a price per seat. */
    public static OrderAmounts ofSeats(List<BigDecimal> seatPrices) {
        List<BigDecimal> prices = seatPrices.stream().map(OrderAmounts::cents).toList();
        return withFees(
                prices.stream().min(BigDecimal::compareTo).orElse(NO_TAX),
                prices.stream().reduce(NO_TAX, BigDecimal::add),
                prices.size());
    }

    /**
     * Amounts of a stored order.
     *
     * <p>A general-admission order may have no recorded price: it was completed before
     * {@code unit_price} existed. If its captured amount is known, every part is worked back
     * from it. Without a capture or full refund amount, fall back to the current ticket price.
     */
    public static OrderAmounts of(Order order, List<OrderSeat> seats) {
        boolean seated = seats != null && !seats.isEmpty();
        OrderAmounts recorded = null;
        if (seated) {
            recorded = ofSeats(seats.stream().map(OrderSeat::getPrice).toList());
        } else if (order.getUnitPrice() != null) {
            recorded = ofUnits(order.getUnitPrice(), order.getQuantity());
        }
        // Full refunds provide a display fallback only. Never infer capture from them.
        Integer amount = order.getCapturedAmount();
        if (amount == null && order.hasVisibleRefund()) {
            amount = order.getRefundAmount();
        }
        if (amount == null) {
            return recorded != null ? recorded : ofUnits(currentTicketPrice(order), order.getQuantity());
        }
        BigDecimal captured = BigDecimal.valueOf(amount, 2);
        if (recorded != null && captured.compareTo(recorded.total) == 0) {
            return recorded;
        }
        return seated
                ? fromCaptured(captured, recorded, seats.size())
                : fromCaptured(captured, null, order.getQuantity());
    }

    private static BigDecimal currentTicketPrice(Order order) {
        return order.getTicket() == null || order.getTicket().getPrice() == null
                ? BigDecimal.ZERO
                : order.getTicket().getPrice();
    }

    /**
     * Splits a captured amount that the recorded price does not lead to. That is an order
     * without a recorded price, or one charged by an older version of this service, which used
     * the ticket's current price. The ticket's price now has no part in it.
     *
     * @param seatAmounts amounts of the order's seats, null for general admission
     */
    private static OrderAmounts fromCaptured(BigDecimal captured, OrderAmounts seatAmounts, int count) {
        BigDecimal facilityFee = FACILITY_FEE.multiply(BigDecimal.valueOf(count)).min(captured);
        BigDecimal rest = captured.subtract(facilityFee);
        // The seats show their own prices, so keep their sum as the subtotal if it fits.
        BigDecimal subtotal = seatAmounts != null && seatAmounts.subtotal.compareTo(rest) <= 0
                ? seatAmounts.subtotal
                : beforeServiceFee(rest);
        BigDecimal unitPrice = seatAmounts != null
                ? seatAmounts.unitPrice
                : subtotal.divide(BigDecimal.valueOf(count), 2, RoundingMode.HALF_UP);
        return new OrderAmounts(
                unitPrice, subtotal, rest.subtract(subtotal), facilityFee, NO_TAX, captured);
    }

    /** The largest subtotal that, with its service fee, does not exceed {@code amount}. */
    private static BigDecimal beforeServiceFee(BigDecimal amount) {
        BigDecimal cent = new BigDecimal("0.01");
        BigDecimal subtotal = amount.divide(BigDecimal.ONE.add(SERVICE_FEE_RATE), 2, RoundingMode.UP);
        while (subtotal.add(serviceFee(subtotal)).compareTo(amount) > 0) {
            subtotal = subtotal.subtract(cent);
        }
        return subtotal;
    }

    private static OrderAmounts withFees(BigDecimal unitPrice, BigDecimal subtotal, int count) {
        BigDecimal serviceFee = serviceFee(subtotal);
        BigDecimal facilityFee = FACILITY_FEE.multiply(BigDecimal.valueOf(count));
        return new OrderAmounts(unitPrice, subtotal, serviceFee, facilityFee, NO_TAX,
                subtotal.add(serviceFee).add(facilityFee).add(NO_TAX));
    }

    private static BigDecimal serviceFee(BigDecimal subtotal) {
        return cents(subtotal.multiply(SERVICE_FEE_RATE));
    }

    private static BigDecimal cents(BigDecimal amount) {
        return amount.setScale(2, RoundingMode.HALF_UP);
    }

    public boolean exceedsOrderLimit() {
        return total.compareTo(MAX_ORDER_TOTAL) > 0;
    }
}
