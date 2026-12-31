package com.ticketing.orders.service;

import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.grpc.VenueServiceClient;
import com.ticketing.orders.repository.AbandonedPurchases;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Service;

import java.time.Duration;
import java.util.Optional;
import java.util.UUID;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.Executor;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;

/**
 * A buyer whose purchase was never confirmed gives it up before making another, so
 * that the two can never both become orders.
 */
@Service
public class PurchaseAbandonment {

    private static final Logger log = LoggerFactory.getLogger(PurchaseAbandonment.class);

    /**
     * How long a given-up purchase is remembered. A request can save an order only
     * within the reservation lifetime from its arrival (order.expiration.minutes + 1,
     * see OrderService), and the shop sends a key for at most 20 minutes and never
     * after giving it up. This is far beyond both.
     */
    static final Duration KEPT = Duration.ofDays(7);

    /** The answer does not wait longer than this for places to be released. */
    private static final Duration RELEASE_WAIT = Duration.ofSeconds(2);

    private static final Executor RELEASES = task -> Thread.ofVirtual().start(task);

    private final AbandonedPurchases abandonedPurchases;
    private final TicketServiceClient ticketServiceClient;
    private final VenueServiceClient venueServiceClient;

    public PurchaseAbandonment(AbandonedPurchases abandonedPurchases,
                               TicketServiceClient ticketServiceClient,
                               VenueServiceClient venueServiceClient) {
        this.abandonedPurchases = abandonedPurchases;
        this.ticketServiceClient = ticketServiceClient;
        this.venueServiceClient = venueServiceClient;
    }

    /** @param orderId null: no order was made under the key, and none can be */
    public record PurchaseOutcome(UUID orderId) {}

    public PurchaseOutcome abandon(UUID userId, String idempotencyKey) {
        IdempotencyKeys.requireValid(idempotencyKey);
        UUID reservationId = IdempotencyKeys.reservationId(userId, idempotencyKey);
        Optional<UUID> made = abandonedPurchases.abandon(reservationId, userId);
        if (made.isEmpty()) {
            releasePlaces(reservationId);
        }
        return new PurchaseOutcome(made.orElse(null));
    }

    /**
     * Frees what the purchase may hold, so that it does not count against what the
     * buyer picks next. No order can use it any more. Only one of the two services
     * knows the id; which one is not known here. Best-effort: a release that fails
     * leaves the places held until the reservation expires.
     */
    private void releasePlaces(UUID reservationId) {
        CompletableFuture<Void> released = CompletableFuture.allOf(
                CompletableFuture.runAsync(() -> ticketServiceClient
                        .releaseReservation(reservationId, "ABANDONED"), RELEASES),
                CompletableFuture.runAsync(() -> venueServiceClient
                        .releaseSeatReservation(reservationId, "ABANDONED"), RELEASES));
        try {
            released.get(RELEASE_WAIT.toMillis(), TimeUnit.MILLISECONDS);
        } catch (TimeoutException stillRunning) {
            log.warn("Still releasing an abandoned purchase reservationId={}", reservationId);
        } catch (ExecutionException e) {
            log.warn("Release of an abandoned purchase failed reservationId={}", reservationId, e);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    @Scheduled(fixedDelay = 60 * 60 * 1000) // every hour
    public void forgetOld() {
        try {
            int forgotten = abandonedPurchases.deleteOlderThan(KEPT);
            if (forgotten > 0) {
                log.info("Forgot {} abandoned purchases older than {} days", forgotten, KEPT.toDays());
            }
        } catch (RuntimeException e) {
            log.warn("Forgetting old abandoned purchases failed, will retry", e);
        }
    }
}
