-- Pick the first N free standing places without sorting the whole section.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_seats_available_by_column
    ON seats (section_id, column_number) WHERE status = 'AVAILABLE';
