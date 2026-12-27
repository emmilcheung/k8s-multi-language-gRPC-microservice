package graph

import (
	"context"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/acme/venue-service/internal/hold"
	"github.com/acme/venue-service/internal/repository"
	"github.com/acme/venue-service/internal/security"
	"github.com/acme/venue-service/internal/service"
)

// priceTierRepository is the subset of the price-tier repo used by GraphQL resolvers.
type priceTierRepository interface {
	Create(ctx context.Context, t *repository.PriceTier) error
	ListByPlan(ctx context.Context, planID string) ([]*repository.PriceTier, error)
}

// holdManager is the subset of hold.Manager used by GraphQL resolvers.
type holdManager interface {
	HoldSeats(ctx context.Context, planID, userID, sessionID string, seatIDs []string) (*hold.HoldResult, error)
	ReleaseHold(ctx context.Context, planID, userID string, seatIDs []string) error
}

// Resolver is the root resolver wired with data-access dependencies.
type Resolver struct {
	PlanRepo         repository.PlanRepository
	SectionRepo      repository.SectionRepository
	VenueRepo        repository.VenueRepository
	VenueSectionRepo repository.VenueSectionRepository
	PriceTierRepo    priceTierRepository
	HoldMgr          holdManager
	// Access and Verifier send organizer writes through the permission check.
	// Left nil, only the old creator comparison applies.
	Access   *service.OrganizerAccess
	Verifier *security.CallerVerifier
}

// ── mapping helpers ───────────────────────────────────────────────────────────

func mapVenueToGQL(v *repository.Venue) *Venue {
	return &Venue{
		ID:          v.ID,
		OrganizerID: v.OrganizerID,
		Name:        v.Name,
		Capacity:    v.Capacity,
		Timezone:    v.Timezone,
		Address:     v.Address,
	}
}

func mapVenueSectionToGQL(vs *repository.VenueSection) *VenueSection {
	sectionType := SectionTypeSeated
	if vs.Type == repository.SectionTypeGA {
		sectionType = SectionTypeGa
	}
	capacity := vs.RowCount * vs.ColumnCount
	if vs.Type == repository.SectionTypeGA {
		capacity = vs.ColumnCount
	}
	return &VenueSection{
		ID:           vs.ID,
		VenueID:      vs.VenueID,
		Name:         vs.Name,
		Type:         sectionType,
		RowCount:     vs.RowCount,
		ColumnCount:  vs.ColumnCount,
		DisplayOrder: vs.DisplayOrder,
		Capacity:     capacity,
	}
}

func mapPriceTierToGQL(t *repository.PriceTier) *PriceTier {
	return &PriceTier{
		ID:     t.ID,
		PlanID: t.PlanID,
		Name:   t.Name,
		Price:  t.Price,
	}
}

// mapPlanToGQL converts a domain SeatingPlan to the GraphQL model, eagerly
// attaching pre-loaded sections.  Pass nil sections to get an empty slice.
func mapPlanToGQL(plan *repository.SeatingPlan, sections []*Section) *SeatingPlan {
	assignmentMode := AssignmentModeManual
	if plan.AssignmentMode == "auto" {
		assignmentMode = AssignmentModeAuto
	}

	status := PlanStatusDraft
	switch plan.Status {
	case repository.PlanStatusActive:
		status = PlanStatusActive
	case repository.PlanStatusInactive:
		status = PlanStatusArchived
	}

	gqlSections := sections
	if gqlSections == nil {
		gqlSections = []*Section{}
	}

	return &SeatingPlan{
		ID:             plan.ID,
		Sections:       gqlSections,
		AssignmentMode: assignmentMode,
		Status:         status,
	}
}

func sectionKind(kind repository.SectionType) SectionType {
	if kind == repository.SectionTypeGA {
		return SectionTypeGa
	}
	return SectionTypeSeated
}

