-- The same for orders closed before V12. Separate from V13 so that this longer update does
-- not hold up payments of open orders.

-- Closed within the last day: from the created event.
UPDATE orders o
SET unit_price = round((e.payload -> 'data' ->> 'ticketPrice')::numeric, 2)
FROM outbox e
WHERE e.topic = 'orders.order.created'
  AND e.partition_key = o.id::text
  AND e.payload -> 'data' ->> 'ticketPrice' IS NOT NULL
  AND o.order_type = 'GA'
  AND o.unit_price IS NULL;

-- Cancelled earlier without a payment: fixed at the price known now, so that it stops
-- changing. The price it was made at is not recorded anywhere.
UPDATE orders o
SET unit_price = t.price
FROM order_tickets t
WHERE t.id = o.ticket_id
  AND o.order_type = 'GA'
  AND o.status = 'CANCELLED'
  AND o.cancel_reason IS DISTINCT FROM 'UNFULFILLABLE_REFUNDED'
  AND o.unit_price IS NULL;

-- Orders that were paid stay NULL: writing today's price would claim it was the price paid.
-- With a captured_amount the application works the price back from it.
