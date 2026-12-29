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
 * @param unitPrice price of one ticket; for a seated order the lowest price among its seats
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
     * {@code unit_price} existed. If its captured amount is known, the parts are worked back
     * from it. If not, nothing records what was paid, and the current ticket price is all
     * there is to show.
     */
    public static OrderAmounts of(Order order, List<OrderSeat> seats) {
        boolean seated = seats != null && !seats.isEmpty();
        BigDecimal unit = order.getUnitPrice();
        if (unit == null) {
            unit = order.getTicket() == null || order.getTicket().getPrice() == null
                    ? BigDecimal.ZERO
                    : order.getTicket().getPrice();
        }
        OrderAmounts recorded = seated
                ? ofSeats(seats.stream().map(OrderSeat::getPrice).toList())
                : ofUnits(unit, order.getQuantity());
        if (order.getCapturedAmount() == null) {
            return recorded;
        }
        BigDecimal captured = BigDecimal.valueOf(order.getCapturedAmount(), 2);
        if (captured.compareTo(recorded.total) == 0) {
            return recorded;
        }
        return fromCaptured(captured, recorded, seated, seated ? seats.size() : order.getQuantity());
    }

    /**
     * Splits a captured amount that the recorded price does not lead to. That is an order
     * without a recorded price, or one charged by an older version of this service, which used
     * the ticket's current price.
     */
    private static OrderAmounts fromCaptured(
            BigDecimal captured, OrderAmounts recorded, boolean seated, int count) {
        BigDecimal facilityFee = recorded.facilityFee.min(captured);
        BigDecimal rest = captured.subtract(facilityFee);
        // The seats show their own prices, so keep their sum as the subtotal if it fits.
        BigDecimal subtotal = seated && recorded.subtotal.compareTo(rest) <= 0
                ? recorded.subtotal
                : beforeServiceFee(rest);
        BigDecimal[] perTicket = subtotal.movePointRight(2).divideAndRemainder(BigDecimal.valueOf(count));
        BigDecimal unitPrice = seated || perTicket[1].signum() != 0
                ? recorded.unitPrice
                : cents(perTicket[0].movePointLeft(2));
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
