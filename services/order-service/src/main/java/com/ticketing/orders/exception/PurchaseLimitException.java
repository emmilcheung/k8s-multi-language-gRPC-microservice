package com.ticketing.orders.exception;

import org.springframework.http.HttpStatus;
import org.springframework.web.server.ResponseStatusException;

public final class PurchaseLimitException extends ResponseStatusException {
    public PurchaseLimitException() {
        super(HttpStatus.UNPROCESSABLE_ENTITY, "Purchase limit exceeded for this ticket");
    }
}
