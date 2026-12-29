-- The price of one ticket when the order was made. Until now an order had no price of its own
-- and was priced from order_tickets, which follows every later edit of the ticket.
-- Seated orders keep their prices in order_seats, so this stays NULL for them.
ALTER TABLE orders
    ADD COLUMN unit_price NUMERIC(12,2),
    ADD CONSTRAINT ck_orders_unit_price_non_negative CHECK (unit_price >= 0);

-- During a rolling deployment the previous version still inserts orders, without the new
-- column. It prices them from order_tickets, so take the same value at the same moment.
-- Can be dropped once no pod of a version before this migration runs.
CREATE FUNCTION set_order_unit_price() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    SELECT price INTO NEW.unit_price FROM order_tickets WHERE id = NEW.ticket_id;
    RETURN NEW;
END
$$;

CREATE TRIGGER trg_orders_unit_price
    BEFORE INSERT ON orders
    FOR EACH ROW
    WHEN (NEW.unit_price IS NULL AND NEW.order_type = 'GA')
    EXECUTE FUNCTION set_order_unit_price();
