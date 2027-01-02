package com.ticketing.orders.grpc;

/** What a request to release a reservation came to. */
public enum ReleaseResult {
    /** Released now or before. Nothing can be reserved under the id there again. */
    RELEASED,
    /** The service holds nothing under the id. A request still running may yet reserve it. */
    NOTHING_HELD,
    /** The service did not answer. */
    UNREACHABLE,
    /** The service answered with an error. */
    FAILED
}
