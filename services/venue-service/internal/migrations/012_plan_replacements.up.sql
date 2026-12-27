-- No existing plan changes. A retry after a lost reply returns the same draft.
CREATE TABLE IF NOT EXISTS plan_replacements (
    source_id UUID PRIMARY KEY REFERENCES seating_plans (id),
    replacement_id UUID UNIQUE NOT NULL REFERENCES seating_plans (id),
    CHECK (source_id <> replacement_id)
);
