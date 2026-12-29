-- Keep COMPLETE readable and writable by older pods. Legacy captures can lack
-- a payment ID, so retain the refund's identity independently for replay checks.
ALTER TABLE orders
    ADD COLUMN captured_payment_id UUID,
    ADD COLUMN refunded_at TIMESTAMPTZ,
    ADD COLUMN refund_payment_id UUID,
    ADD COLUMN refund_id UUID,
    ADD COLUMN refund_amount INT,
    ADD CONSTRAINT ck_order_refund_complete CHECK (
        num_nonnulls(refunded_at, refund_payment_id, refund_id, refund_amount) IN (0, 4)
        AND (refunded_at IS NULL OR status = 'COMPLETE')
        AND (captured_payment_id IS NULL OR refund_payment_id IS NULL OR captured_payment_id = refund_payment_id)
    );
