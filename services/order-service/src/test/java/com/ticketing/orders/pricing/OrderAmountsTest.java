package com.ticketing.orders.pricing;

import com.ticketing.orders.entity.Order;
import com.ticketing.orders.entity.OrderSeat;
import com.ticketing.orders.entity.OrderStatus;
import com.ticketing.orders.entity.OrderTicket;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
import org.junit.jupiter.params.provider.ValueSource;

import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.UUID;
import java.util.stream.Stream;

import static org.assertj.core.api.Assertions.assertThat;

/** The expected amounts are written by hand: 10% service fee, $1.50 per ticket. */
class OrderAmountsTest {

    @ParameterizedTest
    @CsvSource({
            "79.99, 1, 79.99, 79.99, 8.00, 1.50, 89.49",
            // Rounded per ticket, so the buyer pays twice the price shown on the event.
            "24.755, 2, 24.76, 49.52, 4.95, 3.00, 57.47",
            "24.754, 2, 24.75, 49.50, 4.95, 3.00, 57.45",
            "0, 3, 0.00, 0.00, 0.00, 4.50, 4.50",
            "0.05, 1, 0.05, 0.05, 0.01, 1.50, 1.56"})
    void ofUnits(String price, int quantity, String unit, String subtotal, String serviceFee,
                 String facilityFee, String total) {
        assertAmounts(OrderAmounts.ofUnits(new BigDecimal(price), quantity),
                unit, subtotal, serviceFee, facilityFee, total);
    }

    @Test
    void ofSeats_usesEachSeatsOwnPrice() {
        assertAmounts(OrderAmounts.ofSeats(List.of(new BigDecimal("45"), new BigDecimal("20.00"))),
                "20.00", "65.00", "6.50", "3.00", "74.50");
    }

    @Test
    void recordedPrice_winsOverTheTicketsCurrentPrice() {
        assertAmounts(OrderAmounts.of(order("40.00", "24.76", 2, null), List.of()),
                "24.76", "49.52", "4.95", "3.00", "57.47");
        assertAmounts(OrderAmounts.of(order("40.00", "24.76", 2, 5747), List.of()),
                "24.76", "49.52", "4.95", "3.00", "57.47");
    }

    @Test
    void paidOrderWithoutARecordedPrice_isWorkedBackFromTheCapturedAmount() {
        assertAmounts(OrderAmounts.of(order("40.00", null, 2, 5747), List.of()),
                "24.76", "49.52", "4.95", "3.00", "57.47");
    }

    /** 57.48 - 3.00 is 54.48, so 49.53 and 4.95: half of 49.53 is 24.765. */
    @ParameterizedTest
    @CsvSource(nullValues = "none", value = {
            "40.00, none, 2, 5748, 24.77, 49.53, 4.95, 3.00, 57.48",
            "55.00, none, 2, 5748, 24.77, 49.53, 4.95, 3.00, 57.48",
            "40.00, 24.76, 2, 5748, 24.77, 49.53, 4.95, 3.00, 57.48",
            "40.00, none, 3, 10000, 28.94, 86.82, 8.68, 4.50, 100.00",
            "40.00, none, 3, 10001, 28.94, 86.83, 8.68, 4.50, 100.01"})
    void capturedAmount_leavesNoPartToTheTicketsCurrentPrice(
            String ticketPriceNow, String unitPrice, int quantity, int captured,
            String unit, String subtotal, String serviceFee, String facilityFee, String total) {
        assertAmounts(OrderAmounts.of(order(ticketPriceNow, unitPrice, quantity, captured), List.of()),
                unit, subtotal, serviceFee, facilityFee, total);
    }

    @Test
    void capturedAmountIsTheTotal_alsoWhenItDiffersFromTheRecordedPrice() {
        // Charged by a version that used the ticket's price of that moment, $40.00.
        assertAmounts(OrderAmounts.of(order("50.00", "24.76", 2, 9100), List.of()),
                "40.00", "80.00", "8.00", "3.00", "91.00");
    }

