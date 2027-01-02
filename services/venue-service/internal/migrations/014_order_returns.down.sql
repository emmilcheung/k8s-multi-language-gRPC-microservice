DROP TABLE IF EXISTS order_returns;
ALTER TABLE seats DROP COLUMN IF EXISTS close_requested_for;
ALTER TABLE seat_reservation_items DROP COLUMN IF EXISTS returned_at;
