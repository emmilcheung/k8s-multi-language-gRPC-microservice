-- A refunded order gives its places back. Pods on the previous release name
-- their columns, so they keep working beside these additions.

-- Set when the place was returned; a returned place no longer counts for its buyer.
ALTER TABLE seat_reservation_items ADD COLUMN IF NOT EXISTS returned_at TIMESTAMPTZ;

-- The reservation that owned the seat when the organizer tried to close it.
ALTER TABLE seats ADD COLUMN IF NOT EXISTS close_requested_for UUID;

-- One row per refunded order whose passes were revoked. It is kept before any
-- seat changes, so a notice that arrives early or a crash loses nothing.
CREATE TABLE IF NOT EXISTS order_returns (
    order_id        UUID        PRIMARY KEY,
    used_quantity   INTEGER     NOT NULL CHECK (used_quantity >= 0),
    used_seat_ids   UUID[]      NOT NULL DEFAULT '{}',
    used_unknown    BOOLEAN     NOT NULL,
    received_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    applied_at      TIMESTAMPTZ,
    outcome         TEXT,
    seats_synced_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_order_returns_pending
    ON order_returns (received_at) WHERE applied_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_order_returns_unsynced
    ON order_returns (applied_at) WHERE applied_at IS NOT NULL AND seats_synced_at IS NULL;
