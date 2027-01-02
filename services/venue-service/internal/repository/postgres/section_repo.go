package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/acme/venue-service/internal/repository"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// querier is satisfied by both *pgxpool.Pool and pgx.Tx, so the section and seat
// insert helpers can run standalone or inside a caller's transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// SectionRepo implements repository.SectionRepository using pgxpool.
type SectionRepo struct {
	pool *pgxpool.Pool
}

// NewSectionRepo creates a new SectionRepo backed by the given pool.
func NewSectionRepo(pool *pgxpool.Pool) *SectionRepo {
	return &SectionRepo{pool: pool}
}

// CreateSection inserts a new section. On return, s.ID, s.CreatedAt, s.UpdatedAt are populated.
func (r *SectionRepo) CreateSection(ctx context.Context, s *repository.Section) error {
	return createSection(ctx, conn(ctx, r.pool), s)
}

// createSection stamps created_at with the clock rather than the transaction
// start, so sections copied together keep the order they were copied in.
func createSection(ctx context.Context, db querier, s *repository.Section) error {
	const q = `
		INSERT INTO sections (plan_id, name, type, row_count, column_count, price_tier_id, display_order, created_at)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, '')::uuid, $7, clock_timestamp())
		RETURNING id, created_at, updated_at`
	return db.QueryRow(ctx, q, s.PlanID, s.Name, s.Type, s.RowCount, s.ColumnCount, s.PriceTierID, s.DisplayOrder).
		Scan(&s.ID, &s.CreatedAt, &s.UpdatedAt)
}

// BulkInsertSeats auto-generates seat rows for a newly created section using a
// pgx batch to avoid N round-trips. priceTierID is optional; pass "" for NULL.
func (r *SectionRepo) BulkInsertSeats(ctx context.Context, sectionID, planID, sectionType, priceTierID string, rowCount, columnCount int) error {
	return bulkInsertSeats(ctx, conn(ctx, r.pool), sectionID, planID, sectionType, priceTierID, rowCount, columnCount)
}

func bulkInsertSeats(ctx context.Context, db querier, sectionID, planID, sectionType, priceTierID string, rowCount, columnCount int) error {
	return extendSeats(ctx, db, sectionID, planID, sectionType, priceTierID, rowCount, columnCount, 0, 0)
}

func seatRowLabel(r int) string { return fmt.Sprintf("R%d", r) }

func extendSeats(ctx context.Context, db querier, sectionID, planID, sectionType, priceTierID string, rowCount, columnCount, existingRows, existingColumns int) error {
	const q = `
		INSERT INTO seats (section_id, plan_id, seat_label, row_label, column_number, price_tier_id, attributes)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, '')::uuid, $7)`

	batch := &pgx.Batch{}

	switch sectionType {
	case string(repository.SectionTypeSeated):
		for r := 1; r <= rowCount; r++ {
			first := 1
			if r <= existingRows {
				first = existingColumns + 1
			}
			for c := first; c <= columnCount; c++ {
				label := fmt.Sprintf("R%dS%d", r, c)
				rowLabel := seatRowLabel(r)
				batch.Queue(q, sectionID, planID, label, rowLabel, c, priceTierID, "{}")
			}
		}
	case string(repository.SectionTypeGA):
		for i := existingColumns + 1; i <= columnCount; i++ {
			label := fmt.Sprintf("GA%d", i)
			batch.Queue(q, sectionID, planID, label, "GA", i, priceTierID, "{}")
		}
	default:
		return fmt.Errorf("unknown section type: %s", sectionType)
	}

	if batch.Len() == 0 {
		return nil
	}

	br := db.SendBatch(ctx, batch)
	defer br.Close() //nolint:errcheck

	for i := 0; i < batch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return nil
}

