package com.ticketing.orders.service;

import com.ticketing.orders.grpc.ReleaseResult;
import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.grpc.VenueServiceClient;
import com.ticketing.orders.repository.AbandonedPurchases;
import jakarta.annotation.PostConstruct;
import jakarta.annotation.PreDestroy;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Service;

import java.time.Duration;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Optional;
import java.util.UUID;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.Executor;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.function.Supplier;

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

    private static final Duration RETRY_AFTER = Duration.ofSeconds(30);
    private static final int RETRY_BATCH = 100;

    @Value("${order.abandoned-release.interval-ms:15000}")
    private long retryIntervalMs;
    private ScheduledExecutorService timer;

    /** The reservation lifetime, see OrderService. */
    private final Duration holdsFor;

    private final AbandonedPurchases abandonedPurchases;
    private final TicketServiceClient ticketServiceClient;
    private final VenueServiceClient venueServiceClient;

    public PurchaseAbandonment(AbandonedPurchases abandonedPurchases,
                               TicketServiceClient ticketServiceClient,
                               VenueServiceClient venueServiceClient,
                               @Value("${order.expiration.minutes:15}") int expirationMinutes) {
        this.abandonedPurchases = abandonedPurchases;
        this.ticketServiceClient = ticketServiceClient;
        this.venueServiceClient = venueServiceClient;
        this.holdsFor = Duration.ofMinutes(expirationMinutes + 1L);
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
     * knows the id; which one is not known here. What is not confirmed in time here
     * is tried again, see {@link #retryReleases}.
     */
    private void releasePlaces(UUID reservationId) {
        try {
            release(reservationId, true, true).both().get(RELEASE_WAIT.toMillis(), TimeUnit.MILLISECONDS);
        } catch (TimeoutException stillRunning) {
            log.warn("Still releasing an abandoned purchase reservationId={}", reservationId);
        } catch (ExecutionException e) {
            log.warn("Release of an abandoned purchase failed reservationId={}", reservationId, e);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    private record Releases(CompletableFuture<ReleaseResult> ticket, CompletableFuture<ReleaseResult> venue) {
        CompletableFuture<Void> both() {
            return CompletableFuture.allOf(ticket, venue);
        }
    }

    private Releases release(UUID reservationId, boolean askTicket, boolean askVenue) {
        return new Releases(
                ask(askTicket, reservationId,
                        () -> ticketServiceClient.releaseReservation(reservationId, "ABANDONED")),
                ask(askVenue, reservationId,
                        () -> venueServiceClient.releaseSeatReservation(reservationId, "ABANDONED")));
    }

    private CompletableFuture<ReleaseResult> ask(boolean wanted, UUID reservationId,
                                                 Supplier<ReleaseResult> service) {
        if (!wanted) {
            return CompletableFuture.completedFuture(null);
        }
        return CompletableFuture.supplyAsync(() -> {
            ReleaseResult result = service.get();
            if (result == ReleaseResult.RELEASED) {
                abandonedPurchases.markReleased(reservationId);
            }
            return result;
        }, RELEASES).exceptionally(failure -> {
            log.warn("Release of an abandoned purchase failed reservationId={}", reservationId, failure);
            return ReleaseResult.FAILED;
        });
    }

    /**
     * The retry has its own thread. The scheduler's one thread is shared with the outbox
     * relay, which can hold it for minutes while Kafka is down.
     */
    @PostConstruct
    void startRetrying() {
        timer = Executors.newSingleThreadScheduledExecutor(
                Thread.ofPlatform().daemon().name("abandoned-release").factory());
        timer.scheduleWithFixedDelay(this::retryReleases,
                retryIntervalMs, retryIntervalMs, TimeUnit.MILLISECONDS);
    }

    @PreDestroy
    void stopRetrying() {
        timer.shutdownNow();
    }

    /**
     * Tries again to release what given-up purchases hold. One is finished with when a
     * service confirms its release. Where both hold nothing it is tried again, as a
     * request still running may reserve late, and pods of the previous release do not
     * release what the database then refuses. After the reservation lifetime anything
     * it held has expired, and it is left alone.
     */
    public void retryReleases() {
        try {
            List<UUID> due = new ArrayList<>(
                    abandonedPurchases.claimDueReleases(holdsFor, RETRY_AFTER, RETRY_BATCH));
            // So that one that never gets an answer cannot always be ahead of the rest.
            Collections.shuffle(due);
            boolean askTicket = true;
            boolean askVenue = true;
            for (UUID reservationId : due) {
                if (!askTicket && !askVenue) {
                    break;
                }
                Releases releases = release(reservationId, askTicket, askVenue);
                releases.both().join();
                // A service that does not answer is asked once a round, not once a purchase.
                askTicket &= releases.ticket().join() != ReleaseResult.UNREACHABLE;
                askVenue &= releases.venue().join() != ReleaseResult.UNREACHABLE;
            }
        } catch (RuntimeException e) {
            log.warn("Retrying releases of abandoned purchases failed, will retry", e);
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