// mapSectionToGQL converts a domain Section + pre-loaded seats to the GraphQL
// model, computing availableSeats inline.
func mapSectionToGQL(sec *repository.Section, seats []*Seat) *Section {
	available := 0
	for _, s := range seats {
		if s.Status == SeatStatusAvailable {
			available++
		}
	}
	return &Section{
		Type: sectionKind(sec.Type), Price: sec.Price,
		ID:             sec.ID,
		Name:           sec.Name,
		Seats:          seats,
		AvailableSeats: available,
	}
}

type availabilityReader interface {
	ListSectionAvailability(context.Context, string) ([]repository.SectionAvailability, error)
}

// Use the direct availability query's selections, including fragments, aliases
// and directives. Federated plan-loader entries are shared between callers
// with potentially different selections and must retain their full maps.
func wantsSeatMap(ctx context.Context) bool {
	field := graphql.GetFieldContext(ctx)
	if field == nil || field.Field.Name != "seatingPlan" {
		return true
	}
	op := graphql.GetOperationContext(ctx)
	for _, planField := range graphql.CollectFieldsCtx(ctx, []string{"SeatingPlan"}) {
		if planField.Name != "sections" {
			continue
		}
		for _, sectionField := range graphql.CollectFields(op, planField.Selections, []string{"Section"}) {
			if sectionField.Name == "seats" {
				return true
			}
		}
	}
	return false
}

// loadSections uses counts for buyers who don't need a seat map.
func loadSections(ctx context.Context, sectionRepo repository.SectionRepository, planID string) ([]*Section, error) {
	if reader, ok := sectionRepo.(availabilityReader); ok && !wantsSeatMap(ctx) {
		counts, err := reader.ListSectionAvailability(ctx, planID)
		if err != nil {
			return nil, err
		}
		sections := make([]*Section, len(counts))
		for i, c := range counts {
			sections[i] = &Section{ID: c.ID, Name: c.Name, Type: sectionKind(c.Type), Price: c.Price, AvailableSeats: c.AvailableSeats}
		}
		return sections, nil
	}
	dbSections, err := sectionRepo.ListSectionsByPlan(ctx, planID)
	if err != nil {
		return nil, err
	}
	result := make([]*Section, len(dbSections))
	for i, s := range dbSections {
		seats, err := sectionRepo.FindSeatsBySection(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		gqlSeats := make([]*Seat, len(seats))
		for j, seat := range seats {
			status := SeatStatusAvailable
			switch seat.Status {
			case repository.SeatStatusHeld:
				status = SeatStatusHeld
			case repository.SeatStatusBlocked:
				status = SeatStatusBlocked
			case repository.SeatStatusSold, repository.SeatStatusReserved:
				status = SeatStatusSold
			}
			gqlSeats[j] = &Seat{
				ID:           seat.ID,
				Label:        seat.SeatLabel,
				RowLabel:     seat.RowLabel,
				ColumnNumber: seat.ColumnNumber,
				Price:        0, // PriceTier lookup deferred
				Status:       status,
			}
		}
		result[i] = mapSectionToGQL(s, gqlSeats)
	}
	return result, nil
}

// loadPlanWithSections loads a plan and eagerly fetches its sections.
func loadPlanWithSections(ctx context.Context, planRepo repository.PlanRepository, sectionRepo repository.SectionRepository, id string) (*SeatingPlan, error) {
	plan, err := planRepo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	sections, err := loadSections(ctx, sectionRepo, plan.ID)
	if err != nil {
		return nil, err
	}
	return mapPlanToGQL(plan, sections), nil
}

// holdResultToGQL converts a hold.HoldResult to the GraphQL SeatHoldResult.
func holdResultToGQL(r *hold.HoldResult) *SeatHoldResult {
	return &SeatHoldResult{
		Held:      r.Held,
		ExpiresAt: r.ExpiresAt.Format(time.RFC3339),
	}
}

func normalizeAssignmentMode(mode AssignmentMode) string {
	return strings.ToLower(string(mode))
}
