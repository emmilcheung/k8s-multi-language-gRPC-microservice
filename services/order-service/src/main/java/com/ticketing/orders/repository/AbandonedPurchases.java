package com.ticketing.orders.repository;

import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.stereotype.Repository;

import java.time.Duration;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;
import java.util.UUID;

/**
 * The purchases given up, see V16__abandoned_purchases.sql. The database holds the
 * rule that none of them becomes an order, across every replica.
 */
@Repository
public class AbandonedPurchases {

    private final JdbcTemplate jdbc;

    public AbandonedPurchases(JdbcTemplate jdbc) {
        this.jdbc = jdbc;
    }

    /**
     * Gives up the purchase unless it already made an order. Runs as one statement in
     * its own transaction: the answer has committed when this returns.
     *
     * @return the order it made, or empty once it can never make one
     */
    public Optional<UUID> abandon(UUID reservationId, UUID userId) {
        return Optional.ofNullable(jdbc.queryForObject(
                "SELECT abandon_purchase(?, ?)", UUID.class, reservationId, userId));
    }

    public boolean contains(UUID reservationId) {
        return Boolean.TRUE.equals(jdbc.queryForObject(
                "SELECT EXISTS (SELECT 1 FROM abandoned_purchases WHERE reservation_id = ?)",
                Boolean.class, reservationId));
    }

    /**
     * Takes the purchases that are due another release attempt, so that no other
     * process takes them for {@code retryAfter}.
     *
     * @param window how long after it is given up a purchase may still hold anything
     */
    public List<UUID> claimDueReleases(Duration window, Duration retryAfter, int limit) {
        return jdbc.queryForList("""
                UPDATE abandoned_purchases SET release_at = now() + make_interval(secs => ?)
                WHERE reservation_id IN (
                    SELECT reservation_id FROM abandoned_purchases
                    WHERE abandoned_at > now() - make_interval(secs => ?) AND release_at <= now()
                    ORDER BY release_at
                    LIMIT ?
                    FOR UPDATE SKIP LOCKED)
                RETURNING reservation_id""",
                UUID.class, retryAfter.toSeconds(), window.toSeconds(), limit);
    }

    public void markReleased(UUID reservationId) {
        jdbc.update("UPDATE abandoned_purchases SET release_at = NULL WHERE reservation_id = ?",
                reservationId);
    }

    public int deleteOlderThan(Duration age) {
        return jdbc.update("DELETE FROM abandoned_purchases WHERE abandoned_at < ?",
                OffsetDateTime.now().minus(age));
    }
}
