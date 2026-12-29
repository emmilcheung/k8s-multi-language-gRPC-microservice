-- Give every order that can still be paid the price it was made at.
-- Separate from V12, whose lock blocks all use of the table until it commits.

-- The created event holds that price. The outbox keeps a day of events, and an order is open
-- for minutes.
UPDATE orders o
SET unit_price = round((e.payload -> 'data' ->> 'ticketPrice')::numeric, 2)
FROM outbox e
WHERE e.topic = 'orders.order.created'
  AND e.partition_key = o.id::text
  AND e.payload -> 'data' ->> 'ticketPrice' IS NOT NULL
  AND o.order_type = 'GA'
  AND o.status IN ('CREATED', 'AWAITING_PAYMENT')
  AND o.unit_price IS NULL;

-- Any other open order is fixed at the price it would be charged now.
UPDATE orders o
SET unit_price = t.price
FROM order_tickets t
WHERE t.id = o.ticket_id
  AND o.order_type = 'GA'
  AND o.status IN ('CREATED', 'AWAITING_PAYMENT')
  AND o.unit_price IS NULL;
