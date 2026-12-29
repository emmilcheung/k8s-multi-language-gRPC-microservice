-- Keep status COMPLETE so older pods can still load and update the row.
ALTER TABLE orders ADD COLUMN refunded_at TIMESTAMPTZ;
