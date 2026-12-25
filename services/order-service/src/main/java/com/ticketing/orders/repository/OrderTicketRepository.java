package com.ticketing.orders.repository;

import com.ticketing.orders.entity.OrderTicket;
import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.Modifying;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;
import org.springframework.stereotype.Repository;
import org.springframework.transaction.annotation.Transactional;

import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;
import java.util.UUID;

@Repository
public interface OrderTicketRepository extends JpaRepository<OrderTicket, UUID> {

    /**
     * Inserts or replaces the copy of a ticket, only if {@code ticketVersion} is newer than
     * the stored one. It is one statement, so concurrent writers cannot leave an older state
     * behind.
     *
     * <p>An unverified copy (version 0) is only replaced by a snapshot, ticket-service's
     * current state. An event could be older than what the copy already holds.
     *
     * @return 1 if the state was applied, 0 otherwise
     */
    @Transactional
    @Modifying(flushAutomatically = true, clearAutomatically = true)
    @Query(value = """
            INSERT INTO order_tickets
                (id, title, price, starts_at, ticket_version, version, created_at, updated_at)
            VALUES
                (:id, :title, :price, CAST(:startsAt AS TIMESTAMPTZ), :ticketVersion, 0, now(), now())
            ON CONFLICT (id) DO UPDATE SET
                title = EXCLUDED.title,
                price = EXCLUDED.price,
                starts_at = EXCLUDED.starts_at,
                ticket_version = EXCLUDED.ticket_version,
                version = order_tickets.version + 1,
                updated_at = now()
            WHERE order_tickets.ticket_version < EXCLUDED.ticket_version
              AND (order_tickets.ticket_version > 0 OR CAST(:snapshot AS BOOLEAN))
            """, nativeQuery = true)
    int applyIfNewer(@Param("id") UUID id,
                     @Param("title") String title,
                     @Param("price") BigDecimal price,
                     @Param("startsAt") OffsetDateTime startsAt,
                     @Param("ticketVersion") int ticketVersion,
                     @Param("snapshot") boolean snapshot);

    @Query("SELECT t.ticketVersion FROM OrderTicket t WHERE t.id = :id")
    Optional<Integer> findTicketVersion(@Param("id") UUID id);

    /** Ids of unverified copies after {@code after}, in id order. */
    @Query(value = """
            SELECT id FROM order_tickets
            WHERE ticket_version = 0 AND id > :after
            ORDER BY id LIMIT :limit
            """, nativeQuery = true)
    List<UUID> findUnverifiedIds(@Param("after") UUID after, @Param("limit") int limit);

    @Query(value = "SELECT count(*) FROM order_tickets WHERE ticket_version = 0", nativeQuery = true)
    long countUnverified();

    /** Stores an unverified copy, unless a copy already exists. */
    @Transactional
    @Modifying
    @Query(value = """
            INSERT INTO order_tickets (id, title, price, version, created_at, updated_at)
            VALUES (:id, :title, :price, 0, now(), now())
            ON CONFLICT (id) DO NOTHING
            """, nativeQuery = true)
    int insertIfAbsent(@Param("id") UUID id,
                       @Param("title") String title,
                       @Param("price") BigDecimal price);
}
