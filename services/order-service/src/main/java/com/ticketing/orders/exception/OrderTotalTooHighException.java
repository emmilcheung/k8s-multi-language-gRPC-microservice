package com.ticketing.orders.exception;

import com.ticketing.orders.pricing.OrderAmounts;

/** The order could not be charged, so it is not made (maps to 422 ORDER_TOTAL_TOO_HIGH). */
public class OrderTotalTooHighException extends RuntimeException {
    public OrderTotalTooHighException() {
        super(String.format("The total is too high for one order. An order can be at most $%,.2f, "
                + "fees included. Choose fewer tickets.", OrderAmounts.MAX_ORDER_TOTAL));
    }
}
