-- Organizer-controlled order of the zones in a plan. Rows that predate this
-- keep 0, so they stay in creation order.
ALTER TABLE sections
  ADD COLUMN IF NOT EXISTS display_order INTEGER NOT NULL DEFAULT 0;

-- Set on a price tier that was made for one zone's own price. Tiers created
-- through the price-tier API keep NULL and are never rewritten by zone edits.
ALTER TABLE price_tiers
  ADD COLUMN IF NOT EXISTS section_id UUID NULL REFERENCES sections (id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_price_tiers_section_id
  ON price_tiers (section_id) WHERE section_id IS NOT NULL;
