CREATE TABLE refunded_orders (
    order_id UUID PRIMARY KEY,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Old pods also insert directly into admission_credentials. Serialize even the
-- first insert (when no row exists) with the refund, until the outbox commits.
-- At READ COMMITTED the separate SELECT sees refunds committed while waiting.
CREATE FUNCTION guard_refunded_pass() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM pg_advisory_xact_lock(hashtextextended(NEW.order_id::text, 0));
        IF EXISTS (SELECT FROM refunded_orders WHERE order_id = NEW.order_id) THEN
            RAISE EXCEPTION 'order refunded' USING ERRCODE = 'P1001';
        END IF;
    ELSIF OLD.status = 'REVOKED' AND
          (NEW.status, NEW.buyer_user_id) IS DISTINCT FROM (OLD.status, OLD.buyer_user_id) THEN
        RAISE EXCEPTION 'pass revoked';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_refunded_pass
BEFORE INSERT OR UPDATE OF status, buyer_user_id ON admission_credentials
FOR EACH ROW EXECUTE FUNCTION guard_refunded_pass();