// ProvisionFromVenue clones venue template sections into plan-scoped sections and
// generates seat rows for each.  Idempotent: returns (0, nil) if the plan already
// has sections.  Returns the count of sections provisioned.
func (r *SectionRepo) ProvisionFromVenue(ctx context.Context, planID, venueID string) (int, error) {
	// One transaction for the whole clone. pg_advisory_xact_lock serialises concurrent
	// callers for the same plan (the COUNT guard below is otherwise a check-then-act
	// race), and committing only at the end makes the clone atomic so a mid-loop
	// failure cannot leave a half-built plan that the COUNT guard then treats as
	// complete forever. Doing the inserts on this same tx — rather than on the
	// pool — keeps each caller to ONE pooled connection, which is what stops the pool
	// from deadlocking under concurrent provisioning.
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, planID); err != nil {
		return 0, err
	}

	// Check idempotency: if plan already has sections, do nothing.
	var existing int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM sections WHERE plan_id = $1`, planID,
	).Scan(&existing); err != nil {
		return 0, err
	}
	if existing > 0 {
		return 0, nil
	}

	count, err := provisionSections(ctx, tx, planID, venueID)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return count, nil
}

func provisionSections(ctx context.Context, tx pgx.Tx, planID, venueID string) (int, error) {
	// Fetch venue template sections ordered by display_order.
	const vsQ = `
		SELECT id, name, type, row_count, column_count, display_order
		FROM   venue_sections
		WHERE  venue_id = $1
		ORDER  BY display_order, created_at`

	rows, err := tx.Query(ctx, vsQ, venueID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type templateSection struct {
		id          string
		name        string
		sectionType string
		rowCount    int
		colCount    int
		order       int
	}
	var templates []templateSection
	for rows.Next() {
		var ts templateSection
		if err := rows.Scan(&ts.id, &ts.name, &ts.sectionType, &ts.rowCount, &ts.colCount, &ts.order); err != nil {
			return 0, err
		}
		templates = append(templates, ts)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	if len(templates) == 0 {
		return 0, nil
	}

	// Clone each template section into the plan.
	for _, ts := range templates {
		s := &repository.Section{
			PlanID:      planID,
			Name:        ts.name,
			Type:        repository.SectionType(ts.sectionType),
			RowCount:    ts.rowCount,
			ColumnCount: ts.colCount,

			DisplayOrder: ts.order,
		}
		if err := createSection(ctx, tx, s); err != nil {
			return 0, fmt.Errorf("provision section %q: %w", ts.name, err)
		}
		if err := bulkInsertSeats(ctx, tx, s.ID, planID, ts.sectionType, "", ts.rowCount, ts.colCount); err != nil {
			return 0, fmt.Errorf("provision seats for section %q: %w", ts.name, err)
		}
	}

	return len(templates), nil
}

func (r *SectionRepo) FindSectionByID(ctx context.Context, id string) (*repository.Section, error) {
	return scanSection(conn(ctx, r.pool).QueryRow(ctx,
		`SELECT `+sectionColumns+` `+sectionFrom+` WHERE s.id = $1`, id))
}

// ListSectionAvailability reads names and counts in one snapshot. Count
// only available places, keeping sold-out zones in the usual display order.
func (r *SectionRepo) ListSectionAvailability(ctx context.Context, planID string) ([]repository.SectionAvailability, error) {
	rows, err := conn(ctx, r.pool).Query(ctx, `
		SELECT z.type, t.price::text, z.id, z.name, count(s.section_id)
		FROM sections z
		LEFT JOIN price_tiers t ON t.id = z.price_tier_id
		LEFT JOIN seats s ON s.section_id = z.id AND s.status = 'AVAILABLE'
		WHERE z.plan_id = $1
		GROUP BY z.id, t.price
		ORDER BY z.display_order, z.created_at, z.id`, planID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[repository.SectionAvailability])
}

// ListSectionsByPlan returns all sections for a seating plan in display order.
func (r *SectionRepo) ListSectionsByPlan(ctx context.Context, planID string) ([]*repository.Section, error) {
	return listSections(ctx, conn(ctx, r.pool), planID)
}

// UpsertSeat creates or updates a seat. ID is used for upsert key.
// On insert, seat.ID, seat.CreatedAt, seat.UpdatedAt are populated.
func (r *SectionRepo) UpsertSeat(ctx context.Context, seat *repository.Seat) error {
	const q = `
		INSERT INTO seats (section_id, plan_id, price_tier_id, seat_label, row_label, column_number, attributes)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO UPDATE
		SET seat_label    = EXCLUDED.seat_label,
		    row_label     = EXCLUDED.row_label,
		    column_number = EXCLUDED.column_number,
		    price_tier_id = EXCLUDED.price_tier_id,
		    attributes    = EXCLUDED.attributes,
		    updated_at    = now()
		RETURNING id, status, version, created_at, updated_at`

	attrs := seat.Attributes
	if attrs == "" {
		attrs = "{}"
	}

	return r.pool.QueryRow(ctx, q,
		seat.SectionID, seat.PlanID, seat.PriceTierID,
		seat.SeatLabel, seat.RowLabel, seat.ColumnNumber, attrs,
	).Scan(&seat.ID, &seat.Status, &seat.Version, &seat.CreatedAt, &seat.UpdatedAt)
}

func (r *SectionRepo) orderedSectionSeats(ctx context.Context, q, sectionID string) ([]*repository.Seat, error) {
	seats, err := r.scanSeats(ctx, q, sectionID)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(seats, func(a, b *repository.Seat) int {
		if a.RowLabel == b.RowLabel {
			return cmp.Compare(a.ColumnNumber, b.ColumnNumber)
		}
		return repository.CompareRows(a.RowLabel, b.RowLabel)
	})
	return seats, nil
}

// FindSeatsBySection returns all seats in a section, ordered by row+column.
func (r *SectionRepo) FindSeatsBySection(ctx context.Context, sectionID string) ([]*repository.Seat, error) {
	const q = `
		SELECT id, section_id, plan_id, price_tier_id, seat_label, row_label,
		       column_number, status, COALESCE(held_by::text,''), held_until,
		       attributes::text, version, created_at, updated_at
		FROM seats
		WHERE section_id = $1`
	return r.orderedSectionSeats(ctx, q, sectionID)
}

// FindSeatsByPlan returns every seat in the plan's sections in one statement,
// so reading a plan costs one query however many sections it has. Seats are
// matched through their section, as FindSeatsBySection per section did, so only
// seats in this plan's sections are returned. Order is not guaranteed.
func (r *SectionRepo) FindSeatsByPlan(ctx context.Context, planID string) ([]*repository.Seat, error) {
	const q = `
		SELECT s.id, s.section_id, s.plan_id, s.price_tier_id, s.seat_label, s.row_label,
		       s.column_number, s.status, COALESCE(s.held_by::text,''), s.held_until,
		       s.attributes::text, s.version, s.created_at, s.updated_at
		FROM seats s
		JOIN sections sec ON sec.id = s.section_id
		WHERE sec.plan_id = $1`
	return r.scanSeats(ctx, q, planID)
}

// FindSeatsByIDs returns seats matching the given IDs. Order is not guaranteed.
func (r *SectionRepo) FindSeatsByIDs(ctx context.Context, seatIDs []string) ([]*repository.Seat, error) {
	if len(seatIDs) == 0 {
		return nil, nil
	}
	const q = `
		SELECT id, section_id, plan_id, price_tier_id, seat_label, row_label,
		       column_number, status, COALESCE(held_by::text,''), held_until,
		       attributes::text, version, created_at, updated_at
		FROM seats
		WHERE id = ANY($1)`
	return r.scanSeats(ctx, q, seatIDs)
}

// GetAvailableSeatsInSection returns all AVAILABLE seats in the given section.
func (r *SectionRepo) GetAvailableSeatsInSection(ctx context.Context, sectionID string) ([]*repository.Seat, error) {
	const q = `
		SELECT id, section_id, plan_id, price_tier_id, seat_label, row_label,
		       column_number, status, COALESCE(held_by::text,''), held_until,
		       attributes::text, version, created_at, updated_at
		FROM seats
		WHERE section_id = $1 AND status = 'AVAILABLE'`
	return r.orderedSectionSeats(ctx, q, sectionID)
}

// HoldSeats atomically transitions seats AVAILABLE (or HELD with an expired
// hold) → HELD for the given user.
// Uses a FOR UPDATE lock to prevent concurrent hold races.
// Returns ErrSeatNotAvailable if any seat is not free.
func (r *SectionRepo) HoldSeats(ctx context.Context, planID string, seatIDs []string, userID string, expiresAt time.Time, maxPerUser int) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	paused, err := salesPaused(ctx, tx, planID)
	if err != nil {
		return err
	}
	if paused {
		return repository.ErrPlanNotActive
	}
	if err := lockBuyerOnPlan(ctx, tx, planID, userID, maxPerUser); err != nil {
		return err
	}

	// Lock all target seats for update. A seat from another plan is not
	// found, so it is refused below like any unavailable seat.
	const lockQ = `
		SELECT id, status, COALESCE(status = 'HELD' AND held_until < now(), false) AS lapsed
		FROM seats WHERE id = ANY($1) AND plan_id = $2 ORDER BY id FOR UPDATE`
	rows, err := tx.Query(ctx, lockQ, seatIDs, planID)
	if err != nil {
		return err
	}
	free := make(map[string]bool, len(seatIDs))
	for rows.Next() {
		var id, status string
		var lapsed bool
		if err := rows.Scan(&id, &status, &lapsed); err != nil {
			rows.Close()
			return err
		}
		free[id] = status == string(repository.SeatStatusAvailable) || lapsed
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Verify all seats exist and are AVAILABLE, or HELD by a hold whose time
	// has run out. Taking over a lapsed hold here means a seat goes back on
	// sale the moment its hold expires, not when the sweeper next runs.
	for _, id := range seatIDs {
		if !free[id] {
			return repository.ErrSeatNotAvailable
		}
	}

	if err := checkSeatLimit(ctx, tx, planID, userID, seatIDs, maxPerUser); err != nil {
		return err
	}

	// Apply transition.
	const updateQ = `
		UPDATE seats
		SET status     = 'HELD',
		    held_by    = $1,
		    held_until = $2,
		    version    = version + 1,
		    updated_at = now()
		WHERE id = ANY($3)`
	if _, err := tx.Exec(ctx, updateQ, userID, expiresAt, seatIDs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// lockBuyerOnPlan serialises one buyer's holds and reserves on one plan for the
// rest of the transaction, so two parallel requests can't each count the seats
// before the other has written its own. It must be taken before any seat row
// lock: every capped transaction then acquires locks in the same order.
// maxPerUser <= 0 means no cap, so nothing is locked.
func lockBuyerOnPlan(ctx context.Context, tx pgx.Tx, planID, userID string, maxPerUser int) error {
	if maxPerUser <= 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, planID+":"+userID)
	return err
}

// checkSeatLimit fails with ErrSeatLimitExceeded when the buyer's seats on the
// plan — live holds, reserved and sold, plus the requested ones — would exceed
// maxPerUser. Seats are counted once, so re-holding or reserving a seat the
// buyer already holds does not count it twice. On automatic plans standing
// places have their own ticket-wide cap and do not use the seated allowance.
func checkSeatLimit(ctx context.Context, tx pgx.Tx, planID, userID string, seatIDs []string, maxPerUser int) error {
	if maxPerUser <= 0 {
		return nil
	}
	const q = `
		SELECT count(*) FROM (
			SELECT id FROM seats
			WHERE  plan_id = $1 AND status = 'HELD' AND held_by = $2 AND held_until > now()
			UNION
			SELECT unnest($3::uuid[])
			UNION
			SELECT i.seat_id
			FROM   seat_reservations r
			JOIN   seat_reservation_items i ON i.reservation_id = r.id
			WHERE  r.plan_id = $1 AND r.user_id = $2 AND r.status IN ('RESERVED', 'SOLD')
			  AND  i.returned_at IS NULL
		) AS buyer_seats
		JOIN seats s ON s.id = buyer_seats.id
		JOIN sections z ON z.id = s.section_id
		JOIN seating_plans p ON p.id = s.plan_id
		WHERE z.type = 'seated' OR p.assignment_mode = 'manual'`
	var n int
	if err := tx.QueryRow(ctx, q, planID, userID, seatIDs).Scan(&n); err != nil {
		return err
	}
	if n > maxPerUser {
		return repository.ErrSeatLimitExceeded
	}
	return nil
}

// ReleaseHold releases HELD seats back to AVAILABLE for the given user.
// Seats not held by the user are silently skipped (idempotent-friendly).
func (r *SectionRepo) ReleaseHold(ctx context.Context, seatIDs []string, userID string) error {
	const q = `
		UPDATE seats
		SET status     = 'AVAILABLE',
		    held_by    = NULL,
		    held_until = NULL,
		    version    = version + 1,
		    updated_at = now()
		WHERE id = ANY($1) AND held_by = $2 AND status = 'HELD'`
	_, err := r.pool.Exec(ctx, q, seatIDs, userID)
	return err
}

// ReserveSeats atomically transitions HELD or AVAILABLE seats → RESERVED.
// The reservationID is stored in the seat's held_by column as a projection
// (the reservation ledger is the durable authority).
// Returns ErrSeatNotAvailable if any seat cannot be reserved.
func (r *SectionRepo) ReserveSeats(ctx context.Context, seatIDs []string, reservationID string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	const lockQ = `SELECT id, status FROM seats WHERE id = ANY($1) FOR UPDATE`
	rows, err := tx.Query(ctx, lockQ, seatIDs)
	if err != nil {
		return err
	}
	locked := make(map[string]string, len(seatIDs))
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			rows.Close()
			return err
		}
		locked[id] = status
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, id := range seatIDs {
		st, ok := locked[id]
		if !ok {
			return repository.ErrSeatNotAvailable
		}
		if st != string(repository.SeatStatusHeld) && st != string(repository.SeatStatusAvailable) {
			return repository.ErrSeatNotAvailable
		}
	}

	const updateQ = `
		UPDATE seats
		SET status     = 'RESERVED',
		    held_by    = $1,
		    held_until = NULL,
		    version    = version + 1,
		    updated_at = now()
		WHERE id = ANY($2)`
	if _, err := tx.Exec(ctx, updateQ, reservationID, seatIDs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ReleaseReservedSeats transitions RESERVED seats → AVAILABLE.
func (r *SectionRepo) ReleaseReservedSeats(ctx context.Context, seatIDs []string) error {
	const q = `
		UPDATE seats
		SET status     = 'AVAILABLE',
		    held_by    = NULL,
		    held_until = NULL,
		    version    = version + 1,
		    updated_at = now()
		WHERE id = ANY($1) AND status = 'RESERVED'`
	_, err := r.pool.Exec(ctx, q, seatIDs)
	return err
}

// SellSeats transitions RESERVED seats → SOLD (terminal).
func (r *SectionRepo) SellSeats(ctx context.Context, seatIDs []string) error {
	const q = `
		UPDATE seats
		SET status     = 'SOLD',
		    version    = version + 1,
		    updated_at = now()
		WHERE id = ANY($1) AND status = 'RESERVED'`
	_, err := r.pool.Exec(ctx, q, seatIDs)
	return err
}

// SweepExpiredHolds releases all HELD seats whose held_until timestamp has
// already passed. Called periodically by the hold sweeper goroutine.
// Only one pod sweeps per tick: it takes pg_try_advisory_xact_lock and returns
// (0, nil) without sweeping when another pod already holds it.
// Returns the number of seats released.
func (r *SectionRepo) SweepExpiredHolds(ctx context.Context) (int64, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	// Attempt to become leader for this sweep cycle.
	var gotLock bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext($1))`, "venue-hold-sweeper").Scan(&gotLock); err != nil {
		return 0, err
	}
	if !gotLock {
		// Another pod is sweeping this tick.
		return 0, nil
	}

	// We are the leader; run the sweep.
	const q = `
		UPDATE seats
		SET status     = 'AVAILABLE',
		    held_by    = NULL,
		    held_until = NULL,
		    version    = version + 1,
		    updated_at = now()
		WHERE status = 'HELD'
		  AND held_until < now()`
	tag, err := tx.Exec(ctx, q)
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}

	return tag.RowsAffected(), nil
}

