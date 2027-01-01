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
import java.util.Queue;
import java.util.UUID;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ConcurrentLinkedQueue;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.Executor;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.Semaphore;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.concurrent.atomic.AtomicInteger;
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

    /** A purchase is not claimed for another attempt sooner than this. */
    private static final Duration RETRY_AFTER = Duration.ofSeconds(30);
    private static final int RETRY_BATCH = 100;
    /**
     * Purchases released at the same time, each with one call to each service. The
     * database is used only by the retry's own thread, one connection at a time.
     */
    static final int RETRY_CONCURRENCY = 8;
    /**
     * A service that left this many calls in a row unanswered is taken to be down
     * and not called again that round. With those already out, a service that is
     * down gets fewer than this plus {@link #RETRY_CONCURRENCY} calls a round.
     */
    static final int UNANSWERED_LIMIT = 8;
    /**
     * No purchase is started later than this into a round, so that a round ends
     * before its claims run out and no other process does the same work in it.
     */
    private static final Duration ROUND = Duration.ofSeconds(20);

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
            release(reservationId, new Answers(), new Answers(),
                    () -> abandonedPurchases.markReleased(reservationId))
                    .get(RELEASE_WAIT.toMillis(), TimeUnit.MILLISECONDS);
        } catch (TimeoutException stillRunning) {
            log.warn("Still releasing an abandoned purchase reservationId={}", reservationId);
        } catch (ExecutionException e) {
            log.warn("Release of an abandoned purchase failed reservationId={}", reservationId, e);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    /** The calls to one service that it has left unanswered since it last answered. */
    private static final class Answers {
        private final AtomicInteger unanswered = new AtomicInteger();

        boolean down() {
            return unanswered.get() >= UNANSWERED_LIMIT;
        }

        void add(ReleaseResult result) {
            unanswered.updateAndGet(count -> result == ReleaseResult.UNREACHABLE ? count + 1 : 0);
        }
    }

    /**
     * Asks each service that is not down to release. {@code onReleased} runs if one
     * confirms it, before the returned future ends.
     */
    private CompletableFuture<Void> release(UUID reservationId, Answers ticket, Answers venue,
                                            Runnable onReleased) {
        return CompletableFuture.allOf(
                ask(ticket, reservationId, onReleased,
                        () -> ticketServiceClient.releaseReservation(reservationId, "ABANDONED")),
                ask(venue, reservationId, onReleased,
                        () -> venueServiceClient.releaseSeatReservation(reservationId, "ABANDONED")));
    }

    private CompletableFuture<Void> ask(Answers answers, UUID reservationId, Runnable onReleased,
                                        Supplier<ReleaseResult> service) {
        if (answers.down()) {
            return CompletableFuture.completedFuture(null);
        }
        return CompletableFuture.runAsync(() -> {
            ReleaseResult result = service.get();
            answers.add(result);
            if (result == ReleaseResult.RELEASED) {
                onReleased.run();
            }
        }, RELEASES).exceptionally(failure -> {
            log.warn("Release of an abandoned purchase failed reservationId={}", reservationId, failure);
            return null;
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
     * Tries again to release what given-up purchases hold, all that are due. One is
     * finished with when a service confirms its release. Where both hold nothing it
     * is tried again, as a request still running may reserve late, and pods of the
     * previous release do not release what the database then refuses. After the
     * reservation lifetime anything it held has expired, and it is left alone.
     */
    public void retryReleases() {
        try {
            long stopAt = System.nanoTime() + ROUND.toNanos();
            Answers ticket = new Answers();
            Answers venue = new Answers();
            Semaphore slots = new Semaphore(RETRY_CONCURRENCY);
            Queue<UUID> released = new ConcurrentLinkedQueue<>();
            boolean connected = false;
            boolean more = true;
            while (more) {
                List<UUID> due = new ArrayList<>(
                        abandonedPurchases.claimDueReleases(holdsFor, RETRY_AFTER, RETRY_BATCH));
                more = due.size() == RETRY_BATCH;
                // So that one that never gets an answer cannot always be ahead of the rest.
                Collections.shuffle(due);
                if (!connected && !due.isEmpty()) {
                    // Else a long outage is followed by a long wait for the next connection.
                    ticketServiceClient.reconnect();
                    venueServiceClient.reconnect();
                    connected = true;
                }
                for (UUID reservationId : due) {
                    slots.acquire();
                    markReleased(released);
                    if ((ticket.down() && venue.down()) || System.nanoTime() - stopAt > 0) {
                        slots.release();
                        more = false;
                        break;
                    }
                    release(reservationId, ticket, venue, () -> released.add(reservationId))
                            .whenComplete((done, failure) -> slots.release());
                }
            }
            slots.acquire(RETRY_CONCURRENCY);
            markReleased(released);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        } catch (RuntimeException e) {
            log.warn("Retrying releases of abandoned purchases failed, will retry", e);
        }
    }

    private void markReleased(Queue<UUID> released) {
        for (UUID reservationId = released.poll(); reservationId != null; reservationId = released.poll()) {
            abandonedPurchases.markReleased(reservationId);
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
