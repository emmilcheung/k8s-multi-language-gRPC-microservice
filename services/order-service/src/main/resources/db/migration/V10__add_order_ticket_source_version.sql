-- The ticket's version in ticket-service that the copy reflects. The copy only moves forward.
-- (The existing version column is JPA's lock.)
--
-- 0 means unverified: the source version is not known. That is every row from before this
-- migration, and a copy made at order placement while ticket-service could not be read.
-- Events are not applied to such a row, because an older one could not be told from a newer
-- one. It is filled from ticket-service's current state instead (TicketReplicaSync).
ALTER TABLE order_tickets
    ADD COLUMN ticket_version INT NOT NULL DEFAULT 0;

CREATE INDEX idx_order_tickets_unverified ON order_tickets (id) WHERE ticket_version = 0;