    @Test
    void capturedAmountOfASeatedOrder_keepsTheSeatPrices() {
        Order order = order("99.00", null, 2, 7451);
        List<OrderSeat> seats = Stream.of("20.00", "45.00")
                .map(p -> new OrderSeat(null, UUID.randomUUID(), UUID.randomUUID(), "A1", new BigDecimal(p)))
                .toList();
        assertAmounts(OrderAmounts.of(order, seats), "20.00", "65.00", "6.51", "3.00", "74.51");
        order.setCapturedAmount(5000);
        assertAmounts(OrderAmounts.of(order, seats), "20.00", "42.73", "4.27", "3.00", "50.00");
    }

    @Test
    void orderWithNeitherValue_showsTheTicketsCurrentPrice() {
        assertAmounts(OrderAmounts.of(order("40.00", null, 2, null), List.of()),
                "40.00", "80.00", "8.00", "3.00", "91.00");
    }

    @ParameterizedTest
    @ValueSource(ints = {0, 1, 149, 150, 151, 156, 299, 5747, 5748, 99999999, Integer.MAX_VALUE})
    void partsAddUpToTheCapturedAmount(int captured) {
        for (int quantity : new int[] {1, 2, 3, 7}) {
            OrderAmounts amounts = OrderAmounts.of(order("40.00", "24.76", quantity, captured), List.of());
            assertThat(amounts.total()).isEqualTo(BigDecimal.valueOf(captured, 2));
            assertPartsAddUp(amounts);
            assertThat(Stream.of(amounts.subtotal(), amounts.serviceFee(), amounts.facilityFee()))
                    .allMatch(part -> part.signum() >= 0);
        }
    }

    @ParameterizedTest
    @CsvSource({
            "41320.94, 22, 999999.75, false",
            "41320.95, 22, 999999.99, false",
            "41320.96, 22, 1000000.23, true",
            "454544.08, 2, 999999.98, false",
            "454544.09, 2, 1000000.00, true",
            "909089.54, 1, 999999.99, false",
            "909089.55, 1, 1000000.01, true",
            // More cents than a 32-bit number holds.
            "9999999999.99, 50, 550000000074.45, true"})
    void orderLimit(String price, int quantity, String total, boolean exceeds) {
        OrderAmounts amounts = OrderAmounts.ofUnits(new BigDecimal(price), quantity);
        assertThat(amounts.total()).isEqualTo(total);
        assertThat(amounts.exceedsOrderLimit()).isEqualTo(exceeds);
    }

    @Test
    void orderLimit_fitsTheIntegerCentsTheAmountsAreStoredIn() {
        assertThat(OrderAmounts.MAX_ORDER_TOTAL.movePointRight(2).intValueExact()).isPositive();
    }

    private static Order order(String ticketPriceNow, String unitPrice, int quantity, Integer captured) {
        OrderTicket ticket = new OrderTicket(UUID.randomUUID(), "Show", new BigDecimal(ticketPriceNow));
        Order order = new Order(UUID.randomUUID(), OrderStatus.CREATED, OffsetDateTime.now(), ticket,
                UUID.randomUUID(), quantity);
        order.setUnitPrice(unitPrice == null ? null : new BigDecimal(unitPrice));
        order.setCapturedAmount(captured);
        return order;
    }

    private static void assertAmounts(OrderAmounts amounts, String unit, String subtotal,
                                      String serviceFee, String facilityFee, String total) {
        assertThat(Stream.of(amounts.unitPrice(), amounts.subtotal(), amounts.serviceFee(),
                amounts.facilityFee(), amounts.tax(), amounts.total()).map(BigDecimal::toPlainString))
                .containsExactly(unit, subtotal, serviceFee, facilityFee, "0.00", total);
        assertPartsAddUp(amounts);
    }

    private static void assertPartsAddUp(OrderAmounts amounts) {
        assertThat(amounts.subtotal().add(amounts.serviceFee()).add(amounts.facilityFee()).add(amounts.tax()))
                .isEqualByComparingTo(amounts.total());
    }
}
