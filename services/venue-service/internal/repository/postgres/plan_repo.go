package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/acme/venue-service/internal/repository"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PlanRepo implements repository.PlanRepository using pgxpool.
type PlanRepo struct {
	pool *pgxpool.Pool
}

// NewPlanRepo creates a new PlanRepo backed by the given pool.
func NewPlanRepo(pool *pgxpool.Pool) *PlanRepo {
	return &PlanRepo{pool: pool}
}

// Create inserts a new seating plan. On return, p.ID, p.Status, p.Version,
// p.LayoutJSON, p.CreatedAt, p.UpdatedAt, and mode defaults are populated.
func (r *PlanRepo) Create(ctx context.Context, p *repository.SeatingPlan) error {
	const q = `
		INSERT INTO seating_plans (venue_id, ticket_id, organizer_id, name, max_seats_per_order, assignment_mode, pricing_mode)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, status, layout_json, version, assignment_mode, pricing_mode, created_at, updated_at`

	maxSeats := p.MaxSeatsPerOrder
	if maxSeats <= 0 {
		maxSeats = 10
	}

	assignmentMode := p.AssignmentMode
	if assignmentMode == "" {
		assignmentMode = "manual"
	}

	pricingMode := p.PricingMode
	if pricingMode == "" {
		pricingMode = "single"
	}

	return conn(ctx, r.pool).QueryRow(ctx, q,
		p.VenueID, p.TicketID, p.OrganizerID, p.Name, maxSeats, assignmentMode, pricingMode,
	).Scan(&p.ID, &p.Status, &p.LayoutJSON, &p.Version, &p.AssignmentMode, &p.PricingMode, &p.CreatedAt, &p.UpdatedAt)
}

// FindByID returns a seating plan by primary key.
func (r *PlanRepo) FindByID(ctx context.Context, id string) (*repository.SeatingPlan, error) {
	// PostgreSQL reports an id that is not a UUID as an error. No plan can have
	// such an id, so answer that instead of looking like an outage.
	parsed, err := uuid.Parse(id)
	if err != nil {
		return nil, repository.ErrPlanNotFound
	}

	const q = `
		SELECT id, venue_id, COALESCE(ticket_id::text, ''), organizer_id, name,
		       status, max_seats_per_order, layout_json, version, assignment_mode, pricing_mode, created_at, updated_at,
		       COALESCE((SELECT source_id::text FROM plan_replacements WHERE replacement_id = $1), '')
		FROM seating_plans
		WHERE id = $1`

	p := &repository.SeatingPlan{}
	err = conn(ctx, r.pool).QueryRow(ctx, q, parsed.String()).Scan(
		&p.ID, &p.VenueID, &p.TicketID, &p.OrganizerID, &p.Name,
		&p.Status, &p.MaxSeatsPerOrder, &p.LayoutJSON, &p.Version, &p.AssignmentMode, &p.PricingMode,
		&p.CreatedAt, &p.UpdatedAt, &p.ReplacesPlanID,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, repository.ErrPlanNotFound
		}
		return nil, err
	}
	return p, nil
}

