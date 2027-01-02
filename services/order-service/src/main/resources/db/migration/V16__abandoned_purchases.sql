-- Purchases their buyers gave up on. No order may ever be made under the reservation
-- id of one. The id is derived from the buyer and the idempotency key, so a buyer can
-- only ever give up their own.
CREATE TABLE abandoned_purchases (
    reservation_id UUID        NOT NULL,
    user_id        UUID        NOT NULL,
    abandoned_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- When to next try releasing what the purchase holds; null once that is confirmed.
    -- The default leaves the first try to the request that gives the purchase up.
    release_at     TIMESTAMPTZ          DEFAULT now() + interval '30 seconds',
    CONSTRAINT pk_abandoned_purchases PRIMARY KEY (reservation_id)
);

CREATE INDEX idx_abandoned_purchases_abandoned_at ON abandoned_purchases (abandoned_at);

-- Saving an order and giving up its purchase take the same lock until they commit, so
-- one of them sees what the other did. Both functions rely on READ COMMITTED, where
-- each statement after the lock sees what has committed by then.

-- A trigger, so that the rule also holds for pods of the previous release.
CREATE FUNCTION refuse_abandoned_purchase() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended(NEW.reservation_id::text, 0));
    IF EXISTS (SELECT 1 FROM abandoned_purchases WHERE reservation_id = NEW.reservation_id) THEN
        RAISE EXCEPTION 'purchase was abandoned'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ck_orders_purchase_not_abandoned';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER trg_orders_abandoned_purchase
    BEFORE INSERT ON orders
    FOR EACH ROW WHEN (NEW.reservation_id IS NOT NULL)
    EXECUTE FUNCTION refuse_abandoned_purchase();

-- Returns the order made under the reservation id. Where there is none, gives the
-- purchase up and returns null.
CREATE FUNCTION abandon_purchase(purchase UUID, buyer UUID) RETURNS UUID LANGUAGE plpgsql AS $$
DECLARE
    made UUID;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended(purchase::text, 0));
    SELECT id INTO made FROM orders WHERE reservation_id = purchase AND user_id = buyer;
    IF made IS NULL THEN
        INSERT INTO abandoned_purchases (reservation_id, user_id) VALUES (purchase, buyer)
            ON CONFLICT (reservation_id) DO NOTHING;
    END IF;
    RETURN made;
END $$;
