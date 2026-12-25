-- What payment-service charged for the order, in minor units, from payments.payment.captured.
-- NULL if not known (every order completed before this column): a refund amount is then
-- not stated rather than worked out from current prices.
ALTER TABLE orders
    ADD COLUMN captured_amount INT;