// ── internal helpers ──────────────────────────────────────────────────────────

func (r *SectionRepo) scanSeats(ctx context.Context, q string, arg any) ([]*repository.Seat, error) {
	rows, err := r.pool.Query(ctx, q, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var seats []*repository.Seat
	for rows.Next() {
		s := &repository.Seat{}
		var priceTierID sql.NullString
		if err := rows.Scan(
			&s.ID, &s.SectionID, &s.PlanID, &priceTierID,
			&s.SeatLabel, &s.RowLabel, &s.ColumnNumber,
			&s.Status, &s.HeldBy, &s.HeldUntil,
			&s.Attributes, &s.Version,
			&s.CreatedAt, &s.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if priceTierID.Valid {
			s.PriceTierID = priceTierID.String
		} else {
			s.PriceTierID = ""
		}
		seats = append(seats, s)
	}
	return seats, rows.Err()
}

// ListPlanOffers uses the same availability and section prices as
// ListSectionAvailability. A missing tier means the ticket price also competes.
func (r *SectionRepo) ListPlanOffers(ctx context.Context, ids []string) ([]repository.PlanOffer, error) {
	rows, err := conn(ctx, r.pool).Query(ctx, `
		SELECT p.id, COALESCE(min(t.price)::text, ''), bool_or(t.price IS NULL)
		FROM seating_plans p JOIN sections z ON z.plan_id = p.id
		LEFT JOIN price_tiers t ON t.id = z.price_tier_id
		WHERE p.id = ANY($1::uuid[]) AND p.status = 'active'
		  AND EXISTS (SELECT 1 FROM seats s WHERE s.section_id = z.id AND s.status = 'AVAILABLE')
		GROUP BY p.id`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[repository.PlanOffer])
}
