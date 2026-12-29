-- Old pods still read and write the four existing statuses. A refund can
-- precede capture, so neither its payment ID nor its amount proves capture.
ALTER TABLE orders
    ADD COLUMN captured_payment_id UUID,
    ADD COLUMN refunded_at TIMESTAMPTZ,
    ADD COLUMN refund_payment_id UUID,
    ADD COLUMN refund_id UUID,
    ADD COLUMN refund_amount INT,
    ADD CONSTRAINT ck_order_refund_complete CHECK (
        num_nonnulls(refunded_at, refund_payment_id, refund_id, refund_amount) IN (0, 4)
    );
