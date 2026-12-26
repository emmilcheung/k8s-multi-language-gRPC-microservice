package com.ticketing.orders.exception;

/**
 * Seats remain, but other buyers took the ones chosen for this request on every attempt.
 * Trying again can succeed (maps to 409 SEATS_CONTENDED).
 */
public class SeatContentionException extends ConflictException {
    public SeatContentionException() {
        super("Other buyers are taking these seats right now. Please try again.");
    }
}