// FindByIDs fetches multiple seating plans in a single WHERE id = ANY($1) query
// and returns them in the same order as the input ids slice.  Missing plans are
// nil at the corresponding position.
func (r *PlanRepo) FindByIDs(ctx context.Context, ids []string) ([]*repository.SeatingPlan, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	const q = `
		SELECT id, venue_id, COALESCE(ticket_id::text, ''), organizer_id, name,
		       status, max_seats_per_order, layout_json, version, assignment_mode, pricing_mode, created_at, updated_at
		FROM seating_plans
		WHERE id = ANY($1)`

	rows, err := conn(ctx, r.pool).Query(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := make(map[string]*repository.SeatingPlan, len(ids))
	for rows.Next() {
		p := &repository.SeatingPlan{}
		if err := rows.Scan(
			&p.ID, &p.VenueID, &p.TicketID, &p.OrganizerID, &p.Name,
			&p.Status, &p.MaxSeatsPerOrder, &p.LayoutJSON, &p.Version, &p.AssignmentMode, &p.PricingMode,
			&p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		byID[p.ID] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]*repository.SeatingPlan, len(ids))
	for i, id := range ids {
		out[i] = byID[id] // nil if not found
	}
	return out, nil
}

// ListByVenue returns all seating plans for the given venue belonging to the organizer,
// ordered newest-first.
func (r *PlanRepo) ListByVenue(ctx context.Context, venueID, organizerID string) ([]*repository.SeatingPlan, error) {
	const q = `
		SELECT id, venue_id, COALESCE(ticket_id::text, ''), organizer_id, name,
		       status, max_seats_per_order, layout_json, version, assignment_mode, pricing_mode, created_at, updated_at
		FROM seating_plans
		WHERE venue_id = $1 AND organizer_id = $2
		ORDER BY created_at DESC`

	rows, err := conn(ctx, r.pool).Query(ctx, q, venueID, organizerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var plans []*repository.SeatingPlan
	for rows.Next() {
		p := &repository.SeatingPlan{}
		if err := rows.Scan(
			&p.ID, &p.VenueID, &p.TicketID, &p.OrganizerID, &p.Name,
			&p.Status, &p.MaxSeatsPerOrder, &p.LayoutJSON, &p.Version, &p.AssignmentMode, &p.PricingMode,
			&p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	return plans, rows.Err()
}

// ListActivePlans returns all seating plans with status = 'active'.
// Used by the Redis reconciler to re-seed seat state after a Redis flush.
func (r *PlanRepo) ListActivePlans(ctx context.Context) ([]*repository.SeatingPlan, error) {
	const q = `
		SELECT id, venue_id, COALESCE(ticket_id::text, ''), organizer_id, name,
		       status, max_seats_per_order, layout_json, version, assignment_mode, pricing_mode, created_at, updated_at
		FROM seating_plans
		WHERE status = 'active'
		ORDER BY created_at ASC`

	rows, err := conn(ctx, r.pool).Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var plans []*repository.SeatingPlan
	for rows.Next() {
		p := &repository.SeatingPlan{}
		if err := rows.Scan(
			&p.ID, &p.VenueID, &p.TicketID, &p.OrganizerID, &p.Name,
			&p.Status, &p.MaxSeatsPerOrder, &p.LayoutJSON, &p.Version, &p.AssignmentMode, &p.PricingMode,
			&p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	return plans, rows.Err()
}

// ListByTicket returns all seating plans attached to the given ticket for the organizer.
// Organizer-scoped to prevent unauthorized access to other organizers' plans.
func (r *PlanRepo) ListByTicket(ctx context.Context, ticketID, organizerID string) ([]*repository.SeatingPlan, error) {
	const q = `
		SELECT id, venue_id, COALESCE(ticket_id::text, ''), organizer_id, name,
		       status, max_seats_per_order, layout_json, version, assignment_mode, pricing_mode, created_at, updated_at
		FROM seating_plans
		WHERE ticket_id = $1 AND organizer_id = $2
		ORDER BY created_at DESC`

	rows, err := conn(ctx, r.pool).Query(ctx, q, ticketID, organizerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var plans []*repository.SeatingPlan
	for rows.Next() {
		p := &repository.SeatingPlan{}
		if err := rows.Scan(
			&p.ID, &p.VenueID, &p.TicketID, &p.OrganizerID, &p.Name,
			&p.Status, &p.MaxSeatsPerOrder, &p.LayoutJSON, &p.Version, &p.AssignmentMode, &p.PricingMode,
			&p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	return plans, rows.Err()
}

// Activate puts a draft or inactive plan on sale. The plan row stays locked
// from the check to the status change, so no zone edit can slip between them.
// The refusals are the errors of repository.CheckPlanActivation.
func (r *PlanRepo) Activate(ctx context.Context, planID string, expectedVersion int) error {
	return inTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		p, err := lockPlan(ctx, tx, planID)
		if err != nil {
			return err
		}
		if p.status == repository.PlanStatusActive {
			return repository.ErrPlanAlreadyActive
		}
		if p.status == repository.PlanStatusInactive {
			var replaced bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM plan_replacements WHERE source_id = $1)`, planID).Scan(&replaced); err != nil {
				return err
			}
			if replaced {
				return repository.ErrPlanReplaced
			}
		}
		zones, err := listSections(ctx, tx, planID)
		if err != nil {
			return err
		}
		if err := repository.CheckPlanActivation(p.status, p.pricingMode, p.assignmentMode, zones); err != nil {
			return err
		}

		// Attempt activation with optimistic concurrency check.
		const q = `
			UPDATE seating_plans
			SET status = 'active', updated_at = now()
			WHERE id = $1 AND version = $2 AND status IN ('draft', 'inactive')
			RETURNING id`
		var id string
		err = tx.QueryRow(ctx, q, planID, expectedVersion).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return repository.ErrVersionConflict
		}
		return err
	})
}

// Deactivate transitions an active seating plan to inactive status.
// Only the plan owner may deactivate, and the plan must currently be active.
// Returns ErrPlanNotFound if the plan does not exist or is not owned by organizerID.
// Returns ErrPlanNotActive if the plan is not currently active.
func (r *PlanRepo) Deactivate(ctx context.Context, planID, organizerID string) error {
	p, err := r.FindByID(ctx, planID)
	if err != nil {
		return err
	}
	if p.OrganizerID != organizerID {
		return repository.ErrPlanNotFound // surface as 404 to prevent probing
	}
	if p.Status != repository.PlanStatusActive {
		return repository.ErrPlanNotActive
	}

	const q = `
		UPDATE seating_plans
		SET status = 'inactive', updated_at = now()
		WHERE id = $1 AND organizer_id = $2 AND status = 'active'
		RETURNING id`

	var id string
	err = conn(ctx, r.pool).QueryRow(ctx, q, planID, organizerID).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return repository.ErrPlanNotActive
		}
		return err
	}
	return nil
}

// Update writes the supplied changes in one statement. The row lock taken by
// "old" makes a concurrent writer finish first, so both the values kept and the
// values reported as previous are the ones stored at write time.
//
// Once opened, assignment and pricing modes are immutable.
func (r *PlanRepo) Update(ctx context.Context, planID, organizerID string, c repository.PlanChanges) (*repository.SeatingPlan, *repository.SeatingPlan, error) {
	const q = `
		WITH old AS (
			SELECT id, name, max_seats_per_order, assignment_mode, pricing_mode
			FROM seating_plans
			WHERE id = $5 AND organizer_id = $6
			FOR UPDATE
		)
		UPDATE seating_plans p
		SET name = COALESCE($1, p.name),
		    max_seats_per_order = COALESCE($2, p.max_seats_per_order),
		    assignment_mode = COALESCE($3, p.assignment_mode),
		    pricing_mode = COALESCE($4, p.pricing_mode),
		    updated_at = now()
		FROM old
		WHERE p.id = old.id
		RETURNING p.id, p.venue_id, COALESCE(p.ticket_id::text, ''), p.organizer_id, p.name,
		          p.status, p.max_seats_per_order, p.layout_json, p.version, p.assignment_mode, p.pricing_mode,
		          p.created_at, p.updated_at,
		          old.name, old.max_seats_per_order, old.assignment_mode, old.pricing_mode`

	after := &repository.SeatingPlan{}
	var previous repository.SeatingPlan
	err := inTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, q, c.Name, c.MaxSeatsPerOrder, c.AssignmentMode, c.PricingMode, planID, organizerID).Scan(
			&after.ID, &after.VenueID, &after.TicketID, &after.OrganizerID, &after.Name,
			&after.Status, &after.MaxSeatsPerOrder, &after.LayoutJSON, &after.Version, &after.AssignmentMode, &after.PricingMode,
			&after.CreatedAt, &after.UpdatedAt,
			&previous.Name, &previous.MaxSeatsPerOrder, &previous.AssignmentMode, &previous.PricingMode,
		)
		if err != nil {
			return err
		}
		if after.Status == repository.PlanStatusDraft {
			if after.AssignmentMode == previous.AssignmentMode && after.PricingMode == previous.PricingMode {
				return nil
			}
			var replacement bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM plan_replacements WHERE replacement_id = $1)`, planID).Scan(&replacement); err != nil {
				return err
			}
			if replacement {
				return repository.ErrModeLocked
			}
			return nil
		}
		if after.PricingMode == "section" && previous.PricingMode != "section" {
			// Preserve the detailed list for clients which already surface it.
			zones, err := listSections(ctx, tx, planID)
			if err != nil {
				return err
			}
			if err := repository.CheckZonePrices(zones); err != nil {
				return err
			}
		}
		if after.AssignmentMode != previous.AssignmentMode || after.PricingMode != previous.PricingMode {
			return repository.ErrModeLocked
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, repository.ErrPlanNotFound
		}
		return nil, nil, err
	}
	before := *after
	before.Name, before.MaxSeatsPerOrder = previous.Name, previous.MaxSeatsPerOrder
	before.AssignmentMode, before.PricingMode = previous.AssignmentMode, previous.PricingMode
	return &before, after, nil
}

// SaveLayout persists a free-form layout_json blob for the plan.
//
// A zone node (see zoneNodeID) that names no zone of this plan is left out, so
// an editor holding an older copy cannot bring a deleted zone back. Every other
// node, such as a stage, is stored as sent.
//
// The layout is stored as sent first, so PostgreSQL accepts or refuses exactly
// what arrived, and only the stored value is pruned.
func (r *PlanRepo) SaveLayout(ctx context.Context, planID, organizerID string, layoutJSON json.RawMessage) error {
	if len(layoutJSON) == 0 {
		layoutJSON = json.RawMessage("{}")
	}
	const q = `
		UPDATE seating_plans
		SET layout_json = $1, updated_at = now()
		WHERE id = $2 AND organizer_id = $3
		RETURNING layout_json`

	err := inTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Locked in its own statement, so the zones read below include a delete
		// that committed while this waited.
		p, err := lockPlan(ctx, tx, planID)
		if err != nil {
			return err
		}
		var previous json.RawMessage
		if p.status != repository.PlanStatusDraft {
			if err := tx.QueryRow(ctx, `SELECT layout_json FROM seating_plans WHERE id=$1`, planID).Scan(&previous); err != nil {
				return err
			}
		}
		var stored json.RawMessage
		if err := tx.QueryRow(ctx, q, layoutJSON, planID, organizerID).Scan(&stored); err != nil {
			return err
		}
		zones, err := listSections(ctx, tx, planID)
		if err != nil {
			return err
		}
		before, after := layoutByID(previous), layoutByID(stored)
		kept := make(map[string]bool, len(zones))
		for _, z := range zones {
			if p.status != repository.PlanStatusDraft && !slices.Equal(before[z.ID], after[z.ID]) {
				if err := allowMove(ctx, tx, z.ID); err != nil {
					return err
				}
			}
			kept[z.ID] = true
		}
		return pruneStoredLayout(ctx, tx, planID, stored, func(zoneID string) bool { return !kept[zoneID] })
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.ErrPlanNotFound
	}
	return err
}
