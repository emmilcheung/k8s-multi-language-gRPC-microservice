-- The ticket's version in ticket-service, as carried by its events. The copy only moves
-- forward: an event is applied when its version is higher than the one stored here.
-- 0 means no event has been applied yet. (The existing version column is JPA's lock.)
ALTER TABLE order_tickets
    ADD COLUMN ticket_version INT NOT NULL DEFAULT 0;

-- Rows that exist before this migration did not record a version, but each of them is at
-- least as new as the ticket's creation (version 1). This stops a delayed created event
-- from overwriting them; every updated event carries a higher version and still applies.
UPDATE order_tickets SET ticket_version = 1;
