package com.ticketing.orders.service;

import com.google.protobuf.Timestamp;
import com.ticketing.orders.grpc.GetTicketResponse;
import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.repository.OrderTicketRepository;
import io.grpc.Status;
import io.micrometer.core.instrument.Counter;
import io.micrometer.core.instrument.Gauge;
import io.micrometer.core.instrument.MeterRegistry;
import jakarta.annotation.PreDestroy;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Component;

import java.math.BigDecimal;
import java.time.Instant;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * Fills ticket copies from ticket-service's current state ({@code GetTicket}).
 *
 * <p>Every order placement reads the ticket, so the copy an order is made from is at least as
 * new as the ticket was then, even if an older event was applied just before.
 *
 * <p>A copy is unverified when its source version is unknown: a row from before
 * {@code ticket_version}, or one made at order placement while the lookup failed. Events are
 * not applied to it. It is filled at the next placement or event for the ticket, or by a
 * periodic pass, so it does not depend on either happening. The pass can take long, so it has
 * a thread of its own: the other scheduled jobs share one.
 *
 * <p>Never throws. A failed lookup is logged and counted
 * ({@code order.ticket_replica.lookup_failed}); an unverified copy stays unverified for the
 * next attempt, and {@code order.ticket_replica.unverified} shows how many remain.
 */
@Component
public class TicketReplicaSync {

    private static final Logger log = LoggerFactory.getLogger(TicketReplicaSync.class);
    private static final int PAGE_SIZE = 100;
    /** Ends a pass early when ticket-service looks unavailable. */
    private static final int MAX_CONSECUTIVE_FAILURES = 5;

    private final OrderTicketRepository repository;
    private final TicketServiceClient ticketServiceClient;

    private final Counter lookupFailed;
    private final ExecutorService passExecutor = Executors.newSingleThreadExecutor(
            Thread.ofPlatform().name("ticket-replica-reconcile").daemon().factory());
    private final AtomicBoolean passRunning = new AtomicBoolean();

    public TicketReplicaSync(OrderTicketRepository repository,
                             TicketServiceClient ticketServiceClient,
                             MeterRegistry meterRegistry) {
        this.repository = repository;
        this.ticketServiceClient = ticketServiceClient;
        Gauge.builder("order.ticket_replica.unverified", repository, OrderTicketRepository::countUnverified)
                .register(meterRegistry);
        this.lookupFailed = meterRegistry.counter("order.ticket_replica.lookup_failed");
    }

    /** Brings the copy up to the ticket's current state, if ticket-service can be read. */
    public void refresh(UUID ticketId) {
        try {
            fill(ticketId);
        } catch (Exception e) {
            lookupFailed.increment();
            log.warn("Ticket could not be read, local copy not refreshed ticketId={}: {}",
                    ticketId, e.getMessage());
        }
    }

    /** Like {@link #refresh}, but only for a copy whose source version is unknown. */
    public void ensureVerified(UUID ticketId) {
        if (repository.findTicketVersion(ticketId).orElse(0) == 0) {
            refresh(ticketId);
        }
    }

    /** Starts a pass unless one is still running. Returns at once. */
    @Scheduled(fixedDelayString = "${order.ticket-replica.reconcile-interval-ms:60000}")
    public void startReconcilePass() {
        if (!passRunning.compareAndSet(false, true)) {
            return;
        }
        passExecutor.execute(() -> {
            try {
                reconcileUnverified();
            } catch (Exception e) {
                log.warn("Ticket copy pass failed, will retry on next schedule: {}", e.getMessage(), e);
            } finally {
                passRunning.set(false);
            }
        });
    }

    @PreDestroy
    void stop() {
        passExecutor.shutdownNow();
    }

    /** Reads every unverified copy from ticket-service once. */
    public void reconcileUnverified() {
        UUID after = new UUID(0, 0);
        int failures = 0;
        int failed = 0;
        String lastError = null;
        List<UUID> page;
        do {
            page = repository.findUnverifiedIds(after, PAGE_SIZE);
            for (UUID ticketId : page) {
                if (Thread.currentThread().isInterrupted()) {
                    return; // shutting down
                }
                after = ticketId;
                try {
                    fill(ticketId);
                    failures = 0;
                } catch (Exception e) {
                    lookupFailed.increment();
                    failed++;
                    lastError = e.getMessage();
                    // A ticket that cannot be answered for (e.g. NOT_FOUND) must not
                    // keep the pass from reaching the ones after it.
                    failures = isUnreachable(e) ? failures + 1 : 0;
                    if (failures >= MAX_CONSECUTIVE_FAILURES) {
                        page = List.of();
                        break;
                    }
                }
            }
        } while (page.size() == PAGE_SIZE);
        if (failed > 0) {
            log.warn("Ticket copies still unverified after this pass, failed lookups={} lastError={}",
                    failed, lastError);
        }
    }

    private static boolean isUnreachable(Exception e) {
        Status.Code code = Status.fromThrowable(e).getCode();
        return code == Status.Code.UNAVAILABLE || code == Status.Code.DEADLINE_EXCEEDED;
    }

    private void fill(UUID ticketId) {
        applySnapshot(ticketId, ticketServiceClient.getTicket(ticketId));
    }

    void applySnapshot(UUID ticketId, GetTicketResponse ticket) {
        int version = Math.toIntExact(ticket.getVersion());
        if (version < 1) {
            throw new IllegalStateException("ticket-service returned no version for ticket " + ticketId);
        }
        if (repository.applyIfNewer(ticketId, ticket.getTitle(), new BigDecimal(ticket.getPrice()),
                startsAt(ticket), version, true) == 1) {
            log.info("Ticket copy filled from ticket-service ticketId={} ticketVersion={}", ticketId, version);
        }
    }

    private static OffsetDateTime startsAt(GetTicketResponse ticket) {
        Timestamp startsAt = ticket.getEventStartsAt();
        // ticket-service sends its zero time for an event without a start.
        if (!ticket.hasEventStartsAt() || startsAt.getSeconds() <= 0) {
            return null;
        }
        return Instant.ofEpochSecond(startsAt.getSeconds(), startsAt.getNanos()).atOffset(ZoneOffset.UTC);
    }
}
