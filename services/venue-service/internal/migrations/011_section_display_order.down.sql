DROP INDEX IF EXISTS idx_price_tiers_section_id;
ALTER TABLE price_tiers DROP COLUMN IF EXISTS section_id;
ALTER TABLE sections DROP COLUMN IF EXISTS display_order;
